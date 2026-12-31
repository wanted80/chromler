package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

const first = "https://catalog.example"
const second = "https://other.example"

type fixture struct {
	requests, rotations, checks, closes atomic.Int32
	offline                             atomic.Bool
	call                                func(context.Context, model.Request, model.Hooks) (model.Result, error)
}

func (f *fixture) Check(context.Context, string, bool) (model.Exit, error) {
	f.checks.Add(1)
	if f.offline.Load() {
		return model.Exit{}, errors.New("offline")
	}
	country, _ := config.BrowserCountry("NL")
	ip := "192.0.2.1"
	if f.rotations.Load() > 0 {
		ip = "192.0.2.2"
	}
	return model.Exit{IP: ip, Country: country}, nil
}
func (f *fixture) CheckWithWait(context.Context, string, int) (object, error) {
	return object{"verified": true}, nil
}
func (f *fixture) Snapshot(string) object { return object{} }

type mockRecovery struct{ f *fixture }

func (mockRecovery) Blocked() bool                { return false }
func (mockRecovery) Rejected(string, string) bool { return false }
func (mockRecovery) OriginFailure(string) error   { return nil }
func (mockRecovery) RecordSuccess([]string) error { return nil }
func (mockRecovery) RecordDenial(string) error    { return nil }
func (m mockRecovery) Request(_ context.Context, origin, ip string) error {
	if ip != "192.0.2.1" || origin != first {
		return errors.New("unexpected rotation")
	}
	m.f.rotations.Add(1)
	return nil
}
func (mockRecovery) Resume(context.Context) error { return nil }
func (mockRecovery) Snapshot(int) object          { return object{} }
func (f *fixture) Connected() bool                { return true }
func (f *fixture) Close() error                   { f.closes.Add(1); return nil }
func (f *fixture) Runtime() object                { return object{"version": "123"} }
func (f *fixture) Profile() object                { return object{"id": "windows-nl"} }
func (f *fixture) Crawl(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
	if err := h.Navigation(r.URL); err != nil {
		return model.Result{}, err
	}
	f.requests.Add(1)
	return f.call(ctx, r, h)
}
func sample(t *testing.T, f *fixture) *worker {
	t.Helper()
	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	c := &cfg.Chromler
	c.SchedulerIntervalMs = 1
	c.CrawlDeadlineMs = 1500
	c.QueueTimeoutMs = 100
	c.Browser.RetryDelayMs = 1
	c.VPNRotation.Enabled = true
	c.VPNRotation.CooldownMs = 10
	cfg.Debug.Enabled = true
	p, err := model.NewPolicy(t.TempDir()+"/sites.json", 0, 2000, 3000)
	if err != nil {
		t.Fatal(err)
	}
	w := newWorker(cfg, p, f)
	w.recovery = mockRecovery{f}
	w.launch = func(context.Context, config.Browser, model.Country) (session, error) { return f, nil }
	return w
}
func start(t *testing.T, w *worker) {
	ctx, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	go func() { w.run(ctx); close(exited) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			t.Error("could not drain worker")
		}
	})
}
func post(w *worker, body, accept string) *httptest.ResponseRecorder {
	out := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://127.0.0.1:3000/crawl", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	w.ServeHTTP(out, req)
	return out
}
func jobFor(origin string) model.Request {
	return model.Request{URL: origin + "/path?token=redact", AllowedOrigins: []string{origin}, TimeoutMs: 1000}
}
func success(_ context.Context, r model.Request, _ model.Hooks) (model.Result, error) {
	return model.Result{FinalURL: r.URL, Status: 200, Content: []byte("  [1.00] "), ContentType: "application/json"}, nil
}

func TestRequestValidationBeforeBrowser(t *testing.T) {
	f := &fixture{}
	w := sample(t, f)
	for _, s := range []string{
		`{"url":"https://catalog.example"}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://else.example"]}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"extraBlockStatuses":[403]}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"extraBlockStatuses":null}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"timeoutMs":-1}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"responseType":"json","expectedSelector":"*"}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"url":"http://localhost"}`,
		`{"url":"https://catalog.example","allowedOrigins":["https://catalog.example"],"unknown":true}`,
		`{"url":"https://127.0.0.1","allowedOrigins":["https://127.0.0.1"]}`,
		`{"url":"https://cdn_assets.example","allowedOrigins":["https://cdn_assets.example"]}`,
		`{"url":"https://[::ffff:c000:201]","allowedOrigins":["https://[::ffff:c000:201]"]}`,
	} {
		if out := post(w, s, ""); out.Code != 400 {
			t.Fatalf("%s: %d", s, out.Code)
		}
	}
	for _, host := range []string{"http://public.example", "http://localhost:3000"} {
		r := httptest.NewRequest("GET", host+"/status", nil)
		if strings.Contains(host, "localhost") {
			r.Header.Set("Origin", "https://catalog.example")
		}
		out := httptest.NewRecorder()
		w.ServeHTTP(out, r)
		if out.Code != 403 {
			t.Fatalf("host check %d", out.Code)
		}
	}
	if post(w, strings.Repeat("x", 16385), "").Code != 413 || f.checks.Load() != 0 {
		t.Fatal("validation triggered browser activity")
	}
}

func TestAPIPreservesJSONAndReportsRetry(t *testing.T) {
	f := &fixture{}
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		if f.requests.Load() == 1 {
			return model.Result{}, &model.Error{Code: "UPSTREAM_HTTP_ERROR", URL: r.URL, UpstreamStatus: 522, Retryable: true, Status: 502, Phase: "navigation", CFRay: "1234567890abcdef"}
		}
		return success(ctx, r, h)
	}
	w := sample(t, f)
	start(t, w)
	body := `{"url":"https://catalog.example/path","allowedOrigins":["https://catalog.example"],"responseType":"json"}`
	out := post(w, body, "")
	if out.Code != 200 || out.Body.String() != "  [1.00] " || out.Header().Get("Content-Type") != "application/json" || f.requests.Load() != 2 || f.rotations.Load() != 0 {
		t.Fatal(out.Code, out.Body.String())
	}
	status, _ := json.Marshal(w.status()["lastSuccessfulCrawl"])
	if !strings.Contains(string(status), "522") || strings.Contains(string(status), "cfRay") {
		t.Fatal(string(status))
	}
	out = post(w, body, resultType)
	if out.Code != 200 || !strings.Contains(out.Body.String(), "browserRuntimeInfo") {
		t.Fatal(out.Body.String())
	}
}

func TestRecoveryOnlyForConfiguredMainResponse(t *testing.T) {
	for _, tc := range []struct {
		name, code              string
		status                  int
		extra, partial, enabled bool
		want                    string
	}{
		{"configured", "UPSTREAM_HTTP_ERROR", 406, true, false, true, ""},
		{"default", "UPSTREAM_HTTP_ERROR", 406, false, false, true, "UPSTREAM_HTTP_ERROR"},
		{"disabled", "UPSTREAM_HTTP_ERROR", 406, true, false, false, "SITE_BLOCKED"},
		{"incomplete", "UPSTREAM_HTTP_ERROR", 406, true, true, true, "SITE_BLOCKED"},
		{"challenge", "SITE_CHALLENGE", 406, true, false, true, "SITE_CHALLENGE"},
		{"rate", "SITE_RATE_LIMITED", 429, false, false, true, "SITE_RATE_LIMITED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{}
			f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
				if f.requests.Load() == 1 {
					return model.Result{}, &model.Error{URL: r.URL, Code: tc.code, Status: 502, UpstreamStatus: tc.status, Incomplete: tc.partial}
				}
				return success(ctx, r, h)
			}
			w := sample(t, f)
			w.cfg.VPNRotation.Enabled = tc.enabled
			start(t, w)
			req := jobFor(first)
			if tc.extra {
				req.ExtraBlockStatuses = []int{406}
			}
			got := w.submit(t.Context(), req, "")
			if tc.want == "" {
				if got.err != nil || f.rotations.Load() != 1 || f.closes.Load() != 1 || f.requests.Load() != 2 {
					t.Fatalf("unexpected result %+v, %d rotations, %d requests", got.err, f.rotations.Load(), f.requests.Load())
				}
			} else if got.err == nil || got.err.Code != tc.want || f.rotations.Load() != 0 || f.requests.Load() != 1 {
				t.Fatalf("unexpected denial %+v", got.err)
			}
			if tc.status == 429 && (got.err.RetryAfterMs == nil || *got.err.RetryAfterMs != 2000) {
				t.Fatal("rate limit missing")
			}
		})
	}
}

func TestQueueDoesNotBlockOtherSitesAndRedactsSnapshots(t *testing.T) {
	f := &fixture{call: success}
	w := sample(t, f)
	w.cfg.CrawlDeadlineMs = 250
	if err := w.policy.Cooldown([]string{first}, 2000, "server-cooldown"); err != nil {
		t.Fatal(err)
	}
	start(t, w)
	waited := make(chan outcome, 1)
	go func() { waited <- w.submit(t.Context(), jobFor(first), "") }()
	before := time.Now()
	for w.status()["queued"] == 0 && time.Since(before) < time.Second {
		time.Sleep(time.Millisecond)
	}
	w.diag.snapshot(time.Second)
	got := w.submit(t.Context(), jobFor(second), "")
	if got.err != nil {
		t.Fatal(got.err)
	}
	obs, _ := json.Marshal(w.diag.snapshot(time.Second))
	if strings.Contains(string(obs), "token") || !strings.Contains(string(obs), second) {
		t.Fatal(string(obs))
	}
	blocked := <-waited
	if blocked.err == nil || blocked.err.Code != "CRAWL_DEADLINE_EXCEEDED" || blocked.err.RetryAfterMs == nil || f.requests.Load() != 1 {
		t.Fatalf("unexpected deadline %+v", blocked.err)
	}
}

func TestRedirectAndResourceCooldown(t *testing.T) {
	f := &fixture{}
	f.call = func(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
		if err := h.OnError(second+"/script", &model.Error{UpstreamStatus: 429}); err != nil {
			return model.Result{}, err
		}
		if h.Resource(second + "/image") {
			return model.Result{}, errors.New("resource was allowed")
		}
		return model.Result{}, h.RetryAfter(first, second, 5000, true)
	}
	w := sample(t, f)
	start(t, w)
	r := w.submit(t.Context(), jobFor(first), "")
	if r.err == nil || r.err.Code != "TARGET_NOT_ALLOWED" || w.policy.Wait(first) < 4000 || w.policy.Wait(second) == 0 || f.rotations.Load() != 0 {
		t.Fatalf("redirect: %+v", r.err)
	}
}
func TestUnavailableVPNPreventsCrawl(t *testing.T) {
	f := &fixture{call: success}
	f.offline.Store(true)
	w := sample(t, f)
	start(t, w)
	r := w.submit(t.Context(), jobFor(first), "")
	if r.err == nil || r.err.Code != "VPN_UNAVAILABLE" || f.requests.Load() != 0 {
		t.Fatal(r.err)
	}
}
