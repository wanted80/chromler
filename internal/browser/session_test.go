package browser

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func fixtureConfig(t *testing.T) (config.Browser, model.Country) {
	t.Helper()
	bin, err := exec.LookPath("chromium")
	if err != nil {
		t.Fatal("the browser test image must include Chromium")
	}
	country, ok := config.BrowserCountry("nl")
	if !ok {
		t.Fatal("missing country")
	}
	cfg, err := config.Parse([]byte(`{"version":1,"chromler":{},"vpns":{"browser":{"provider":"airvpn","countries":["nl"]},"http":{"provider":"airvpn","countries":["se"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	b := cfg.Chromler.Browser
	b.ExecutablePath = bin
	b.NetworkIdleTimeMs = 80
	b.NetworkIdleTimeoutMs = 600
	return b, country
}

func fixtureSession(t *testing.T) *Session {
	t.Helper()
	cfg, country := fixtureConfig(t)
	start, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, err := New(start, cfg, country)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func localHooks(site string) model.Hooks {
	allowed := func(raw string) bool { return model.CanonicalOrigin(raw) == site }
	return model.Hooks{
		Navigation: func(raw string) error {
			if !allowed(raw) {
				return &model.Error{Code: "TARGET_NOT_ALLOWED", Status: 400, Message: "unexpected target"}
			}
			return nil
		},
		Resource:   allowed,
		OnError:    func(string, *model.Error) error { return nil },
		RetryAfter: func(string, string, int64, bool) error { return nil },
	}
}

func compressed(value []byte) []byte {
	var b bytes.Buffer
	writer := gzip.NewWriter(&b)
	writer.Write(value)
	writer.Close()
	return b.Bytes()
}

func requireCode(t *testing.T, err error, want string) *model.Error {
	t.Helper()
	var e *model.Error
	if !errors.As(err, &e) || e.Code != want {
		t.Fatalf("wanted %s, got %#v", want, err)
	}
	return e
}

func TestBrowserDocuments(t *testing.T) {
	s := fixtureSession(t)
	var requests atomic.Int32
	const raw = " { \"big\": 1234567890123456789, \"same\": 1.0 } \n"
	const svg = `<svg xmlns="http://www.w3.org/2000/svg"><script>fetch("/unexpected")</script></svg>`
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/page", "/chunk":
			w.Header().Set("Content-Type", "text/html")
			if r.URL.Path == "/chunk" {
				w.(http.Flusher).Flush()
			}
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main></main><script>document.querySelector("main").textContent=navigator.language+" "+Intl.DateTimeFormat().resolvedOptions().timeZone</script>`)
		case "/image":
			w.Header().Set("Content-Type", "image/svg+xml")
			fmt.Fprint(w, svg)
		case "/plain":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, raw)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			data := compressed([]byte(raw))
			if r.URL.Path == "/broken" {
				data = data[:len(data)-8]
			}
			if r.URL.Path == "/stream" {
				w.(http.Flusher).Flush()
			}
			w.Write(data)
		}
	}))
	defer site.Close()
	for i, path := range []string{"/page", "/chunk", "/image", "/plain", "/gzip", "/stream", "/broken", "/page"} {
		t.Run(path, func(t *testing.T) {
			req := model.Request{URL: site.URL + path, TimeoutMs: 5000}
			if path == "/page" || path == "/chunk" {
				req.ExpectedSelector = "main"
			} else if path != "/image" {
				req.ResponseType = "json"
			}
			result, err := s.Crawl(t.Context(), req, localHooks(site.URL))
			if path == "/broken" {
				requireCode(t, err, "CONTENT_MISMATCH")
				return
			}
			if err != nil {
				t.Fatalf("%#v", err)
			}
			if result.Status != 200 || result.FinalURL != req.URL {
				t.Fatalf("bad response %#v", result)
			}
			switch path {
			case "/page", "/chunk":
				if !strings.Contains(string(result.Content), "<main>nl-NL Europe/Amsterdam</main>") {
					t.Errorf("HTML: %s", result.Content)
				}
			case "/image":
				if string(result.Content) != svg {
					t.Error("changed image")
				}
			default:
				if string(result.Content) != raw {
					t.Error("changed JSON")
				}
			}
			if requests.Load() != int32(i+1) {
				t.Fatalf("unexpected request count %d", requests.Load())
			}
		})
	}
}
