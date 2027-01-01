package worker

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func benchmarkWorker(b testing.TB) *worker {
	b.Helper()
	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		b.Fatal(err)
	}
	policy, err := model.NewPolicy("", 0, 60000, 60000)
	if err != nil {
		b.Fatal(err)
	}
	f := &fixture{call: success}
	w := newWorker(cfg, policy, f)
	w.recovery = mockRecovery{f}
	return w
}
func BenchmarkRequest(b *testing.B) {
	w := benchmarkWorker(b)
	body := []byte(`{"url":"https://catalog.example/product","allowedOrigins":["https://catalog.example","https://other.example"],"timeoutMs":30000,"expectedSelector":"main","extraBlockStatuses":[406]}`)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := w.parse(body); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkConfiguration(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := config.Parse(chromler.Example); err != nil {
			b.Fatal(err)
		}
	}
}
func BenchmarkBlockedQueue(b *testing.B) {
	w := benchmarkWorker(b)
	w.readiness = ""
	now := time.Now()
	for i := range w.cfg.MaxQueue {
		origin := fmt.Sprintf("https://site%d.example", i)
		if err := w.policy.Cooldown([]string{origin}, 3600000, "server-cooldown"); err != nil {
			b.Fatal(err)
		}
		w.queue = append(w.queue, &job{ctx: b.Context(), origins: []string{origin}, accounted: now, remaining: time.Hour})
	}
	b.ReportAllocs()
	for b.Loop() {
		if w.next(time.Now()) != nil {
			b.Fatal("cooldown lost")
		}
	}
}

// Docker cgroup v2 reports the whole isolated test container, including Chromium.
// Anonymous memory excludes the filesystem cache. Omit measurements if unavailable.
func metric(file, key string) float64 {
	data, _ := os.ReadFile(file)
	for line := range strings.SplitSeq(string(data), "\n") {
		if len(line) > len(key) && strings.HasPrefix(line, key) && (line[len(key)] == ' ' || line[len(key)] == '\t') {
			n, _ := strconv.ParseFloat(strings.Fields(line)[1], 64)
			return n
		}
	}
	return 0
}

//go:embed testdata/webgl.html
var webglPage string

type graphicsMode struct {
	name               string
	headless, software bool
}

var graphicsModes = []graphicsMode{
	{"HeadlessDefault", true, false},
	{"HeadlessSwiftShader", true, true},
	{"HeadedSwiftShader", false, true},
}

func renderJobs(b testing.TB, html string, mode graphicsMode) func() {
	b.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Content-Type", "text/html")
		out.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(out, html)
	}))
	b.Cleanup(site.Close)
	w := benchmarkWorker(b)
	w.cfg.Browser.Headless = mode.headless
	w.cfg.Browser.SoftwareRendering = mode.software
	w.cfg.MaxNavigationAttempts = 1
	w.cfg.Browser.NetworkIdleTimeMs = 50
	w.cfg.Browser.NetworkIdleTimeoutMs = 600
	w.launch = func(ctx context.Context, c config.Browser, country model.Country) (session, error) {
		s, err := browser.New(ctx, c, country)
		if err != nil {
			return nil, err
		}
		return loopbackSession{s, site.URL}, nil
	}
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	b.Cleanup(func() { cancel(); <-done })
	request := jobFor(first)
	request.ExpectedSelector = "main"
	request.TimeoutMs = 5000
	return func() {
		b.Helper()
		result := w.submit(ctx, request, "")
		if result.err != nil || !bytes.Contains(result.Content, []byte("<main>rendered</main>")) {
			b.Fatal("render failed", result.err)
		}
	}
}

func TestWebGLStability(t *testing.T) {
	for _, mode := range graphicsModes {
		t.Run(mode.name, func(t *testing.T) {
			run := renderJobs(t, webglPage, mode)
			for range 5 {
				run()
			}
		})
	}
}

func BenchmarkChromium(b *testing.B) {
	const html = `<main></main><script>document.querySelector("main").textContent="rendered"</script>`
	benchmarkRendering(b, renderJobs(b, html, graphicsModes[0]))
}

// Exercise the queue, browser and HTML selector on a table large enough
// for parsing and serialization to contribute materially to crawl cost.
func BenchmarkTable(b *testing.B) {
	const row = `<tr><td class="code">12345</td><td>Example</td><td>01:02.30</td><td>14.2</td></tr>`
	page := `<!doctype html><title>Results</title><h1>Results</h1><table>` +
		strings.Repeat(row, 2048) + `</table><main></main><script>
		if(document.querySelectorAll("td.code").length===2048)document.querySelector("main").textContent="rendered"
		</script>`
	benchmarkRendering(b, renderJobs(b, page, graphicsModes[0]))
}

func BenchmarkHealth(b *testing.B) {
	w := benchmarkWorker(b)
	w.readiness = ""
	w.exit = model.Exit{IP: "192.0.2.1"}
	w.browser = &fixture{}
	w.sessionExit = w.exit
	for i := range 100 {
		if err := w.policy.Cooldown([]string{fmt.Sprintf("https://site%d.example", i)}, 3600000, "fixture"); err != nil {
			b.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:3000/healthz", nil)
	out := httptest.NewRecorder()
	w.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		b.Fatal(out.Code)
	}
	sink := benchmarkOutput{}
	b.ReportAllocs()
	for b.Loop() {
		w.ServeHTTP(sink, req)
	}
}

func BenchmarkDiagnosticsResponse(b *testing.B) {
	for _, n := range []int{0, 100} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			w := benchmarkWorker(b)
			w.debug.Enabled = true
			w.debug.DemandRetentionMs = 60000
			w.diag.begin("https://catalog.example")
			for i := range n {
				if err := w.policy.Cooldown([]string{fmt.Sprintf("https://site%d.example", i)}, 3600000, "fixture"); err != nil {
					b.Fatal(err)
				}
			}
			req := httptest.NewRequest(http.MethodGet, "http://localhost:3000/debug/snapshot", nil)
			out := httptest.NewRecorder()
			w.ServeHTTP(out, req)
			if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), `"queue"`) {
				b.Fatal("missing diagnostic snapshot")
			}
			sink := benchmarkOutput{}
			b.ReportAllocs()
			for b.Loop() {
				w.ServeHTTP(sink, req)
			}
			w.diag.timer.Stop()
		})
	}
}

func BenchmarkWebGL(b *testing.B) {
	for _, mode := range graphicsModes {
		b.Run(mode.name, func(b *testing.B) {
			benchmarkRendering(b, renderJobs(b, webglPage, mode))
		})
	}
}

func benchmarkRendering(b *testing.B, run func()) {
	run() // Browser launch, policy initialization and one render before timing.
	b.ReportAllocs()
	var timings []time.Duration
	warm := metric("/sys/fs/cgroup/memory.stat", "anon")
	before := metric("/sys/fs/cgroup/cpu.stat", "usage_usec")
	for b.Loop() {
		start := time.Now()
		run()
		timings = append(timings, time.Since(start))
	}
	if after := metric("/sys/fs/cgroup/cpu.stat", "usage_usec"); after > before && before > 0 {
		b.ReportMetric((after-before)/1000/float64(b.N), "container-CPU-ms/op")
	}
	if mem := metric("/sys/fs/cgroup/memory.stat", "anon"); mem > 0 {
		b.ReportMetric(mem/(1<<20), "container-anon-MiB")
		if warm > 0 {
			b.ReportMetric((mem-warm)/(1<<20), "anon-change-MiB")
		}
	}
	if data, err := os.ReadFile("/sys/fs/cgroup/memory.peak"); err == nil {
		if peak, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64); err == nil {
			b.ReportMetric(peak/(1<<20), "cgroup-peak-MiB")
		}
	}
	slices.Sort(timings)
	b.ReportMetric(float64(timings[(len(timings)*95-1)/100])/1e6, "p95-ms/op")
	if rss := metric("/proc/self/status", "VmRSS:"); rss > 0 {
		b.ReportMetric(rss/1024, "go-test-RSS-MiB")
	}
}

type benchmarkOutput http.Header

func (out benchmarkOutput) Header() http.Header     { return http.Header(out) }
func (benchmarkOutput) WriteHeader(int)             {}
func (benchmarkOutput) Write(p []byte) (int, error) { return io.Discard.Write(p) }

func BenchmarkImageEnvelope(b *testing.B) {
	out := benchmarkOutput{}
	req := jobFor(first)
	result := outcome{Result: model.Result{Content: make([]byte, 1<<20), ContentType: "image/png", Status: 200, FinalURL: req.URL}}
	b.ReportAllocs()
	b.SetBytes(int64(len(result.Content)))
	for b.Loop() {
		sendContent(out, "application/json", req, result)
	}
}
