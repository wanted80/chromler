package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestContainerCommands(t *testing.T) {
	if !exists("/app/config.jsonc") && Container([]string{"dashboard-data"}) == nil {
		t.Fatal("dashboard accepted missing configuration")
	}
	out, err := streams(t, "", func() error { return Container([]string{"--browser-version"}) })
	if exists("/usr/bin/chromium") {
		check(t, err)
		if !strings.Contains(out, "(Chromium ") {
			t.Fatal("missing installed browser version")
		}
	} else if err == nil {
		t.Fatal("invented a version without a browser")
	}
	oversized := strings.Repeat("x", 17<<10)
	if _, err := streams(t, oversized, func() error { return Container([]string{"submit", "raw"}) }); err == nil || err.Error() != "message exceeded the size limit" {
		t.Fatalf("oversized stdin returned %v", err)
	}
	if err := Container([]string{"https://catalog.example/", "--expect-selector=" + oversized}); ExitCode(err) != 2 || err.Error() != "The request exceeds 16 KiB." {
		t.Fatalf("oversized crawl arguments returned %v", err)
	}
	for _, args := range [][]string{nil, {"-h"}, {"--version"}, {"-v"}} {
		out, err := streams(t, "", func() error { return Container(args) })
		check(t, err)
		if out == "" || strings.Contains(out, "\033") {
			t.Fatalf("bad output for %v", args)
		}
	}
	for _, args := range [][]string{{"submit"}, {"submit", "unknown"}, {"unknown"}, {"--timeout=1"}} {
		if err := Container(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, body := range []string{"{}", strings.Repeat("x", 257<<10)} {
		out, err := streams(t, body, func() error { return Container([]string{"inspect-config"}) })
		if err == nil || out != "" {
			t.Fatal("invalid configuration accepted by target image")
		}
	}
	const source = `{
		"version":1, "chromler":{}, "setup":{"serviceWaitTimeoutMs":1500},
		"vpns":{
			"browser":{"enabled":false,"provider":"airvpn","countries":["Netherlands"]},
			"http":{"enabled":true,"provider":"airvpn","countries":["Sweden"]}
		}
	}`
	out, err = streams(t, source, func() error { return Container([]string{"inspect-config"}) })
	check(t, err)
	if strings.TrimSpace(out) != `{"browser":false,"http":true,"wait":2}` {
		t.Fatal("wrong setup defaults or precision")
	}
}

func TestBrowserVersionProfiles(t *testing.T) {
	paths := imagePaths{chromium: filepath.Join(t.TempDir(), "chromium")}
	check(t, os.WriteFile(paths.chromium, []byte("#!/bin/sh\necho 'Chromium 156.0.8078.159'\n"), 0700))
	version := func(args ...string) (string, error) {
		return streams(t, "", func() error { return paths.execute(args) })
	}
	t.Setenv("CHROMLER_FINGERPRINT_PROFILE", "missing-profile")
	if out, err := version("--browser-version"); out != "" || err == nil {
		t.Error("did not validate the environment default")
	}
	for _, args := range [][]string{
		{"--browser-version", "--fingerprint-profile=windows11-nl-1920"},
		{"--fingerprint-profile=macos-au-1512", "--browser-version"},
		{"--browser-version", "--fingerprint-profile=native"},
		{"--browser-version", "--fingerprint-profile=random"},
		{"--browser-version", "--fingerprint-profile=missing", "--fingerprint-profile= windows-us-east-1920 "},
	} {
		out, err := version(args...)
		check(t, err)
		if out != chromler.Version+" (Chromium 156.0.8078.159)\n" {
			t.Errorf("unexpected version for %v: %q", args, out)
		}
	}
	for _, id := range []string{"missing-profile", "", "windows-be", "secret\nvalue"} {
		out, err := version("--browser-version", "--fingerprint-profile="+id)
		if out != "" || err == nil || !strings.Contains(err.Error(), "Unknown fingerprint profile id") || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid profile did not produce a safe error: %q, %v", out, err)
		}
	}
	if out, err := version("--browser-version", "--fingerprint-profil=native"); out != "" || err == nil {
		t.Error("accepted a misspelled version option")
	}
	if _, err := containerRequest([]string{"https://catalog.example/", "--fingerprint-profile=native"}); err == nil {
		t.Error("allowed a per-request worker profile")
	}
	original := chromler.BrowserPresets
	t.Cleanup(func() { chromler.BrowserPresets = original })
	chromler.BrowserPresets = []byte("[")
	if out, err := version("--browser-version", "--fingerprint-profile=macos-nl-1440"); out != "" || err == nil || !strings.Contains(err.Error(), "catalog") {
		t.Error("accepted a damaged preset catalog")
	}
}

func TestContainerWorkerProtocol(t *testing.T) {
	// Only talk to this fixture, including for the image's fixed loopback port.
	listener, err := net.Listen("tcp4", "127.0.0.1:3000")
	if err != nil {
		t.Skip("fixture port in use")
	}
	var observations atomic.Int32
	var stallObservation atomic.Bool
	var down atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		switch r.URL.Path {
		case "/crawl":
			if r.Method != "POST" {
				t.Error("crawl did not POST")
			}
			if r.Header.Get("Accept") == "application/json" {
				_, _ = io.WriteString(w, `{"content":"ok"}`)
			} else {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "ok")
			}
		case "/status":
			_, _ = io.WriteString(w, `{"ready":true,"queued":4}`)
		case "/debug/snapshot":
			observations.Add(1)
			if stallObservation.Load() {
				<-r.Context().Done()
				return
			}
			_, _ = io.WriteString(w, `{"latest":{"phase":"finished"}}`)
		case "/healthz":
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		default:
			t.Error("unexpected route")
		}
	})
	server := http.Server{Handler: handler}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	defer func() { server.Close(); <-done }()
	t.Setenv("CHROMLER_API_PORT", "3000")
	t.Setenv("WORKER_HEALTH_REQUEST_TIMEOUT_MS", "invalid")
	check(t, Container([]string{"health"}))
	for _, item := range []struct {
		args []string
		want string
	}{
		{[]string{"submit", "raw"}, "ok"},
		{[]string{"submit", "json"}, `{"content":"ok"}`},
		{[]string{"https://catalog.example/"}, "ok\n"},
	} {
		out, err := streams(t, "{}", func() error { return Container(item.args) })
		check(t, err)
		if out != item.want {
			t.Fatalf("incorrect response for %v", item.args)
		}
	}
	f := newFixture(t)
	f.install()
	paths := imagePaths{config: f.path("config.jsonc"), chromium: f.path("absent"), browserStatus: t.TempDir(), httpStatus: t.TempDir()}
	for _, args := range [][]string{{"--browser-version"}, {"dashboard-data", "--unknown"}, {"operator", "unknown"}} {
		if err := paths.execute(args); err == nil {
			t.Fatalf("accepted invalid image command %v", args)
		}
	}
	check(t, os.WriteFile(filepath.Join(paths.httpStatus, "applied.json"), []byte(appliedFixture), 0600))
	for _, enabled := range []bool{false, true} {
		if enabled {
			f.ok("config", "set", "debug.enabled", "true")
			check(t, os.WriteFile(filepath.Join(paths.httpStatus, "disabled"), nil, 0600))
		}
		out, err := streams(t, "", func() error { return paths.execute([]string{"dashboard-data", "--observe"}) })
		check(t, err)
		var data snapshot
		check(t, json.Unmarshal([]byte(out), &data))
		if !data.Status.Ready || data.DebugEnabled != enabled || data.Status.Queued != 4 || enabled != (data.Observations != nil) {
			t.Error("wrong dashboard snapshot")
		}
		if data.HTTPEnabled == enabled || data.HTTPProvider != "airvpn" {
			t.Error("applied HTTP status did not take precedence over the existing bind mount")
		}
	}
	if observations.Load() != 1 {
		t.Error("diagnostics activated while disabled")
	}
	stallObservation.Store(true)
	f.ok("config", "set", "debug.httpTimeoutMs", "100")
	partial, err := streams(t, "", func() error { return paths.execute([]string{"dashboard-data", "--observe"}) })
	check(t, err)
	var data snapshot
	check(t, json.Unmarshal([]byte(partial), &data))
	if observations.Load() != 2 || !data.Status.Ready || data.Status.Queued != 4 || data.Observations == nil || !data.Observations.Unavailable {
		t.Fatal("a diagnostic timeout lost the worker status")
	}
	down.Store(true)
	if Container([]string{"health"}) == nil {
		t.Error("unhealthy worker passed healthcheck")
	}
	out, err := streams(t, "", func() error { return paths.execute([]string{"dashboard-data", "--observe"}) })
	check(t, err)
	if !strings.Contains(out, "readinessError") || !strings.Contains(out, "unavailable") {
		t.Error("worker outage hidden")
	}
	broken, err := os.Open(os.DevNull)
	check(t, err)
	defer broken.Close()
	if err := submit([]byte("{}"), false, true, io.Discard, broken); err == nil || errors.Is(err, ErrReported) {
		t.Fatal("diagnostic write failure was hidden")
	}
	check(t, server.Close())
	if err := submit([]byte("{}"), false, false, io.Discard, io.Discard); err == nil {
		t.Fatal("lost worker accepted a crawl")
	}
	if _, err := readEndpoint("/healthz", 1024, 500); err == nil {
		t.Fatal("missing worker marked healthy")
	}
	t.Setenv("CHROMLER_API_PORT", "bad-port")
	if Container([]string{"https://catalog.example/"}) == nil {
		t.Error("invalid worker port accepted")
	}
}

func TestInvalidMessages(t *testing.T) {
	if _, err := requestBody(object{"bad": make(chan bool)}); err == nil {
		t.Fatal("encoded an unsupported request")
	}
	if _, _, err := call("3000/\n", "", nil, false, 1024, 0); err == nil {
		t.Fatal("accepted a malformed HTTP route")
	}
}

func TestCrawlBodyUsesCompactJSONLimit(t *testing.T) {
	const origin = "https://example.com"
	url := origin + "/?" + strings.Repeat("a=1&", 1960)
	want := `{"allowedOrigins":["https://example.com"],"url":"` + url + `"}`
	f := newFixture(t)
	f.install()
	f.ok("crawl", url, "--allow-origin", origin)
	body, err := containerRequest([]string{url})
	check(t, err)
	if len(want) != 7912 || f.read("crawl-body") != want || string(body) != want {
		t.Fatal("host and container should send the compact request without HTML escapes")
	}
	// Quotes still need JSON escaping and both bytes count towards the cap.
	value := strings.Repeat(`"`, (16<<10-len(`{"x":""}`))/2)
	b, err := requestBody(object{"x": value})
	if err != nil || len(b) != 16<<10 {
		t.Fatalf("exact limit rejected: %d bytes, %v", len(b), err)
	}
	if _, err := requestBody(object{"x": value + "&"}); ExitCode(err) != 2 {
		t.Fatal("accepted oversized encoded body")
	}
}

const appliedFixture = `{"provider":"airvpn","version":2,"identity":"0000000000000000000000000000000000000000000000000000000000000000","countries":["Sweden"]}`

func TestAppliedProvider(t *testing.T) {
	dir := t.TempDir()
	for data, want := range map[string]string{
		appliedFixture: "airvpn",
		strings.Replace(appliedFixture, "Sweden", " ", 1): "pending",
		strings.Replace(appliedFixture, "000", "bad!", 1): "pending",
		`{"provider":"airvpn","version":2}`:               "pending",
		`{"provider":"unknown","version":2}`:              "pending",
		`{"provider":"airvpn","version":1}`:               "pending",
		`{}`:                                              "pending",
	} {
		check(t, os.WriteFile(filepath.Join(dir, "applied.json"), []byte(data), 0600))
		if appliedProvider(dir) != want {
			t.Error("unknown or stale provider used")
		}
	}
}

func TestContainerRequest(t *testing.T) {
	if data, err := containerRequest([]string{"https://catalog.example/items/é/A%2FB"}); err != nil || !strings.Contains(string(data), `"url":"https://catalog.example/items/%C3%A9/A%2FB"`) {
		t.Fatal("changed the requested path", string(data), err)
	}
	if data, err := containerRequest([]string{"https://catalog.example/", "--expect-selector=main"}); err != nil || !strings.Contains(string(data), `"expectedSelector":"main"`) {
		t.Fatal("selector lost")
	}
	for _, args := range [][]string{{"extra", "argument"}, {"--response-type=text"}} {
		if _, err := containerRequest(args); err == nil {
			t.Error("accepted invalid request")
		}
	}
	b, err := containerRequest([]string{"--timeout=2500", "https://CATALOG.example:443", "--allow-origin=https://catalog.example", "--allow-origin=https://other.example", "--extra-block-status=406", "--response-type=json"})
	check(t, err)
	var data model.Request
	check(t, json.Unmarshal(b, &data))
	if data.URL != "https://catalog.example/" || len(data.AllowedOrigins) != 2 || data.AllowedOrigins[0] != "https://catalog.example" || data.ResponseType != "json" || data.TimeoutMs != 2500 || len(data.ExtraBlockStatuses) != 1 || data.ExtraBlockStatuses[0] != 406 {
		t.Errorf("unexpected request %s", b)
	}
	for _, args := range [][]string{{"https://site.example", "--timeout=foo"}, {"https://site.example", "--proxy=socks://invalid"}, {"https://site.example", "--retries=100"}, {"--unknown"}, {"http://site.example"}, {"https://login:password@site.example"}} {
		if _, err := containerRequest(args); err == nil {
			t.Errorf("accepted invalid request")
		}
	}
}

func TestOperatorCommandErrorsAndControls(t *testing.T) {
	var cfg config.Config
	cfg.Chromler.HTTP.ControlTimeoutMs = 1000
	cfg.Chromler.StatePath = filepath.Join(t.TempDir(), "state")
	for _, args := range [][]string{
		nil, {"check-vpn", "--wait-ms=-100"}, {"status", "--unknown"},
		{"creepjs", "--authorized-origin=" + strings.Repeat("x", 17<<10)}, {"status"},
	} {
		if operator(cfg, args) == nil {
			t.Fatal("invalid command or missing socket was accepted")
		}
	}
	socket, err := net.Listen("unix", cfg.Chromler.StatePath+".sock")
	check(t, err)
	requests := make(chan object, 4)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data object
		if json.NewDecoder(r.Body).Decode(&data) != nil {
			t.Error("invalid control message")
		}
		requests <- data
		if data["command"] == "status" {
			_, _ = io.WriteString(w, "broken")
			return
		}
		_, _ = io.WriteString(w, `{"overallResult":"PASS","complete":true}`)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(socket) }()
	defer func() { server.Close(); <-done }()
	for _, name := range []string{"check-staged", "runtime-config"} {
		check(t, operator(cfg, []string{name}))
		if data := <-requests; data["command"] != name || len(data) != 1 {
			t.Fatal("unexpected preview options", data)
		}
	}
	check(t, operator(cfg, []string{"update", "--outside-window", "--download-only"}))
	if data := <-requests; data["outsideWindow"] != true || data["downloadOnly"] != true {
		t.Fatal("maintenance flags missing")
	}
	check(t, operator(cfg, []string{"sannysoft", "--authorized-origin=https://bot.sannysoft.com", "--authorized-origin=https://cdnjs.cloudflare.com", "--authorized-origin=https://cdn.jsdelivr.net"}))
	if data := <-requests; !slices.Equal(data["authorizedOrigins"].([]any), []any{"https://bot.sannysoft.com", "https://cdnjs.cloudflare.com", "https://cdn.jsdelivr.net"}) {
		t.Fatal("diagnostic scope changed")
	}
	if operator(cfg, []string{"status"}) == nil {
		t.Fatal("malformed operator reply accepted")
	}
	withBrokenOutput(t, func() {
		if err := operator(cfg, []string{"update", "--download-only"}); err == nil {
			t.Fatal("lost response on broken pipe")
		}
	})
}

func TestSubmitStreamsExactContentAndStopsOnFailure(t *testing.T) {
	for _, test := range []struct {
		name             string
		status           int
		mime, body, want string
	}{
		{"HTML", 200, "text/html; charset=utf-8", "<p>text</p>", "<p>text</p>\n"},
		{"JSON", 200, "application/json", " [ 1.0 ] ", " [ 1.0 ] "},
		{"image", 200, "image/png", "\x89PNG\x00", "\x89PNG\x00"},
		{"redirect", 302, "application/json", "redirect", ""},
		{"denial", 429, "application/json", `{"error":{"code":"SITE_BLOCKED","message":"Denied https://catalog.example/private token=test-only"}}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Method != "POST" || r.URL.Path != "/crawl" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("wrong request")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "{}" {
					t.Error("wrong payload")
				}
				w.Header().Set("Content-Type", test.mime)
				w.Header().Set("Location", "/do-not-follow")
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			t.Setenv("CHROMLER_API_PORT", strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
			t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
			var out, diagnostic bytes.Buffer
			err := submit([]byte("{}"), false, true, &out, &diagnostic)
			if hits.Load() != 1 || out.String() != test.want {
				t.Fatalf("request count or output changed (%d, %q)", hits.Load(), out.String())
			}
			if test.status != 200 {
				want := "Crawl failed: Unexpected response from the local worker\n"
				if test.status == 429 {
					want = "Crawl failed: Denied [redacted] [redacted]\n"
				}
				if !errors.Is(err, ErrReported) || diagnostic.String() != want {
					t.Fatal("missing response error")
				}
			} else if err != nil || diagnostic.Len() != 0 {
				t.Fatal("unexpected response error")
			}
		})
	}
}

func TestOperatorUsesPrivateSocketAndBoundsWait(t *testing.T) {
	var cfg config.Config
	cfg.Chromler.HTTP.ControlTimeoutMs = 2500
	cfg.Chromler.StatePath = filepath.Join(t.TempDir(), "state")
	socket, err := net.Listen("unix", cfg.Chromler.StatePath+".sock")
	check(t, err)
	observed := make(chan object, 1)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/control" {
			t.Error("wrong operator endpoint")
		}
		var command object
		if json.NewDecoder(r.Body).Decode(&command) != nil {
			t.Error("invalid operator request")
		}
		observed <- command
		_, _ = io.WriteString(w, `{"overallResult":"INCOMPLETE"}`)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(socket) }()
	defer func() { server.Close(); <-done }()
	err = operator(cfg, []string{"check-vpn", "--role=http", "--wait-ms=5000"})
	if !errors.Is(err, ErrReported) {
		t.Fatalf("unexpected operator response %v", err)
	}
	command := <-observed
	if command["command"] != "check-vpn" || command["role"] != "http" || command["waitMs"] != 2500.0 {
		t.Fatal("wrong operator command")
	}
	if _, err = os.Stat(cfg.Chromler.StatePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("client changed host state")
	}
}

func TestOperatorDiagnosticResults(t *testing.T) {
	var cfg config.Config
	cfg.Chromler.HTTP.ControlTimeoutMs = 2500
	cfg.Chromler.StatePath = filepath.Join(t.TempDir(), "state")
	socket, err := net.Listen("unix", cfg.Chromler.StatePath+".sock")
	check(t, err)
	replies := make(chan string, 1)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, <-replies)
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(socket) }()
	defer func() { server.Close(); <-done }()
	for _, name := range []string{"sannysoft", "creepjs"} {
		for _, result := range []struct {
			body string
			pass bool
		}{
			{`{"overallResult":"PASS","complete":true}`, true},
			{`{"overallResult":"FAIL","complete":true}`, false},
			{`{"overallResult":"INCOMPLETE","complete":false}`, false},
			{`{"overallResult":"PASS","complete":false}`, false},
			{`{"complete":true}`, false},
			{`{}`, false},
		} {
			replies <- result.body
			err := operator(cfg, []string{name, "--authorized-origin=https://reports.example"})
			if result.pass && err != nil || !result.pass && !errors.Is(err, ErrReported) {
				t.Fatalf("%s %s: %v", name, result.body, err)
			}
		}
	}
}
