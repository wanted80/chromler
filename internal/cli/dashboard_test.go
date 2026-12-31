package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/sys/unix"
)

const sampleSnapshot = `{
 "browserProvider":"airvpn","httpProvider":"mullvad","httpEnabled":true,
 "debugEnabled":true,"pollIntervalMs":2000,
 "status":{
 "workerVersion":"1.4.1","browserVersion":"152.0.7999.0","ready":true,"coolingSites":1,
 "browserProfile":{"id":"windows-nl","locale":"nl-NL","timezone":"Europe/Amsterdam"},
 "vpnMetadata":{
 "browser":{"healthy":true,"verified":true,"country":"Netherlands","exitIp":"192.0.2.1"},
 "http":{"healthy":true,"verified":false,"source":"gluetun","country":"Sweden","exitIp":"192.0.2.2"}},
 "active":false,"queued":3,"completed":142,"failed":2,"maintenance":{"phase":"idle"},
 "lastSuccessfulCrawl":{"elapsedMs":600,"headersMs":140,"waitingMs":50,"upstreamStatus":200}},
 "observations":{"latest":{"url":"https://catalog.example/","phase":"completed","resources":{"requested":3,"responses":3,"failed":0},"outcome":{"code":"SUCCESS"}}}
}`

func TestDashboard(t *testing.T) {
	var data snapshot
	check(t, json.Unmarshal([]byte(sampleSnapshot), &data))
	for _, color := range []bool{false, true} {
		m := newDashboard(t.Context(), deployment{}, color)
		for _, size := range [][2]int{{80, 19}, {40, 22}, {28, 9}, {12, 5}, {2, 2}} {
			width, height := size[0], size[1]
			m.Update(tea.WindowSizeMsg{Width: width, Height: height})
			m.Update(statusMessage{data: data})
			view := m.View()
			if !view.AltScreen || lipgloss.Width(view.Content) > width || lipgloss.Height(view.Content) > height {
				t.Fatalf("layout exceeds %dx%d: %q", width, height, view.Content)
			}
			if !color && strings.Contains(view.Content, "\033") {
				t.Fatal("unexpected escape sequence with color disabled")
			}
			if width == 80 {
				if !color {
					t.Log("\n" + view.Content)
				}
				for _, value := range []string{"Verified", "Healthy (Gluetun)", "Ready", "142", "Waiting", "Europe/Amsterdam", "Quit"} {
					if !strings.Contains(view.Content, value) {
						t.Errorf("missing dashboard value %s", value)
					}
				}
			}
		}
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 18})
		_, cmd := m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
		if m.tab != diagnosticsTab || cmd == nil {
			t.Fatal("did not request diagnostics")
		}
		m.Update(statusMessage{data: data, tab: diagnosticsTab})
		if !strings.Contains(m.View().Content, "catalog.example") {
			t.Fatal("missing diagnostic outcome")
		}
		if !color {
			t.Log("\n" + m.View().Content)
		}
		m.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
		if m.tab != overviewTab {
			t.Fatal("did not return to overview")
		}
		_, cmd = m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
		if cmd == nil {
			t.Fatal("missing quit command")
		}
	}
}

func TestVPNLabels(t *testing.T) {
	message := "failed"
	v := vpnStatus{Healthy: true, Source: "gluetun"}
	if v.label("browser", true) != "Awaiting verification" || v.label("http", true) != "Healthy (Gluetun)" {
		t.Fatal("reported local evidence as independent verification")
	}
	v.Verified = true
	if v.label("browser", true) != "Verified" || v.label("http", true) != "Verified" {
		t.Fatal("missing verification")
	}
	v.FailureReason = &message
	if v.label("http", true) != "Verification failed" || v.label("http", false) != "Disabled" {
		t.Fatal("stale verification hid failure")
	}
}

func TestDashboardUnavailableAndLegacySnapshots(t *testing.T) {
	var data snapshot
	check(t, json.Unmarshal([]byte(`{"status":{"active":true,"sites":{"example":{"retryAt":4102444800000}}}}`), &data))
	view := strings.Join(data.overview(palette(false), 76), "\n")
	for _, value := range []string{"Crawling", "Disabled", "Unavailable", "1", "—"} {
		if !strings.Contains(view, value) {
			t.Fatalf("dashboard omitted %q", value)
		}
	}
	if !strings.Contains(data.observations(palette(false), 76)[0], "disabled") {
		t.Fatal("missing disabled state")
	}
	data.DebugEnabled = true
	if !strings.Contains(data.observations(palette(false), 76)[0], "unavailable") {
		t.Fatal("missing offline state")
	}
	if strings.Contains(text("test\033[31m"), "\033") {
		t.Fatal("unsanitized terminal data")
	}
	if palette(false).badge("Verification failed") == "" {
		t.Fatal("failed exit status missing")
	}
	m := newDashboard(t.Context(), deployment{}, false)
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 8})
	data.PollIntervalMs = 1000
	_, tick := m.Update(statusMessage{data: data})
	if next, ok := tick().(pollMessage); !ok || int(next) != m.generation {
		t.Fatal("poll timer lost the current generation")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.page.AtTop() {
		t.Fatal("down arrow did not scroll")
	}
}

func TestStatusAndRefresh(t *testing.T) {
	f := newFixture(t)
	f.install()
	show := func() string {
		out, err := streams(t, "", func() error { return f.command("status") })
		check(t, err)
		return out
	}
	if !strings.Contains(show(), "Worker stopped") {
		t.Fatal("missing stopped state")
	}
	f.write("worker-running", "")
	f.write("dashboard", sampleSnapshot)
	if out := show(); !strings.Contains(out, "Verified") || strings.Contains(out, "\033") {
		t.Fatal("missing plain status")
	}
	m := newDashboard(t.Context(), f.deployment, false)
	p, err := f.project("")
	check(t, err)
	m.project = p
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 23})
	load := m.Init()
	if load == nil {
		t.Fatal("dashboard did not request a snapshot")
	}
	_, queued := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if queued != nil || m.tab != diagnosticsTab {
		t.Fatal("parallel refresh started")
	}
	_, next := m.Update(load())
	if next == nil || m.available {
		t.Fatal("did not reject overview result after switching tabs")
	}
	m.Update(next())
	f.assertLog("dashboard-data --observe")
	if !strings.Contains(m.View().Content, "catalog.example") {
		t.Fatal("missing observed result")
	}
	generation := m.generation
	f.write("dashboard", "invalid")
	_, next = m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
	m.Update(next())
	if !strings.Contains(m.View().Content, "Worker unavailable") {
		t.Fatal("malformed status displayed as current")
	}
	if _, next = m.Update(pollMessage(generation)); next != nil {
		t.Fatal("old timer refreshed the dashboard")
	}
	if _, next = m.Update(pollMessage(m.generation)); next == nil {
		t.Fatal("did not schedule a refresh")
	}
	f.remove("dashboard")
	f.fail("status")
	if _, err := streams(t, "", func() error { return f.command("dashboard") }); ExitCode(err) != 2 {
		t.Fatal("dashboard started without a terminal")
	}
}

func TestDashboardQuitBeforeRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	m := newDashboard(ctx, deployment{}, false)
	m.tab = resourcesTab
	read := m.Init()
	cancel()
	if read() != nil {
		t.Fatal("late refresh used the closed dashboard")
	}
}

func TestDashboardSnapshotBudget(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.ok("config", "set", "debug.httpTimeoutMs", "20000")
	p, err := f.project("")
	check(t, err)
	status := f.snapshotBudget(p, false)
	if status <= statusTimeoutMs*time.Millisecond || f.snapshotBudget(p, true) != status+20*time.Second {
		t.Fatal("snapshot deadline must cover Docker, status and the configured diagnostic timeout")
	}
	f.write("deployment/config.jsonc", "broken")
	if f.snapshotBudget(p, true) != status || f.snapshotBudget(project{}, true) != status {
		t.Fatal("a missing or invalid local config should still allow a bounded worker query")
	}
	f.remove("deployment/config.jsonc")
	check(t, unix.Mkfifo(f.path("config.jsonc"), 0600))
	if f.snapshotBudget(p, true) != status {
		t.Fatal("a replaced config mount should not stall dashboard polling")
	}
}

func TestHelpLayout(t *testing.T) {
	for _, width := range []int{24, 38, 46, 52, 60, 80} {
		plain := helpText(palette(false), width)
		if width == 80 {
			t.Log("\n" + plain)
		}
		if lipgloss.Width(plain) > width || strings.Contains(plain, "\033") || !strings.Contains(plain, "swap-pools") {
			t.Fatalf("incorrect plain help at width %d: %s", width, plain)
		}
		if !strings.Contains(helpText(palette(true), width), "\033") {
			t.Fatal("missing TTY styles")
		}
	}
}
