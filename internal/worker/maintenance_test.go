package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func withFirstStart(t *testing.T, u *updater) *updater {
	t.Helper()
	u.w.cfg.BrowserUpdates.OnFirstStart = true
	next, err := newUpdater(u.w, u.root)
	if err != nil {
		t.Fatal(err)
	}
	next.compatible = u.compatible
	next.transport = u.transport
	next.w.updates = next
	return next
}

// Exercise the real CDP compatibility gate and launch in the offline test
// image. The fixture archive starts the installed Debian Chromium, so no
// proprietary browser or external download is required.
func TestStableActivationWithChromium(t *testing.T) {
	u := withFirstStart(t, newTestUpdater(t))
	w := u.w
	w.launch, u.compatible = launchBrowser, browser.Compatible
	w.cfg.Browser.NetworkIdleTimeMs = 80
	w.cfg.Browser.NetworkIdleTimeoutMs = 600
	defer w.recycle()
	info, err := exec.CommandContext(t.Context(), u.image, "--version").Output()
	parts := strings.Fields(string(info))
	if err != nil || len(parts) < 2 || !versionPattern.MatchString(parts[1]) {
		t.Fatal("cannot read installed Chromium version", err)
	}
	version := parts[1]
	requests := 0
	u.transport = chromeRelease(t, version, &requests, "#!/bin/sh\nexec /usr/bin/chromium \"$@\"\n")
	w.exit = model.Exit{IP: "192.0.2.1"}
	w.sessionExit, w.readiness = w.exit, ""
	w.browser = installedSession{&fixture{}, "1.0.0.0"}
	u.automatic(t.Context(), time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	active := u.read().Active
	if requests != 1 || active.Version != version || w.browser == nil || !w.browser.Connected() ||
		w.browser.Runtime()["executablePath"] != active.Path || w.status()["ready"] != true {
		t.Fatalf("activation failed: %+v", u.snapshot())
	}
	if _, err := u.update(t.Context(), command{Command: "rollback", OutsideWindow: true}); err != nil ||
		w.browser == nil || w.browser.Runtime()["executablePath"] != u.image || w.status()["ready"] != true {
		t.Fatalf("rollback failed: %v, %+v", err, u.snapshot())
	}
}

func TestFirstStartAndScheduledStable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := withFirstStart(t, newTestUpdater(t))
		n := 0
		u.transport = fakeChrome(t, "159.0.8154.9", &n)
		runPoll := func() {
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); u.schedule(ctx) }()
			synctest.Wait()
			time.Sleep(ms(u.cfg.PollIntervalMs))
			synctest.Wait()
			stop()
			<-done
		}
		// At startup the VPN and browser must be ready and the queue idle.
		runPoll()
		if u.snapshot()["firstStartPending"] != true || n != 0 {
			t.Fatal("attempted an update before readiness")
		}
		w := u.w
		w.exit = model.Exit{IP: "192.0.2.1"}
		w.sessionExit, w.readiness = w.exit, ""
		w.browser = installedSession{&fixture{}, "156.0.8078.159"}
		w.queue = []*job{{}}
		runPoll()
		w.queue = nil
		if n != 0 || !u.firstStartPending {
			t.Fatal("queued work lost priority")
		}
		runPoll()
		first := u.read()
		if n != 1 || first.Active.Version != "159.0.8154.9" || first.Window != nil || first.Previous == nil || first.Previous.Version != "image" || u.snapshot()["firstStartPending"] != false {
			t.Fatalf("first start: downloads=%d status=%+v", n, u.snapshot())
		}
		// A persisted selection survives recreation. Use the actual default
		// Thursday 07:00 Rome schedule, with a higher two-digit patch release.
		u = withFirstStart(t, u)
		u.transport = fakeChrome(t, "159.0.8154.10", &n)
		runPoll()
		if n != 1 || u.firstStartPending || u.executable() != first.Active.Path {
			t.Fatal("restart repeated the initial check")
		}
		time.Sleep(time.Until(time.Date(2000, 1, 6, 6, 0, 0, 0, time.UTC)))
		runPoll()
		second := u.read()
		if n != 2 || second.Window == nil || *second.Window != "2000-01-06" || second.Active.Version != "159.0.8154.10" || second.Previous == nil || *second.Previous != first.Active {
			t.Fatalf("weekly update: downloads=%d status=%+v", n, u.snapshot())
		}
		u = withFirstStart(t, u)
		u.transport = fakeChrome(t, "160.1.2.3", &n)
		runPoll()
		if n != 2 || u.read().Active != second.Active {
			t.Fatal("window repeated after restart")
		}
	})
}

func TestFirstStartFailureRetainsImage(t *testing.T) {
	for _, name := range []string{"manual", "blocked", "offline", "busy during download", "wrong version", "same version", "older version"} {
		t.Run(name, func(t *testing.T) {
			old := newTestUpdater(t)
			w := old.w
			w.cfg.BrowserUpdates.Automatic = name != "manual"
			w.exit = model.Exit{IP: "192.0.2.1"}
			w.sessionExit, w.readiness = w.exit, ""
			w.browser = installedSession{&fixture{}, "159.0.8154.10"}
			u := withFirstStart(t, old)
			outside := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
			version := "160.0.0.1"
			switch name {
			case "blocked":
				w.recovery = failingRecovery{failure: "blocked"}
			case "offline":
				w.metadata.(*fixture).offline.Store(true)
			case "wrong version":
				w.launch = func(context.Context, config.Browser, model.Country) (session, error) {
					return installedSession{&fixture{}, "159.0.8154.10"}, nil
				}
			case "same version":
				version = "159.0.8154.10"
			case "older version":
				version = "159.0.8154.9"
			}
			requests, downloads := 0, 0
			release := fakeChrome(t, version, &downloads)
			u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				if name == "busy during download" {
					w.active = true
				}
				return release.RoundTrip(r)
			})
			u.automatic(t.Context(), outside)
			status := u.snapshot()
			if u.executable() != u.image || w.browser == nil || w.maintenance {
				t.Fatal("image lost", status)
			}
			switch name {
			case "manual", "blocked":
				if requests != 0 || u.firstStartPending != (name == "blocked") {
					t.Fatal("unexpected automatic check", status)
				}
				return
			case "offline":
				if requests != 0 || status["lastError"] != "VPN_UNAVAILABLE" {
					t.Fatal("failed VPN check", status)
				}
			case "busy during download":
				if downloads != 1 || u.read().Staged == nil || status["lastError"] != "BUSY_WINDOW_SKIPPED" {
					t.Fatal("expected staged candidate", status)
				}
			case "wrong version":
				if downloads != 1 || status["lastError"] != "BROWSER_UPDATE_FAILED" {
					t.Fatal("expected rollback", status)
				}
			default:
				if requests != 1 || downloads != 0 || status["lastError"] != nil {
					t.Fatal("unnecessary replacement", status)
				}
			}
			w.active = false
			w.metadata.(*fixture).offline.Store(false)
			again := withFirstStart(t, u)
			if again.firstStartPending || again.executable() != u.image {
				t.Fatal("first start was not recorded")
			}
		})
	}
}

// synctest starts on Saturday 2000-01-01. Advance into a real weekday
// maintenance window and let the worker become busy during the download.
func TestMaintenanceClaimsOnlyOneWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(48 * time.Hour)
		u := newTestUpdater(t)
		u.cfg.Timezone = "UTC"
		u.cfg.Time = "00:00"
		u.cfg.Weekday = 1
		u.cfg.Enabled = true
		u.cfg.Automatic = true
		u.cfg.WindowMs = 60000
		u.cfg.PollIntervalMs = 10
		n := 0
		fixture := fakeChrome(t, "152.1.2.3", &n)
		u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
			response, err := fixture.RoundTrip(r)
			if n > 0 {
				u.w.mu.Lock()
				u.w.active = true
				u.w.mu.Unlock()
			}
			return response, err
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); u.schedule(ctx) }()
		time.Sleep(50 * time.Millisecond)
		cancel()
		<-done
		m := u.read()
		if n != 1 || m.Active.Version != "image" || m.Staged == nil || m.Window == nil || *m.Window != "2000-01-03" || u.snapshot()["lastError"] != "BUSY_WINDOW_SKIPPED" {
			t.Fatalf("unexpected maintenance result: downloads=%d, snapshot=%+v", n, u.snapshot())
		}
		again, err := newUpdater(u.w, u.root)
		if err != nil {
			t.Fatal(err)
		}
		again.transport = u.transport
		again.cfg = u.cfg
		u.w.active = false
		again.automatic(t.Context(), time.Now())
		if n != 1 || again.snapshot()["lastError"] != "BUSY_WINDOW_SKIPPED" || again.executable() != m.Active.Path {
			t.Fatal("already claimed maintenance window repeated after restart")
		}
	})
}

type unclosableBrowser struct{ session }

func (unclosableBrowser) Close() error { return io.ErrClosedPipe }

func TestMaintenanceAbortsOnTeardownFailure(t *testing.T) {
	u := newTestUpdater(t)
	old := u.read().Active
	u.w.browser = unclosableBrowser{}
	if err := u.activate(t.Context(), installation{"image", "/candidate"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if u.w.browser != nil || u.w.maintenance || len(u.w.slot) > 0 || u.read().Active != old {
		t.Fatal("failed teardown left maintenance state behind")
	}
}

func TestMaintenanceRecoveryCancellation(t *testing.T) {
	u := newTestUpdater(t)
	pending, stop := context.WithCancel(t.Context())
	defer stop()
	u.cancel = stop
	u.done = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := u.w.recoverTunnel(ctx, first, "192.0.2.1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if pending.Err() == nil || u.w.metadata.(*fixture).rotations.Load() != 0 {
		t.Fatal("recovery raced update cleanup")
	}
	close(u.done)
	u.w.updates = nil
	if u.w.interruptUpdates() != nil {
		t.Fatal("worker without updates requested maintenance cleanup")
	}
}

func TestMaintenanceRetainsImageAcrossSymlinkChanges(t *testing.T) {
	u := newTestUpdater(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "browser")
	if err := os.Symlink(u.image, link); err != nil {
		t.Fatal(err)
	}
	u.w.cfg.Browser.ExecutablePath = link
	running, err := newUpdater(u.w, u.root)
	if err != nil {
		t.Fatal(err)
	}
	if err = checkImage(filepath.Join(dir, "missing"), link); err == nil {
		t.Fatal("invalid update root accepted")
	}
	managed := filepath.Join(u.root, "installations", "150.1.2.3")
	if err = os.MkdirAll(managed, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(managed, "chrome")
	if err = os.WriteFile(executable, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(executable, link); err != nil {
		t.Fatal(err)
	}
	if _, err = newUpdater(u.w, u.root); err == nil {
		t.Fatal("managed image accepted on reload")
	}
	running.prune(running.read())
	if !usable(executable) || running.snapshot()["lastError"] != "BROWSER_CLEANUP_FAILED" {
		t.Fatal("pruning did not protect the configured image")
	}
}

func TestNextWindow(t *testing.T) {
	cfg := config.Updates{Enabled: true, Automatic: true, Timezone: "Europe/Rome", Weekday: 4, Time: "07:00", WindowMs: 900000}
	before := time.Date(2026, 3, 26, 5, 45, 0, 0, time.UTC)
	date := "2026-03-26"
	for _, tc := range []struct {
		now   time.Time
		last  *string
		start string
		wait  time.Duration
	}{
		{before, nil, "2026-03-26T07:00:00+01:00", 15 * time.Minute},
		{before.Add(20 * time.Minute), nil, "2026-03-26T07:00:00+01:00", 0},
		{before.Add(20 * time.Minute), &date, "2026-04-02T07:00:00+02:00", 167*time.Hour - 5*time.Minute},
		{before.Add(30 * time.Minute), nil, "2026-04-02T07:00:00+02:00", 167*time.Hour - 15*time.Minute},
		{before.AddDate(0, 0, 3), nil, "2026-04-02T07:00:00+02:00", 95*time.Hour + 15*time.Minute},
	} {
		got := nextWindow(cfg, tc.last, tc.now).(object)
		if got["startsAt"] != tc.start || got["inMs"] != tc.wait.Milliseconds() || window(cfg, tc.now.Add(tc.wait)) == "" {
			t.Fatalf("wrong maintenance window at %v: %v", tc.now, got)
		}
	}
	cfg.Automatic = false
	if nextWindow(cfg, nil, before) != nil {
		t.Fatal("manual mode advertised automatic activation")
	}
	cfg.Automatic = true
	cfg.Timezone = "Invalid/Zone"
	if nextWindow(cfg, nil, before) != nil {
		t.Fatal("invalid timezone produced a window")
	}
}

func TestSkippedMaintenanceStart(t *testing.T) {
	cfg := config.Updates{Enabled: true, Automatic: true, Timezone: "Africa/Cairo", Weekday: 5, Time: "00:00", WindowMs: 900000}
	// Cairo jumps from Thursday 23:59 to Friday 01:00 on April 24.
	before := time.Date(2026, 4, 23, 12, 0, 0, 0, time.UTC)
	got := nextWindow(cfg, nil, before).(object)
	start := before.Add(time.Duration(got["inMs"].(int64)) * time.Millisecond)
	if got["startsAt"] != "2026-05-01T00:00:00+03:00" || got["endsAt"] != "2026-05-01T00:15:00+03:00" ||
		window(cfg, before.Add(10*time.Hour)) != "" || window(cfg, start) != "2026-05-01" {
		t.Fatal(got)
	}
}

func TestMaintenanceEndsByLocalMidnight(t *testing.T) {
	cfg := config.Updates{Enabled: true, Automatic: true, Timezone: "Asia/Jerusalem", Weekday: 5, Time: "01:00", WindowMs: 23 * 3600000}
	// The clock advances one hour during this Friday's window.
	midnight := time.Date(2026, 3, 27, 21, 0, 0, 0, time.UTC)
	inside := midnight.Add(-time.Millisecond)
	got := nextWindow(cfg, nil, inside).(object)
	if got["endsAt"] != "2026-03-28T00:00:00+03:00" || window(cfg, inside) != "2026-03-27" || window(cfg, midnight) != "" {
		t.Fatal(got)
	}
}

func TestMaintenanceWindowMillisecondBoundary(t *testing.T) {
	cfg := config.Updates{Enabled: true, Automatic: true, Timezone: "Europe/Rome", Weekday: 4, Time: "07:00", WindowMs: 1500}
	start := time.Date(2026, 1, 8, 6, 0, 0, 0, time.UTC)
	end := start.Add(1500 * time.Millisecond)
	inside := end.Add(-time.Nanosecond)
	open := nextWindow(cfg, nil, inside).(object)
	if open["endsAt"] != "2026-01-08T07:00:01.5+01:00" || open["inMs"] != int64(0) || window(cfg, inside) != "2026-01-08" {
		t.Fatal(open)
	}
	next := nextWindow(cfg, nil, end).(object)
	if next["startsAt"] != "2026-01-15T07:00:00+01:00" || window(cfg, end) != "" {
		t.Fatal(next)
	}
}

func TestCheckStagedPreservesSession(t *testing.T) {
	u := newTestUpdater(t)
	w := u.w
	ctx := t.Context()
	active := &fixture{}
	w.cfg.Browser.NetworkIdleTimeMs, w.cfg.Browser.NetworkIdleTimeoutMs = 80, 600
	w.browser, w.readiness = active, ""
	w.exit, _ = active.Check(ctx, "browser", false)
	w.sessionExit = w.exit
	info, err := exec.CommandContext(ctx, u.image, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	version := strings.Fields(string(info))[1]
	path := filepath.Join(u.root, "installations", version, "fixture", "chrome")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec /usr/bin/chromium \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	date := "2026-12-31"
	m := u.read()
	m.Staged = &installation{version, path}
	m.Window = &date
	if err := u.save(m); err != nil {
		t.Fatal(err)
	}
	u.lastError = "BROWSER_WEBGL_FAILED"
	if err := u.recordLocked(updateResult{Operation: "scheduled", Version: version}); err != nil {
		t.Fatal(err)
	}
	last := u.lastUpdate
	cmd := command{Command: "check-staged"}
	w.slot <- struct{}{}
	_, err = w.dispatch(ctx, cmd)
	code(t, err, "MAINTENANCE_BUSY")
	<-w.slot
	w.active = true
	_, err = w.dispatch(ctx, cmd)
	code(t, err, "MAINTENANCE_BUSY")
	w.active = false
	result, err := w.dispatch(ctx, cmd)
	if err != nil || result["compatible"] != true || result["activated"] != false || result["staged"].(browser.Compatibility).Version != version {
		t.Fatal(result, err)
	}
	u.state.Staged = &installation{"1.2.3.4", path}
	_, err = w.dispatch(ctx, cmd)
	code(t, err, "BROWSER_VERSION_MISMATCH")
	u.state.Staged = m.Staged
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, err = w.dispatch(ctx, cmd)
	code(t, err, "BROWSER_CHECK_FAILED")
	if u.read() != m || u.lastUpdate != last || u.lastError != "BROWSER_WEBGL_FAILED" || w.browser != active ||
		active.closes.Load() != 0 || w.status()["ready"] != true || len(w.slot) != 0 || u.cancel != nil || u.phase != "idle" {
		t.Fatal("preview changed the running session, schedule or previous update result")
	}
	reloaded, err := newUpdater(w, u.root)
	if err != nil || reloaded.lastError != u.lastError || *reloaded.read().Window != date || *reloaded.read().Staged != *m.Staged {
		t.Fatal("preview changed persisted state", err)
	}
}
