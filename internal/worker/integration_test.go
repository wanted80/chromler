package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

// Only the test adapter can translate a permitted logical HTTPS origin to loopback.
// Chromium and the coordinator both exercise their normal request/response checks.
type loopbackSession struct {
	session
	site string
}

func (s loopbackSession) Crawl(ctx context.Context, r model.Request, h model.Hooks) (model.Result, error) {
	target := model.CanonicalOrigin(r.URL)
	logical := func(raw string) string {
		if model.CanonicalOrigin(raw) == s.site {
			return target + strings.TrimPrefix(raw, s.site)
		}
		return raw
	}
	mapped := h
	mapped.Navigation = func(raw string) error { return h.Navigation(logical(raw)) }
	mapped.Resource = func(raw string) bool { return model.CanonicalOrigin(raw) == s.site && h.Resource(logical(raw)) }
	mapped.OnError = func(raw string, e *model.Error) error { return h.OnError(logical(raw), e) }
	mapped.RetryAfter = func(src, dest string, d int64, main bool) error {
		return h.RetryAfter(logical(src), logical(dest), d, main)
	}
	r.URL = s.site + strings.TrimPrefix(r.URL, target)
	r.AllowedOrigins = []string{s.site}
	result, err := s.session.Crawl(ctx, r, mapped)
	result.FinalURL = logical(result.FinalURL)
	var e *model.Error
	if errors.As(err, &e) {
		copy := *e
		copy.URL = logical(copy.URL)
		err = &copy
	}
	return result, err
}

func TestHTTPThroughChromium(t *testing.T) {
	const raw = " { \"id\": 9007199254740993, \"value\": 1.00 }\n"
	const svg = "<svg/>"
	const jpeg = "\xff\xd8\xffimage fixture\x00\xff\xd9"
	var hits, feeds atomic.Int32
	var fixed, chunked atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/items/é/A/B":
			out.Header().Set("Content-Type", "text/html")
			io.WriteString(out, r.RequestURI)
		case "/empty":
			out.Header().Set("Content-Type", "text/html")
			out.Header().Set("Content-Length", "0")
		case "/empty-503", "/chunked-503":
			out.Header().Set("Content-Type", "text/html")
			if r.URL.Path == "/empty-503" && fixed.Add(1) == 1 {
				out.Header().Set("Content-Length", "0")
				out.Header().Set("Retry-After", "1")
				out.WriteHeader(503)
				return
			}
			if r.URL.Path == "/chunked-503" && chunked.Add(1) == 1 {
				out.WriteHeader(503)
				out.(http.Flusher).Flush()
				return
			}
			io.WriteString(out, "ok")
		case "/page":
			hits.Add(1)
			out.Header().Set("Content-Type", "text/html")
			io.WriteString(out, `<!doctype html><main></main><script src="/render"></script>`)
		case "/render":
			out.Header().Set("Content-Type", "application/javascript")
			io.WriteString(out, `document.querySelector("main").textContent="rendered";`)
		case "/json":
			hits.Add(1)
			if feeds.Add(1) == 1 {
				http.Error(out, "temporarily unavailable", 522)
				return
			}
			out.Header().Set("Content-Type", "application/json")
			io.WriteString(out, raw)
		case "/logo.svg":
			hits.Add(1)
			out.Header().Set("Content-Type", "image/svg+xml")
			io.WriteString(out, svg)
		case "/logo.jpg":
			hits.Add(1)
			out.Header().Set("Content-Type", "image/jpeg")
			io.WriteString(out, jpeg)
		case "/incomplete.jpg":
			hits.Add(1)
			out.Header().Set("Content-Type", "image/jpeg")
			out.Header().Set("Content-Range", "bytes 0-5/80")
			out.WriteHeader(http.StatusPartialContent)
			io.WriteString(out, jpeg[:6])
		case "/mislabelled":
			hits.Add(1)
			out.Header().Set("Content-Type", "image/png")
			io.WriteString(out, "\ufeff<title>Access denied</title>")
		case "/redirect":
			hits.Add(1)
			out.Header().Set("Cf-Ray", "abcdef0123456789-AMS")
			http.Redirect(out, r, "http://127.0.0.1:1/forbidden", 302)
		case "/denied":
			hits.Add(1)
			out.Header().Set("Retry-After", "60")
			http.Error(out, "denied", 429)
		default:
			http.NotFound(out, r)
		}
	}))
	defer site.Close()
	f := &fixture{}
	w := sample(t, f)
	state := t.TempDir() + "/sites.json"
	policy, err := model.NewPolicy(state, 0, 2000, 3000)
	if err != nil {
		t.Fatal(err)
	}
	w.policy = policy
	w.cfg.CrawlDeadlineMs = 30000
	w.cfg.QueueTimeoutMs = 10000
	w.cfg.Browser.NetworkIdleTimeMs = 80
	w.cfg.Browser.NetworkIdleTimeoutMs = 600
	w.launch = func(ctx context.Context, b config.Browser, c model.Country) (session, error) {
		s, err := launchBrowser(ctx, b, c)
		if err != nil {
			return nil, err
		}
		return loopbackSession{s, site.URL}, nil
	}
	start(t, w)
	server := httptest.NewServer(w)
	defer server.Close()
	client := server.Client()
	client.Timeout = 35 * time.Second
	send := func(route, extra string, status int, want string) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/crawl", strings.NewReader(`{"url":"https://catalog.example/`+route+`","allowedOrigins":["https://catalog.example"],"timeoutMs":10000`+extra+`}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		// The client requests HTML, raw JSON and images with the same Accept header.
		req.Header.Set("Accept", "text/html, image/*")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status || !strings.Contains(string(body), want) {
			t.Fatalf("%s %d: %s %v", route, res.StatusCode, body, err)
		}
		if status == 200 && route != "page" && string(body) != want {
			t.Fatalf("%s changed the original bytes", route)
		}
		if route == "denied" && res.Header.Get("Retry-After") != "60" {
			t.Fatal(res.Header)
		}
		return body
	}
	send("items/é/A%2FB", "", 200, "<html><head></head><body>/items/%C3%A9/A%2FB</body></html>")
	send("empty", "", 200, "<html><head></head><body></body></html>")
	before := time.Now()
	send("empty-503", "", 200, "<html><head></head><body>ok</body></html>")
	if fixed.Load() != 2 || time.Since(before) < time.Second {
		t.Fatal("empty 503 lost its retry or server delay")
	}
	send("chunked-503", "", 200, "<html><head></head><body>ok</body></html>")
	if chunked.Load() != 2 {
		t.Fatal("completed chunked 503 lost its retry")
	}
	send("page", `,"expectedSelector":"main"`, 200, "<main>rendered</main>")
	send("json", `,"responseType":"json"`, 200, raw)
	last := w.status()["lastSuccessfulCrawl"].(object)
	failed := last["failedAttempts"].([]attempt)
	if feeds.Load() != 2 || len(failed) != 1 || failed[0].Status != 522 || last["waitingMs"] == nil || last["headersMs"] == nil {
		t.Fatalf("missing retry telemetry: %+v", last)
	}
	send("logo.svg", `,"extraBlockStatuses":[406]`, 200, svg)
	send("logo.jpg", `,"extraBlockStatuses":[]`, 200, jpeg)
	send("incomplete.jpg", "", 422, "CONTENT_MISMATCH")
	redirect := send("redirect", "", 400, "TARGET_NOT_ALLOWED")
	var denied struct {
		Error struct {
			model.Error
			Failed []attempt `json:"failedAttempts"`
		}
	}
	if err := json.Unmarshal(redirect, &denied); err != nil {
		t.Fatal(err)
	}
	e := denied.Error
	if e.UpstreamStatus != 302 || e.UpstreamStatusText != "Found" || e.CFRay != "abcdef0123456789-AMS" ||
		len(e.Failed) != 1 || e.Failed[0].Status != 302 || e.Failed[0].Ray != e.CFRay {
		t.Fatalf("lost response on blocked redirect: %s", redirect)
	}
	send("denied", "", 502, "SITE_RATE_LIMITED")
	if hits.Load() != 8 || f.rotations.Load() != 0 || w.policy.Wait(first) < 55000 || w.status()["browserStarts"] != 1 {
		t.Fatal(hits.Load(), w.status())
	}
	const third = "https://third.example"
	for origin, selector := range map[string]string{second: "", third: "main"} {
		result := w.submit(t.Context(), model.Request{URL: origin + "/mislabelled", AllowedOrigins: []string{origin}, TimeoutMs: 5000, ExpectedSelector: selector}, "")
		code(t, result.err, "SITE_CHALLENGE")
	}
	restored, err := model.NewPolicy(state, 0, 2000, 3000)
	if err != nil || restored.Wait(second) <= 0 || restored.Wait(third) <= 0 || restored.Wait(first) < 50000 || hits.Load() != 10 || f.rotations.Load() != 0 {
		t.Fatal("challenge did not preserve all cooldowns across reload", err)
	}
}

func TestPrivateSocketAndWorkerShutdown(t *testing.T) {
	dir := t.TempDir()
	socket := dir + "/test.sock"
	if err := os.WriteFile(socket, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := controlSocket(socket); err == nil {
		t.Fatal("replaced existing file")
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	old.Close()
	l, err := controlSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlSocket(socket); err == nil {
		t.Fatal("replaced live socket")
	}
	l.Close()

	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Chromler.StatePath = dir + "/state/sites"
	cfg.Chromler.BrowserUpdates.Automatic = false
	ctx, cancel := context.WithCancel(t.Context())
	exited := make(chan error, 1)
	go func() { exited <- serve(ctx, cfg, dir+"/browsers") }()
	defer func() {
		cancel()
		select {
		case err := <-exited:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("service did not stop")
		}
	}()
	path := cfg.Chromler.StatePath + ".sock"
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: time.Second}
	for until := time.Now().Add(4 * time.Second); ; {
		res, err := client.Post("http://worker/control", "application/json", strings.NewReader(`{"command":"status"}`))
		if err == nil {
			defer res.Body.Close()
			var reply object
			if json.NewDecoder(res.Body).Decode(&reply) != nil || reply["ready"] != false || res.StatusCode != 200 {
				t.Fatal(reply)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("unexpected socket permissions")
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFailClosedStartup(t *testing.T) {
	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".vpn-metadata", ".vpn-lookup", ".recovery"} {
		cfg.Chromler.StatePath = t.TempDir() + "/sites"
		if err = os.WriteFile(cfg.Chromler.StatePath+suffix, []byte("corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
		if err = Serve(t.Context(), cfg); err == nil {
			t.Fatalf("started with corrupt %s state", suffix)
		}
	}
}

func TestUnfinishedDiagnosticThroughChromium(t *testing.T) {
	visible, err := os.ReadFile("../diagnostic/testdata/sannysoft-visible.html")
	if err != nil {
		t.Fatal(err)
	}
	var requests, unexpected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { unexpected.Add(1) }))
	defer other.Close()
	site := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(out, r)
			return
		}
		requests.Add(1)
		out.Header().Set("Content-Type", "text/html")
		io.WriteString(out, `<!doctype html><link rel="icon" href="data:,">
   <script src="`+other.URL+`/private.js"></script>
   <script src="/unavailable.js"></script>
   <script>throw new Error("private diagnostic detail")</script>`)
		out.Write(visible)
	}))
	defer site.Close()
	f := &fixture{}
	w := sample(t, f)
	w.cfg.CrawlDeadlineMs = 15000
	w.cfg.Browser.OS = "native"
	w.cfg.Browser.NetworkIdleTimeMs = 50
	w.cfg.Browser.NetworkIdleTimeoutMs = 600
	w.debug.SannysoftTimeoutMs = 2000
	w.launch = func(ctx context.Context, b config.Browser, c model.Country) (session, error) {
		s, err := launchBrowser(ctx, b, c)
		if err != nil {
			return nil, err
		}
		return loopbackSession{s, site.URL}, nil
	}
	start(t, w)
	req := httptest.NewRequest("POST", "/control", strings.NewReader(`{"command":"sannysoft","authorizedOrigins":["https://bot.sannysoft.com"]}`))
	out := httptest.NewRecorder()
	w.operator(out, req)
	var reply struct {
		ActiveBrowser struct {
			BrowserProfile struct{ OS string }
			BrowserVersion string
		}
		Error, Phase, FailedPage, OverallResult string
		Events                                  model.ReportEvents
		UpstreamStatus, CompletedPages          int
		Partial                                 struct {
			OverallResult                          string
			Complete                               bool
			PassedCount, FailedCount, UnknownCount int
			MissingChecks                          []string
		}
	}
	if err := json.Unmarshal(out.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.ActiveBrowser.BrowserProfile.OS != "linux" || reply.ActiveBrowser.BrowserVersion == "" {
		t.Fatalf("missing native Chromium details: %+v", reply.ActiveBrowser)
	}
	if reply.Error != "DIAGNOSTIC_NOT_READY" || reply.Phase != "page-ready" || reply.FailedPage != "sannysoft" || reply.UpstreamStatus != 200 ||
		reply.OverallResult != "INCOMPLETE" || reply.CompletedPages != 0 || reply.Partial.Complete || reply.Partial.OverallResult != "INCOMPLETE" ||
		reply.Partial.PassedCount != 9 || reply.Partial.FailedCount != 2 || reply.Partial.UnknownCount != 0 || len(reply.Partial.MissingChecks) != 20 ||
		reply.Events.BlockedScripts != 1 || reply.Events.FailedScripts != 1 || reply.Events.PageErrors < 1 || strings.Contains(out.Body.String(), "private") || unexpected.Load() != 0 || requests.Load() != 1 || f.rotations.Load() != 0 {
		t.Fatal(out.Body.String(), requests.Load())
	}
}
