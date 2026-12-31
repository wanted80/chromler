package browser

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	cdio "github.com/chromedp/cdproto/io"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

// Simulate command replies which a healthy Chromium never emits. Real browser
// fixtures exercise the same control paths with actual event subscriptions.
type commandSession struct {
	cdp.Session
	reply func(string, any) error
}

func (s commandSession) Call(_ context.Context, method string, params, result any) error {
	return s.reply(method, result)
}

func TestRuntimeHandshake(t *testing.T) {
	cfg, _ := fixtureConfig(t)
	for _, tc := range []struct {
		name, version string
		canceled      bool
	}{
		{"disconnected", "", false}, {"invalid product", "Chromium", false}, {"expired", "Chromium/1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startup, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			releases := 0
			s := Session{cfg: cfg, ctx: t.Context(), release: func() { releases++ }}
			s.browser = commandSession{reply: func(method string, out any) error {
				if method != "Browser.getVersion" {
					t.Fatal(method)
				}
				if tc.version == "" {
					return errors.New("connection dropped")
				}
				out.(*cdb.GetVersionResult).Product = tc.version
				return nil
			}}
			result, err := s.initialize(startup, func() bool { return !tc.canceled })
			if result != nil || err == nil || releases != 1 || errors.Is(err, context.Canceled) != tc.canceled {
				t.Fatalf("startup result=%v, error=%v, release calls=%d", result, err, releases)
			}
		})
	}
}

func TestLostTargetsAndContexts(t *testing.T) {
	cfg, _ := fixtureConfig(t)
	cfg.MaxContexts = 1
	cfg.CloseTimeoutMs = 20
	s := Session{cfg: cfg, ctx: t.Context()}
	failure := errors.New("connection lost")
	for _, blocked := range []string{"Target.closeTarget", "Target.getTargets", "still open"} {
		s.browser = commandSession{reply: func(method string, out any) error {
			if method == blocked {
				return failure
			}
			if method == "Target.getTargets" {
				out.(*target.GetTargetsResult).TargetInfos = []*target.Info{{TargetID: "active"}}
			}
			return nil
		}}
		err := s.closeTarget("active")
		if blocked == "still open" && !errors.Is(err, context.DeadlineExceeded) || blocked != "still open" && !errors.Is(err, failure) {
			t.Fatalf("lost target %s: %v", blocked, err)
		}
	}
	if _, err := s.contextID(t.Context(), "http://127.0.0.1"); err == nil || len(s.origins) > 0 {
		t.Fatal("cached an empty context id")
	}
	s.origins = []originContext{{origin: "http://127.0.0.1", id: "original"}}
	s.browser = commandSession{reply: func(method string, out any) error { return failure }}
	if _, err := s.contextID(t.Context(), "http://localhost"); !errors.Is(err, failure) || len(s.origins) != 1 || s.origins[0].id != "original" {
		t.Fatalf("failed eviction did not preserve the active context: %v", err)
	}
}

func TestInterceptionCommands(t *testing.T) {
	cfg, _ := fixtureConfig(t)
	s := Session{cfg: cfg}
	var methods []string
	conn := commandSession{reply: func(method string, out any) error {
		methods = append(methods, method)
		if method == "IO.read" {
			out.(*cdio.ReadResult).Data = make([]byte, model.MaxDocumentBytes+1)
		}
		return nil
	}}
	c := newCapture(&s, t.Context(), conn, model.Request{}, model.Hooks{})
	c.frame = "main"
	e := &fetch.EventRequestPaused{FrameID: "main", ResourceType: "Document", Request: &network.Request{URL: "http://127.0.0.1/"}}
	c.transfer = &download{}
	if err := c.paused(e); err != nil {
		t.Fatal(err)
	}
	e.ResponseErrorReason = "Aborted"
	if err := c.paused(e); err != nil {
		t.Fatal(err)
	}
	c.transfer = nil
	if err := c.paused(e); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(methods, []string{"Fetch.failRequest", "Fetch.failRequest", "Fetch.continueRequest"}) {
		t.Fatalf("unexpected handling of concurrent documents: %v", methods)
	}
	e.ResponseErrorReason = ""
	e.ResponseStatusCode = 200
	e.ResponseHeaders = []*fetch.HeaderEntry{{Name: "Content-Length", Value: "1"}}
	requireCode(t, c.paused(e), "CONTENT_TOO_LARGE")
	if methods[len(methods)-1] != "IO.close" {
		t.Fatal("leaked oversized response stream")
	}
	// Chromium rejects an empty responsePhrase, but trims a single blank.
	if err := c.deliver(e, c.main, "", []byte("x"), false); err != nil || methods[len(methods)-1] != "Fetch.fulfillRequest" {
		t.Fatalf("blank reason phrase: %v", err)
	}
}

func TestListenerBackpressure(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	c := newCapture(&Session{}, ctx, nil, model.Request{}, model.Hooks{})
	notify := c.listener(cancel)
	for range cap(c.events) {
		notify(&network.EventLoadingFinished{})
	}
	if ctx.Err() != nil {
		t.Fatal("event queue exhausted too soon")
	}
	notify(&network.EventLoadingFinished{})
	if context.Cause(ctx) == nil {
		t.Fatal("overflow silently dropped policy events")
	}
}

func frameReply(out any, id string) {
	out.(*page.GetFrameTreeResult).FrameTree = &page.FrameTree{Frame: &cdp.Frame{ID: "main", LoaderID: cdp.LoaderID(id), URL: "about:blank"}}
}

func TestCaptureSetup(t *testing.T) {
	s := fixtureSession(t)
	disconnected := errors.New("disconnected")
	start := func(ctx context.Context, conn cdp.Session) error {
		job, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		c := newCapture(s, job, conn, model.Request{}, model.Hooks{Phase: func(string) {}})
		_, err := c.run(stop)
		return err
	}
	empty := commandSession{reply: func(method string, out any) error { return nil }}
	valid := commandSession{reply: func(method string, out any) error {
		if method == "Page.getFrameTree" {
			frameReply(out, "one")
			return nil
		}
		return disconnected
	}}
	for _, err := range []error{start(s.ctx, empty), start(t.Context(), valid), start(s.ctx, valid), s.configure(s.ctx, valid)} {
		if err == nil {
			t.Fatal("missing frame, invalid context or failed Fetch command was ignored")
		}
	}
	failAgent := commandSession{reply: func(method string, out any) error {
		if method == "Emulation.setUserAgentOverride" {
			return disconnected
		}
		return nil
	}}
	if !errors.Is(s.configure(s.ctx, failAgent), disconnected) {
		t.Fatal("failed language settings were ignored")
	}
	if err := waitForBrowser(t.Context(), func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	deadline, stop := context.WithTimeout(t.Context(), time.Millisecond)
	defer stop()
	if err := waitForBrowser(deadline, func() (bool, error) { return false, nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestProfileTargetSetup(t *testing.T) {
	cfg, country := fixtureConfig(t)
	p, err := selectProfile(cfg.OS, country)
	if err != nil {
		t.Fatal(err)
	}
	s := Session{cfg: cfg, profile: p, version: "156.0.0.0"}
	disconnected := errors.New("disconnected")
	for kind, command := range map[string]string{
		"page": "Page.addScriptToEvaluateOnNewDocument", "iframe": "Page.addScriptToEvaluateOnNewDocument",
		"worker": "Runtime.evaluate", "shared_worker": "Runtime.evaluate", "service_worker": "Runtime.evaluate",
		"other": "",
	} {
		var methods []string
		var failure error
		conn := commandSession{reply: func(method string, _ any) error {
			methods = append(methods, method)
			if method == command {
				return failure
			}
			return nil
		}}
		if err := s.applyProfile(t.Context(), conn, kind); err != nil {
			t.Fatal(err)
		}
		want := []string{"Emulation.setUserAgentOverride"}
		if command != "" {
			want = append(want, command)
		}
		if !slices.Equal(methods, want) {
			t.Errorf("%s: got %v, want %v", kind, methods, want)
		}
		failure = disconnected
		if command != "" && !errors.Is(s.applyProfile(t.Context(), conn, kind), disconnected) {
			t.Errorf("lost %s error", command)
		}
	}
	exception := commandSession{reply: func(method string, out any) error {
		if method == "Runtime.evaluate" {
			out.(*cdpruntime.EvaluateResult).ExceptionDetails = &cdpruntime.ExceptionDetails{Text: "private details"}
		}
		return nil
	}}
	if err := s.applyProfile(t.Context(), exception, "worker"); err == nil || err.Error() != "worker profile setup failed" {
		t.Errorf("worker exception was lost or exposed: %v", err)
	}
}

func TestDownloadTeardown(t *testing.T) {
	s := fixtureSession(t)
	var commands []string
	s.browser = commandSession{reply: func(method string, out any) error {
		commands = append(commands, method)
		return fmt.Errorf("unavailable: %s", method)
	}}
	c := newCapture(s, s.ctx, nil, model.Request{}, model.Hooks{})
	if err := c.beginDownload(nil, response{}, ""); err == nil {
		t.Fatal("allowed download on shared profile")
	}
	if c.transfer != nil {
		t.Fatal("left a transfer in the default browser context")
	}
	tab, done := chromedp.NewContext(s.ctx, chromedp.WithExistingBrowserContext("fixture"))
	defer done()
	c.ctx = tab
	if err := c.beginDownload(nil, response{}, ""); err == nil {
		t.Fatal("failed to set isolated download directory")
	}
	c.transfer.guid = "pending"
	c.endDownload()
	if s.Connected() || !slices.Contains(commands, "Browser.cancelDownload") {
		t.Fatalf("left a failed download running: %v", commands)
	}
}

func TestSessionRecycledAfterProtocolFailures(t *testing.T) {
	const origin = "http://127.0.0.1"
	for _, phase := range []string{"browser-context", "page-creation", "configuration"} {
		t.Run(phase, func(t *testing.T) {
			s := fixtureSession(t)
			if phase != "browser-context" {
				if _, err := s.contextID(t.Context(), origin); err != nil {
					t.Fatal(err)
				}
			}
			// A browser command failure must never leave the next job with
			// a partially initialized context or an unguarded tab.
			s.browser = commandSession{reply: func(string, any) error { return errors.New("connection dropped") }}
			s.profile.country.TimezoneID = "Invalid/Zone"
			if phase == "page-creation" {
				s.cfg.ProtocolTimeoutMs = 0
			}
			if phase == "browser-context" {
				s.cfg.CloseTimeoutMs = 0
			}
			_, err := s.Crawl(t.Context(), model.Request{URL: origin + "/", TimeoutMs: 500}, localHooks(origin))
			e := requireCode(t, err, "CRAWL_FAILED")
			if e.Phase != phase || s.Connected() {
				t.Fatalf("incorrect failure lifecycle in %s: %#v", phase, e)
			}
		})
	}
}
