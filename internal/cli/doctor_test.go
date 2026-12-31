package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/wanted80/chromler/internal/config"
)

const pendingUpdate = `{
 "browserProvider":"airvpn","httpEnabled":false,"status":{
 "workerVersion":"1.4.1","browserVersion":"158.0.8127.107","ready":true,
 "maintenance":{"phase":"idle","lastWindow":"2026-12-31","lastError":"BROWSER_WEBGL_FAILED",
 "lastUpdate":{"operation":"scheduled","version":"159.0.8154.112","finishedAt":1798746243396,"reason":"WebGL rendering failed"},
 "previous":{"version":"158.0.8127.88"},"staged":{"version":"159.0.8154.112","executablePath":"NEVER-PRINT"}},
 "vpnMetadata":{"browser":{"healthy":true,"verified":true,"verifiedAt":1798746243396}},
 "recovery":{"phase":"idle","tunnelPhase":"active","origins":{"NEVER-PRINT":{}}},
 "sites":{"NEVER-PRINT":{"retryAt":4102444800000}}}}
`

func TestDoctorBrowserWarning(t *testing.T) {
	f := liveFixture(t)
	f.write("dashboard", pendingUpdate)
	f.remove("http-vpn-running")
	f.ok("config", "set", "vpns.http.enabled", "false")
	for _, args := range [][]string{{"doctor"}, {"doctor", "--json"}, {"status"}, {"status", "--json"}} {
		out := f.outputFor(args...)
		for _, want := range []string{"158.0.8127.107", "159.0.8154.112", "BROWSER_WEBGL_FAILED"} {
			if !strings.Contains(out, want) {
				t.Fatalf("%v missing %q in %s", args, want, out)
			}
		}
		if args[0] == "doctor" && !strings.Contains(strings.ToLower(out), "warning") {
			t.Fatal(out)
		}
	}
	t.Log("\n" + f.outputFor("doctor"))
	f.write("dashboard", strings.Replace(pendingUpdate, "BROWSER_WEBGL_FAILED", "", 1))
	if out := f.outputFor("doctor"); !strings.Contains(out, "awaiting activation") || !strings.Contains(out, "Overall  OK") {
		t.Fatal(out)
	}
	for code, advice := range map[string]string{"BROWSER_DOWNLOAD_TIMEOUT": "downloadTimeoutMs", "BUSY_WINDOW_SKIPPED": "workload", "UNKNOWN": "browser status"} {
		if !strings.Contains(updateAdvice(code), advice) {
			t.Error(code)
		}
	}
	f.absent("check-vpn", "--observe", "operator update", " up ", " stop ")
}

func TestDoctorUnavailable(t *testing.T) {
	f := liveFixture(t)
	failure := func(part string) {
		t.Helper()
		out, err := streams(t, "", func() error { return f.command("doctor", "--json") })
		if err == nil || !json.Valid([]byte(out)) || !strings.Contains(out, part) {
			t.Fatal(part, out, err)
		}
	}
	f.write("detached", "")
	failure("reattach")
	f.remove("detached")
	f.remove("dashboard")
	failure("Cached status unavailable")
	f.write("deployment/config.jsonc", "invalid")
	failure("Invalid config.jsonc")
	f.remove("deployment/config.jsonc")
	failure("Cannot inspect")
	script := strings.Replace(fakeDocker, `"target":"/app/config.jsonc"`, `"target":"/wrong"`, 1)
	check(t, os.WriteFile(filepath.Join(f.root, "docker"), []byte(script), 0755))
	if err := f.command("doctor"); ExitCode(err) != 3 {
		t.Fatal(err)
	}
	f.write("foreign", "")
	failure("ownership")
}

func TestDoctorDegraded(t *testing.T) {
	var cfg config.Config
	cfg.VPNs.Browser.Enabled = true
	w := &workerStatus{ReadinessError: "VPN_UNAVAILABLE"}
	w.Recovery.StateFailed = true
	r := report{Worker: w, Services: inventory{
		"worker":   {State: "running", Health: "unhealthy", OOMKilled: true},
		"vpn":      {State: "running", Health: "starting"},
		"http-vpn": {State: "running", Health: "healthy"},
	}, BrowserProvider: "pending"}
	r.diagnose(cfg)
	raw, err := json.Marshal(r.Checks)
	check(t, err)
	for _, want := range []string{"Unhealthy", "pending or unavailable", "Running but disabled", "out-of-memory", "Missing or read-only", "VPN_UNAVAILABLE", "Cannot persist", "chromler check browser", "provider differs"} {
		if !strings.Contains(string(raw), want) || r.Result != "error" {
			t.Fatal(want, string(raw))
		}
	}
	w.Recovery.StateFailed = false
	w.Recovery.Phase = "waiting"
	cfg.VPNs.HTTP.Enabled = true
	r.Checks = nil
	r.diagnose(cfg)
	raw, err = json.Marshal(r.Checks)
	check(t, err)
	if !strings.Contains(string(raw), "waiting") || !strings.Contains(string(raw), "Applied state differs") {
		t.Fatal(string(raw))
	}
}

func TestDashboardServiceViews(t *testing.T) {
	f := liveFixture(t)
	f.write("dashboard", pendingUpdate)
	m := newDashboard(t.Context(), f.deployment, false)
	api, err := openEngine(t.Context())
	check(t, err)
	defer api.Close()
	m.project, m.api = project{Name: "fixture"}, api
	m.Update(tea.WindowSizeMsg{Width: 88, Height: 23})
	view := func(key, want string) {
		t.Helper()
		_, read := m.Update(tea.KeyPressMsg{Code: rune(key[0]), Text: key})
		m.Update(read())
		if screen := m.View().Content; !strings.Contains(screen, want) || strings.Contains(screen, "NEVER-PRINT") {
			t.Fatalf("%s missing from %s", want, screen)
		}
	}
	t.Setenv("FAIL_MATCH", "context inspect")
	view("3", "50.0%")
	f.write("next-sample", "")
	view("r", "25.0%")
	for _, name := range monitoredServices {
		v := m.resources[name].Usage
		if v == nil || v.CPU == nil || *v.CPU != 25 || v.PIDs != 12 {
			t.Fatalf("incorrect refresh for %s: %+v", name, v)
		}
	}
	f.remove("next-sample")
	view("4", "WebGL rendering failed")
	view("5", "Last verified")
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if m.tab != browserTab {
		t.Fatal("reverse navigation did not restore browser view")
	}
	m.Update(statusMessage{tab: browserTab})
	f.write("foreign", "")
	view("3", "Docker statistics unavailable")
	f.absent("--observe", "check-vpn")
	var data snapshot
	check(t, json.Unmarshal([]byte(`{"status":{"readinessError":"VPN_UNAVAILABLE",
		"vpnMetadata":{"browser":{"failureReason":"unknown country","nextRetryAt":1000000}},
		"recovery":{"phase":"waiting","retryAt":1000000,"lastError":"VPN_RECOVERING"}}}`), &data))
	rows := strings.Join(append(data.overview(theme{}, 80), data.vpnRows(theme{}, 80)...), "\n")
	if !strings.Contains(rows, "VPN_UNAVAILABLE") || !strings.Contains(rows, "unknown country") || strings.Count(rows, "Next retry") != 2 || !strings.Contains(rows, "VPN_RECOVERING") {
		t.Fatal(rows)
	}
}
