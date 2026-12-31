package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type disconnectedSession struct{ session }

func (disconnectedSession) Connected() bool { return false }

func TestHealthMatchesReadiness(t *testing.T) {
	for _, state := range []string{"ready", "starting", "maintenance", "broken", "blocked", "no exit", "exit changed", "no browser", "disconnected"} {
		t.Run(state, func(t *testing.T) {
			f := &fixture{}
			w := sample(t, f)
			w.readiness = ""
			w.browser = f
			w.exit = model.Exit{IP: "192.0.2.1"}
			w.sessionExit = w.exit
			switch state {
			case "starting":
				w.readiness = "STARTING"
			case "maintenance":
				w.maintenance = true
			case "broken":
				w.broken = true
			case "blocked":
				w.recovery = failingRecovery{failure: "blocked"}
			case "no exit":
				w.exit, w.sessionExit = model.Exit{}, model.Exit{}
			case "exit changed":
				w.exit.IP = "192.0.2.2"
			case "no browser":
				w.browser = nil
			case "disconnected":
				w.browser = disconnectedSession{f}
			}
			ready := state == "ready"
			if w.status()["ready"] != ready {
				t.Fatal("incorrect status readiness")
			}
			debug := httptest.NewRecorder()
			w.ServeHTTP(debug, httptest.NewRequest(http.MethodGet, "http://localhost:3000/debug/snapshot", nil))
			var snapshot struct{ Queue struct{ Connected *bool } }
			connected := state != "no browser" && state != "disconnected"
			if err := json.Unmarshal(debug.Body.Bytes(), &snapshot); err != nil || snapshot.Queue.Connected == nil || *snapshot.Queue.Connected != connected {
				t.Fatal("snapshot confused session connectivity with readiness", debug.Body.String())
			}
			// A health check should not consult the full diagnostic snapshots.
			w.metadata, w.policy = nil, nil
			out := httptest.NewRecorder()
			w.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "http://localhost:3000/healthz", nil))
			want := http.StatusServiceUnavailable
			if ready {
				want = http.StatusOK
			}
			if out.Code != want {
				t.Fatalf("health returned %d, want %d", out.Code, want)
			}
		})
	}
}

func TestOperatorAndLocalEndpoints(t *testing.T) {
	u := newTestUpdater(t)
	w := u.w
	check := func(cmd bool, method, path, body string, status int, part string) {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost:3000"+path, strings.NewReader(body))
		out := httptest.NewRecorder()
		if cmd {
			w.operator(out, r)
		} else {
			w.ServeHTTP(out, r)
		}
		if out.Code != status || !strings.Contains(out.Body.String(), part) {
			t.Fatalf("%s %s got %d %s", path, body, out.Code, out.Body.String())
		}
	}
	check(false, "GET", "/healthz", "", 503, "WORKER_UNAVAILABLE")
	check(false, "GET", "/status", "", 200, "STARTING")
	check(false, "POST", "/crawl", "", 415, "INVALID_REQUEST")
	check(false, "GET", "/control", "", 404, "NOT_FOUND")
	w.debug.Enabled = false
	check(false, "GET", "/debug/snapshot", "", 404, "NOT_FOUND")
	w.debug.Enabled = true
	check(false, "GET", "/debug/snapshot", "", 200, "queue")
	check(true, "GET", "/control", "", 404, "NOT_FOUND")
	for _, body := range []string{"{", "[]", `{"command":42}`, `{"command":"check-vpn","role":"bogus"}`, `{"command":"unknown"}`, `{"command":"update","waitMs":-1}`, `{"command":"status","authorizedOrigins":["http://localhost"]}`} {
		check(true, "POST", "/control", body, 400, "INVALID_COMMAND")
	}
	check(true, "POST", "/control", `{"command":"status"}`, 200, "previous")
	check(true, "POST", "/control", `{"command":"status"}`, 200, "nextWindow")
	check(true, "POST", "/control", `{"command":"runtime-config"}`, 200, "httpStatus")
	check(true, "POST", "/control", `{"command":"check-staged"}`, 409, "NO_STAGED_BROWSER")
	check(true, "POST", "/control", `{"command":"check-vpn","role":"http"}`, 200, "verified")
	check(true, "POST", "/control", `{"command":"rollback","outsideWindow":true}`, 409, "NO_PREVIOUS_BROWSER")
	check(true, "POST", "/control", `{"command":"creepjs"}`, 400, "DIAGNOSTIC_AUTHORIZATION_REQUIRED")
	start(t, w)
	// All diagnostic requests below terminate in the in-memory session.
	check(true, "POST", "/control", `{"command":"sannysoft","authorizedOrigins":["https://bot.sannysoft.com"]}`, 200, "INCOMPLETE")
	check(false, "GET", "/healthz", "", 200, "ok")
	check(false, "GET", "/status", "", 200, `"lastSuccessfulCrawl":null`)
}

func TestImageAndErrorEnvelopes(t *testing.T) {
	payload := []byte{0, 255, 1}
	r := outcome{Result: model.Result{Content: payload, Status: 200, ContentType: "image/png", FinalURL: first}}
	for _, accept := range []string{"", resultType, "text/html, application/json; charset=utf-8"} {
		out := httptest.NewRecorder()
		sendContent(out, accept, jobFor(first), r)
		if accept == "" {
			if out.Body.String() != string(payload) || out.Header().Get("Content-Disposition") != "attachment" || out.Header().Get("Content-Security-Policy") == "" {
				t.Fatal(out)
			}
		} else {
			var body object
			if err := json.Unmarshal(out.Body.Bytes(), &body); err != nil || body["content"] != "AP8B" || body["encoding"] != "base64" || body["contentType"] != "image/png" {
				t.Fatal(err, body)
			}
		}
	}
	out := httptest.NewRecorder()
	sendError(out, &model.Error{Code: "CRAWL_FAILED", Message: "https://site.example/path\ntoken=private", RetryAfterMs: model.RetryAfter("2")}, nil)
	if out.Code != 503 || out.Header().Get("Retry-After") != "2" || !strings.Contains(out.Body.String(), "originalError") || strings.Contains(out.Body.String(), "private") || strings.Contains(out.Body.String(), "site.example") {
		t.Fatal(out)
	}
}

func TestInvalidInputLimits(t *testing.T) {
	w := sample(t, &fixture{})
	for _, body := range []string{
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example","https://catalog.example"]}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"expectedSelector":" "}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"extraBlockStatuses":[` + strings.Repeat("400,", 100) + "401]}",
		`{"url":,`, `{12}`, `null`,
	} {
		if _, err := w.parse([]byte(body)); err == nil {
			t.Fatal(body)
		}
	}
	for _, url := range []string{"ftp://catalog.example/", first + "/x\\y", "https://user@catalog.example", "https://sub.localhost", "https://[::1]", "%"} {
		if _, err := guard(url, []string{url, first}); err == nil {
			t.Fatal(url)
		}
	}
}

func TestSnapshotLeaseAndRedaction(t *testing.T) {
	var d observations
	d.observe("main", 200, first)
	d.begin(first)
	d.snapshot(time.Minute)
	d.observe("main", 200, first+"/secret")
	d.observe("requested", 0, second+"/secret")
	d.observe("other", 0, second)
	d.phase("rendering")
	d.finish("OK", attempt{Status: 200})
	encoded, _ := json.Marshal(d.snapshot(10 * time.Millisecond))
	if strings.Contains(string(encoded), "secret") || !strings.Contains(string(encoded), `"requested":1`) {
		t.Fatal(string(encoded))
	}
	for limit := time.Now().Add(time.Second); ; {
		d.mu.Lock()
		cleared := d.latest == nil
		d.mu.Unlock()
		if cleared {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("expired snapshot kept")
		}
		time.Sleep(time.Millisecond)
	}
}

type failingRecovery struct {
	mockRecovery
	failure string
}

func (f failingRecovery) OriginFailure(o string) error {
	if f.failure == "exhausted" {
		return problem("SITE_VPN_RECOVERY_EXHAUSTED", "exhausted", 503)
	}
	return nil
}
func (f failingRecovery) RecordSuccess([]string) error {
	if f.failure == "persist" {
		return errors.New("write failed")
	}
	return nil
}
func (f failingRecovery) RecordDenial(string) error {
	if f.failure == "denial" {
		return stateError()
	}
	return nil
}
func (f failingRecovery) Request(context.Context, string, string) error { return stateError() }
func (f failingRecovery) Rejected(o, ip string) bool                    { return f.failure == "rejected" }
func (f failingRecovery) Blocked() bool                                 { return f.failure == "blocked" }

func TestRecoveryFailures(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"exhausted", "SITE_VPN_RECOVERY_EXHAUSTED"}, {"persist", "STATE_UNAVAILABLE"}, {"rejected", "VPN_EXIT_REJECTED"}, {"denial", "STATE_UNAVAILABLE"}, {"request", "STATE_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{call: success}
			w := sample(t, f)
			w.recovery = failingRecovery{mockRecovery{f}, tc.name}
			r := jobFor(first)
			if tc.name == "exhausted" {
				if err := w.policy.Cooldown([]string{first}, 6000, "server-cooldown"); err != nil {
					t.Fatal(err)
				}
			} else if tc.name == "denial" || tc.name == "request" {
				r.ExtraBlockStatuses = []int{406}
				f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
					return model.Result{}, &model.Error{URL: r.URL, Code: "UPSTREAM_HTTP_ERROR", Status: 502, UpstreamStatus: 406}
				}
			}
			start(t, w)
			got := w.submit(t.Context(), r, "")
			if got.err == nil || got.err.Code != tc.want {
				t.Fatal(got.err)
			}
			if tc.name == "exhausted" && got.err.RetryAfterMs == nil {
				t.Fatal("lost cooldown")
			}
			if tc.want == "STATE_UNAVAILABLE" {
				again := w.submit(t.Context(), r, "")
				code(t, again.err, "STATE_UNAVAILABLE")
			}
		})
	}
}

func TestQueueLimitsAndCancellation(t *testing.T) {
	w := sample(t, &fixture{call: success})
	w.cfg.MaxQueue = 1
	w.cfg.QueueTimeoutMs = 20
	w.readiness = ""
	w.active = true
	start(t, w)
	done := make(chan outcome, 1)
	go func() { done <- w.submit(t.Context(), jobFor(first), "") }()
	for until := time.Now().Add(time.Second); w.status()["queued"] == 0; {
		if time.Now().After(until) {
			t.Fatal("job not queued")
		}
		time.Sleep(time.Millisecond)
	}
	code(t, w.submit(t.Context(), jobFor(second), "").err, "QUEUE_FULL")
	code(t, (<-done).err, "QUEUE_TIMEOUT")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	code(t, w.submit(canceled, jobFor(first), "").err, "CANCELLED")
}

func TestExhaustedOriginPrecedesQueueCapacity(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.recovery = redirectRecovery{mockRecovery{f}, true}
	w.cfg.MaxQueue = 1
	w.queue = []*job{{origins: []string{first}}}
	if err := w.policy.Cooldown([]string{second}, 120000, "server-cooldown"); err != nil {
		t.Fatal(err)
	}
	stopped := w.submit(t.Context(), jobFor(second), "")
	code(t, stopped.err, "SITE_VPN_RECOVERY_EXHAUSTED")
	if stopped.err.RetryAfterMs == nil || *stopped.err.RetryAfterMs < 119000 {
		t.Fatal("lost the longer upstream wait")
	}
	code(t, w.submit(t.Context(), jobFor(first), "").err, "QUEUE_FULL")
	if len(w.queue) != 1 || f.requests.Load() != 0 || f.rotations.Load() != 0 {
		t.Fatal("admission changed the queue or started work")
	}
}

func TestSchedulerRechecksQueuedJobsBeforeDispatch(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.readiness = ""
	cancelled, cancel := context.WithCancel(t.Context())
	entry := func(ctx context.Context, origin string) *job {
		return &job{ctx: ctx, origins: []string{origin}, remaining: time.Minute, result: make(chan outcome, 1)}
	}
	gone, stopped := entry(cancelled, first), entry(t.Context(), second)
	stopped.remaining = 0 // The longer batch stop still takes precedence.
	w.queue = []*job{gone, stopped}
	// Cancellation and an origin stop arrived after admission, just before
	// the scheduler took the lock ahead of the waiting HTTP handlers.
	cancel()
	w.recovery = redirectRecovery{mockRecovery{f}, true}
	if w.next(time.Now()) != nil || len(w.queue) != 0 || w.failed != 2 || len(gone.result) != 1 || len(stopped.result) != 1 {
		t.Fatal("scheduler retained or dispatched a terminal request")
	}
	code(t, (<-gone.result).err, "CANCELLED")
	code(t, (<-stopped.result).err, "SITE_VPN_RECOVERY_EXHAUSTED")
}

func TestSelectorAndBodyGuards(t *testing.T) {
	for _, want := range []string{"CONTENT_TOO_LARGE", "TARGET_NOT_ALLOWED", "SITE_COOLDOWN"} {
		t.Run(want, func(t *testing.T) {
			f := &fixture{}
			w := sample(t, f)
			w.cfg.MaxNavigationAttempts = 1
			f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
				if h.Resource("bad") || h.OnError("bad", &model.Error{}) == nil || h.RetryAfter("bad", first, 1, true) == nil {
					t.Error("allowed malformed origins")
				}
				switch want {
				case "CONTENT_TOO_LARGE":
					return model.Result{Content: make([]byte, 5<<20+1)}, nil
				case "TARGET_NOT_ALLOWED":
					return model.Result{}, h.Navigation("https://forbidden.example")
				default:
					if err := h.Navigation(second); err != nil {
						return model.Result{}, err
					}
					return model.Result{}, h.RetryAfter(first, second, 3000, true)
				}
			}
			start(t, w)
			r := jobFor(first)
			r.AllowedOrigins = append(r.AllowedOrigins, second)
			got := w.submit(t.Context(), r, "")
			code(t, got.err, want)
			if want == "SITE_COOLDOWN" && w.policy.Wait(second) < 2000 {
				t.Fatal("destination cooldown lost")
			}
		})
	}
}

func TestInFlightDeadlineCarriesAttemptDetails(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	w.cfg.CrawlDeadlineMs = 100
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		h.Phase("response-body")
		h.MainResponse(200, "OK", "1234567890abcdef")
		h.Observe("main", 200, r.URL)
		<-ctx.Done()
		if h.Navigation(first) == nil {
			t.Error("allowed navigation after cancellation")
		}
		return model.Result{}, ctx.Err()
	}
	start(t, w)
	result := w.submit(t.Context(), jobFor(first), "")
	code(t, result.err, "CRAWL_DEADLINE_EXCEEDED")
	if result.err.Phase != "response-body" || result.err.UpstreamStatus != 200 || result.err.UpstreamStatusText != "OK" ||
		result.err.CFRay != "1234567890abcdef" || len(result.history) != 1 || result.history[0].Elapsed < 50 || result.history[0].Ray != result.err.CFRay {
		t.Fatalf("%+v %+v", result.err, result.history)
	}
}

func TestStateFailureDuringCapture(t *testing.T) {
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
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		if h.OnError(second, &model.Error{UpstreamStatus: 429}) == nil {
			t.Error("discarded write failure")
		}
		return success(ctx, r, h)
	}
	start(t, w)
	code(t, w.submit(t.Context(), jobFor(first), "").err, "STATE_UNAVAILABLE")
	code(t, w.submit(t.Context(), jobFor(second), "").err, "STATE_UNAVAILABLE")
	if f.requests.Load() != 1 {
		t.Fatal("continued after failed write")
	}
}

func TestAttemptBudgetIncludesLaunchFailures(t *testing.T) {
	f := &fixture{call: success}
	w := sample(t, f)
	// Simulate a verified prewarmed worker that loses the browser before a job.
	w.readiness = ""
	w.cfg.MaxNavigationAttempts = 2
	var launches int
	w.launch = func(ctx context.Context, b config.Browser, c model.Country) (session, error) {
		launches++
		if launches == 1 {
			return nil, errors.New("failed to launch browser")
		}
		return f, nil
	}
	// Dispatch via the queue after preloading the job to avoid an idle warm-up.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := jobFor(first)
	j := &job{ctx: ctx, request: req, origins: []string{first}, result: make(chan outcome, 1), accepted: time.Now(), queued: time.Now(), remaining: time.Second}
	w.queue = []*job{j}
	start(t, w)
	select {
	case result := <-j.result:
		if result.err != nil || len(result.history) != 1 || result.history[0].Phase != "browser-readiness" || f.requests.Load() != 1 {
			t.Fatal(result.err, result.history)
		}
	case <-ctx.Done():
		t.Fatal("failed to retry launch")
	}
}

func TestRedirectDuringNewCooldown(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		if f.requests.Load() == 1 {
			if err := w.policy.Cooldown([]string{second}, 40, "server-cooldown"); err != nil {
				return model.Result{}, err
			}
			return model.Result{}, h.Navigation(second)
		}
		if err := h.Navigation(second); err != nil {
			return model.Result{}, err
		}
		return success(ctx, r, h)
	}
	start(t, w)
	req := jobFor(first)
	req.AllowedOrigins = append(req.AllowedOrigins, second)
	result := w.submit(t.Context(), req, "")
	if result.err != nil || f.requests.Load() != 2 || w.policy.Wait(second) > 0 {
		t.Fatal(result.err, f.requests.Load())
	}
}

func TestSnapshotSizeBound(t *testing.T) {
	w := sample(t, &fixture{})
	w.diag.latest = object{"unexpected": strings.Repeat("x", 70000)}
	out := httptest.NewRecorder()
	w.ServeHTTP(out, httptest.NewRequest("GET", "http://localhost/debug/snapshot", nil))
	if !strings.Contains(out.Body.String(), `"truncated":true`) || out.Body.Len() >= 65536 {
		t.Fatal("oversized snapshot")
	}
}

func TestSnapshotWireFormat(t *testing.T) {
	const limit = 64 << 10
	padding := strings.Repeat("x", limit-len(`{"value":""}`)-1)
	for _, test := range []struct {
		value any
		want  string
	}{
		{padding, `{"value":"` + padding + `"}`},
		{padding + "x", `{"message":"Snapshot exceeded 64 KiB","truncated":true}`},
		{make(chan int), `{"unavailable":true}`},
	} {
		out := httptest.NewRecorder()
		sendSnapshot(out, object{"value": test.value})
		if out.Code != 200 || out.Header().Get("Content-Type") != "application/json; charset=utf-8" || out.Body.String() != test.want+"\n" {
			t.Fatalf("unexpected snapshot response: %d bytes, status %d", out.Body.Len(), out.Code)
		}
	}
}
