package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/vpn"
)

func TestPreviewApplyAndStagedCheck(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("compose-log", "")
	if exists(filepath.Join(f.root, "volume-owner")) {
		f.remove("volume-owner")
	}
	preview := f.outputFor("apply", "--dry-run")
	if !strings.Contains(preview, "Stop http-vpn") || !strings.Contains(preview, "Recreate vpn and worker") ||
		strings.Index(preview, "Stop http-vpn") > strings.Index(preview, "Recreate vpn") {
		t.Fatal(preview)
	}
	if s := f.outputFor("apply", "http", "--dry-run"); !strings.Contains(s, "release the http") || strings.Contains(s, "worker") {
		t.Fatal(s)
	}
	for _, group := range []string{"chromler", "debug"} {
		if s := f.outputFor("apply", "--dry-run", group); !strings.Contains(s, "recreate worker") || strings.Contains(s, "http-vpn") {
			t.Fatal(s)
		}
	}
	f.absent(" run ", " up ", " stop ", " exec ", " restart ")
	if exists(filepath.Join(f.root, "volume-owner")) {
		t.Fatal("preview reserved Docker state")
	}
	f.ok("browser", "check", "--staged")
	f.assertLog("exec -T worker /usr/local/bin/chromler operator check-staged")
	f.absent("operator update", "operator rollback")
	for _, args := range [][]string{{"browser", "check"}, {"browser", "status", "--staged"}, {"browser", "check", "--staged", "--outside-window"}, {"config", "diff", "--effective"}, {"config", "diff", "extra"}, {"start", "--dry-run"}} {
		if ExitCode(f.command(args...)) != 2 {
			t.Fatal("invalid options accepted", args)
		}
	}
	f.ok("config", "set", "vpns.http.enabled", "true")
	f.ok("config", "set", "vpns.browser.enabled", "false")
	f.fail("apply", "--dry-run", "chromler")
	if s := f.outputFor("apply", "all", "--dry-run"); !strings.Contains(s, "Stop vpn and worker") || !strings.Contains(s, "Recreate http-vpn") {
		t.Fatal(s)
	}
}

func TestPreviewRetainedVolumes(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("legacy-volumes", "")
	f.write("compose-log", "")
	preview := f.command("apply", "--dry-run")
	apply := f.command("apply")
	if ExitCode(preview) != 3 || ExitCode(apply) != 3 || preview.Error() != apply.Error() ||
		!strings.Contains(preview.Error(), "Retained Compose volumes") {
		t.Fatalf("preview %v, apply %v", preview, apply)
	}
	f.write("legacy-container", f.dir+"\n")
	f.ok("apply", "--dry-run")
	f.absent(" run ", " up ", " stop ", " exec ")
	if exists(filepath.Join(f.root, "volume-owner")) {
		t.Fatal("preview claimed retained volumes")
	}
}

func (f fixture) loadRunningConfig() {
	t := f.t
	t.Helper()
	cfg, err := config.Parse([]byte(f.read("deployment/config.jsonc")))
	check(t, err)
	runtime, err := json.Marshal(cfg)
	check(t, err)
	f.write("runtime-config", string(runtime))
	for name, v := range map[string]config.VPN{"vpn": cfg.VPNs.Browser, "http-vpn": cfg.VPNs.HTTP} {
		settings, err := vpn.ConfiguredSettings(v)
		check(t, err)
		var raw strings.Builder
		for k, value := range settings {
			raw.WriteString(k + "=" + value + "\x00")
		}
		f.write(name+"-settings", raw.String()+"EXTRA_SETTING=NEVER-PRINT\x00")
		record, err := json.Marshal(object{
			"version": 2, "provider": v.Provider, "countries": v.Countries,
			"identity": strings.Repeat("a", 64), "extra": "NEVER-PRINT",
		})
		check(t, err)
		f.write(name+"-applied.json", string(record))
	}
}

func TestLiveConfigDiff(t *testing.T) {
	f := liveFixture(t)
	f.loadRunningConfig()
	diff := func() string { return f.outputFor("config", "diff") }
	if s := diff(); !strings.Contains(s, "No differences") {
		t.Fatal(s)
	}
	f.ok("config", "set", "chromler.browser.softwareRendering", "true")
	f.ok("config", "set", "chromler.exitVerification.expectedIps", `["192.0.2.77"]`)
	f.ok("config", "set", "vpns.http.cities", `["Helsinki"]`)
	f.ok("config", "set", "debug.enabled", "true")
	f.write("compose-log", "")
	s := diff()
	for _, want := range []string{"chromler.browser.softwareRendering  false -> true", "expectedIps  changed (addresses hidden)", "debug.enabled  false -> true", `vpns.http.cities  "" -> "Helsinki"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
	if strings.Contains(s, "192.0.2.77") {
		t.Fatal("printed IP address")
	}
	f.absent("WIREGUARD", " run ", " up ", " stop ", "--observe", "check-vpn")
	f.write("http-vpn-settings", "VPN_SERVICE_PROVIDER=airvpn\x00")
	f.fail("config", "diff")
	f.ok("config", "set", "vpns.http.enabled", "false")
	if s := diff(); !strings.Contains(s, "vpns.http.enabled  true -> false") {
		t.Fatal(s)
	}
	f.write("runtime-config", "unreadable")
	f.fail("config", "diff")
	f.write("runtime-config", `{"chromler":{},"debug":{},"httpStatus":{}}`)
	if s := diff(); !strings.Contains(s, "chromler.browser  unavailable") {
		t.Fatal(s)
	}
	f.write("runtime-config", "{}")
	f.fail("config", "diff")
	f.remove("worker-running")
	f.remove("vpn-running")
	if s := diff(); !strings.Contains(s, "Worker stopped") || !strings.Contains(s, "vpn stopped") {
		t.Fatal(s)
	}
	f.write("deployment/config.jsonc", "{}")
	f.fail("config", "diff")
	f.remove("deployment/config.jsonc")
	f.fail("config", "diff")
}

func TestConfigDiffAppliedCountries(t *testing.T) {
	f := liveFixture(t)
	f.ok("config", "set", "vpns.http.provider", "windscribe")
	f.ok("config", "set", "vpns.http.countries", `["United States","Canada"]`)
	f.ok("config", "set", "vpns.http.regions", `["US East"]`)
	f.loadRunningConfig()
	f.ok("config", "set", "vpns.http.countries", `["ca","us"]`)
	if s := f.outputFor("config", "diff"); !strings.Contains(s, "No differences") {
		t.Fatal("equivalent pool reported as changed", s)
	}
	f.ok("config", "set", "vpns.http.countries", `["United States"]`)
	if s := f.outputFor("config", "diff"); !strings.Contains(s, `vpns.http.countries  ["United States","Canada"] -> ["United States"]`) ||
		strings.Contains(s, "regions") || strings.Contains(s, strings.Repeat("a", 64)) {
		t.Fatal(s)
	}
	f.remove("worker-running")
	f.remove("http-vpn-applied.json")
	f.write("vpn-applied.json", "NEVER-PRINT")
	if s := f.outputFor("config", "diff"); !strings.Contains(s, "vpns.http.countries  applied pool unavailable") ||
		!strings.Contains(s, "vpns.browser.countries  applied pool unavailable") {
		t.Fatal(s)
	}
}

func TestConfigDiffInspectionDeadline(t *testing.T) {
	f := liveFixture(t)
	f.loadRunningConfig()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.projectContext(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("project lookup ignored cancellation: %v", err)
	}
	p, err := f.project("")
	check(t, err)
	for _, name := range monitoredServices {
		f.afterDocker("exec -T "+name+" ", "exec sleep 3")
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		err := f.configDiff(ctx, p, inventory{name: {State: "running"}})
		cancel()
		if ExitCode(err) != 5 || err.Error() != "docker compose exec timed out." || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("%s inspection did not stop at the deadline: %v", name, err)
		}
	}
}

func TestLiveConfigDiffUnavailable(t *testing.T) {
	f := liveFixture(t)
	t.Setenv("FAIL_MATCH", "operator runtime-config")
	f.fail("config", "diff")
	f.remove("worker-running")
	t.Setenv("FAIL_MATCH", "exec -T vpn sh")
	f.fail("config", "diff")
}
