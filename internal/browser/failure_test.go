package browser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/wanted80/chromler/internal/model"
)

func TestSessionLifecycle(t *testing.T) {
	cfg, country := fixtureConfig(t)
	cfg.ExecutablePath = "/missing-chromium"
	if _, err := New(t.Context(), cfg, country); err == nil {
		t.Fatal("missing binary")
	}
	if _, err := selectProfile("unknown", country); err == nil {
		t.Fatal("unknown OS")
	}
	if _, err := selectProfile("windows", model.Country{}); err == nil {
		t.Fatal("missing country")
	}
	s := fixtureSession(t)
	if !s.Connected() || s.Runtime()["name"] != "Chromium" || s.Runtime()["version"] == "" {
		t.Fatal("missing runtime")
	}
	req := model.Request{URL: "http://127.0.0.1/", TimeoutMs: 500}
	if _, err := s.Crawl(t.Context(), req, model.Hooks{}); err == nil {
		t.Fatal("allowed a crawl without a worker policy")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.Connected() {
		t.Fatal("session still connected")
	}
	if _, err := s.Crawl(t.Context(), req, localHooks("http://127.0.0.1")); err == nil {
		t.Fatal("closed session accepted a crawl")
	}
}

func TestRedactionAndRetryClassification(t *testing.T) {
	for _, reason := range []string{"secret token", "Cookie: private", "https://invalid.example/path", "line\nbreak"} {
		response := readResponse("", 503, reason, map[string]string{"cf-ray": "invalid credentials", "retry-after": "3"}, time.Now())
		e := response.httpError(3000)
		if e.UpstreamStatusText != "" || e.CFRay != "" || !e.Retryable || strings.Contains(e.Message, reason) || response.httpError(2999).Retryable {
			t.Fatalf("invalid failure context: %#v", e)
		}
	}
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{context.DeadlineExceeded, true}, {errors.New("net::ERR_CONNECTION_RESET"), true}, {errors.New("net::ERR_NAME_NOT_RESOLVED"), false}, {errors.New("sensitive"), false},
	} {
		got := failed("navigation", tc.err)
		if got.Retryable != tc.retry || strings.Contains(got.Message, "sensitive") {
			t.Fatalf("unexpected failure: %#v", got)
		}
	}
}

func TestInterruptedDownload(t *testing.T) {
	session := &Session{}
	session.closed.Store(true)
	resp := readResponse("http://127.0.0.1/", 200, "OK", nil, time.Now())
	c := capture{ctx: t.Context(), session: session, transfer: &download{guid: "fixture", response: resp}}
	// Either the canceled event or the browser disconnect may arrive first.
	requireCode(t, c.progress(&cdb.EventDownloadProgress{GUID: "fixture", State: "canceled"}), "CONTENT_MISMATCH")
	requireCode(t, c.failure(context.Canceled), "CONTENT_MISMATCH")
	requireCode(t, c.progress(&cdb.EventDownloadProgress{GUID: "fixture", ReceivedBytes: model.MaxDocumentBytes + 1}), "CONTENT_TOO_LARGE")
	c.pending = &model.Error{Code: "SITE_BLOCKED"}
	requireCode(t, c.failure(context.Canceled), "SITE_BLOCKED")
	if err := c.progress(&cdb.EventDownloadProgress{GUID: "another", State: "completed"}); err != nil || c.direct != nil {
		t.Fatal("unrelated download affected capture")
	}
}

func TestSelectorOnImageTransfer(t *testing.T) {
	s := fixtureSession(t)
	var requests atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Retry-After", "2")
		switch r.URL.Path {
		case "/challenge", "/chunked-challenge":
			if r.URL.Path == "/chunked-challenge" {
				w.(http.Flusher).Flush()
			}
			fmt.Fprint(w, "\ufeff<title>Access Denied</title>")
		case "/large":
			w.Header().Set("Content-Length", fmt.Sprint(model.MaxDocumentBytes+1))
			w.WriteHeader(200)
		case "/stalled", "/chunked-stall":
			if r.URL.Path == "/stalled" {
				w.Header().Set("Content-Length", "10")
			}
			fmt.Fprint(w, "image")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			fmt.Fprint(w, "image")
		}
	}))
	defer site.Close()
	for _, tc := range []struct{ path, code string }{
		{"/challenge", "SITE_CHALLENGE"}, {"/chunked-challenge", "SITE_CHALLENGE"},
		{"/image", "CONTENT_MISMATCH"}, {"/large", "CONTENT_TOO_LARGE"},
		{"/stalled", "CONTENT_MISMATCH"}, {"/chunked-stall", "CONTENT_MISMATCH"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			requests.Store(0)
			req := model.Request{URL: site.URL + tc.path, TimeoutMs: 800, ExpectedSelector: "main"}
			_, err := s.Crawl(t.Context(), req, localHooks(site.URL))
			failure := requireCode(t, err, tc.code)
			if failure.Status != 422 || failure.Retryable || failure.RetryAfterMs == nil || *failure.RetryAfterMs != 2000 || requests.Load() != 1 {
				t.Fatalf("wrong terminal result: %#v, requests %d", failure, requests.Load())
			}
		})
	}
}

func TestResponseBoundaries(t *testing.T) {
	s := fixtureSession(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/invalid":
			fmt.Fprint(w, "{")
		case "/invalid-utf8":
			w.Write([]byte{'"', 0xff, '"'})
		case "/partial":
			w.Header().Set("Content-Range", "bytes 0-1/4")
			fmt.Fprint(w, "{}")
		case "/partial-image":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "\xff\xd8\xff123")
		case "/ranged-image":
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Header().Set("Content-Range", "bytes 0-5/80")
			fmt.Fprint(w, "<svg/>")
		case "/empty":
			w.WriteHeader(204)
		case "/oversized":
			w.Header().Set("Content-Length", fmt.Sprint(model.MaxDocumentBytes+1))
			w.WriteHeader(200)
		case "/short":
			w.Header().Set("Content-Length", "15")
			fmt.Fprint(w, "{}")
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "image")
		case "/empty-image":
			w.Header().Set("Content-Type", "image/png")
		case "/challenge-header":
			w.Header().Set("cf-mitigated", "challenge")
		case "/challenge-html":
			fmt.Fprint(w, `<!doctype html><form id="challenge-form"></form>`)
		case "/later-challenge":
			fmt.Fprint(w, `<!doctype html><script>window.onload=()=>setTimeout(()=>document.title='Access Denied',10)</script>`)
		case "/temporary":
			w.WriteHeader(503)
			fmt.Fprint(w, `<!doctype html><h1>Maintenance in progress</h1>`)
		default:
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main>ok</main><script>throw new Error('test')</script>`)
		}
	}))
	defer site.Close()
	for _, tc := range []struct{ path, mode, selector, code string }{
		{"/invalid", "json", "", "CONTENT_MISMATCH"}, {"/invalid-utf8", "json", "", "CONTENT_MISMATCH"},
		{"/partial", "json", "", "CONTENT_MISMATCH"}, {"/empty", "json", "", "CONTENT_MISMATCH"},
		{"/partial-image", "", "", "CONTENT_MISMATCH"}, {"/ranged-image", "", "", "CONTENT_MISMATCH"},
		{"/oversized", "json", "", "CONTENT_TOO_LARGE"}, {"/short", "json", "", "CONTENT_MISMATCH"},
		{"/image", "", "main", "CONTENT_MISMATCH"}, {"/empty-image", "", "", "CONTENT_MISMATCH"},
		{"/challenge-header", "", "", "SITE_CHALLENGE"}, {"/challenge-html", "json", "", "SITE_CHALLENGE"},
		{"/later-challenge", "", "", "SITE_CHALLENGE"}, {"/temporary", "", "", "UPSTREAM_HTTP_ERROR"},
		{"/html", "", "[", "CONTENT_MISMATCH"}, {"/html", "", "aside", "CONTENT_MISMATCH"}, {"/html", "", "main", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			observed := map[string]int{}
			hooks := localHooks(site.URL)
			hooks.Observe = func(event string, status int, raw string) { observed[event]++ }
			req := model.Request{URL: site.URL + tc.path, ResponseType: tc.mode, ExpectedSelector: tc.selector, TimeoutMs: 3000}
			result, err := s.Crawl(t.Context(), req, hooks)
			if tc.code != "" {
				e := requireCode(t, err, tc.code)
				if tc.path == "/partial-image" && (e.Status != 422 || e.UpstreamStatus != 206 || e.Retryable ||
					e.RetryAfterMs == nil || *e.RetryAfterMs != 2000 || len(result.Content) != 0) {
					t.Fatalf("partial image lost its terminal status or delay: %#v", e)
				}
				if tc.path == "/temporary" && (!e.Retryable || e.UpstreamStatus != 503 || observed["httpErrors"] != 1) {
					t.Fatalf("temporary status lost: %#v %#v", e, observed)
				}
				return
			}
			if err != nil || result.Status != 200 {
				t.Fatalf("%#v, %#v", result, err)
			}
			for _, event := range []string{"requested", "responses", "main", "pageErrors"} {
				if observed[event] != 1 {
					t.Errorf("missing event %s in %v", event, observed)
				}
			}
		})
	}
}
