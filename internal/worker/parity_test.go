package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestRequestURLAndCharacterLimits(t *testing.T) {
	w := sample(t, &fixture{call: success})
	start(t, w)
	body := func(target, selector string) string {
		b, err := json.Marshal(model.Request{URL: target, ExpectedSelector: selector, AllowedOrigins: []string{first}, TimeoutMs: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	out := post(w, body("https://CATALOG.example:443", "#"+strings.Repeat("é", 512)), resultType)
	if out.Code != 200 || !strings.Contains(out.Body.String(), `"targetUrl":"https://catalog.example/"`) {
		t.Fatal(out.Code, out.Body)
	}
	for _, tc := range []struct {
		target, selector string
		ok               bool
	}{
		{first + "/" + strings.Repeat("é", 4200), "main", true},
		{first, strings.Repeat("📦", 512), true},
		{first, "#" + strings.Repeat("📦", 512), false},
		{first + strings.Repeat("a", 8192), "main", false},
	} {
		if _, err := w.parse([]byte(body(tc.target, tc.selector))); (err == nil) != tc.ok {
			t.Errorf("valid=%t, got %v", tc.ok, err)
		}
	}
}

type delayedMetadata struct {
	*fixture
	started, release chan struct{}
}

func (m delayedMetadata) Check(ctx context.Context, role string, fresh bool) (model.Exit, error) {
	if m.checks.Load() > 0 {
		return m.fixture.Check(ctx, role, fresh)
	}
	close(m.started)
	select {
	case <-m.release:
		return m.fixture.Check(ctx, role, fresh)
	case <-ctx.Done():
		return model.Exit{}, ctx.Err()
	}
}

func TestExpiredWaiterReleasesCapacityDuringReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{call: success}
		w := sample(t, f)
		w.cfg.MaxQueue = 1
		started, release := make(chan struct{}), make(chan struct{})
		w.metadata = delayedMetadata{f, started, release}
		start(t, w)
		<-started
		// The scheduler is still inside the VPN check for both callers.
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan outcome, 1)
		go func() { done <- w.submit(ctx, jobFor(first), "") }()
		synctest.Wait()
		if w.status()["queued"] != 1 {
			t.Fatal("first job did not enter the queue")
		}
		cancel()
		code(t, (<-done).err, "CANCELLED")
		code(t, w.submit(t.Context(), jobFor(first), "").err, "CRAWL_DEADLINE_EXCEEDED")
		if status := w.status(); status["queued"] != 0 || status["failed"] != 2 {
			t.Fatalf("incorrect cancellation accounting: %+v", status)
		}
		go func() { done <- w.submit(t.Context(), jobFor(second), "") }()
		synctest.Wait()
		close(release)
		if got := <-done; got.err != nil || f.requests.Load() != 1 || w.status()["failed"] != 2 {
			t.Fatal("expired work displaced the new request", got.err)
		}
	})
}

func TestReadinessDuringQueuedCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{call: success}
		w := sample(t, f)
		w.cfg.ExitVerification.StatusIntervalMs = 20
		if err := w.policy.Cooldown([]string{first}, 1000, "server-cooldown"); err != nil {
			t.Fatal(err)
		}
		done := make(chan outcome, 1)
		go func() { done <- w.submit(t.Context(), jobFor(first), "") }()
		synctest.Wait()
		start(t, w)
		for i, ip := range []string{"192.0.2.1", "192.0.2.2"} {
			f.rotations.Store(int32(i))
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			out := httptest.NewRecorder()
			w.ServeHTTP(out, httptest.NewRequest("GET", "http://127.0.0.1/healthz", nil))
			status := w.status()
			if out.Code != 200 || status["browserStarts"] != i+1 || status["exitIp"] != ip || status["queued"] != 1 || f.requests.Load() != 0 {
				t.Fatalf("health=%d while waiting for cooldown: %+v", out.Code, status)
			}
		}
		if r := <-done; r.err != nil || len(r.history) != 0 || f.requests.Load() != 1 || w.policy.Wait(first) != 0 {
			t.Fatal("cooldown consumed an attempt or stalled the job", r.err, r.history)
		}
	})
}

func TestExitCheckSuspendsOnlyQueueBudget(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.readiness = ""
	w.active = true
	started, release := make(chan struct{}), make(chan struct{})
	w.metadata = delayedMetadata{f, started, release}
	j := &job{ctx: t.Context(), origins: []string{first}, eligible: true, remaining: time.Second, accounted: time.Now(), result: make(chan outcome, 1)}
	w.queue = []*job{j}
	done := make(chan error, 1)
	go func() { _, err := w.check(t.Context(), false); done <- err }()
	<-started
	now := time.Now()
	left := j.remaining
	w.next(now.Add(2 * time.Second))
	w.next(now.Add(3 * time.Second))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if j.remaining != left || j.eligible || len(w.queue) != 1 {
		t.Fatal("charged a pending exit check to the queue")
	}
	w.next(now.Add(4 * time.Second))
	w.next(now.Add(5 * time.Second))
	if len(w.queue) != 0 {
		t.Fatal("queue clock did not resume")
	}
	code(t, (<-j.result).err, "QUEUE_TIMEOUT")
}

func TestDeadlineReportsRedirectCooldown(t *testing.T) {
	f := &fixture{call: func(_ context.Context, _ model.Request, h model.Hooks) (model.Result, error) {
		return model.Result{}, h.Navigation(second + "/new")
	}}
	w := sample(t, f)
	w.cfg.CrawlDeadlineMs = 200
	w.cfg.MaxNavigationAttempts = 3
	if err := w.policy.Cooldown([]string{second}, 5000, "server-cooldown"); err != nil {
		t.Fatal(err)
	}
	start(t, w)
	out := post(w, `{"url":"https://catalog.example/","allowedOrigins":["https://catalog.example","https://other.example"]}`, "")
	var body struct{ Error model.Error }
	if err := json.Unmarshal(out.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if f.requests.Load() != 1 || out.Code != 504 || out.Header().Get("Retry-After") != "5" || body.Error.RetryAfterMs == nil || *body.Error.RetryAfterMs < 4000 || w.policy.Wait(second) <= 0 {
		t.Fatalf("lost redirect delay or repeated navigation: %d %v %s", out.Code, out.Header(), out.Body)
	}
}

type failedCheck struct{ *fixture }

func (m failedCheck) Check(context.Context, string, bool) (model.Exit, error) {
	return model.Exit{}, &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "VPN verification is unavailable", RetryAfterMs: model.RetryAfter("60")}
}

func TestHealthReportsCachedFailureAndClearsIt(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.metadata = failedCheck{f}
	_, _ = w.check(t.Context(), false)
	health := func() *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		w.ServeHTTP(out, httptest.NewRequest("GET", "http://127.0.0.1/healthz", nil))
		return out
	}
	out := health()
	if out.Code != 503 || out.Header().Get("Retry-After") != "60" || !strings.Contains(out.Body.String(), "VPN_UNAVAILABLE") {
		t.Fatal(out.Header(), out.Body)
	}
	w.metadata = f
	if _, err := w.check(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if out := health(); out.Header().Get("Retry-After") != "" || strings.Contains(out.Body.String(), "VPN_UNAVAILABLE") {
		t.Fatal("retained stale failure")
	}
}

func TestCancellationDuringAndAfterAttemptCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j := &job{ctx: ctx, request: jobFor(first), accepted: time.Now(), origins: []string{first}, result: make(chan outcome, 1)}
	f := &fixture{}
	w := sample(t, f)
	var during outcome
	f.call = func(_ context.Context, _ model.Request, h model.Hooks) (model.Result, error) {
		h.Phase("response-body")
		h.MainResponse(200, "OK", "1234567890abcdef")
		cancel()
		during = w.expired(j)
		return model.Result{}, ctx.Err()
	}
	result, _, _, _ := w.try(t.Context(), j)
	w.finishLocked(j, result)
	for _, r := range []outcome{during, <-j.result, w.expired(j)} {
		code(t, r.err, "CANCELLED")
		if r.err.UpstreamStatusText != "OK" || r.err.CFRay != "1234567890abcdef" || len(r.history) != 1 || r.history[0].Ray != r.err.CFRay {
			t.Fatalf("lost response details at cancellation: %#v %#v", r.err, r.history)
		}
	}
}

func TestInterruptedDenialPreservesCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, code        string
		deadline, partial bool
		server, want      int64
	}{
		{"cancelled", "CANCELLED", false, false, 0, 60000},
		{"deadline", "CRAWL_DEADLINE_EXCEEDED", true, false, 1000, 60000},
		{"longer server delay", "CANCELLED", false, false, 120000, 120000},
		{"partial", "CANCELLED", false, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fixture{}
				w := sample(t, f)
				w.cfg.VPNRotation.CooldownMs = 60000
				path := t.TempDir() + "/sites"
				p, err := model.NewPolicy(path, 0, 2000, 3000)
				if err != nil {
					t.Fatal(err)
				}
				w.policy = p
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				req := jobFor(first)
				req.ExtraBlockStatuses = []int{406}
				req.AllowedOrigins = append(req.AllowedOrigins, second)
				f.call = func(_ context.Context, _ model.Request, h model.Hooks) (model.Result, error) {
					if err := h.Navigation(second); err != nil {
						t.Fatal(err)
					}
					h.MainResponse(406, "Not Acceptable", "")
					e := &model.Error{Code: "UPSTREAM_HTTP_ERROR", URL: second, Status: 502, UpstreamStatus: 406, Incomplete: tc.partial}
					if tc.server != 0 {
						e.RetryAfterMs = &tc.server
					}
					if tc.deadline {
						<-ctx.Done()
					} else {
						cancel()
					}
					return model.Result{}, e
				}
				j := &job{ctx: ctx, request: req, origins: []string{first}}
				got, retry, origin, ip := w.try(t.Context(), j)
				code(t, got.err, tc.code)
				if retry || f.requests.Load() != 1 || got.err.UpstreamStatus != 406 {
					t.Fatal("interrupted request retried or lost its response")
				}
				if tc.partial && (origin != "" || ip != "") || !tc.partial && (origin != second || ip != "192.0.2.1") {
					t.Fatal("incorrect denial attribution", origin, ip)
				}
				if tc.deadline && (got.err.RetryAfterMs == nil || *got.err.RetryAfterMs != tc.want) {
					t.Fatal("deadline lost the configured delay")
				}
				reloaded, err := model.NewPolicy(path, 0, 2000, 3000)
				if err != nil || reloaded.Wait(first) != tc.want || reloaded.Wait(second) != tc.want {
					t.Fatal("lost the original or redirected cooldown", err)
				}
			})
		})
	}
}

func TestQueuedDeadlineRetainsSanitizedStartupError(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	exit, err := w.check(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, cause := range []error{context.DeadlineExceeded, errors.New("launch failed https://example.invalid/path token=private")} {
		w.launch = func(context.Context, config.Browser, model.Country) (session, error) { return nil, cause }
		if err := w.ensure(t.Context(), exit); err == nil {
			t.Fatal("unexpected success")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		r := w.expired(&job{ctx: ctx, origins: []string{first}})
		cancel()
		out := httptest.NewRecorder()
		sendError(out, r.err, r.history)
		if out.Code != 504 || r.err.Phase != "browser-readiness" || r.err.Original == nil || len(r.history) > 0 ||
			strings.Contains(out.Body.String(), "private") || strings.Contains(out.Body.String(), "example.invalid") {
			t.Fatal(out.Code, out.Body)
		}
		if (cause == context.DeadlineExceeded) != (r.err.Original.Name == "TimeoutError") {
			t.Fatal(out.Body)
		}
	}
}

func TestSnapshotRetainsBrowserAndFailedPhase(t *testing.T) {
	var d observations
	d.begin(first)
	d.setBrowser(object{"name": "Chromium", "version": "156"}, object{"id": "native-nl"})
	active, _ := json.Marshal(d.snapshot(time.Second))
	if !strings.Contains(string(active), `"profile":"native-nl"`) {
		t.Fatal(string(active))
	}
	d.finish("UPSTREAM_HTTP_ERROR", attempt{Phase: "navigation", Elapsed: 180, Status: 522, Ray: "1234567890abcdef"})
	out := d.snapshot(time.Second)["latest"].(object)["outcome"].(object)
	if out["cfRay"] != "1234567890abcdef" || out["phase"] != "navigation" || out["elapsedMs"] != int64(180) {
		t.Fatal(out)
	}
}

type timedCommand struct {
	*fixture
	cancelled, release chan struct{}
}

func (m timedCommand) CheckWithWait(ctx context.Context, _ string, _ int) (object, error) {
	<-ctx.Done()
	close(m.cancelled)
	<-m.release
	return nil, problem("VPN_UNAVAILABLE", "Unavailable", 503)
}
func TestOperatorDeadlineAndInputLimits(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.cfg.HTTP.ControlTimeoutMs = 25
	m := timedCommand{f, make(chan struct{}), make(chan struct{})}
	w.metadata = m
	run := func(body string) *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		w.operator(out, httptest.NewRequest("POST", "http://localhost/control", strings.NewReader(body)))
		return out
	}
	if out := run(strings.Repeat("x", 16385)); out.Code != 413 {
		t.Fatal(out.Code)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- run(`{"command":"check-vpn"}`) }()
	select {
	case out := <-done:
		if out.Code != 504 || !strings.Contains(out.Body.String(), "OPERATOR_TIMEOUT") {
			t.Error(out.Code, out.Body)
		}
	case <-time.After(time.Second):
		t.Error("response waited for command cleanup")
	}
	close(m.release)
	w.commands.Wait()
	select {
	case <-m.cancelled:
	default:
		t.Fatal("command was not cancelled")
	}
	w.stopping = true
	if out := run(`{"command":"status"}`); out.Code != 503 {
		t.Fatal("started command during shutdown")
	}
}
