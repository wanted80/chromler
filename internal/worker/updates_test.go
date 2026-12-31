package worker

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type installedSession struct {
	session
	version string
}

func (s installedSession) Runtime() object { return object{"version": s.version} }

func newTestUpdater(t *testing.T) *updater {
	t.Helper()
	w := sample(t, &fixture{call: success})
	u, err := newUpdater(w, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w.updates = u
	launch := w.launch
	w.launch = func(ctx context.Context, b config.Browser, country model.Country) (session, error) {
		s, err := launch(ctx, b, country)
		if b.ExecutablePath != u.image {
			version := filepath.Base(filepath.Dir(filepath.Dir(b.ExecutablePath)))
			return installedSession{s, version}, err
		}
		return s, err
	}
	u.compatible = func(_ context.Context, b config.Browser, c model.Country) error {
		if b.ExecutablePath == "" || c.Code != "nl" {
			return errors.New("invalid launch settings")
		}
		return nil
	}
	u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected network request to %s", r.Host)
	})
	return u
}

func archive(t *testing.T, name string, mode os.FileMode) []byte {
	return archiveWithContent(t, name, mode, "fixture")
}

func archiveWithContent(t *testing.T, name string, mode os.FileMode, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	h := zip.FileHeader{Name: name}
	h.SetMode(mode)
	f, err := writer.CreateHeader(&h)
	if err != nil {
		t.Fatal(err)
	}
	if !mode.IsDir() {
		if _, err := io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fakeChrome(t *testing.T, version string, downloads *int) http.RoundTripper {
	return chromeRelease(t, version, downloads, "fixture")
}

func chromeRelease(t *testing.T, version string, downloads *int, executable string) http.RoundTripper {
	t.Helper()
	platform := map[string]string{"arm64": "linux-arm64", "amd64": "linux64"}[runtime.GOARCH]
	target := fmt.Sprintf("https://storage.googleapis.com/chrome-for-testing-public/%s/%s/chrome-%s.zip", version, platform, platform)
	return stubTransport(func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.String() {
		case "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json":
			body = []byte(fmt.Sprintf(`{"channels":{"Stable":{"version":%q,"downloads":{"chrome":[{"platform":%q,"url":%q}]}}}}`, version, platform, target))
		case target:
			*downloads++
			body = archiveWithContent(t, "chrome-"+platform+"/chrome", 0700, executable)
		default:
			return nil, errors.New("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
	})
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var e *model.Error
	if !errors.As(err, &e) || e.Code != want {
		t.Fatalf("expected %s, got %#v", want, err)
	}
}

type activationMetadata struct {
	*fixture
	country string
}

func (m *activationMetadata) Check(ctx context.Context, role string, fresh bool) (model.Exit, error) {
	if _, bounded := ctx.Deadline(); !bounded || m.checks.Load() == 0 && !fresh {
		return model.Exit{}, errors.New("expected a bounded check and fresh preflight")
	}
	// The provider returned Retry-After with the successful preflight.
	if m.checks.Load() > 0 && fresh {
		return model.Exit{}, &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, RetryAfterMs: model.RetryAfter("180")}
	}
	exit, err := m.fixture.Check(ctx, role, fresh)
	exit.Country.Code = m.country
	return exit, err
}

func TestActivationRechecksExitAfterCompatibility(t *testing.T) {
	for _, name := range []string{"activate", "rollback", "offline", "unchanged", "failed launch"} {
		t.Run(name, func(t *testing.T) {
			u := newTestUpdater(t)
			w := u.w
			m := &activationMetadata{w.metadata.(*fixture), "nl"}
			w.metadata = m
			old := u.read().Active
			candidate := installation{"image", "/candidate"}
			u.compatible = func(_ context.Context, _ config.Browser, country model.Country) error {
				if country.Code != "nl" {
					t.Fatal("incorrect initial exit")
				}
				if name != "unchanged" && name != "failed launch" {
					m.country = "de"
				}
				m.offline.Store(name == "offline")
				if name == "rollback" {
					return errors.New("incompatible candidate")
				}
				return nil
			}
			launches := 0
			w.launch = func(_ context.Context, b config.Browser, country model.Country) (session, error) {
				launches++
				if country.Code != m.country || name == "offline" {
					t.Fatalf("launch used a stale exit: %+v", country)
				}
				if name == "failed launch" && b.ExecutablePath == candidate.Path {
					return nil, errors.New("candidate crashed")
				}
				return m.fixture, nil
			}
			err := u.activate(t.Context(), candidate)
			wantChecks := int32(2)
			if name == "offline" || name == "failed launch" {
				wantChecks++ // A failed activation also verifies the exit before rollback.
			}
			if m.checks.Load() != wantChecks {
				t.Fatalf("got %d exit checks, want %d", m.checks.Load(), wantChecks)
			}
			switch name {
			case "offline":
				code(t, err, "VPN_UNAVAILABLE")
				if w.browser != nil || w.status()["ready"] != false || u.read().Active != old || u.snapshot()["lastError"] != "BROWSER_ROLLBACK_PENDING" {
					t.Fatal("served a browser after VPN failure", u.snapshot())
				}
				return
			case "activate", "unchanged":
				if err != nil || u.read().Active != candidate {
					t.Fatal("candidate not activated", err)
				}
			case "rollback", "failed launch":
				if err == nil || u.read().Active != old {
					t.Fatal("previous installation not restored")
				}
				if name == "failed launch" && launches != 2 {
					t.Fatal("rollback lost its independent exit check or launch")
				}
			}
			if w.status()["ready"] != true || w.sessionExit.Country.Code != m.country {
				t.Fatal("did not publish the verified exit", w.status())
			}
		})
	}
}

func TestDownloadStageActivateRollback(t *testing.T) {
	u := newTestUpdater(t)
	ctx := t.Context()
	old := u.read().Active
	n := 0
	u.transport = fakeChrome(t, "152.1.2.3", &n)
	download := command{Command: "update", DownloadOnly: true}
	activate := command{Command: "update", OutsideWindow: true}
	rollback := command{Command: "rollback", OutsideWindow: true}
	_, err := u.update(ctx, rollback)
	code(t, err, "NO_PREVIOUS_BROWSER")
	for range 2 {
		if _, err = u.update(ctx, download); err != nil {
			t.Fatal(err)
		}
		if u.read().Active != old || u.read().Staged == nil || !usable(u.read().Staged.Path) || n != 1 {
			t.Fatalf("stage %+v (%d downloads)", u.read(), n)
		}
	}
	staged := *u.read().Staged
	for range 2 {
		if _, err = u.update(ctx, activate); err != nil {
			t.Fatal(err)
		}
		if u.read().Active != staged || *u.read().Previous != old || u.read().Staged != nil || n != 1 {
			t.Fatal(u.read())
		}
	}
	fresh, err := newUpdater(u.w, u.root)
	if err != nil || fresh.executable() != staged.Path {
		t.Fatalf("reloaded manifest %v %v", fresh, err)
	}
	if _, err = u.update(ctx, rollback); err != nil || u.executable() != old.Path || *u.read().Previous != staged {
		t.Fatal(u.read(), err)
	}
	if _, err = u.update(ctx, download); err != nil || n != 1 || *u.read().Staged != staged {
		t.Fatal("did not reuse previous browser", err)
	}
	u.compatible = func(context.Context, config.Browser, model.Country) error { return errors.New("compatibility failure") }
	_, err = u.update(ctx, activate)
	code(t, err, "BROWSER_UPDATE_FAILED")
	if u.w.browser == nil || u.w.maintenance || u.executable() != old.Path || u.snapshot()["lastError"] != "BROWSER_UPDATE_FAILED" {
		t.Fatal("did not restore previous browser")
	}
	u.w.launch = func(context.Context, config.Browser, model.Country) (session, error) {
		return nil, errors.New("launch failed")
	}
	_, err = u.update(ctx, activate)
	code(t, err, "BROWSER_UPDATE_FAILED")
	if u.snapshot()["lastError"] != "BROWSER_ROLLBACK_PENDING" {
		t.Fatal(u.snapshot())
	}
	if err := os.Remove(staged.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := u.update(ctx, rollback); err == nil {
		t.Fatal("missing binary accepted")
	}
	if _, err := u.update(ctx, download); err == nil {
		t.Fatal("missing previous browser overwritten")
	}
}

func TestUpdateGuardsAndScheduling(t *testing.T) {
	u := newTestUpdater(t)
	ctx := t.Context()
	u.cfg.Enabled = false
	_, err := u.update(ctx, command{Command: "update"})
	code(t, err, "BROWSER_UPDATES_DISABLED")
	u.schedule(ctx)
	u.cfg.Enabled = true
	u.cfg.Timezone = "Europe/Rome"
	u.cfg.Time = "02:00"
	u.cfg.Weekday = 1
	u.cfg.WindowMs = 60000
	winter := time.Date(2026, 1, 5, 1, 0, 0, 0, time.UTC)
	summer := time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC)
	if window(u.cfg, winter) != "2026-01-05" || window(u.cfg, summer) != "2026-07-06" || window(u.cfg, summer.Add(time.Minute)) != "" || window(u.cfg, winter.Add(-time.Hour)) != "" || window(u.cfg, winter.Add(24*time.Hour)) != "" {
		t.Fatal("incorrect maintenance window")
	}
	u.w.active = true
	u.automatic(ctx, winter.Add(-time.Minute))
	if u.read().Window != nil {
		t.Fatal("claimed early")
	}
	u.automatic(ctx, winter)
	u.w.active = false
	u.automatic(ctx, winter)
	if u.snapshot()["lastError"] != "BUSY_WINDOW_SKIPPED" || *u.read().Window != "2026-01-05" {
		t.Fatal(u.snapshot())
	}
	u.cfg.Timezone = "Invalid/Zone"
	_, err = u.update(ctx, command{Command: "rollback"})
	code(t, err, "OUTSIDE_MAINTENANCE_WINDOW")
	stopped, stop := context.WithCancel(ctx)
	u.cancel = stop
	_, err = u.update(ctx, command{Command: "update"})
	code(t, err, "MAINTENANCE_BUSY")
	u.w.interruptUpdates()
	if stopped.Err() == nil {
		t.Fatal("maintenance did not stop")
	}
	u.cancel = nil
	u.cfg.DrainTimeoutMs = 5
	u.w.slot <- struct{}{}
	other := installation{"image", "/other"}
	code(t, u.activate(ctx, other), "MAINTENANCE_BUSY")
	if !errors.Is(u.activate(stopped, other), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
	<-u.w.slot
	if u.w.maintenance {
		t.Fatal("maintenance leaked")
	}
	u.w.metadata.(*fixture).offline.Store(true)
	code(t, u.activate(ctx, other), "VPN_UNAVAILABLE")
	_, err = u.update(ctx, command{Command: "update", DownloadOnly: true})
	code(t, err, "VPN_UNAVAILABLE")
	u.schedule(stopped)
}

func TestUpdaterRejectsCorruptStateAndArchives(t *testing.T) {
	u := newTestUpdater(t)
	root := u.root
	dest := filepath.Join(root, "staging")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "test.zip")
	for _, test := range []struct {
		name string
		mode os.FileMode
		ok   bool
	}{
		{"../escaped", 0700, false}, {"/absolute", 0700, false}, {"link", os.ModeSymlink | 0700, false}, {"dir/", os.ModeDir | 0700, true}, {"bin/chrome", 0700, true}, {"bin/chrome", 0700, false},
	} {
		if err := os.WriteFile(file, archive(t, test.name, test.mode), 0600); err != nil {
			t.Fatal(err)
		}
		if err := unpack(t.Context(), dest, file); (err == nil) != test.ok {
			t.Fatalf("%s %v", test.name, err)
		}
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if !errors.Is(unpack(stopped, dest, file), context.Canceled) {
		t.Fatal("ignored cancellation")
	}
	if err := unpack(t.Context(), dest, dest); err == nil {
		t.Fatal("accepted directory")
	}
	if err := os.Symlink(filepath.Join(dest, "bin/chrome"), root+"/link"); err != nil || usable(root+"/link") {
		t.Fatal("accepted linked executable")
	}
	if err := os.WriteFile(root+"/manifest.json", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newUpdater(u.w, root); err == nil {
		t.Fatal("corrupt manifest accepted")
	}
	if _, err := newUpdater(u.w, file); err == nil {
		t.Fatal("file as root accepted")
	}
	u.w.cfg.Browser.ExecutablePath = root + "/missing"
	if _, err := newUpdater(u.w, root); err == nil {
		t.Fatal("missing browser accepted")
	}
	for _, name := range []string{"1.0.0.0", "2.0.0.0", "other"} {
		if err := os.MkdirAll(filepath.Join(root, "installations", name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	u.prune(manifest{Active: installation{Version: "1.0.0.0"}})
	for _, name := range []string{"1.0.0.0", "2.0.0.0", "other"} {
		if _, err := os.Stat(filepath.Join(root, "installations", name)); os.IsNotExist(err) != (name == "2.0.0.0") {
			t.Fatalf("prune %s %v", name, err)
		}
	}
}

func TestDownloadDenials(t *testing.T) {
	for _, tc := range []struct {
		status     int
		challenge  bool
		body, code string
	}{
		{429, false, "", "BROWSER_DOWNLOAD_FAILED"}, {200, true, "", "SITE_CHALLENGE"}, {302, false, "", "BROWSER_DOWNLOAD_FAILED"}, {200, false, "{}", "BROWSER_UNSUPPORTED"}, {200, false, "broken", "BROWSER_UPDATE_FAILED"},
	} {
		u := newTestUpdater(t)
		count := 0
		u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
			count++
			h := http.Header{"Retry-After": []string{"120"}}
			if tc.challenge {
				h.Set("cf-mitigated", "challenge")
			}
			return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		cmd := command{Command: "update", DownloadOnly: true}
		_, err := u.update(t.Context(), cmd)
		code(t, err, tc.code)
		_, err = u.update(t.Context(), cmd)
		code(t, err, "SITE_COOLDOWN")
		if count != 1 || u.read().Staged != nil {
			t.Fatal("retried despite server limit")
		}
	}
}

func TestAutomaticUpdateAndActivationStorageFailures(t *testing.T) {
	u := newTestUpdater(t)
	ctx := t.Context()
	u.cfg.Timezone = "UTC"
	u.cfg.Time = "00:00"
	u.cfg.Weekday = 1
	u.cfg.WindowMs = 60000
	winter := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	u.automatic(ctx, winter)
	if u.read().Window == nil || u.snapshot()["lastError"] == nil {
		t.Fatal("missing scheduled window or failure")
	}
	if err := os.Remove(u.root + "/manifest.json"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(u.root+"/manifest.json", 0700); err != nil {
		t.Fatal(err)
	}
	u.automatic(ctx, winter.Add(7*24*time.Hour))
	if u.snapshot()["lastError"] != "AUTOMATIC_UPDATE_FAILED" || *u.read().Window != "2026-01-05" {
		t.Fatal("failed save advanced schedule")
	}
	if _, err := newUpdater(u.w, u.root); err == nil {
		t.Fatal("directory accepted as manifest")
	}
	other := installation{"image", "/candidate"}
	u.w.recovery = failingRecovery{failure: "blocked"}
	code(t, u.activate(ctx, other), "VPN_RECOVERING")
	u.w.recovery = mockRecovery{u.w.metadata.(*fixture)}
	code(t, u.activate(ctx, other), "STATE_UNAVAILABLE")
	if !u.w.broken || u.w.browser != nil || u.executable() == other.Path {
		t.Fatal("served uncommitted installation")
	}
}

func TestDownloadFailuresCleanUpStaging(t *testing.T) {
	for _, test := range []string{"unavailable", "broken", "empty", "blocked-path", "missing-mode", "policy", "corrupt-policy", "redirect"} {
		t.Run(test, func(t *testing.T) {
			u := newTestUpdater(t)
			n := 0
			fake := fakeChrome(t, "152.1.2.3", &n)
			u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				res, err := fake.RoundTrip(r)
				if test == "redirect" {
					res.StatusCode = 302
					res.Header.Set("Location", "https://unapproved.example/")
				}
				if n > 0 {
					switch test {
					case "unavailable":
						return nil, errors.New("fixture unavailable")
					case "broken":
						res.Body = io.NopCloser(strings.NewReader("broken"))
					case "empty":
						res.Body = io.NopCloser(bytes.NewReader(archive(t, "unrelated", 0700)))
					case "missing-mode":
						res.Body = io.NopCloser(bytes.NewReader(archive(t, "chrome-linux64/chrome", 0600)))
					}
				}
				return res, err
			})
			switch test {
			case "blocked-path":
				if err := os.WriteFile(u.root+"/installations", nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "policy":
				if err := os.Mkdir(u.root+"/download-policy.json", 0700); err != nil {
					t.Fatal(err)
				}
			case "corrupt-policy":
				if err := os.WriteFile(u.root+"/download-policy.json", []byte("!"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := newUpdater(u.w, u.root); err == nil {
					t.Fatal("corrupt policy accepted")
				}
				return
			}
			if _, err := u.update(t.Context(), command{Command: "update", DownloadOnly: true}); err == nil {
				t.Fatal("unexpected success")
			}
			files, err := filepath.Glob(u.root + "/staging-*")
			if err != nil || len(files) != 0 || u.read().Staged != nil || u.read().Active.Version != "image" {
				t.Fatal("staging leaked", files, err)
			}
		})
	}
	u := newTestUpdater(t)
	if _, err := u.get(t.Context(), ":bad"); err == nil {
		t.Fatal("invalid source")
	}
	if _, err := u.get(t.Context(), "https://unexpected.invalid"); err == nil {
		t.Fatal("ignored transport error")
	}
}

func TestRecoveryWaitsForUpdateTransport(t *testing.T) {
	u := newTestUpdater(t)
	started, cleaning, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(cleaning)
		<-release
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	updated := make(chan error, 1)
	go func() { _, err := u.update(ctx, command{Command: "update", DownloadOnly: true}); updated <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("download never started")
	}
	rotated := make(chan error, 1)
	go func() { rotated <- u.w.recoverTunnel(ctx, first, "192.0.2.1") }()
	select {
	case <-cleaning:
	case <-ctx.Done():
		t.Fatal("download was not cancelled")
	}
	if u.w.metadata.(*fixture).rotations.Load() != 0 {
		t.Error("tunnel changed while download still active")
	}
	close(release)
	if err := <-updated; err == nil {
		t.Error("download succeeded when interrupted")
	}
	if err := <-rotated; err != nil || u.w.metadata.(*fixture).rotations.Load() != 1 {
		t.Fatal("tunnel recovery failed", err)
	}
}
