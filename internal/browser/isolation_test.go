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

func TestPerOriginContexts(t *testing.T) {
	s := fixtureSession(t)
	a, err := s.contextID(t.Context(), model.CanonicalOrigin("https://CATALOG.example:443/a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.contextID(t.Context(), model.CanonicalOrigin("https://catalog.example/b"))
	if err != nil || a != b {
		t.Fatalf("equivalent origins split a warm context: %q, %q, %v", a, b, err)
	}
	s.cfg.MaxContexts = 2
	cookie := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			value := "new"
			if _, err := r.Cookie("fixture"); err == nil {
				value = "reused"
			}
			http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "isolated"})
			fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><main>%s</main>`, value)
		}))
	}
	first, second, third := cookie(), cookie(), cookie()
	defer first.Close()
	defer second.Close()
	defer third.Close()
	for i, site := range []*httptest.Server{first, second, first, third, first} {
		expected := "new"
		if i == 2 {
			expected = "reused"
		}
		out, err := s.Crawl(t.Context(), model.Request{URL: site.URL + "/", TimeoutMs: 5000}, localHooks(site.URL))
		if err != nil || !strings.Contains(string(out.Content), "<main>"+expected+"</main>") {
			t.Fatalf("job %d: %s %#v", i, out.Content, err)
		}
	}
}

func TestWorkerResourceGuard(t *testing.T) {
	s := fixtureSession(t)
	var blocked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/script":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `fetch("/denied").then(()=>postMessage("unexpected"),()=>postMessage("blocked"))`)
		case "/denied":
			blocked.Add(1)
			fmt.Fprint(w, "unexpected")
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><link rel="icon" href="data:,"><main></main><script>const worker = new Worker('/script'); worker.onmessage = e => document.querySelector("main").textContent=e.data</script>`)
		}
	}))
	defer site.Close()
	hooks := localHooks(site.URL)
	hooks.Resource = func(raw string) bool { return raw == site.URL+"/script" }
	hooks.ReadyExpression = `!!document.querySelector("main")?.textContent`
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := s.Crawl(ctx, model.Request{URL: site.URL + "/", TimeoutMs: 3000}, hooks)
	if err != nil || blocked.Load() != 0 || !strings.Contains(string(result.Content), "<main>blocked</main>") {
		t.Fatalf("worker guard: %s %#v requests %d", result.Content, err, blocked.Load())
	}
}
