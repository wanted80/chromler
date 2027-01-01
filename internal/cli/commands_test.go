package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/wanted80/chromler"
)

// Exercise the actual command entry points without sharing process streams
// with other tests. The Docker executable, if used, is always the fixture.
func streams(t *testing.T, input string, call func() error) (string, error) {
	t.Helper()
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	check(t, err)
	defer stdin.Close()
	_, err = stdin.WriteString(input)
	check(t, err)
	_, err = stdin.Seek(0, 0)
	check(t, err)
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	check(t, err)
	defer stdout.Close()
	in, out := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = in, out }()
	os.Stdin, os.Stdout = stdin, stdout
	result := call()
	body, err := os.ReadFile(stdout.Name())
	check(t, err)
	return string(body), result
}

func TestCommandReferenceAndInvalidArguments(t *testing.T) {
	f := newFixture(t)
	if err := Run([]string{"--dir=/", "status"}); ExitCode(err) != 2 {
		t.Fatal("invalid --dir accepted")
	}
	for _, item := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "swap-pools"},
		{[]string{"help", "config"}, "--effective"},
		{[]string{"crawl", "--help"}, "--allow-origin"},
		{[]string{"--version"}, chromler.Version},
		{[]string{"config", "list"}, "vpns.browser.provider"},
		{[]string{"config", "describe", "debug.enabled"}, "boolean"},
		{[]string{"config", "example"}, string(chromler.Example)},
	} {
		out, err := streams(t, "", func() error { return f.command(item.args...) })
		check(t, err)
		if !strings.Contains(out, item.want) || strings.Contains(out, "\033") {
			t.Fatalf("bad output for %v", item.args)
		}
	}
	for _, args := range [][]string{
		{"--dir"}, {"unknown"}, {"config", "show", "extra"}, {"config", "set", "debug.enabled"},
		{"config", "describe", "nonexistent"}, {"install", "--image", "x", "--build", "."},
		{"install", "--http-only", "--provider", "airvpn"}, {"prune-images", "--older-than", "0"},
		{"browser"}, {"browser", "status", "--outside-window"}, {"check", "other"},
		{"apply", "--bad-option"}, {"crawl", "--allow-origin", "https://catalog.example", "https://catalog.example", "--extra-block-status", "NaN"},
		{"crawl", "https://catalog.example", "--allow-origin", "https://catalog.example", "--response-type", "text"},
		{"crawl", "https://catalog.example", "--allow-origin", "https://catalog.example", "--expected-selector", strings.Repeat("x", 16<<10)},
	} {
		if err := f.command(args...); ExitCode(err) != 2 {
			t.Fatalf("expected usage failure for %s, got %v", args[0], err)
		}
	}
	if ExitCode(nil) != 0 || ExitCode(os.ErrPermission) != 4 {
		t.Fatal("wrong process exit category")
	}
}

func TestExplicitEmptyTargets(t *testing.T) {
	for _, args := range [][]string{
		{"--dir", "", "stop"}, {"--dir=", "stop"}, {"stop", "--dir="},
		{"install", "--image="}, {"install", "--build", ""}, {"install", "--bin-dir="},
		{"update", "--yes", ""},
	} {
		var o options
		if ready, err := o.parse(args); ready || ExitCode(err) != 2 {
			t.Errorf("accepted an empty target in %q: %v", args, err)
		}
	}
}

func TestDecimalCommandLimits(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.ok("prune-images", "--older-than=010", "--force")
	if got := f.read("prune"); got != "image prune --filter until=10h --force\n" {
		t.Fatalf("wrong daemon-wide retention filter %q", got)
	}
	crawl := []string{"crawl", "https://catalog.example/", "--allow-origin=https://catalog.example"}
	f.ok(append(crawl, "--timeout-ms=01000")...)
	var body struct{ TimeoutMs int }
	check(t, json.Unmarshal([]byte(f.read("crawl-body")), &body))
	if body.TimeoutMs != 1000 {
		t.Fatalf("submitted timeout %d", body.TimeoutMs)
	}
	for _, value := range []string{"0", "0x1000", "0b1000", "0o1000", "18446744073709551616"} {
		for _, args := range [][]string{
			{"prune-images", "--older-than", value},
			append(crawl, "--timeout-ms", value),
		} {
			var o options
			if ready, err := o.parse(args); ready || ExitCode(err) != 2 {
				t.Errorf("accepted %q: %v", args, err)
			}
		}
	}
	for _, value := range []string{"999", "4294967296"} {
		var o options
		if ready, err := o.parse(append(crawl, "--timeout-ms", value)); ready || ExitCode(err) != 2 {
			t.Errorf("accepted out-of-range timeout %q", value)
		}
	}
}

func TestRejectAmbiguousDeploymentSelectors(t *testing.T) {
	for _, args := range [][]string{
		{"--dir", "/one", "--dir=/two", "uninstall"},
		{"uninstall", "--dir=/one", "--dir", "/two"},
		{"--dir=/one", "down", "--dir=/two", "--remove-orphans"},
		{"--dir=/one", "update", "--dir=/one"},
	} {
		var o options
		if ready, err := o.parse(args); ready || ExitCode(err) != 2 {
			t.Errorf("accepted multiple deployment selectors in %q", args)
		}
	}
	var o options
	ready, err := o.parse([]string{"crawl", "https://catalog.example", "--dir=/one", "--allow-origin=https://catalog.example",
		"--allow-origin=https://other.example", "--extra-block-status=406", "--extra-block-status=522"})
	if err != nil || !ready || o.dir != "/one" || !strings.Contains(string(o.request), `"extraBlockStatuses":[406,522]`) {
		t.Fatalf("single selector or repeatable flags rejected: %v", err)
	}
}

func TestExplicitEmptyVPNOptions(t *testing.T) {
	for _, name := range []string{"provider", "country", "wireguard", "http-provider", "http-country", "http-wireguard"} {
		for _, only := range []bool{false, true} {
			args := []string{"install", "--non-interactive"}
			if only {
				args = append(args, "--http-only")
			}
			var o options
			if ready, err := o.parse(append(args, "--"+name+"=")); ready || ExitCode(err) != 2 {
				t.Errorf("accepted explicit empty --%s with %q", name, args)
			}
		}
	}
	f := newFixture(t)
	args := f.installArgs("fixture", "--http-provider=airvpn", "--http-wireguard", "")
	if err := f.command(args...); ExitCode(err) != 2 || exists(f.path(".env")) {
		t.Fatalf("empty file path reused browser credentials: %v", err)
	}
	f.install("--http-provider=airvpn")
	if !strings.Contains(f.read("deployment/.env"), "HTTP_WIREGUARD_CONFIG=\n") {
		t.Fatal("omitting the HTTP file should retain credential sharing")
	}
}

func TestCommandStartFailures(t *testing.T) {
	f := newFixture(t)
	f.install()
	t.Setenv("VISUAL", f.path("missing-editor"))
	if err := f.command("config", "edit"); ExitCode(err) != 4 {
		t.Fatalf("missing editor did not return an I/O failure: %v", err)
	}
	t.Setenv("PATH", f.dir)
	if err := f.command("status"); ExitCode(err) != 4 {
		t.Fatalf("missing Docker did not return an I/O failure: %v", err)
	}
	check(t, os.WriteFile(f.path("docker"), []byte("#!/bin/sh\nexit 1\n"), 0755))
	for _, run := range []func() error{
		func() error { return f.command("status") },
		func() error { return f.compose("ps") },
	} {
		if err := run(); ExitCode(err) != 5 {
			t.Errorf("Docker exit status lost: %v", err)
		}
	}
}

func TestBrokenConfiguration(t *testing.T) {
	f := newFixture(t)
	f.install()
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "false")
	f.fail("config", "edit")
	t.Setenv("EDITOR", "")
	f.write("vi", "#!/bin/sh\nexit 0\n")
	check(t, os.Chmod(filepath.Join(f.root, "vi"), 0755))
	f.ok("config", "edit")
	f.write("deployment/config.jsonc", "// broken\n{")
	f.fail("validate")
	f.fail("config", "show", "--effective")
	f.fail("config", "set", "debug.enabled", "true")
	f.write("deployment/config.jsonc", `{"debug":false}`)
	f.fail("config", "set", "debug.enabled", "true")
	f.write("deployment/config.jsonc", `{}`)
	out, err := streams(t, "", func() error { return f.command("config", "unset", "debug.enabled") })
	if ExitCode(err) != 3 || out != "" || f.read("deployment/config.jsonc") != "{}" {
		t.Fatal("removing an absent setting concealed invalid configuration")
	}
	f.write("deployment/config.jsonc", string(chromler.Example))
	f.fail("config", "set", "debug.enabled", strings.Repeat("x", 257<<10))
	for _, name := range []string{"config.example.jsonc", "config.schema.json"} {
		f.remove("deployment/" + name)
		check(t, os.Mkdir(f.path(name), 0700))
	}
	f.fail("config", "example")
	f.fail("config", "list")
}

func TestResolveDeploymentAndLock(t *testing.T) {
	f := newFixture(t)
	t.Chdir(f.root)
	t.Setenv("HOME", f.root)
	t.Setenv("XDG_DATA_HOME", "relative")
	d, err := resolveDeployment("", true, os.Executable)
	check(t, err)
	if d.dir != filepath.Join(f.root, ".local/share/chromler") {
		t.Fatal("did not use default user directory")
	}
	t.Setenv("XDG_DATA_HOME", f.root)
	d, err = resolveDeployment("", true, os.Executable)
	check(t, err)
	if d.dir != filepath.Join(f.root, "chromler") {
		t.Fatal("did not use XDG data directory")
	}
	f.write("compose.yaml", "")
	f.write(".env", "")
	d, err = resolveDeployment("", false, os.Executable)
	check(t, err)
	if d.dir != f.root {
		t.Fatal("unmanaged checkout not found")
	}
	for _, path := range []string{"/", "bad\nname"} {
		if _, err := resolveDeployment(path, false, os.Executable); err == nil {
			t.Error("accepted invalid deployment")
		}
	}
	f.install()
	exe := filepath.Join(f.bin, "chromler")
	dir, err := installedDirectory(exe)
	check(t, err)
	if dir != f.dir {
		t.Fatal("installed location lost")
	}
	lock, err := f.lock()
	check(t, err)
	defer lock.Close()
	f.fail("start")
	f.fail("config", "set", "debug.enabled", "true")
	f.fail("update", "fixture")
	f.fail("uninstall")
	f.absent(" stop ", "down --remove-orphans")
	for _, record := range []string{"", "relative", "/bad\nrecord"} {
		f.write("bin/.chromler-deployment", record)
		if _, err := installedDirectory(exe); ExitCode(err) != 3 {
			t.Error("accepted corrupt deployment record")
		}
	}
}

func TestConfigReferenceAndEditor(t *testing.T) {
	f := newFixture(t)
	f.install()
	t.Setenv("VISUAL", filepath.Join(f.root, "editor"))
	f.write("editor", "#!/bin/sh\nset -eu\nprintf '%s' \"$1\" >\"$FIXTURE/edited-path\"\n")
	check(t, os.Chmod(filepath.Join(f.root, "editor"), 0755))
	f.ok("config", "edit")
	for _, item := range []struct {
		args []string
		want string
	}{
		{[]string{"config"}, f.path("config.jsonc") + "\n"},
		{[]string{"config", "show"}, f.read("deployment/config.jsonc")},
		{[]string{"config", "get", "debug.enabled"}, "false\n"},
	} {
		out, err := streams(t, "", func() error { return f.command(item.args...) })
		check(t, err)
		if out != item.want {
			t.Fatalf("incorrect configuration output for %v", item.args)
		}
	}
	if f.read("edited-path") != f.path("config.jsonc") {
		t.Fatal("editor received the wrong path")
	}
	original := f.read("deployment/config.jsonc")
	check(t, os.Chmod(f.path("config.jsonc"), 0640))
	f.ok("config", "unset", "debug.enabled")
	if f.read("deployment/config.jsonc") != original {
		t.Fatal("unsetting an absent field edited config")
	}
	f.ok("config", "set", "debug.enabled", "true")
	info, err := os.Stat(f.path("config.jsonc"))
	check(t, err)
	if info.Mode().Perm() != 0640 {
		t.Fatal("config edits changed file permissions")
	}
	f.write("deployment/config.schema.json", "{}")
	f.fail("config", "list")
	f.write("deployment/config.jsonc", strings.Repeat(" ", (256<<10)+1))
	f.fail("config", "show", "--effective")
	f.fail("validate")
}

func TestRestartAndTargetedApply(t *testing.T) {
	f := newFixture(t)
	f.install("--http-provider", "airvpn")
	f.fail("restart")
	f.write("vpn-running", "")
	f.write("settings-missing", "")
	f.fail("restart", "http")
	f.absent(" restart ", " stop ")
	f.remove("settings-missing")
	f.write("worker-running", "")
	f.ok("restart", "browser")
	f.assertLog("stop worker", "restart --no-deps vpn", "--no-recreate", "--force-recreate", "check-vpn --role=browser")
	f.write("compose-log", "")
	f.ok("restart", "http")
	f.assertLog("restart --no-deps http-vpn", "--no-recreate", "check-vpn --role=http")
	f.absent(" stop ", "--force-recreate")
	for _, target := range []string{"debug", "chromler"} {
		f.write("compose-log", "")
		f.ok("apply", target)
		f.assertLog("exec -T vpn /gluetun-entrypoint healthcheck", "--force-recreate", "check-vpn --role=browser")
		f.absent(" stop ", "browser-vpn-config")
	}
}

func TestHostMaintenanceCommands(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.ok("pull")
	f.ok("browser", "download")
	f.ok("browser", "status")
	f.ok("browser", "update", "--outside-window")
	f.ok("browser", "rollback")
	f.ok("logs", "http-vpn")
	f.ok("logs")
	f.ok("stop")
	f.ok("down", "--remove-orphans", "--prune-images")
	f.ok("prune-images", "--older-than", "24", "--all", "--force")
	f.assertLog("pull vpn-config vpn worker http-vpn-config http-vpn", "operator update --download-only", "operator status", "operator update --outside-window", "operator rollback", "logs --follow --tail 100 http-vpn", "logs --follow --tail 100 worker vpn http-vpn", "stop worker vpn http-vpn", "down --remove-orphans")
	if f.read("prune") != "image prune --filter until=168h\nimage prune --filter until=24h --all --force\n" {
		t.Fatal("pruning scope changed")
	}
}

func TestPrivilegedUpdatePreservesOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires an isolated root test container")
	}
	f := newFixture(t)
	f.install()
	files := []string{f.path(".env"), f.path("config.jsonc"), f.path(".chromler-executable"), filepath.Join(f.bin, receipt), filepath.Join(f.bin, "chromler")}
	for _, path := range files {
		err := os.Chown(path, 14001, 14002)
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) {
			t.Skip("UID mapping unavailable")
		}
		check(t, err)
	}
	f.ok("config", "set", "debug.enabled", "true")
	f.ok("update", "fixture")
	for _, path := range files {
		info, err := os.Stat(path)
		check(t, err)
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Uid != 14001 || stat.Gid != 14002 {
			t.Errorf("privileged update changed the owner of %s", path)
		}
	}
}
