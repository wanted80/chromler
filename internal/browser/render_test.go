package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

func TestCompatibilityRejections(t *testing.T) {
	s := fixtureSession(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/missing":
			fmt.Fprint(w, "<p>no result</p>")
		case "/corrupt":
			fmt.Fprint(w, `<main id="result">{</main>`)
		case "/refused":
			w.Header().Set("CF-Mitigated", "challenge")
			fmt.Fprint(w, `<main id="result">{}</main>`)
		case "/empty":
			fmt.Fprint(w, `<main id="result">{}</main>`)
		case "/broken-webgl", "/canvas", "/broken-canvas":
			page := httptest.NewRecorder()
			probe(page, r)
			html := page.Body.String()
			if r.URL.Path == "/broken-webgl" {
				html = strings.Replace(html, `drawPixel("webgl")`, "false", 1)
			} else {
				html = strings.Replace(html, "const gl=canvasContext(api)", "const gl=null", 1)
				if r.URL.Path == "/broken-canvas" {
					html = strings.Replace(html, "#ff0000", "#000000", 1)
				}
			}
			fmt.Fprint(w, html)
		}
	}))
	defer site.Close()
	policy := probePolicy(site.URL)
	if policy.Navigation(site.URL+"/outside") == nil || policy.Resource(site.URL) || policy.OnError("", nil) == nil || policy.RetryAfter("", "", 1, true) == nil {
		t.Fatal("compatibility check accepted a request outside the fixture")
	}
	for _, path := range []string{"/missing", "/corrupt", "/refused", "/empty", "/broken-webgl", "/broken-canvas"} {
		check, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, err := s.checkCompatibility(check, site.URL+path)
		cancel()
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected a prompt rejection for %s, got %v", path, err)
		}
		switch path {
		case "/refused":
			requireCode(t, err, "SITE_CHALLENGE")
		case "/empty":
			requireCode(t, err, "BROWSER_INCOMPATIBLE")
		case "/broken-webgl":
			requireCode(t, err, "BROWSER_WEBGL_FAILED")
		case "/broken-canvas":
			if s.graphicsRequest == "auto" {
				requireCode(t, err, "BROWSER_CANVAS_FAILED")
			} else {
				requireCode(t, err, "BROWSER_WEBGL_FAILED")
			}
		}
	}
	if s.graphicsRequest == "auto" {
		if _, err := s.checkCompatibility(t.Context(), site.URL+"/canvas"); err != nil {
			t.Fatal("automatic rendering rejected working 2D canvas without WebGL", err)
		}
	}
	s.cfg.DocumentTimeoutMs = 0
	if _, err := s.checkCompatibility(t.Context(), site.URL); err == nil {
		t.Fatal("expired probe started")
	}
	if err := s.compareProbe(observation{}, iotest.ErrReader(io.ErrUnexpectedEOF)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if err := s.compareProbe(observation{}, strings.NewReader("<main></main>")); err == nil {
		t.Fatal("accepted missing result")
	}
	_, err := response{}.checkedDocument(iotest.ErrReader(io.ErrUnexpectedEOF))
	requireCode(t, err, "CONTENT_MISMATCH")
}

func TestSnapshotSelectors(t *testing.T) {
	doc, err := (response{}).checkedDocument(strings.NewReader(`<aside></aside><main class="ok" title=":first"><p>Item <em>(A+B)</em></p></main>
		<noscript><article>hidden</article></noscript>`))
	if err != nil {
		t.Fatal(err)
	}
	for _, sel := range []string{
		"main:is(.ok,.fallback)", "main:where(.ok)", "main:has(> p)", "main:first",
		"main > p", "main:has(p)", "main:not(:where(.wrong)):is(.ok)",
		`main:has(> p:contains("Item"))`, `main > p:contains('(A+B)')`, "main:contains(Item)",
		`p:contains("\49 tem")`, `p:contains("A\+B")`,
		`[title=":first"]`, "p:first-child", "p:where(:is(p, q))", "article, main:first",
	} {
		if why := selectorMismatch(doc, sel); why != "" {
			t.Errorf("%s: %s", sel, why)
		}
	}
	for _, sel := range []string{
		`main > p:contains("item")`, `main:contains("A.B")`, "main:has(> em)",
		"main:where(.fallback)", "main:is(article)", "main:first-child", "article:first",
	} {
		if why := selectorMismatch(doc, sel); !strings.Contains(why, "does not contain") {
			t.Errorf("%s should miss, got %q", sel, why)
		}
	}
	for _, sel := range []string{"[", "main:is(", "main:where(.ok))", "main:has(>)", `main:contains('broken)`} {
		if why := selectorMismatch(doc, sel); !strings.Contains(why, "invalid") {
			t.Errorf("%s should be invalid, got %q", sel, why)
		}
	}
}

func TestRelativeSelectors(t *testing.T) {
	doc, err := (response{}).checkedDocument(strings.NewReader(`<main><article><b class="x+y" title="a, b > c" data-note="/*literal*/">Hi</b></article>
		<!-- gap --><p>ok</p><footer class="end"></footer></main>`))
	if err != nil {
		t.Fatal(err)
	}
	original, err := doc.Html()
	if err != nil {
		t.Fatal(err)
	}
	for _, sel := range []string{
		"main:has(> article b)", "main:has(> article > b)", "article:has(+ p)", "main:has(> section, b)",
		"article:has(~ footer.end) b", "main:has(article + p)", "main:has(> article + p)",
		"article:has(+ p, ~ aside):has(> b)", "p:not(:has(+ article))",
		"main:has(> article, > aside)", "article:has(~ *)", "main:has(article:has(> b))",
		"main:has(/* note */ > article)", "main:has(> /* note */ article)", "main:has(article /* , ) */ b)",
		`main:has(> article > b[data-note="/*literal*/"])`,
		`main:has(> article .x\+y)`, "main:has(> article + p:nth-child(2n + 0))",
		`main:has(> :is(article, aside) > b[title="a, b > c"]:contains("Hi"))`,
	} {
		if why := selectorMismatch(doc, sel); why != "" {
			t.Errorf("%s: %s", sel, why)
		}
	}
	for _, sel := range []string{
		"main:has(> b)", "main:has(> section, > b)", "article:has(+ footer)",
		"footer:has(~ article)", "article:has(main b)", "article:not(:has(+ p))",
		"main:has(> article + footer)", "p:has(+ footer b)",
	} {
		if why := selectorMismatch(doc, sel); !strings.Contains(why, "does not contain") {
			t.Errorf("%s should miss, got %q", sel, why)
		}
	}
	for _, sel := range []string{
		"main:has(+)", "main:has(> article,)", "main:has(, b)", "main:has(> > p)",
		"main:has(> article", "main:has([data-broken)", "main:has(> article)[",
	} {
		if why := selectorMismatch(doc, sel); !strings.Contains(why, "invalid") {
			t.Errorf("%s should be invalid, got %q", sel, why)
		}
	}
	if after, err := doc.Html(); err != nil || after != original {
		t.Errorf("relative selectors modified the snapshot: %s, %v", after, err)
	}
}

func TestValidateFinalSnapshot(t *testing.T) {
	s := fixtureSession(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><title>Results</title><main id="first">Original</main>`)
	}))
	defer site.Close()
	for _, tc := range []struct{ name, selector, ready, code, want string }{
		{"unchanged", "#first", "true", "", "Original"},
		{"missing", "#late", "true", "CONTENT_MISMATCH", ""},
		{"invalid", "[", "true", "CONTENT_MISMATCH", ""},
		{"appeared", "#late", `(document.querySelector("main").id="late",true)`, "", `id="late"`},
		{"disappeared", "#first", `(document.querySelector("main").remove(),true)`, "CONTENT_MISMATCH", ""},
		{"changed", "#first", `(document.querySelector("main").textContent="Updated",true)`, "", "Updated"},
		{"relative", "main:has(> article b):has(> article + p)", `(document.querySelector("main").innerHTML="<article><b>Hi</b></article><p>ok</p>",true)`, "", "<p>ok</p>"},
		{"challenge", "#first", `(document.querySelector("main").id="challenge-form",true)`, "SITE_CHALLENGE", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks := localHooks(site.URL)
			hooks.ReadyExpression = tc.ready
			req := model.Request{URL: site.URL + "/", TimeoutMs: 5000, ExpectedSelector: tc.selector}
			result, err := s.Crawl(t.Context(), req, hooks)
			if tc.code != "" {
				requireCode(t, err, tc.code)
			} else if err != nil || !strings.Contains(string(result.Content), tc.want) {
				t.Fatalf("unexpected final content %q, err=%v", result.Content, err)
			}
		})
	}
}

func TestCaptureSnapshotFailures(t *testing.T) {
	s := fixtureSession(t)
	// The real renderer supplies the DOM. Vary only the Page.getFrameTree
	// replies to exercise races on each side of the serialization boundary.
	for _, name := range []string{"before", "after", "closed", "changed", "unknown", "expired", "network", "loading", "partial", "denied"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(s.ctx)
			defer cancel()
			calls := 0
			conn := commandSession{reply: func(method string, out any) error {
				if method != "Page.getFrameTree" {
					return fmt.Errorf("unexpected method %s", method)
				}
				calls++
				if name == "before" && calls == 1 || name == "after" && calls == 2 {
					return io.EOF
				}
				if name == "closed" {
					cancel()
				}
				id := "first"
				if name == "changed" && calls > 1 {
					id = "next"
				}
				frameReply(out, id)
				return nil
			}}
			hooks := model.Hooks{Phase: func(phase string) {
				if phase == "validation" && name == "expired" || phase == "dom-ready" && name == "loading" || phase == "network-idle" && name == "network" {
					cancel()
				}
			}}
			c := newCapture(s, ctx, conn, model.Request{}, hooks)
			c.loaded = name != "loading"
			c.lastActivity = time.Now()
			c.main = readResponse("about:blank", 200, "OK", nil, time.Now())
			if name != "unknown" {
				c.docs[cdp.LoaderID("first")] = c.main
			}
			if name == "denied" {
				c.docs["first"] = readResponse("about:blank", 503, "Service unavailable", nil, time.Now())
				// The final committed response may differ from the initial document.
				c.hooks.ReadyExpression = `(document.title="Access Denied", true)`
			}
			if name == "partial" {
				c.hooks.Diagnostic = true
				c.hooks.ReadyExpression = "false"
				c.req.TimeoutMs = 1000
				c.started = time.Now().Add(-2 * time.Second)
			}
			result, err := c.render()
			if err == nil {
				t.Fatal("accepted a partial or incorrect snapshot")
			}
			switch name {
			case "expired", "network", "loading", "closed":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation: %v", err)
				}
			case "before", "after":
				if !errors.Is(err, io.EOF) {
					t.Fatalf("lost transport error: %v", err)
				}
			case "changed":
				if !strings.Contains(err.Error(), "changed") {
					t.Fatal(err)
				}
			case "unknown":
				if !strings.Contains(err.Error(), "missing response") {
					t.Fatal(err)
				}
			case "partial":
				e := requireCode(t, err, "DIAGNOSTIC_NOT_READY")
				if len(result.Content) == 0 || e.Phase != "page-ready" || e.UpstreamStatus != 200 {
					t.Fatal("missing validated partial result")
				}
			case "denied":
				requireCode(t, err, "SITE_CHALLENGE")
			}
		})
	}
}

func TestOriginalResponseRequired(t *testing.T) {
	s := fixtureSession(t)
	hooks := model.Hooks{Phase: func(string) {}}
	ctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)
	target := commandSession{reply: func(method string, out any) error {
		switch method {
		case "Page.getFrameTree":
			frameReply(out, "first")
		case "Fetch.enable", "Page.navigate":
		default:
			return fmt.Errorf("unexpected method %s", method)
		}
		return nil
	}}
	c := newCapture(s, ctx, target, model.Request{URL: "about:blank", ResponseType: "json", TimeoutMs: 1000}, hooks)
	// A ready DOM without the original JSON bytes is never a successful download.
	c.ready = true
	_, err := c.run(cancel)
	requireCode(t, err, "CONTENT_MISMATCH")
	c.direct = &model.Result{ContentType: "image/png"}
	if ready, err := c.readyForReport(); err != nil || !ready {
		t.Fatal(err)
	}
}

func TestInterruptedTransferCleanup(t *testing.T) {
	s := fixtureSession(t)
	id, err := s.contextID(t.Context(), "http://127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	tab, closeTab := chromedp.NewContext(s.ctx, chromedp.WithExistingBrowserContext(id))
	defer closeTab()
	if err := chromedp.Do(tab); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(tab)
	defer cancel(nil)
	target := commandSession{reply: func(method string, out any) error {
		if method == "Page.getFrameTree" {
			frameReply(out, "first")
			return nil
		}
		return io.EOF
	}}
	c := newCapture(s, ctx, target, model.Request{}, model.Hooks{Phase: func(string) {}})
	c.transfer = &download{guid: "pending", directory: t.TempDir()}
	_, err = c.run(cancel)
	requireCode(t, err, "CRAWL_FAILED")
	if c.transfer != nil {
		t.Fatal("missing transfer cleanup on CDP failure")
	}
}
