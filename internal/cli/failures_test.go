package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// Inject one Docker failure per step. Later disruptive operations must
// never run if an earlier validation, setup or health check failed.
func TestServicesStopAtFirstFailure(t *testing.T) {
	f := newFixture(t)
	f.install("--http-provider", "airvpn")
	f.write("vpn-running", "")
	f.write("worker-running", "")
	for _, row := range []struct{ command, fail, forbid string }{
		{"apply browser", " stop worker vpn", "browser-vpn-config browser"},
		{"apply browser", "browser-vpn-config browser", " up "},
		{"apply browser", "--wait-timeout 120 vpn", "--wait-timeout 120 worker"},
		{"apply browser", "--wait-timeout 120 worker", "check-vpn"},
		{"apply browser", "exec -T vpn sh -ec", "check-vpn"},
		{"apply http", "ps --status running --quiet worker", "http-vpn-check"},
		{"apply debug", "exec -T vpn sh -ec", " up "},
		{"apply debug", "--wait-timeout 120 worker", "check-vpn"},
		{"restart browser", "ps -q vpn", " stop "},
		{"restart browser", " stop worker", " restart "},
		{"restart http", "restart --no-deps http-vpn", " up "},
		{"start", "vpn-config validate", " stop "},
		{"start", "check-vpn --role=browser", " stop http-vpn"},
		{"swap-pools", "stop worker vpn http-vpn", "offline-both"},
		{"swap-pools", "vpn-config offline-both", " up "},
		{"swap-pools", "--wait-timeout 120 vpn http-vpn", "--wait-timeout 120 worker"},
		{"swap-pools", "--wait-timeout 120 worker", "check-vpn"},
		{"swap-pools", "check-vpn --role=browser", "check-vpn --role=http"},
		{"down --prune-images", " down", "image prune"},
	} {
		t.Run(row.command+"_"+row.fail, func(t *testing.T) {
			f.write("compose-log", "")
			t.Setenv("FAIL_MATCH", row.fail)
			if err := f.command(strings.Fields(row.command)...); ExitCode(err) != 5 {
				t.Fatalf("expected a Docker error, got %v", err)
			}
			f.absent(row.forbid)
			if exists(filepath.Join(f.root, "prune")) {
				t.Fatal("pruning ran after a failed down")
			}
		})
	}
	f.ok("config", "set", "vpns.browser.enabled", "false")
	f.ok("config", "set", "vpns.http.enabled", "false")
	f.ok("validate")
	f.assertLog("vpn-release validate")
	f.fail("apply", "debug")
	t.Setenv("FAIL_MATCH", "vpn-release validate-disable-browser")
	f.fail("apply", "browser")
}

func TestOwnerErrorsBlockMutation(t *testing.T) {
	f := newFixture(t)
	f.install()
	for _, marker := range []string{"fail-containers-json", "fail-volumes", "fail-retained", "fail-volumes-create"} {
		f.write(marker, "")
		if err := f.command("start"); ExitCode(err) != 5 {
			t.Fatalf("%s: %v", marker, err)
		}
		f.remove(marker)
	}
	for _, match := range []string{"context inspect", "config --format json"} {
		t.Setenv("FAIL_MATCH", match)
		f.fail("start")
	}
	t.Setenv("FAIL_MATCH", "")
	f.write("volume-owner", "")
	f.fail("start")
	f.absent(" stop ", " up ")
	f.write("deployment/.chromler-install", "changed")
	f.fail("uninstall")
	f.fail("update", "fixture")
	f.fail("stop")
	if err := f.compose("down"); err == nil {
		t.Fatal("invalid marker was ignored")
	}
	if _, err := f.output("ps"); err == nil {
		t.Fatal("invalid marker was ignored")
	}
	if _, err := f.snapshot(t.Context(), project{}, false); err == nil {
		t.Fatal("invalid marker was ignored")
	}
}

func TestUpdatePreservesPreviousFilesOnDockerErrors(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("bundle/chromler", "replacement")
	old := f.read("deployment/.env")
	for _, match := range []string{"context inspect", "pull version2", "create --pull never", "cp ", "rm ", "inspect-config", "fixture-vpn"} {
		t.Setenv("FAIL_MATCH", match)
		f.fail("update", "version2")
		if f.read("deployment/.env") != old || f.read("bin/chromler") != "chromler" {
			t.Errorf("changed files after %q failed", match)
		}
	}
	t.Setenv("FAIL_MATCH", "")
	for _, row := range []struct{ match, reply string }{
		{"create --pull never", "invalid-id"},
		{"config --format json", "not-json"},
	} {
		t.Setenv("REPLY_MATCH", row.match)
		t.Setenv("REPLY", row.reply)
		f.fail("update", "version2")
	}
	t.Setenv("REPLY_MATCH", "")
	for _, image := range []string{"", "--invalid"} {
		t.Setenv("HTTP_VPN_IMAGE", image)
		f.fail("update", "version2")
	}
	t.Setenv("HTTP_VPN_IMAGE", "fixture-vpn")
	f.write("broken", "")
	f.fail("update", "version2")
	f.remove("broken")
	f.remove("bundle/chromler")
	f.fail("update", "version2")
	f.remove("bundle/resolv.conf")
	f.fail("update", "version2")
	f.absent(" stop ", " up ")
}

func TestUnmanagedAndMissingInstallPaths(t *testing.T) {
	f := newFixture(t)
	f.fail("uninstall")
	f.fail("update")
	f.fail("start")
	f.fail("config", "get", "debug.enabled")
	f.fail("install", "--build", f.root, "--non-interactive", "--wireguard", filepath.Join(f.root, "provider.conf"))
	f.fail("install", "--build", f.bin+"/not-a-dir", "--non-interactive", "--wireguard", filepath.Join(f.root, "provider.conf"))
	f.write("deployment", "file")
	f.fail(f.installArgs("fixture")...)
	f.remove("deployment")
	check(t, os.Symlink(f.root, f.dir))
	f.fail(f.installArgs("fixture")...)
	f.remove("deployment")
	check(t, os.Mkdir(f.dir, 0700))
	check(t, os.Symlink(f.root, f.path("link")))
	f.fail(f.installArgs("fixture")...)
	f.remove("deployment/link")
	check(t, os.Symlink(f.root, f.bin))
	f.fail(f.installArgs("fixture")...)
	f.remove("bin")
	check(t, os.Mkdir(f.bin, 0700))
	f.write("bin/.chromler-deployment", "/someone-else")
	f.fail(f.installArgs("fixture")...)
	f.remove("bin/.chromler-deployment")
	f.install()
	f.write("bin/chromler", "other-launcher")
	f.fail("uninstall")
	f.fail("update", "fixture")
	f.write("deployment/.chromler-bin", "relative")
	f.fail("uninstall")
	f.remove("deployment/config.jsonc")
	check(t, os.Symlink(f.path(".env"), f.path("config.jsonc")))
	f.fail("uninstall")
}

func TestFreshInstallRollbackAndDestinationChanges(t *testing.T) {
	for _, state := range []string{"missing", "empty", "occupied", "file", "lost-backup"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			check(t, os.Mkdir(f.bin, 0700))
			tx := transaction{stage: t.TempDir()}
			payload := deployment{filepath.Join(tx.stage, "payload")}
			check(t, os.Mkdir(payload.dir, 0700))
			// The staged launcher is missing. If the receipt was already written,
			// the transaction must undo it and restore the original directory.
			switch state {
			case "empty", "occupied":
				check(t, os.Mkdir(f.dir, 0750))
				if state == "occupied" {
					f.write("deployment/unmanaged", "original")
				}
			case "file":
				f.write("deployment", "original")
			case "lost-backup":
				f.write("previous", "old")
				f.write("new", "new")
				check(t, tx.add(filepath.Join(f.root, "new"), filepath.Join(f.root, "previous"), 0600))
				check(t, os.Remove(tx.changes[0].backup))
			}
			err := tx.commit(f.deployment, payload, f.bin, false)
			if err == nil || exists(filepath.Join(f.bin, receipt)) {
				t.Fatal("failed install left a launcher receipt")
			}
			tx.close()
			switch state {
			case "missing":
				if _, err := os.Stat(f.dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("partially published installation")
				}
			case "empty":
				list, err := os.ReadDir(f.dir)
				check(t, err)
				if len(list) != 0 {
					t.Fatal("did not restore empty directory")
				}
			case "occupied":
				if f.read("deployment/unmanaged") != "original" {
					t.Fatal("removed unrelated files")
				}
			case "file":
				if f.read("deployment") != "original" {
					t.Fatal("overwrote a file")
				}
			case "lost-backup":
				if !tx.keep || !strings.Contains(err.Error(), tx.stage) || !exists(filepath.Join(tx.stage, "launcher-record")) {
					t.Fatal("incomplete rollback did not retain backups")
				}
			}
		})
	}
}

func TestAtomicWritesRefuseLinksAndMissingParents(t *testing.T) {
	f := newFixture(t)
	f.install()
	target := filepath.Join(f.root, "outside")
	f.write("outside", "original")
	link := filepath.Join(f.root, "link")
	check(t, os.Symlink(target, link))
	if err := replace(target, iotest.ErrReader(errors.New("copy interrupted")), 0600); err == nil || f.read("outside") != "original" {
		t.Fatal("an interrupted copy replaced the original file")
	}
	for _, err := range []error{copyFile(link, target, 0600), writeFile(link, []byte("new"), 0600), removeFile(link), writeFile(f.path("missing/path"), nil, 0600)} {
		if err == nil {
			t.Fatal("unsafe operation accepted")
		}
	}
	for _, name := range []string{"launcher-record", "payload/compose.yaml", "deployment/compose.yaml", "bin/.chromler-deployment", "bin/chromler", "previous-0"} {
		t.Run(name, func(t *testing.T) {
			tx := transaction{stage: t.TempDir()}
			payload := deployment{filepath.Join(tx.stage, "payload")}
			check(t, os.Mkdir(payload.dir, 0700))
			dst := filepath.Join(tx.stage, name)
			if strings.HasPrefix(name, "deployment/") || strings.HasPrefix(name, "bin/") {
				dst = filepath.Join(f.root, name)
				original, err := os.ReadFile(dst)
				check(t, err)
				check(t, os.Remove(dst))
				defer func() { check(t, os.Remove(dst)); check(t, os.WriteFile(dst, original, 0600)) }()
			}
			check(t, os.Symlink(target, dst))
			if tx.commit(f.deployment, payload, f.bin, true) == nil {
				t.Fatal("transaction followed a symbolic link")
			}
			if f.read("outside") != "original" {
				t.Fatal("external file changed")
			}
		})
	}
}

func TestMissingDirectoriesAndUnsafeMetadata(t *testing.T) {
	f := newFixture(t)
	t.Chdir(f.root)
	t.Setenv("HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	if _, err := resolveDeployment("", true, os.Executable); err == nil {
		t.Fatal("invented a home directory")
	}
	if _, err := f.binDirectory("", false); err == nil {
		t.Fatal("invented a default executable path")
	}
	if _, err := credential("~/file"); err == nil {
		t.Fatal("expanded a missing home")
	}
	if _, err := credential(f.root); err == nil {
		t.Fatal("accepted a directory as a credential")
	}
	for _, bad := range []string{"missing/child", "provider.conf/child"} {
		d := deployment{filepath.Join(f.root, bad)}
		if _, err := d.lock(); err == nil {
			t.Fatal("deployment locked without a parent directory")
		}
		if _, err := d.composeCmd(t.Context(), "compose.yaml"); err == nil {
			t.Fatal("resolved a missing directory")
		}
	}
	if err := Run([]string{"install", "--dir", filepath.Join(f.root, "provider.conf", "child")}); err == nil {
		t.Fatal("installation accepted a non-directory parent")
	}
	check(t, os.Symlink(f.root, filepath.Join(f.root, ".deployment.chromler.lock")))
	f.fail(f.installArgs("fixture")...)
	f.remove(".deployment.chromler.lock")
	check(t, os.Mkdir(f.dir, 0700))
	check(t, os.Symlink(f.root, filepath.Join(f.root, "alias")))
	if _, err := f.binDirectory(filepath.Join(f.root, "alias/deployment/bin"), false); err == nil {
		t.Fatal("nested launcher directory accepted")
	}
	f.remove("deployment/bin")
	if _, err := f.binDirectory(filepath.Join(f.root, "provider.conf/bin"), false); err == nil {
		t.Fatal("non-directory parent accepted")
	}
	f.install()
	f.remove("bin/.chromler-deployment")
	check(t, os.Symlink(f.path(".env"), filepath.Join(f.bin, receipt)))
	f.fail("uninstall")
	f.remove("bin/.chromler-deployment")
	f.write("bin/.chromler-deployment", f.dir)
	f.write("deployment/.env", "CHROMLER_IMAGE=x\nCHROMLER_IMAGE=y\n")
	f.fail("update", "fixture")
	f.remove("deployment/config.jsonc")
	f.fail("update", "fixture")
	f.absent(" stop ", "down --remove-orphans")
}

func TestReleaseInputValidation(t *testing.T) {
	f := newFixture(t)
	f.write("bundle/.env.example", "CHROMLER_IMAGE=fixture\n")
	f.fail("install", "--non-interactive", "--http-only", "--http-wireguard", filepath.Join(f.root, "provider.conf"), "--image", "fixture", "--bin-dir", f.bin)
	f.fail(f.installArgs("fixture", "--country", "unknown-country")...)
	f.write("bundle/.env.example", "CHROMLER_IMAGE=fixture\nHTTP_WIREGUARD_CONFIG=\n")
	f.install()
	f.write("legacy-volumes", "")
	f.fail("update", "fixture")
	f.remove("legacy-volumes")
	f.write("deployment/.chromler-source", filepath.Join(f.root, "missing-checkout"))
	f.fail("update")
	f.write("deployment/.chromler-source", "")
	check(t, os.Mkdir(filepath.Join(f.root, "bad\nname"), 0700))
	f.fail("install", "--build", filepath.Join(f.root, "bad\nname"))
	f.absent(" stop ")
}

func TestSetupFailuresStopTheUpdate(t *testing.T) {
	f := newFixture(t)
	f.install()
	for _, match := range []string{"validate-disable-http", " browser-vpn-config validate"} {
		t.Setenv("FAIL_MATCH", match)
		f.fail("update", "fixture")
		f.absent("stop worker vpn")
	}
	t.Setenv("FAIL_MATCH", "")
	f.remove("deployment/compose.yaml")
	f.fail("browser", "status")
	t.Setenv("FAIL_MATCH", "config --format json")
	f.fail(f.installArgs("fixture")...)
}

func TestInvalidComposeConfiguration(t *testing.T) {
	f := newFixture(t)
	f.install()
	t.Setenv("REPLY_MATCH", "config --format json")
	for _, response := range []string{"{}", `{"name":"fixture","services":{}}`} {
		t.Setenv("REPLY", response)
		f.fail("outdated")
		f.fail("config")
		if p, err := f.project(""); err == nil {
			if _, err := f.serviceConfig(p); err == nil {
				t.Fatal("missing worker bind accepted")
			}
		}
	}
	reply := func(src string) {
		t.Setenv("REPLY", fmt.Sprintf(`{"name":"fixture","services":{"worker":{"volumes":[{"type":"bind","target":"/app/config.jsonc","source":%q}]}}}`, src))
	}
	reply(f.path("config.jsonc"))
	project, err := f.project("")
	check(t, err)
	if p, err := f.configMount(project); err != nil || p != f.path("config.jsonc") {
		t.Fatal("incorrect absolute path")
	}
	reply(f.path("missing"))
	f.fail("validate")
	f.fail("config", "show")
	reply(f.dir)
	f.fail("config", "get", "debug.enabled")
	f.fail("validate")
}
