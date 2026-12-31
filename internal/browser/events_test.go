package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/model"
)

func TestNavigationEvents(t *testing.T) {
	const base = "http://127.0.0.1"
	c := newCapture(&Session{}, t.Context(), nil, model.Request{}, localHooks(base))
	c.frame = "top"
	c.navigation = 2
	if err := c.event(navigationResult{sequence: 1, err: context.Canceled}); err != nil {
		t.Fatal("superseded document failed the accepted navigation")
	}
	if err := c.event(navigationResult{sequence: 2, err: context.Canceled}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.event(navigationResult{sequence: 2, errorText: "net::ERR_CONNECTION_RESET"}); err == nil || !failed("navigation", err).Retryable {
		t.Fatalf("transport error: %v", err)
	}
	// Cached navigations may report a response without a matching Fetch event.
	event := &network.EventResponseReceived{FrameID: "top", LoaderID: "abc", Type: "Document", Response: &network.Response{URL: base + "/", Status: 200, StatusText: "OK", Headers: network.Headers{"Content-Type": "text/html; charset=utf-8", "Retry-After": "2"}}}
	if err := c.event(event); err != nil {
		t.Fatal(err)
	}
	r := c.docs[event.LoaderID]
	if r.result.ContentType != "text/html" || r.result.FinalURL != base+"/" || r.wait == nil || *r.wait != 2000 {
		t.Fatalf("cached response lost: %#v", r)
	}
	deadline, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	c.ctx = deadline
	requireCode(t, c.failure(context.Canceled), "CRAWL_FAILED")
	if !c.failure(context.Canceled).(*model.Error).Retryable {
		t.Fatal("deadline lost")
	}
}

func TestMalformedAndDeniedEvents(t *testing.T) {
	const site = "http://127.0.0.1"
	c := newCapture(&Session{}, t.Context(), nil, model.Request{}, localHooks(site))
	c.frame = "top"
	if err := c.paused(&fetch.EventRequestPaused{}); err == nil {
		t.Fatal("nil CDP request")
	}
	req := &fetch.EventRequestPaused{FrameID: c.frame, ResourceType: "Document", Request: &network.Request{URL: site + "/"}}
	c.replay = &fetch.FulfillRequestParams{}
	c.replayURL = site + "/other"
	if err := c.paused(req); err == nil {
		t.Fatal("mismatched local replay")
	}
	c.replay = nil
	req.ResponseStatusCode = 302
	req.ResponseHeaders = []*fetch.HeaderEntry{{Name: "Location", Value: "/%zz"}, {Name: "Retry-After", Value: "1"}}
	if err := c.paused(req); err == nil {
		t.Fatal("invalid destination escaped cooldown")
	}
	denied := errors.New("persistence failure")
	c.hooks.RetryAfter = func(string, string, int64, bool) error { return denied }
	if err := c.paused(req); !errors.Is(err, denied) {
		t.Fatalf("redirect hook: %v", err)
	}
	req.ResourceType = "Fetch"
	req.ResponseStatusCode = 429
	c.hooks.OnError = func(string, *model.Error) error { return denied }
	if err := c.paused(req); !errors.Is(err, denied) {
		t.Fatalf("resource hook: %v", err)
	}
	if !c.denied[site] {
		t.Fatal("resource limit did not guard subsequent requests")
	}
	for _, raw := range []string{"not-an-origin", "http://name@127.0.0.1/", "http://%zz"} {
		if origin(raw) != "" {
			t.Errorf("accepted origin %s", raw)
		}
	}
}

func TestAbortedDocumentMustMatchReplacement(t *testing.T) {
	c := newCapture(&Session{}, t.Context(), nil, model.Request{}, model.Hooks{})
	c.ready, c.committed = true, "original"
	c.loading, c.loadingRequest = "next", "current"
	c.docs[c.loading] = readResponse("https://example.test/empty", 204, "", nil, time.Now())
	abort := &network.EventLoadingFailed{RequestID: "previous", Type: "Document", ErrorText: "net::ERR_ABORTED"}
	if err := c.event(abort); err != nil || c.loading != "next" {
		t.Fatal("a superseded abort resolved a newer request")
	}
	c.docs[c.loading] = readResponse("https://example.test/file", 200, "", nil, time.Now())
	abort.RequestID = "current"
	if err := c.event(abort); err != nil || c.loading != "next" {
		t.Fatal("a transfer abort resolved a pending download")
	}
}

func TestDirectContentErrors(t *testing.T) {
	c := newCapture(&Session{}, t.Context(), nil, model.Request{}, model.Hooks{})
	r := readResponse("http://127.0.0.1/", 200, "OK", map[string]string{"content-type": "image/svg+xml"}, time.Now())
	requireCode(t, c.deliver(nil, r, "", []byte("<title>Access Denied</title>"), false), "SITE_CHALLENGE")
	r.result.ContentType = "image/png"
	for _, prefix := range []string{"", "\ufeff", " \ufeff\n"} {
		requireCode(t, c.deliver(nil, r, "", []byte(prefix+"<title>Access Denied</title>"), false), "SITE_CHALLENGE")
	}
	png := "\x89PNG\r\n\x1a\n"
	if err := c.deliver(nil, r, "", []byte(png), false); err != nil || string(c.direct.Content) != png {
		t.Error("changed PNG bytes")
	}
	c.req.ResponseType = "json"
	requireCode(t, c.deliver(nil, r, "", make([]byte, maxDocument+1), false), "CONTENT_TOO_LARGE")
	r.result.Status = 503
	requireCode(t, c.deliver(nil, r, "", []byte("{}"), false), "UPSTREAM_HTTP_ERROR")
	for _, encoding := range []string{"x-chromler-gzip", "x-chromler-deflate"} {
		if _, err := decodeJSON([]byte{0}, encoding); !errors.Is(err, invalidEncoding) {
			t.Fatalf("accepted invalid %s header", encoding)
		}
	}
}

func TestIncompleteLocalTransfers(t *testing.T) {
	dir := t.TempDir()
	c := capture{transfer: &download{directory: dir}}
	if err := c.beginDownload(nil, response{}, ""); err == nil {
		t.Fatal("overlapping transfer")
	}
	for _, guid := range []string{"../invalid", "missing", "directory", "too-large"} {
		switch guid {
		case "directory":
			if err := os.Mkdir(filepath.Join(dir, guid), 0700); err != nil {
				t.Fatal(err)
			}
		case "too-large":
			if err := os.WriteFile(filepath.Join(dir, guid), make([]byte, maxDocument+1), 0600); err != nil {
				t.Fatal(err)
			}
		}
		c.transfer.guid = guid
		err := c.progress(&cdb.EventDownloadProgress{GUID: guid, State: "completed"})
		if err == nil {
			t.Fatalf("accepted invalid transfer %s", guid)
		}
		if guid == "too-large" {
			requireCode(t, err, "CONTENT_TOO_LARGE")
		}
	}
	c.transfer = nil
	t.Setenv("TMPDIR", filepath.Join(dir, "missing"))
	if err := c.beginDownload(nil, response{}, ""); err == nil {
		t.Fatal("accepted unusable transfer directory")
	}
}

func TestLaunchAndCompatibilityFailures(t *testing.T) {
	cfg, country := fixtureConfig(t)
	if err := Compatible(t.Context(), cfg, model.Country{}); err == nil {
		t.Fatal("unknown country accepted")
	}
	cfg.Headless = false
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if _, err := New(t.Context(), cfg, country); err == nil {
		t.Fatal("started without required display server")
	}
	if err := os.Symlink("/bin/false", filepath.Join(bin, "Xvfb")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), cfg, country); err == nil {
		t.Fatal("ignored premature display exit")
	}
	invalid := t.TempDir()
	t.Setenv("PATH", invalid)
	if err := os.WriteFile(filepath.Join(invalid, "Xvfb"), []byte("#!/bin/sh\necho invalid-display\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), cfg, country); err == nil || err.Error() != "invalid virtual display number" {
		t.Fatalf("malformed display output: %v", err)
	}
	p, err := selectProfile(cfg.OS, country)
	if err != nil {
		t.Fatal(err)
	}
	var o observation
	if o.configured(p) || o.matches("156.0.0.0") {
		t.Fatal("uninitialized fixture accepted")
	}
	o.UA = "Chrome/156.0.0.0"
	o.Headers.UA = o.UA
	o.Headers.Hints = `"Chromium";v="156"`
	o.Rendered, o.WebGL = true, true
	o.Hints.FullVersionList = []struct{ Brand, Version string }{{"Chromium", "156.0.0.1"}}
	if o.matches("156.0.0.0") {
		t.Fatal("wrong full version")
	}
	p.country.Locale = "de"
	if strings.Join(p.languages(), ",") != "de" {
		t.Fatal("base language duplicated")
	}
	lost := make(chan struct{})
	close(lost)
	if (&Session{lost: lost}).Connected() {
		t.Fatal("lost connection reported ready")
	}
}

func TestInvalidProfileCatalog(t *testing.T) {
	// Exercise startup with a damaged embedded catalog. No browser process
	// should be started before decoding and validating the requested profile.
	cfg, country := fixtureConfig(t)
	original := chromler.BrowserPresets
	t.Cleanup(func() { chromler.BrowserPresets = original })
	chromler.BrowserPresets = []byte("[")
	if _, err := New(t.Context(), cfg, country); err == nil {
		t.Fatal("damaged profile catalog was accepted")
	}
}

func TestDiagnosticRequests(t *testing.T) {
	const site = "https://report.example"
	cfg, _ := fixtureConfig(t)
	hooks := localHooks(site)
	hooks.Diagnostic = true
	var command string
	target := commandSession{reply: func(method string, _ any) error { command = method; return nil }}
	c := newCapture(&Session{cfg: cfg}, t.Context(), target, model.Request{URL: site + "/", AllowedOrigins: []string{site}}, hooks)
	for _, tc := range []struct {
		main              bool
		method, raw, want string
	}{
		{true, "GET", site + "/", "Fetch.continueRequest"},
		{false, "GET", site + "/asset.js", "Fetch.continueRequest"},
		{false, "HEAD", site + "/asset.js", "Fetch.continueRequest"},
		{false, "POST", site + "/collect", "Fetch.failRequest"},
		{false, "GET", "https://unapproved.example/data", "Fetch.failRequest"},
		{false, "GET", "https://assets.example.com/script.js?token=private", "Fetch.failRequest"},
		{false, "HEAD", "https://private.example.com/other.js", "Fetch.failRequest"},
		{true, "GET", site + "/", "TARGET_NOT_ALLOWED"},
		{true, "GET", site + "/other", "TARGET_NOT_ALLOWED"},
	} {
		command = ""
		err := c.request(&fetch.EventRequestPaused{ResourceType: "Script", Request: &network.Request{URL: tc.raw, Method: tc.method}}, tc.main)
		if tc.want == "TARGET_NOT_ALLOWED" {
			var e *model.Error
			if !errors.As(err, &e) || e.Code != tc.want || command != "" {
				t.Fatal(tc, err, command)
			}
		} else if err != nil || command != tc.want {
			t.Fatal(tc, err, command)
		}
	}

	if err := c.paused(&fetch.EventRequestPaused{ResourceType: "Script", Request: &network.Request{URL: site + "/not-found.js", Method: "GET"}, ResponseStatusCode: 404}); err != nil {
		t.Fatal(err)
	}
	if c.reportEvents.BlockedScripts != 4 || c.reportEvents.FailedScripts != 1 || strings.Join(c.reportEvents.BlockedScriptSites, ",") != "example.com" {
		t.Fatalf("unexpected script counts: %+v", c.reportEvents)
	}
}

func TestBlockedScriptPrivacy(t *testing.T) {
	var c capture
	for _, raw := range []string{
		"https://127.0.0.1/test.js", "https://[::1]/private", "http://example.org/plain",
		"https://id:secret@example.net/app.js", "https://host.localhost/js", "https://com/script",
		"https://cdn.example.com:8443/path", "https://private.github.io/secret",
	} {
		c.noteBlockedScript(raw, "GET")
	}
	c.noteBlockedScript("https://example.net/private", "POST")
	if c.reportEvents.BlockedScripts != 9 || len(c.reportEvents.BlockedScriptSites) != 0 {
		t.Fatal(c.reportEvents)
	}
	for i := range 10 {
		c.noteBlockedScript("https://secret.example"+string(rune('a'+i))+".co.uk/debug?secret", "GET")
	}
	sites := c.reportEvents.BlockedScriptSites
	if c.reportEvents.BlockedScripts != 19 || len(sites) != 8 || sites[0] != "examplea.co.uk" || sites[7] != "exampleh.co.uk" {
		t.Fatal(c.reportEvents)
	}
}

// Replay the scanner's asset routing at the CDP boundary. No DNS or network
// requests are made. Permitting an asset never authorizes another navigation.
func TestScannerAssetScope(t *testing.T) {
	const page = "https://bot.sannysoft.com"
	assets := []string{"https://cdnjs.cloudflare.com", "https://cdn.jsdelivr.net"}
	cfg, _ := fixtureConfig(t)
	for _, withAssets := range []bool{false, true} {
		origins := []string{page}
		if withAssets {
			origins = append(origins, assets...)
		}
		h := localHooks(page)
		h.Diagnostic = true
		var forwarded []string
		h.Resource = func(raw string) bool { forwarded = append(forwarded, origin(raw)); return true }
		var command string
		target := commandSession{reply: func(method string, _ any) error { command = method; return nil }}
		c := newCapture(&Session{cfg: cfg}, t.Context(), target, model.Request{URL: page + "/", AllowedOrigins: origins}, h)
		for i, site := range []string{assets[0], assets[1], "https://unrelated.example"} {
			command = ""
			want := "Fetch.failRequest"
			if withAssets && i < 2 {
				want = "Fetch.continueRequest"
			}
			err := c.request(&fetch.EventRequestPaused{ResourceType: "Script", Request: &network.Request{URL: site + "/fixture.js", Method: "GET"}}, false)
			if err != nil || command != want {
				t.Fatal(site, command, err)
			}
		}
		if strings.Join(forwarded, ",") != strings.Join(origins[1:], ",") || c.reportEvents.BlockedScripts != 3-len(forwarded) {
			t.Fatal(forwarded, c.reportEvents)
		}
		command = ""
		err := c.request(&fetch.EventRequestPaused{ResourceType: "Document", Request: &network.Request{URL: assets[0] + "/", Method: "GET"}}, true)
		var refusal *model.Error
		if !errors.As(err, &refusal) || refusal.Code != "TARGET_NOT_ALLOWED" || command != "" {
			t.Fatal(err, command)
		}
	}
}
