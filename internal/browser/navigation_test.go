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

func TestPendingDocumentTransfer(t *testing.T) {
	s := fixtureSession(t)
	s.cfg.NetworkIdleTimeMs, s.cfg.NetworkIdleTimeoutMs = 100, 250
	var destinations atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/" {
			fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><main>Loading</main>
				<script>setTimeout(()=>location.replace(%q),15)</script>`, r.URL.Query().Get("to"))
			return
		}
		destinations.Add(1)
		status := map[string]int{"/end": 201, "/gone": 404, "/stalled": 406}[r.URL.Path]
		w.WriteHeader(status)
		fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>`)
		w.(http.Flusher).Flush()
		if r.URL.Path == "/stalled" {
			<-r.Context().Done()
			return
		}
		time.Sleep(700 * time.Millisecond)
		fmt.Fprint(w, "end</main>")
	}))
	defer site.Close()
	for i, path := range []string{"/end", "/gone", "/stalled"} {
		t.Run(path, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			req := model.Request{URL: site.URL + "/?to=" + path, TimeoutMs: 3000}
			if path == "/stalled" {
				req.TimeoutMs = 600
			}
			got, err := s.Crawl(ctx, req, localHooks(site.URL))
			if destinations.Load() != int32(i+1) {
				t.Fatal("expected exactly one request per destination")
			}
			if path == "/end" {
				if err != nil || got.Status != 201 || got.FinalURL != site.URL+path || !strings.Contains(string(got.Content), "<main>end</main>") {
					t.Fatalf("wrong final document: %d %q %q %#v", got.Status, got.FinalURL, got.Content, err)
				}
				return
			}
			failure := requireCode(t, err, "UPSTREAM_HTTP_ERROR")
			if path == "/gone" && (failure.UpstreamStatus != 404 || failure.Incomplete) ||
				path == "/stalled" && (failure.UpstreamStatus != 406 || !failure.Incomplete || failure.Retryable || ctx.Err() != nil) {
				t.Fatalf("lost denial or navigation deadline: %#v", failure)
			}
		})
	}
}

func TestPostLoadIdleInterval(t *testing.T) {
	s := fixtureSession(t)
	s.cfg.NetworkIdleTimeMs, s.cfg.NetworkIdleTimeoutMs = 180, 400
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/start":
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><script>setTimeout(()=>location.replace("/page"),10)</script>`)
		case "/page":
			// Keep the renderer busy after the final response headers.
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>Loading</main>
				<script>
				const end = performance.now() + 350
				while (performance.now() < end) {}
				window.addEventListener("load",()=>setTimeout(()=>document.querySelector("main").id="ready",80))
				</script>`)
		}
	}))
	defer site.Close()
	for _, path := range []string{"/page", "/start"} {
		t.Run(path, func(t *testing.T) {
			req := model.Request{URL: site.URL + path, TimeoutMs: 3000, ExpectedSelector: "#ready"}
			result, err := s.Crawl(t.Context(), req, localHooks(site.URL))
			if err != nil || result.FinalURL != site.URL+"/page" || !strings.Contains(string(result.Content), `<main id="ready">`) {
				t.Fatalf("missed post-load update: %s %#v", result.Content, err)
			}
		})
	}
}

func TestNoContentReplacementKeepsCommittedDocument(t *testing.T) {
	s := fixtureSession(t)
	var requests atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/" {
			fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><main>Original</main>
				<script>setTimeout(()=>location.replace(%q),10)</script>`, r.URL.Query().Get("to"))
			return
		}
		requests.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(map[string]int{"/empty": 204, "/reset": 205}[r.URL.Path])
	}))
	defer site.Close()
	for _, path := range []string{"/empty", "/reset"} {
		t.Run(path, func(t *testing.T) {
			requests.Store(0)
			req := model.Request{URL: site.URL + "/?to=" + path, TimeoutMs: 1500, ExpectedSelector: "main"}
			recorded := false
			hooks := localHooks(site.URL)
			hooks.RetryAfter = func(raw, to string, delay int64, main bool) error {
				recorded = main && raw == site.URL+path && to == "" && delay == 1000
				return nil
			}
			result, err := s.Crawl(t.Context(), req, hooks)
			if err != nil || result.Status != 200 || result.FinalURL != req.URL || !strings.Contains(string(result.Content), "<main>Original</main>") {
				t.Fatalf("lost committed document: %d %q %#v", result.Status, result.FinalURL, err)
			}
			if !recorded || requests.Load() != 1 {
				t.Fatal("lost Retry-After or repeated the replacement request")
			}
		})
	}
}

func TestBackgroundStreamSettlesAfterHeaders(t *testing.T) {
	s := fixtureSession(t)
	s.cfg.NetworkIdleTimeMs, s.cfg.NetworkIdleTimeoutMs = 100, 1500
	started := make(chan time.Time, 1)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			started <- time.Now()
			fmt.Fprint(w, "data")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>Ready</main><script>fetch("/stream")</script>`)
	}))
	defer site.Close()
	result, err := s.Crawl(t.Context(), model.Request{URL: site.URL + "/", TimeoutMs: 5000}, localHooks(site.URL))
	if err != nil || !strings.Contains(string(result.Content), "<main>Ready</main>") {
		t.Fatalf("missing page: %q %#v", result.Content, err)
	}
	select {
	case start := <-started:
		if elapsed := time.Since(start); elapsed < 90*time.Millisecond || elapsed > time.Second {
			t.Errorf("idle wait with open response body: %v", elapsed)
		}
	default:
		t.Fatal("background request never started")
	}
}

func TestRevalidatedHTML(t *testing.T) {
	s := fixtureSession(t)
	var requests, revalidated atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("ETag", `"results-v1"`)
		w.Header().Set("Cache-Control", "no-cache")
		if r.Header.Get("If-None-Match") == `"results-v1"` {
			revalidated.Add(1)
			w.WriteHeader(304)
			return
		}
		fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main id="results">Cached results</main>`)
	}))
	defer site.Close()
	for _, sel := range []string{"#results", "#results", "#results", "#missing"} {
		result, err := s.Crawl(t.Context(), model.Request{URL: site.URL + "/", TimeoutMs: 5000, ExpectedSelector: sel}, localHooks(site.URL))
		if sel == "#missing" {
			requireCode(t, err, "CONTENT_MISMATCH")
		} else if err != nil || !strings.Contains(string(result.Content), "Cached results") {
			t.Fatalf("missing cached page: %q %#v", result.Content, err)
		}
	}
	if requests.Load() != 4 || revalidated.Load() != 3 {
		t.Fatalf("%d requests, %d revalidations", requests.Load(), revalidated.Load())
	}
}
