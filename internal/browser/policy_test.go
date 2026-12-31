package browser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

func TestCompatible(t *testing.T) {
	for _, system := range []string{"windows", "native", "macos"} {
		t.Run(system, func(t *testing.T) {
			cfg, country := fixtureConfig(t)
			cfg.OS = system
			cfg.Headless = system != "macos"
			cfg.SoftwareRendering = true
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := Compatible(ctx, cfg, country); err != nil {
				t.Fatalf("compatibility: %#v", err)
			}
		})
	}
}

func TestBrowserPolicy(t *testing.T) {
	s := fixtureSession(t)
	var unexpected, limited atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { unexpected.Add(1) }))
	defer other.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, other.URL+"/blocked", 302)
		case "/challenge":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(503)
			fmt.Fprint(w, "<h1>Just a moment...</h1>")
		case "/blocked":
			w.Header().Set("CF-Ray", "0123456789abcdef-AMS")
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(403)
		case "/limited":
			limited.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
		case "/embedded":
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>ok</main><script>fetch("/limited").catch(()=>{}).finally(()=>fetch("/after"))</script>`)
		case "/after":
			unexpected.Add(1)
		case "/blank":
			w.Header().Set("Content-Length", "0")
		case "/empty":
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(406)
		case "/stall":
			w.Header().Set("Content-Length", "27")
			w.WriteHeader(406)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/partial":
			w.WriteHeader(206)
			fmt.Fprint(w, "123")
		case "/later":
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><script>setTimeout(()=>location.href="/end",15)</script>`)
		case "/end":
			w.WriteHeader(201)
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>end</main>`)
		}
	}))
	defer site.Close()
	hooks := localHooks(site.URL)
	var mainStatus int
	var mainText, mainRay string
	hooks.MainResponse = func(status int, text, ray string) {
		mainStatus, mainText, mainRay = status, text, ray
	}
	var cooldown int64
	hooks.OnError = func(raw string, e *model.Error) error {
		if raw != site.URL+"/limited" || e.UpstreamStatus != 429 || e.RetryAfterMs == nil {
			t.Fatalf("wrong resource denial %#v", e)
		}
		cooldown = *e.RetryAfterMs
		return nil
	}
	for _, tc := range []struct{ path, want string }{
		{"/start", "TARGET_NOT_ALLOWED"}, {"/challenge", "SITE_CHALLENGE"}, {"/blocked", "SITE_BLOCKED"},
		{"/partial", "CONTENT_MISMATCH"}, {"/embedded", ""}, {"/later", ""},
		{"/blank", ""}, {"/empty", "UPSTREAM_HTTP_ERROR"}, {"/stall", "UPSTREAM_HTTP_ERROR"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := model.Request{URL: site.URL + tc.path, TimeoutMs: 3000}
			if tc.path == "/partial" {
				req.ResponseType = "json"
			}
			if tc.path == "/stall" {
				req.TimeoutMs = 300
			}
			result, err := s.Crawl(t.Context(), req, hooks)
			if tc.want != "" {
				e := requireCode(t, err, tc.want)
				if tc.path == "/blocked" && (e.CFRay != "0123456789abcdef-AMS" || e.RetryAfterMs == nil || *e.RetryAfterMs != 10000) {
					t.Errorf("status lost: %#v", e)
				}
				if tc.path == "/blocked" && (mainStatus != 403 || mainText != "Forbidden" || mainRay != e.CFRay) {
					t.Errorf("main response not observed before abort: %d %q %q", mainStatus, mainText, mainRay)
				}
				if tc.path == "/stall" || tc.path == "/empty" {
					if e.Incomplete != (tc.path == "/stall") || e.Retryable || e.UpstreamStatus != 406 {
						t.Errorf("incorrect denial status or completion: %#v", e)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("%#v", err)
			}
			if tc.path == "/blank" && (result.Status != 200 || string(result.Content) != "<html><head></head><body></body></html>") {
				t.Fatalf("empty document failed to commit: %+v", result)
			}
			if tc.path == "/embedded" && (!strings.Contains(string(result.Content), "<main>ok</main>") || cooldown != 60000 || limited.Load() != 1) {
				t.Fatalf("embedded denial lost: %v %d %d", result.Status, cooldown, limited.Load())
			}
			if tc.path == "/later" && (result.Status != 201 || result.FinalURL != site.URL+"/end" || !strings.Contains(string(result.Content), "<main>end</main>")) {
				t.Fatalf("later navigation: %#v", result)
			}
		})
	}
	if unexpected.Load() != 0 {
		t.Errorf("%d requests escaped guard", unexpected.Load())
	}
}

func TestRedirectDelay(t *testing.T) {
	s := fixtureSession(t)
	var visits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/start":
			w.Header().Set("Retry-After", "1")
			http.Redirect(w, r, "/next", 302)
		case "/next":
			visits.Add(1)
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>ok</main>`)
		case "/page":
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>done</main><script>fetch("/long")</script>`)
		case "/long":
			w.Header().Set("Retry-After", "90")
			http.Redirect(w, r, "/next", 302)
		}
	}))
	defer site.Close()
	hooks := localHooks(site.URL)
	for _, path := range []string{"/start", "/page", "/long"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var since time.Time
		hooks.RetryAfter = func(from, to string, delayMs int64, main bool) error {
			since = time.Now()
			if to != site.URL+"/next" || main != (path != "/page") || (from == site.URL+"/start") != (delayMs == 1000) {
				t.Fatalf("unexpected redirect %s %s %d %v", from, to, delayMs, main)
			}
			if path == "/long" {
				cancel()
			}
			return nil
		}
		out, err := s.Crawl(ctx, model.Request{URL: site.URL + path, TimeoutMs: 3000}, hooks)
		cancel()
		if since.IsZero() || visits.Load() != 1 {
			t.Fatalf("missing cooldown or unexpected redirect for %s: %v, %d", path, since, visits.Load())
		}
		if path == "/long" {
			requireCode(t, err, "CRAWL_FAILED")
		} else if err != nil || len(out.Content) == 0 || path == "/start" && time.Since(since) < time.Second {
			t.Fatalf("redirect %s: %v, elapsed %v", path, err, time.Since(since))
		}
	}
}
