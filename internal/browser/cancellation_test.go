package browser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

func TestReadinessAndCancellation(t *testing.T) {
	s := fixtureSession(t)
	var blocked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/image":
			blocked.Add(1)
		case "/oversized":
			fmt.Fprint(w, `<!doctype html><main></main><script>document.querySelector("main").textContent='x'.repeat(5242880)</script>`)
		case "/image-redirect":
			fmt.Fprint(w, `<!doctype html><script>setTimeout(()=>location.href="/actual",15)</script>`)
		case "/actual":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "image body")
		case "/late-error":
			fmt.Fprint(w, `<!doctype html><script>setTimeout(()=>location.href="/failure",15)</script>`)
		case "/failure":
			w.WriteHeader(404)
			fmt.Fprint(w, `<!doctype html><h1>Missing</h1>`)
		default:
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><img src="/image"><main>ok</main>`)
		}
	}))
	defer site.Close()
	s.cfg.NetworkIdleTimeMs = 175
	for _, tc := range []struct{ path, expression, code string }{
		{"/oversized", "", "CONTENT_TOO_LARGE"}, {"/page", "undefinedFunction()", "CRAWL_FAILED"},
		{"/page", "false", "CRAWL_FAILED"}, {"/late-error", "", "UPSTREAM_HTTP_ERROR"}, {"/image-redirect", "", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			req := model.Request{URL: site.URL + tc.path, TimeoutMs: 3000}
			hooks := localHooks(site.URL)
			hooks.ReadyExpression = tc.expression
			hooks.Phase = func(phase string) {
				if phase == "configuration" {
					if _, err := s.Crawl(ctx, req, localHooks(site.URL)); err == nil {
						t.Fatal("second simultaneous job accepted")
					}
				}
				if phase == "page-ready" && tc.expression == "false" {
					time.AfterFunc(50*time.Millisecond, cancel)
				}
			}
			out, err := s.Crawl(ctx, req, hooks)
			if tc.code != "" {
				e := requireCode(t, err, tc.code)
				if tc.expression != "" && e.Phase != "page-ready" {
					t.Fatalf("incorrect failure phase: %#v", e)
				}
				if tc.path == "/late-error" && e.UpstreamStatus != 404 {
					t.Fatalf("incorrect status: %#v", e)
				}
				return
			}
			if err != nil || out.ContentType != "image/png" || string(out.Content) != "image body" {
				t.Fatalf("late image: %#v %#v", out, err)
			}
		})
	}
	if blocked.Load() != 0 {
		t.Fatal("blocked image reached network")
	}
}

func TestBrowserSetupFailures(t *testing.T) {
	const base = "http://127.0.0.1"
	req := model.Request{URL: base + "/", TimeoutMs: 1000}
	hooks := localHooks(base)
	s := fixtureSession(t)
	if _, err := s.Crawl(t.Context(), req, localHooks("http://localhost")); err == nil {
		t.Fatal("unapproved initial target")
	}
	zone := s.profile.country.TimezoneID
	s.profile.country.TimezoneID = "Unknown/Zone"
	_, err := s.Crawl(t.Context(), req, hooks)
	if failure := requireCode(t, err, "CRAWL_FAILED"); failure.Phase != "configuration" {
		t.Fatalf("unexpected failure: %#v", failure)
	}
	s.profile.country.TimezoneID = zone
	// An isolated JSON rule cannot be installed when the temporary volume is missing.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))
	req.ResponseType = "json"
	_, err = s.Crawl(t.Context(), req, hooks)
	if failure := requireCode(t, err, "CRAWL_FAILED"); failure.Phase != "configuration" || s.Connected() {
		t.Fatalf("unclean extension failure: %#v", failure)
	}
}

func TestCanceledStartupAndCommands(t *testing.T) {
	cfg, country := fixtureConfig(t)
	start, cancelStart := context.WithCancel(t.Context())
	cancelStart()
	if session, err := New(start, cfg, country); !errors.Is(err, context.Canceled) {
		if session != nil {
			session.Close()
		}
		t.Fatalf("ignored canceled launch: %v", err)
	}
	s := fixtureSession(t)
	ctx, cancel := context.WithCancelCause(s.ctx)
	cancel(context.DeadlineExceeded)
	// The controller must propagate the original deadline, even when CDP
	// returns context.Canceled for a command that didn't start.
	page := chromedp.FromContext(s.ctx).Target
	if err := s.configure(ctx, page); err == nil {
		t.Fatal("configured a canceled tab")
	}
	hooks := model.Hooks{Phase: func(string) {}}
	c := newCapture(s, ctx, page, model.Request{}, hooks)
	_, err := c.run(cancel)
	if e := requireCode(t, err, "CRAWL_FAILED"); !e.Retryable || e.Phase != "configuration" {
		t.Fatalf("canceled setup: %#v", e)
	}
	if _, err := c.render(); err == nil {
		t.Fatal("serialized a canceled document")
	}
	if _, err := c.stream("unavailable", 1); err == nil {
		t.Fatal("read a canceled response stream")
	}
	if err := s.profile.native(ctx); err == nil {
		t.Fatal("read a canceled native profile")
	}
	if _, err := s.contextID(ctx, "http://127.0.0.1"); err == nil || len(s.origins) != 0 {
		t.Fatal("cached an invalid context")
	}
}

func TestEncodingRulesCleanupAfterBrowserExit(t *testing.T) {
	s := fixtureSession(t)
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if remove, err := s.installEncodingRules(ctx); err == nil {
		remove()
		t.Fatal("canceled installation succeeded")
	}
	remove, err := s.installEncodingRules(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	remove()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("extension resources survived browser exit: %v, %v", files, err)
	}
}
