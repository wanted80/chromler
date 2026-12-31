// Package browser runs one guarded navigation at a time through Chromium's private CDP pipe.
package browser

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
	"golang.org/x/sys/unix"
)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

type originContext struct {
	origin string
	id     cdp.BrowserContextID
}

type Session struct {
	cfg              config.Browser
	profile          profile
	product, version string
	graphicsRequest  string
	ctx              context.Context
	browser          cdp.Session
	lost             <-chan struct{}
	process          *os.Process
	release          func()
	running, closed  atomic.Bool
	closeOnce        sync.Once
	closeErr         error
	origins          []originContext
}

// A private display belongs to exactly one Chrome process. Xvfb -displayfd allocates
// the number atomically and reports it only once the server accepts connections.
func startDisplay(ctx context.Context, p profile) (string, func(), error) {
	// Chrome reserves a pixel when fitting a window to an X display.
	cmd := exec.CommandContext(ctx, "Xvfb", "-displayfd", "1", "-screen", "0", fmt.Sprintf("%dx%dx24", p.Screen.Width+1, p.Screen.Height+1), "-nolisten", "tcp")
	r, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return "", nil, err
	}
	defer r.Close()
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	data, err := bufio.NewReaderSize(r, 32).ReadSlice('\n')
	if err != nil {
		stop()
		return "", nil, errors.New("virtual display failed to initialize")
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 16)
	if err != nil {
		stop()
		return "", nil, errors.New("invalid virtual display number")
	}
	return ":" + strconv.FormatUint(n, 10), stop, nil
}

// A Linux GPU deployment explicitly passes the DRM render node to the
// non-root worker. Keep the original Chromium defaults everywhere else.
func renderDeviceAvailable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && unix.Access(path, unix.R_OK|unix.W_OK) == nil
}

func graphicsOptions(software, device bool) (string, []chromedp.ExecAllocatorOption) {
	switch {
	case software:
		return "swiftshader", []chromedp.ExecAllocatorOption{chromedp.Flag("use-gl", "angle"), chromedp.Flag("use-angle", "swiftshader")}
	case device:
		return "vulkan", []chromedp.ExecAllocatorOption{chromedp.Flag("enable-gpu", true), chromedp.Flag("use-angle", "vulkan")}
	default:
		return "auto", nil
	}
}

func New(ctx context.Context, cfg config.Browser, country model.Country) (*Session, error) {
	p, err := selectProfile(cfg.OS, country)
	if err != nil {
		return nil, err
	}
	// A launch deadline must not become the lifetime of a reusable browser.
	startup, done := context.WithTimeout(ctx, ms(cfg.LaunchTimeoutMs))
	defer done()
	life, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(startup, cancel)
	defer stop()
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(cfg.ExecutablePath), chromedp.StartTimeout(ms(cfg.LaunchTimeoutMs)),
		// Preserve chromedp's feature exclusions. Each incognito window otherwise
		// spins up two WebUI renderers for address-bar popups the worker never opens.
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-features", "Translate,BlinkGenPropertyTrees,WebUIOmniboxPopup,WebUIOmniboxAimPopup"),
		chromedp.Flag("disable-extensions", false),
		chromedp.Flag("enable-unsafe-extension-debugging", true),
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("lang", country.Locale),
		chromedp.WindowSize(p.Viewport.Width, p.Viewport.Height+80))
	if os.Getenv("CHROMLER_NO_SANDBOX") == "1" {
		opts = append(opts, chromedp.NoSandbox)
	}
	graphics, flags := graphicsOptions(cfg.SoftwareRendering, renderDeviceAvailable("/dev/dri/renderD128"))
	opts = append(opts, flags...)
	stopDisplay := func() {}
	if !cfg.Headless {
		display, closeDisplay, err := startDisplay(life, p)
		if err != nil {
			cancel()
			return nil, err
		}
		stopDisplay = closeDisplay
		opts = append(opts, chromedp.Flag("headless", false), chromedp.Env("DISPLAY="+display))
	}
	alloc, free := chromedp.NewExecAllocator(life, opts...)
	// CDP errors can contain arbitrary page data, credentials and signed URLs.
	root, closeRoot := chromedp.NewContext(alloc, chromedp.WithErrorf(func(string, ...any) {}))
	release := func() { cancel(); closeRoot(); free(); stopDisplay() }
	if err = chromedp.Do(root); err != nil {
		release()
		if startup.Err() != nil {
			return nil, startup.Err()
		}
		return nil, errors.New("Chromium failed to start")
	}
	b := chromedp.FromContext(root).Browser
	s := &Session{ctx: root, browser: b, lost: b.LostConnection, process: b.Process(), release: release, cfg: cfg, profile: p, graphicsRequest: graphics}
	return s.initialize(startup, stop)
}

// Verify the runtime before transferring ownership from the launch budget
// to the long-lived session. Partial startup must release the whole browser.
func (s *Session) initialize(startup context.Context, stop func() bool) (*Session, error) {
	info, err := cdp.Call(s.ctx, s.browser, cdb.GetVersion, cdp.Empty{})
	if err == nil && s.cfg.OS == "native" {
		err = s.profile.native(s.ctx)
	}
	if err != nil || !stop() || startup.Err() != nil {
		s.release()
		if startup.Err() != nil {
			return nil, startup.Err()
		}
		return nil, errors.New("Chromium initialization failed")
	}
	s.product = info.Product
	_, s.version, _ = strings.Cut(info.Product, "/")
	if s.version == "" {
		s.release()
		return nil, errors.New("unknown browser version")
	}
	return s, nil
}

func (s *Session) Runtime() map[string]any {
	name := "Chrome"
	if strings.Contains(filepath.Base(s.cfg.ExecutablePath), "chromium") {
		name = "Chromium"
	}
	return map[string]any{"name": name, "executablePath": s.cfg.ExecutablePath, "version": s.version, "versionString": s.product, "graphicsRequest": s.graphicsRequest}
}

func (s *Session) Connected() bool {
	if s.closed.Load() {
		return false
	}
	select {
	case <-s.lost:
		return false
	default:
		return true
	}
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		closing, done := context.WithTimeout(s.ctx, ms(s.cfg.CloseTimeoutMs))
		defer done()
		kill := time.AfterFunc(ms(s.cfg.CloseTimeoutMs), func() {
			if p := s.process; p != nil {
				_ = p.Kill()
			}
		})
		defer kill.Stop()
		s.closeErr = chromedp.Cancel(closing)
		s.release()
	})
	return s.closeErr
}

func (s *Session) send(ctx context.Context, to cdp.Session, method string, params, result any) error {
	call, cancel := context.WithTimeout(ctx, ms(s.cfg.ProtocolTimeoutMs))
	defer cancel()
	if params == nil {
		params = cdp.Empty{}
	}
	if result == nil {
		result = &cdp.Empty{}
	}
	return to.Call(call, method, params, result)
}

func (s *Session) contextID(ctx context.Context, origin string) (cdp.BrowserContextID, error) {
	for _, entry := range s.origins {
		if entry.origin == origin {
			return entry.id, nil
		}
	}
	if len(s.origins) >= max(1, s.cfg.MaxContexts) {
		err := s.send(ctx, s.browser, "Target.disposeBrowserContext", target.DisposeBrowserContextParams{BrowserContextID: s.origins[0].id}, nil)
		if err != nil {
			return "", err
		}
		s.origins = s.origins[1:]
	}
	var result target.CreateBrowserContextResult
	if err := s.send(ctx, s.browser, "Target.createBrowserContext", target.CreateBrowserContextParams{DisposeOnDetach: new(true)}, &result); err != nil {
		return "", err
	}
	if result.BrowserContextID == "" {
		return "", errors.New("missing isolated browser context")
	}
	s.origins = append(s.origins, originContext{origin, result.BrowserContextID})
	return result.BrowserContextID, nil
}

func origin(raw string) string {
	return model.CanonicalOrigin(raw)
}

// chromedp normally detaches before closing the target. Detaching can release
// a paused redirect or script request. Close the tab while interception is
// still active and confirm it is gone before allowing the debugger to detach.
func (s *Session) closeTarget(id target.ID) error {
	ctx, cancel := context.WithTimeout(s.ctx, ms(s.cfg.CloseTimeoutMs))
	defer cancel()
	if err := s.send(ctx, s.browser, "Target.closeTarget", target.CloseTargetParams{TargetID: id}, nil); err != nil {
		return err
	}
	for {
		var targets target.GetTargetsResult
		if err := s.send(ctx, s.browser, "Target.getTargets", nil, &targets); err != nil {
			return err
		}
		alive := false
		for _, info := range targets.TargetInfos {
			if info.TargetID == id {
				alive = true
				break
			}
		}
		if !alive {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *Session) Crawl(ctx context.Context, req model.Request, hooks model.Hooks) (model.Result, error) {
	if !s.running.CompareAndSwap(false, true) {
		return model.Result{}, errors.New("concurrent browser crawl")
	}
	defer s.running.Store(false)
	if !s.Connected() {
		return model.Result{}, errors.New("Chromium is unavailable")
	}
	if hooks.Navigation == nil || hooks.Resource == nil || hooks.OnError == nil || hooks.RetryAfter == nil {
		return model.Result{}, errors.New("worker request policy is required")
	}
	if err := hooks.Navigation(req.URL); err != nil {
		return model.Result{}, err
	}
	if hooks.Phase == nil {
		hooks.Phase = func(string) {}
	}
	hooks.Phase("browser-context")
	id, err := s.contextID(ctx, origin(req.URL))
	if err != nil {
		_ = s.Close()
		return model.Result{}, failed("browser-context", err)
	}
	if req.ResponseType == "json" {
		remove, err := s.installEncodingRules(ctx)
		if err != nil {
			_ = s.Close()
			return model.Result{}, failed("configuration", err)
		}
		defer remove()
	}
	hooks.Phase("page-creation")
	tab, free := chromedp.NewContext(s.ctx, chromedp.WithExistingBrowserContext(id),
		chromedp.WithChildTargets(func(ctx context.Context, t *chromedp.Target, info *target.Info) error {
			return s.applyProfile(ctx, t, info.Type)
		}))
	defer free()
	attempt, cancel := context.WithCancelCause(tab)
	stop := context.AfterFunc(ctx, func() { cancel(ctx.Err()) })
	defer func() { stop(); cancel(nil) }()
	// The first Do owns the target's event loop. Keep it alive after creation.
	creation := time.AfterFunc(ms(s.cfg.ProtocolTimeoutMs), func() { cancel(context.DeadlineExceeded) })
	err = chromedp.Do(attempt)
	creation.Stop()
	if err != nil {
		_ = s.Close()
		return model.Result{}, failed("page-creation", err)
	}
	t := chromedp.FromContext(tab).Target
	defer func() {
		if err := s.closeTarget(t.TargetID); err != nil {
			_ = s.Close()
		}
	}()
	hooks.Phase("configuration")
	if err = s.configure(attempt, t); err != nil {
		return model.Result{}, failed("configuration", err)
	}
	c := newCapture(s, attempt, t, req, hooks)
	return c.run(cancel)
}
