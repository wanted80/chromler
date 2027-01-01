package worker

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestControlSocketErrors(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/file"
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file + "/socket", dir + "/link/socket", dir + "/" + strings.Repeat("x", 115), dir + "/" + strings.Repeat("x", 260)} {
		if l, err := controlSocket(path); err == nil {
			l.Close()
			t.Fatalf("accepted unsafe socket %q", path)
		}
	}
	path := dir + "/socket"
	for _, deny := range []string{dir, path} {
		_, err := listenControl(path, func(p string, mode os.FileMode) error {
			if p == deny {
				return os.ErrPermission
			}
			return os.Chmod(p, mode)
		})
		if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("failed bind leaked a socket")
		}
	}
	if err := removeStaleSocket(file, syscall.EACCES); !errors.Is(err, syscall.EACCES) {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("removed file after an inconclusive probe")
	}
	// The path can become inaccessible by its longer absolute name even if the socket already exists.
	deep := dir + "/" + strings.Repeat("d", 110)
	if err := os.Mkdir(deep, 0700); err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = os.Rename(path, deep+"/socket"); err != nil {
		t.Fatal(err)
	}
	if _, err = controlSocket(deep + "/socket"); err == nil {
		t.Fatal("replaced a socket after an inconclusive probe")
	}
}

func TestServiceStartupUnwindsListeners(t *testing.T) {
	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.Chromler.StatePath = dir + "/sites"
	cfg.Chromler.BrowserUpdates.Automatic = false
	path := cfg.Chromler.StatePath + ".sock"
	if err = os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if serve(ctx, cfg, path) == nil || serve(ctx, cfg, dir+"/images") == nil {
		t.Fatal("started with a file in place of directory or socket")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"127.0.0.1:3000", "127.0.0.1:3002"} {
		l, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		err = serve(ctx, cfg, dir+"/images")
		l.Close()
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatal(addr, err)
		}
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("socket remains after startup failure")
		}
	}
	if waitStopped(time.Millisecond, make(chan struct{})) == nil {
		t.Fatal("shutdown ignored stuck task")
	}
}

type invalidExit struct {
	*fixture
	err error
}

func (v invalidExit) Check(context.Context, string, bool) (model.Exit, error) {
	return model.Exit{}, v.err
}

type failedClose struct{ *fixture }

func (failedClose) Close() error { return os.ErrClosed }

func TestBrowserReadinessErrors(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.metadata = invalidExit{f, nil}
	_, err := w.verifyExit(t.Context())
	code(t, err, "VPN_UNAVAILABLE")
	if w.readiness != "VPN_UNAVAILABLE" || w.lastCheck != 0 {
		t.Fatal("invalid exit marked ready")
	}
	w.browser = failedClose{f}
	e := model.Exit{IP: "192.0.2.1"}
	if err = w.ensure(t.Context(), e); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = w.ensure(ctx, e); !errors.Is(err, context.Canceled) || w.browser != nil || w.starts != 0 {
		t.Fatal("launched after cancellation")
	}
}

type startupRecovery struct {
	mockRecovery
	blocked bool
	cancel  context.CancelFunc
}

func (s startupRecovery) Blocked() bool                { return s.blocked }
func (s startupRecovery) Resume(context.Context) error { s.cancel(); return stateError() }
func (s startupRecovery) Request(_ context.Context, origin, ip string) error {
	if origin != "" || ip != "192.0.2.1" {
		return errors.New("wrong recovery identity")
	}
	s.f.rotations.Add(1)
	s.cancel()
	return stateError()
}
func TestRecoveryStartupFailsClosed(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		f := &fixture{}
		w := sample(t, f)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		w.sessionExit.IP = "192.0.2.1"
		w.metadata = invalidExit{f, &model.Error{Code: "VPN_UNAVAILABLE", RecoveryEligible: true}}
		w.recovery = startupRecovery{mockRecovery{f}, blocked, cancel}
		w.run(ctx)
		cancel()
		if !w.broken || w.starts != 0 || blocked != (f.rotations.Load() == 0) {
			t.Fatal("did not stop after recovery persistence failure", blocked)
		}
		j := &job{ctx: t.Context(), request: jobFor(first), origins: []string{first}, result: make(chan outcome, 1)}
		w.queue = []*job{j}
		if w.next(time.Now()) != nil || len(w.queue) != 0 {
			t.Fatal("scheduled after failed state write")
		}
		code(t, (<-j.result).err, "STATE_UNAVAILABLE")
	}
}

func TestInFlightDeadlineIsImmutableAndBounded(t *testing.T) {
	w := sample(t, &fixture{})
	j := &job{request: jobFor(first), origins: []string{first}, ctx: t.Context(), history: make([]attempt, 16), current: &attempt{Phase: "navigation", Status: 522}, started: time.Now().Add(-time.Second)}
	if err := w.policy.Cooldown(j.origins, 5000, "server-cooldown"); err != nil {
		t.Fatal(err)
	}
	got := w.expired(j)
	j.current.Status = 200
	if len(got.history) != 16 || got.history[15].Elapsed < 1000 || got.history[15].Retry == nil || got.err.UpstreamStatus != 522 || got.err.Phase != "navigation" {
		t.Fatalf("%+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	j.ctx = ctx
	result, retry, _, _ := w.try(t.Context(), j)
	code(t, result.err, "CANCELLED")
	if len(j.history) != 16 || retry || w.starts != 0 {
		t.Fatal("cancelled attempt leaked or retried")
	}
}

func TestVerificationLossPreservesSessionExit(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.metadata = invalidExit{f, &model.Error{Code: "VPN_UNAVAILABLE", RecoveryEligible: true}}
	w.sessionExit.IP = "192.0.2.17"
	j := &job{request: jobFor(first), ctx: t.Context(), origins: []string{first}}
	got, retry, origin, ip := w.try(t.Context(), j)
	code(t, got.err, "VPN_UNAVAILABLE")
	if !retry || origin != "" || ip != w.sessionExit.IP || j.attempts != 0 || w.starts != 0 {
		t.Fatal("lost original recovery context")
	}
}

func TestDiagnosticFailureIsReportedWithoutRetry(t *testing.T) {
	f := &fixture{call: func(context.Context, model.Request, model.Hooks) (model.Result, error) {
		return model.Result{}, &model.Error{Code: "SITE_CHALLENGE", Status: 502}
	}}
	w := sample(t, f)
	start(t, w)
	req := httptest.NewRequest("POST", "/control", strings.NewReader(`{"command":"sannysoft","authorizedOrigins":["https://bot.sannysoft.com"]}`))
	out := httptest.NewRecorder()
	w.operator(out, req)
	if out.Code != 200 || !strings.Contains(out.Body.String(), "SITE_CHALLENGE") || f.requests.Load() != 1 || f.rotations.Load() != 0 {
		t.Fatal(out.Body.String())
	}
}

type redirectRecovery struct {
	mockRecovery
	exhausted bool
}

func (r redirectRecovery) OriginFailure(o string) error {
	if o == second && r.exhausted {
		return &model.Error{Code: "SITE_VPN_RECOVERY_EXHAUSTED", Status: 503, RetryAfterMs: model.RetryAfter("60")}
	}
	return nil
}
func (r redirectRecovery) Rejected(o, ip string) bool { return o == second && !r.exhausted }

func TestRedirectRespectsTargetRecoveryState(t *testing.T) {
	for _, tc := range []struct {
		exhausted bool
		want      string
	}{{true, "SITE_VPN_RECOVERY_EXHAUSTED"}, {false, "VPN_EXIT_REJECTED"}} {
		f := &fixture{call: func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
			return model.Result{}, h.Navigation(second + "/data")
		}}
		w := sample(t, f)
		w.recovery = redirectRecovery{mockRecovery{f}, tc.exhausted}
		req := jobFor(first)
		req.AllowedOrigins = append(req.AllowedOrigins, second)
		start(t, w)
		got := w.submit(t.Context(), req, "")
		code(t, got.err, tc.want)
		if f.rotations.Load() != 0 || f.requests.Load() != 1 {
			t.Fatal("retried a rejected target")
		}
	}
}

func TestResponseCooldownBeforeRecovery(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.cfg.VPNRotation.CooldownMs = 6000
	r := jobFor(first)
	r.ExtraBlockStatuses = []int{406}
	r.AllowedOrigins = append(r.AllowedOrigins, second)
	j := &job{ctx: t.Context(), request: r, origins: []string{first}}
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		if err := h.RetryAfter(first, "", 12000, false); err != nil {
			return model.Result{}, err
		}
		return model.Result{}, &model.Error{Code: "UPSTREAM_HTTP_ERROR", URL: second + "/redirect", UpstreamStatus: 406, Status: 502}
	}
	got, retry, site, ip := w.try(t.Context(), j)
	code(t, got.err, "SITE_BLOCKED")
	if !retry || site != second || ip != "192.0.2.1" || w.policy.Wait(first) < 11000 || w.policy.Wait(second) < 5000 || len(j.origins) != 2 || j.origins[1] != second {
		t.Fatal("recovery lost origin or cooldown", j.origins, site)
	}
}

func TestCooldownWriteErrorsStopRecovery(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	path := t.TempDir() + "/sites"
	p, err := model.NewPolicy(path, 0, 500, 500)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	w.policy = p
	j := &job{ctx: t.Context(), request: jobFor(first), origins: []string{first}}
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		code(t, h.RetryAfter(first, "", 6000, true), "STATE_UNAVAILABLE")
		return success(ctx, r, h)
	}
	got, retry, _, _ := w.try(t.Context(), j)
	code(t, got.err, "STATE_UNAVAILABLE")
	code(t, w.recordDenial(j, []string{first, second}, second, 6000), "STATE_UNAVAILABLE")
	if retry || len(j.origins) != 1 || f.rotations.Load() != 0 {
		t.Fatal("proceeded after failed write")
	}
}
