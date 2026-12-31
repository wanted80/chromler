package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Perform a fixture-only file change at the end of one successful Docker
// invocation. This gives deterministic tests of stale preflight results.
func (f fixture) afterDocker(pattern, action string) {
	f.t.Helper()
	script := fakeDocker + "\ncase \"$*\" in *\"" + pattern + "\"*)\n" + action + "\n;; esac\n"
	f.write("docker", script)
}

func TestLauncherDiscovery(t *testing.T) {
	f := newFixture(t)
	exe := filepath.Join(f.bin, "chromler")
	self := func() (string, error) { return exe, nil }
	unavailable := func() (string, error) { return "", os.ErrPermission }
	if _, err := resolveDeployment("", false, unavailable); !errors.Is(err, os.ErrPermission) {
		t.Fatal("missing launcher location silently selected another deployment")
	}
	check(t, os.Mkdir(f.bin, 0700))
	f.write("bin/chromler", "initial")
	check(t, f.checkLauncher(f.bin, self))
	if err := f.checkLauncher(f.bin, nil); err == nil {
		t.Fatal("uninstall would remove unregistered launcher")
	}
	if err := f.checkLauncher(f.bin, unavailable); !errors.Is(err, os.ErrPermission) {
		t.Fatal("lost executable lookup failure")
	}
	f.write("bin/.chromler-deployment", "")
	if _, err := resolveDeployment("", false, self); ExitCode(err) != 3 {
		t.Fatal("empty receipt silently selected another deployment")
	}
	f.write("bin/.chromler-deployment", f.dir)
	d, err := resolveDeployment("", false, self)
	check(t, err)
	if d != f.deployment {
		t.Fatal("launcher ignored its receipt")
	}
	if err := verifyLauncher(f.path("absent"), exe); err == nil {
		t.Fatal("disappeared launcher accepted")
	}
	if err := requireEmpty(f.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing installation directory treated as empty")
	}
	if _, err := d.canonicalBin(f.path("absent")); err == nil {
		t.Fatal("missing executable directory accepted")
	}
}

func TestUpgradeLegacyLauncherReceiptPaths(t *testing.T) {
	for _, suffix := range []string{"/deployment/", "/bin/../deployment"} {
		f := newFixture(t)
		f.install()
		f.write("deployment/compose.yaml", "previous runtime")
		legacy := f.root + suffix
		f.write("bin/.chromler-deployment", legacy)
		f.write("bin/chromler", "unmanaged")
		args := []string{"--dir", legacy, "update", "fixture"}
		if err := Run(args); ExitCode(err) != 2 || f.read("bin/.chromler-deployment") != legacy {
			t.Fatalf("mismatched launcher accepted with %s: %v", suffix, err)
		}
		f.write("bin/chromler", f.read("deployment/.chromler-executable"))
		check(t, Run(args))
		if f.read("bin/.chromler-deployment") != f.dir {
			t.Fatal("successful upgrade did not normalize the receipt")
		}
	}
	f := newFixture(t)
	f.install()
	check(t, os.Symlink(f.dir, f.root+"/alias"))
	for _, owner := range []string{f.bin, f.root + "/alias/", "deployment", f.root + "/missing/../deployment"} {
		f.write("bin/.chromler-deployment", owner)
		if err := f.command("update", "fixture"); ExitCode(err) != 2 || f.read("bin/.chromler-deployment") != owner {
			t.Fatalf("unsafe receipt %q accepted: %v", owner, err)
		}
	}
}

func TestManagedConfigWritesUseInstalledParser(t *testing.T) {
	f := newFixture(t)
	f.install()
	t.Setenv("VISUAL", "false")
	f.ok("config", "unset", "chromler.browserUpdates.onFirstStart")
	before := f.read("deployment/config.jsonc")
	f.write("deployment/config.schema.json", `{"properties":{"chromler":{"properties":{"browserUpdates":{}}}}}`)
	f.write("deployment/compose.yaml", "previous runtime")
	f.remove("inspected")
	args := []string{"config", "set", "chromler.browserUpdates", `{"onFirstStart":true}`}
	for _, command := range [][]string{args, {"config", "unset", "chromler.browserUpdates"}, {"config", "edit"}} {
		out, err := streams(t, "", func() error { return f.command(command...) })
		if ExitCode(err) != 3 || out != "" || exists(f.root+"/inspected") || f.read("deployment/config.jsonc") != before {
			t.Fatalf("legacy deployment accepted %q: %v", command, err)
		}
	}
	f.ok("config", "get", "chromler.browserUpdates")
	f.write("deployment/compose.yaml", "compose.yaml")
	f.write("reject-first-start", "")
	out, err := streams(t, "", func() error { return f.command(args...) })
	if err == nil || out != "" || !strings.Contains(f.read("inspected"), "onFirstStart") || f.read("deployment/config.jsonc") != before {
		t.Fatal("published an unsupported nested setting")
	}
	f.remove("reject-first-start")
	f.ok("config", "set", "chromler.browserUpdates", `{"enabled":false}`)
	if f.read("inspected") != f.read("deployment/config.jsonc") {
		t.Fatal("installed parser did not receive the exact edited document")
	}
	f.write("deployment/.env", "CHROMLER_IMAGE=\n")
	f.fail("config", "unset", "chromler.browserUpdates")
	f.write("deployment/.chromler-install", "unknown")
	f.fail("config", "set", "chromler.browserUpdates", "{}")
}

func TestChangingLauncherDuringDockerOperations(t *testing.T) {
	for _, test := range []struct {
		name, match string
		args        []string
	}{
		{"update", "image inspect fixture-vpn", []string{"update", "fixture"}},
		{"uninstall", "down --remove-orphans", []string{"uninstall"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			f.install()
			f.afterDocker(test.match, `printf '%s' unrelated > "$FIXTURE/bin/chromler"`)
			if err := f.command(test.args...); ExitCode(err) != 2 {
				t.Fatalf("missed a replacement launcher: %v", err)
			}
			if f.read("bin/chromler") != "unrelated" || f.read("deployment/.chromler-executable") != "chromler" || f.read("bin/.chromler-deployment") != f.dir {
				t.Fatal("mutated replacement launcher or ownership files")
			}
		})
	}
}

func TestChangedInstallPaths(t *testing.T) {
	for _, row := range []struct{ name, command, script string }{
		{"source replaced", "context inspect", `mv "$FIXTURE/deployment/.chromler-source" "$FIXTURE/source"
mkdir "$FIXTURE/deployment/.chromler-source"`},
		{"occupied staging directory", "cp ", `mkdir "$3/../deployment"`},
		{"missing settings", "config --format json", `for stage in "$FIXTURE"/.chromler-install-*; do if test -d "$stage/deployment"; then mv "$FIXTURE/deployment/.env" "$FIXTURE/old-env"; fi; done`},
		{"staging write error", "config --format json", `for stage in "$FIXTURE"/.chromler-install-*; do if test -d "$stage/deployment"; then mkdir "$stage/deployment/.env"; fi; done`},
		{"launcher missing from bundle", "config --format json", `if test "$3" != "$FIXTURE/deployment"; then mv "$3/.chromler-executable" "$FIXTURE/lost-launcher"; fi`},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newFixture(t)
			f.install()
			f.write("bundle/chromler", "replacement")
			f.afterDocker(row.command, row.script)
			f.fail("update")
			if f.read("bin/chromler") != "chromler" || f.read("deployment/.chromler-executable") != "chromler" {
				t.Fatal("failed preparation replaced the managed binary")
			}
			f.absent(" stop ", " up ")
		})
	}
}

func TestStageParentReplacedAfterSelection(t *testing.T) {
	f := newFixture(t)
	f.dir = filepath.Join(f.root, "parent", "deployment")
	f.afterDocker("image inspect fixture", `mv "$FIXTURE/parent" "$FIXTURE/saved"
touch "$FIXTURE/parent"`)
	f.fail(f.installArgs("fixture")...)
	if exists(filepath.Join(f.bin, "chromler")) {
		t.Fatal("published incomplete installation")
	}
}

func TestChangedDockerOwnership(t *testing.T) {
	t.Run("new reservation unavailable", func(t *testing.T) {
		f := newFixture(t)
		f.install()
		f.write("name-conflict", "")
		f.fail("start")
		f.absent(" stop ", " up ")
	})
	t.Run("concurrent reservation under another project", func(t *testing.T) {
		f := newFixture(t)
		f.install()
		f.write("conflicting-owner", "")
		if err := f.command("start"); ExitCode(err) != 3 {
			t.Fatalf("missed conflict after creating reservation: %v", err)
		}
		f.absent(" stop ", " up ", " run ")
	})
	t.Run("different owner before activation", func(t *testing.T) {
		f := newFixture(t)
		f.install()
		f.afterDocker("image inspect fixture-vpn", `echo /other > "$FIXTURE/volume-owner"`)
		err := f.command("update", "fixture")
		if err == nil || !strings.Contains(err.Error(), "failed to verify Docker ownership") {
			t.Fatalf("unreported activation failure: %v", err)
		}
		f.absent(" stop ", " up ")
	})
	t.Run("directory moved while querying project", func(t *testing.T) {
		f := newFixture(t)
		f.install()
		f.afterDocker("config --format json", `mv "$FIXTURE/deployment" "$FIXTURE/removed"`)
		f.fail("start")
		if exists(filepath.Join(f.root, "volume-owner")) {
			t.Fatal("reserved missing deployment")
		}
	})
	t.Run("incomplete uninstall", func(t *testing.T) {
		f := newFixture(t)
		f.install()
		f.afterDocker("down --remove-orphans", `mv "$FIXTURE/deployment/compose.yaml" "$FIXTURE/saved"
mkdir "$FIXTURE/deployment/compose.yaml"`)
		f.fail("uninstall")
		if !exists(filepath.Join(f.bin, "chromler")) || !exists(filepath.Join(f.bin, receipt)) || !exists(f.path(".chromler-executable")) {
			t.Fatal("incomplete uninstall removed the launcher or its ownership records")
		}
		if !exists(f.path("config.jsonc")) || !exists(f.path("secrets/wireguard.conf")) {
			t.Fatal("lost retained settings")
		}
	})
}

func TestInvalidReleaseInputs(t *testing.T) {
	f := newFixture(t)
	if err := f.command("outdated"); err == nil {
		t.Fatal("queried missing release")
	}
	f.install()
	f.afterDocker("config --format json", `echo changed > "$FIXTURE/deployment/.chromler-install"`)
	if err := f.command("outdated"); ExitCode(err) != 3 {
		t.Fatalf("ignored changed install marker: %v", err)
	}
	f.write("docker", fakeDocker)
	f.write("deployment/.chromler-install", "chromler")
	t.Setenv("FAIL_MATCH", "vpn-release validate-disable-http")
	f.fail("start")
	f.absent("stop worker vpn")
}
