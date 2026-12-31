package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/diagnostic"
	"github.com/wanted80/chromler/internal/model"
	"github.com/wanted80/chromler/internal/vpn"
	"golang.org/x/net/netutil"
)

func controlSocket(path string) (net.Listener, error) {
	return listenControl(path, os.Chmod)
}

func listenControl(path string, chmod func(string, os.FileMode) error) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	owner := func(info os.FileInfo) bool { return info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid()) }
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !owner(info) {
		return nil, errors.New("control directory is not owned by the worker")
	}
	if err = chmod(dir, 0700); err != nil {
		return nil, err
	}
	if info, err = os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 || !owner(info) {
			return nil, errors.New("unrecognized control socket")
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, errors.New("another worker owns the control socket")
		}
		if err = removeStaleSocket(path, err); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	sock, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = chmod(path, 0600); err != nil {
		sock.Close()
		return nil, err
	}
	return sock, nil
}

// A failed probe only proves the socket is stale when the kernel refused the connection.
func removeStaleSocket(path string, probeErr error) error {
	if !errors.Is(probeErr, syscall.ECONNREFUSED) {
		return probeErr
	}
	return os.Remove(path)
}

type command struct {
	Command, Role               string
	WaitMs                      int
	DownloadOnly, OutsideWindow bool
	AuthorizedOrigins           []string
}

func (w *worker) operator(out http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.RequestURI() != "/control" {
		sendError(out, problem("NOT_FOUND", "Unknown command", 404), nil)
		return
	}
	var cmd command
	cmd.Role = "browser"
	body, err := io.ReadAll(http.MaxBytesReader(out, r.Body, model.MaxRequestBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		sendError(out, problem("INVALID_COMMAND", "Command body exceeds 16 KiB", 413), nil)
		return
	}
	limit := w.cfg.HTTP.ControlTimeoutMs
	if err != nil || strict(body, []string{"command", "role", "waitMs", "downloadOnly", "outsideWindow", "authorizedOrigins"}, &cmd) == nil ||
		cmd.WaitMs < 0 || cmd.WaitMs > limit || cmd.Role != "browser" && cmd.Role != "http" || len(cmd.AuthorizedOrigins) > 100 ||
		slices.ContainsFunc(cmd.AuthorizedOrigins, func(o string) bool { return !publicOrigin(o) }) {
		sendError(out, problem("INVALID_COMMAND", "Invalid operator request", 400), nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), ms(limit))
	defer cancel()
	// A browser rollback can outlive the command that triggered it. Let the
	// coordinator finish cleanup without holding the operator response open.
	w.mu.Lock()
	if w.stopping {
		w.mu.Unlock()
		sendError(out, problem("WORKER_UNAVAILABLE", "Worker is stopping", 503), nil)
		return
	}
	var reply object
	done := make(chan struct{})
	w.commands.Go(func() {
		defer close(done)
		reply, err = w.dispatch(ctx, cmd)
	})
	w.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		sendError(out, problem("OPERATOR_TIMEOUT", "Operator command deadline exceeded", 504), nil)
		return
	}
	if err != nil {
		sendError(out, err, nil)
		return
	}
	send(out, 200, reply)
}

func (w *worker) dispatch(ctx context.Context, cmd command) (object, error) {
	switch cmd.Command {
	case "status":
		status := w.status()
		reply := status["maintenance"].(object)
		reply["nextWindow"] = nextWindow(w.updates.cfg, reply["lastWindow"].(*string), time.Now())
		for _, key := range []string{"ready", "browserVersion", "browserProfile", "recovery", "vpnMetadata"} {
			reply[key] = status[key]
		}
		return reply, nil
	case "check-vpn":
		return w.metadata.CheckWithWait(ctx, cmd.Role, cmd.WaitMs)
	case "runtime-config":
		return object{"chromler": w.cfg, "debug": w.debug, "httpStatus": w.httpStatus}, nil
	case "update", "rollback", "check-staged":
		return w.updates.update(ctx, cmd)
	case "creepjs", "sannysoft":
		reply, err := diagnostic.Run(ctx, config.Config{Chromler: w.cfg, Debug: w.debug}, cmd.Command, cmd.AuthorizedOrigins, func(ctx context.Context, req model.Request, expression string) (model.Result, object, object, error) {
			result := w.submit(ctx, req, expression)
			if result.err != nil {
				return result.Result, result.runtime, result.profile, result.err
			}
			return result.Result, result.runtime, result.profile, nil
		})
		if reply["error"] != nil {
			status := w.status()
			reply["activeBrowser"] = object{"ready": status["ready"], "browserVersion": status["browserVersion"], "browserProfile": status["browserProfile"], "recovery": status["recovery"]}
		}
		return reply, err
	default:
		return nil, problem("INVALID_COMMAND", "Unknown command", 400)
	}
}

func launchBrowser(ctx context.Context, b config.Browser, country model.Country) (session, error) {
	return browser.New(ctx, b, country)
}

func (w *worker) verifyExit(ctx context.Context) (model.Exit, error) {
	return w.check(ctx, true)
}

// Serve runs in the browser VPN namespace. Only the worker owns mutable crawl state.
func Serve(parent context.Context, cfg config.Config) error {
	return serve(parent, cfg, "/app/browsers")
}

func serve(parent context.Context, cfg config.Config, browserRoot string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c := cfg.Chromler
	p, err := model.NewPolicy(c.StatePath, c.MinIntervalMs, c.RateLimitCooldownMs, c.ChallengeCooldownMs)
	if err != nil {
		return err
	}
	m, err := vpn.NewMetadata(cfg, false)
	if err != nil {
		return err
	}
	defer m.Close()
	w := newWorker(cfg, p, m)
	w.launch = launchBrowser
	w.recovery, err = vpn.NewRecovery(cfg, vpn.Hooks{CloseBrowser: w.recycle, Verify: w.verifyExit, Launch: w.ensure, Mirror: p.Mirror, Deadline: p.Deadline})
	if err != nil {
		return err
	}
	w.updates, err = newUpdater(w, browserRoot)
	if err != nil {
		return err
	}
	sock, err := controlSocket(c.StatePath + ".sock")
	if err != nil {
		return err
	}
	defer sock.Close()
	api, err := net.Listen("tcp4", "0.0.0.0:3000")
	if err != nil {
		return err
	}
	defer api.Close()
	status, err := net.Listen("tcp4", "0.0.0.0:3002")
	if err != nil {
		return err
	}
	defer status.Close()
	servers := []*http.Server{}
	failed := make(chan error, 3)
	serve := func(listener net.Listener, handler http.Handler, limit, headers, request, idle int) {
		s := &http.Server{Handler: handler, ReadHeaderTimeout: ms(headers), ReadTimeout: ms(request), IdleTimeout: ms(idle), BaseContext: func(net.Listener) context.Context { return ctx }}
		servers = append(servers, s)
		go func() { failed <- s.Serve(netutil.LimitListener(listener, limit)) }()
	}
	m.Start(ctx)
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	scheduled := make(chan struct{})
	go func() { defer close(scheduled); w.updates.schedule(ctx) }()
	h := c.HTTP
	serve(sock, http.HandlerFunc(w.operator), 10, h.HeadersTimeoutMs, h.ControlTimeoutMs, h.KeepAliveTimeoutMs)
	serve(api, w, c.MaxQueue+10, h.HeadersTimeoutMs, h.RequestTimeoutMs, h.KeepAliveTimeoutMs)
	t := cfg.HTTPStatus
	serve(status, m.HTTPHandler(), 40, t.HeadersTimeoutMs, t.RequestTimeoutMs, t.KeepAliveTimeoutMs)
	fmt.Println("Chromler worker listening on port 3000 with VPN verification enabled")
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	cancel()
	w.mu.Lock()
	w.stopping = true
	w.mu.Unlock()
	updating := w.interruptUpdates()
	for _, server := range servers {
		_ = server.Close()
	}
	commands := make(chan struct{})
	go func() { w.commands.Wait(); close(commands) }()
	return errors.Join(err, waitStopped(ms(h.ShutdownTimeoutMs), done, scheduled, updating, commands))
}

func waitStopped(limit time.Duration, tasks ...<-chan struct{}) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, stopped := range tasks {
		if stopped == nil {
			continue
		}
		select {
		case <-stopped:
		case <-timer.C:
			return errors.New("worker shutdown deadline exceeded")
		}
	}
	return nil
}
