package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallLatestAndReinstall(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	f.write("digests", "irrelevant@sha256:"+strings.Repeat("a", 64)+"\n")
	args := []string{"install", "--non-interactive", "--wireguard", "~/provider.conf"}
	f.fail(args...)
	check(t, os.Mkdir(f.dir, 0700))
	digest := release + "@sha256:" + strings.Repeat("b", 64)
	f.write("digests", digest+"\n")
	f.ok(args...)
	if !strings.Contains(f.read("deployment/.env"), "CHROMLER_IMAGE="+digest+"\n") || f.read(".local/bin/chromler") != "chromler" {
		t.Fatal("wrong image or default installation path")
	}
	if !strings.Contains(f.read("pulls"), "pull "+release+":latest") {
		t.Fatal("latest image was not pulled")
	}
	f.write("no-local-image", "")
	f.fail("update", "chromler:local")
	if strings.Contains(f.read("pulls"), "pull chromler:local") {
		t.Fatal("attempted to pull a local build")
	}
}

func TestMissingReleaseMetadata(t *testing.T) {
	f := releaseFixture(t, "1.1.1")
	f.remove("worker-running")
	out, err := streams(t, "", func() error { return f.command("outdated") })
	check(t, err)
	if !strings.Contains(out, "restore the image") {
		t.Fatal("did not offer to restore missing image")
	}
	for _, query := range []string{"ps --status running --quiet worker", "imagetools inspect"} {
		t.Setenv("FAIL_MATCH", query)
		f.fail("outdated")
	}
	t.Setenv("FAIL_MATCH", "")
	for _, version := range []string{"", "CHROMLER_IMAGE=" + release + ":1.4"} {
		f.write("deployment/.env.example", version)
		f.fail("outdated")
	}
	f.remove("deployment/.env.example")
	check(t, os.Symlink(f.path(".env"), f.path(".env.example")))
	f.fail("outdated")
	if exists(filepath.Join(f.root, "pulls")) {
		t.Fatal("outdated changed local images")
	}
}

func TestExplicitUpdateConfirmation(t *testing.T) {
	f := releaseFixture(t, "1.2.0")
	_, err := streams(t, "yes\n", func() error { return f.command("update") })
	check(t, err)
	if f.read("bin/chromler") != "CLI 1.2.0" {
		t.Fatal("confirmed update failed")
	}
}

func TestCustomOutdatedAndFailedDiscovery(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("release", "sha256:"+strings.Repeat("a", 64)+" 1.2.0 ")
	f.fail("outdated")
	f.write("image-version", "1.1.1")
	f.ok("outdated")
	t.Setenv("FAIL_MATCH", "config --format json")
	if _, err := f.selectUpdate(true); err == nil {
		t.Fatal("lost Compose failure")
	}
	for _, query := range []string{"pull " + release + ":latest", "image inspect --format"} {
		t.Setenv("FAIL_MATCH", query)
		if _, err := (installOptions{}).selectImage(false); err == nil {
			t.Fatal("unconfirmed image selected")
		}
	}
	if err := extract("fixture", f.dir); err == nil {
		t.Fatal("extracted bundle over existing files")
	}
}

func TestTargetValidationAndActivationFailure(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("bundle/chromler", "replacement")
	for _, bad := range []string{"", "{}", "not-json", `{"wait":1}`, `{"browser":true,"http":false,"wait":0}`} {
		f.write("settings", bad)
		if err := f.command("update", "fixture"); ExitCode(err) != 3 {
			t.Fatalf("expected incompatible configuration, got %v", err)
		}
		if f.read("bin/chromler") != "chromler" {
			t.Fatal("installed unvalidated image")
		}
	}
	f.remove("settings")
	f.write("invalid-input", "")
	err := f.command("update", "fixture")
	if ExitCode(err) != 5 || !strings.Contains(err.Error(), "deployment files updated") || !strings.Contains(err.Error(), "docker compose run") {
		t.Fatalf("ambiguous post-install failure: %v", err)
	}
	if f.read("bin/chromler") != "replacement" {
		t.Fatal("incorrect installed launcher after activation error")
	}
	f.absent(" stop ")
}

func TestCredentialAndPathErrors(t *testing.T) {
	f := newFixture(t)
	f.fail("install", "--non-interactive")
	f.fail("install", "--non-interactive", "--http-only")
	for _, extra := range [][]string{
		{"--provider", "other"}, {"--http-provider", "other"}, {"--http-country", "Sweden"},
		{"--http-provider", "airvpn", "--http-country", "Netherlands"},
		{"--wireguard", filepath.Join(f.root, "missing")},
		{"--bin-dir", f.path("bin")}, {"--bin-dir", "bad\nname"}, {"--image", "-bad"},
	} {
		f.fail(f.installArgs("fixture", extra...)...)
	}
	f.write("bad.conf", "sample-invalid-value")
	if err := f.command(f.installArgs("fixture", "--wireguard", filepath.Join(f.root, "bad.conf"))...); err == nil || strings.Contains(err.Error(), "sample-invalid-value") {
		t.Fatal("invalid provider accepted or exposed")
	}
	f.write("bad.conf", strings.Repeat("x", (256<<10)+1))
	f.fail(f.installArgs("fixture", "--wireguard", filepath.Join(f.root, "bad.conf"))...)
	if exists(f.path(".env")) {
		t.Fatal("invalid setup was published")
	}
}

func releaseFixture(t *testing.T, version string) fixture {
	t.Helper()
	f := newFixture(t)
	f.ok(f.installArgs(release + ":1.1.1")...)
	f.write("worker-running", "")
	f.write("worker-version", "1.1.1")
	f.write("bundle/.env.example", "CHROMLER_IMAGE="+release+":"+version+" # template\nHTTP_WIREGUARD_CONFIG=\n")
	f.write("bundle/chromler", "CLI "+version)
	f.write("release", "sha256:"+strings.Repeat("a", 64)+" "+version+" "+version+" \n")
	return f
}

func TestUpdateResolvesAndPinsOnce(t *testing.T) {
	f := releaseFixture(t, "1.1.10")
	original := f.read("deployment/.env")
	f.ok("outdated")
	if f.read("deployment/.env") != original || exists(filepath.Join(f.root, "pulls")) || exists(filepath.Join(f.root, "volume-owner")) {
		t.Fatal("outdated changed the deployment")
	}
	f.ok("update", "--yes")
	pin := release + "@sha256:" + strings.Repeat("a", 64)
	if f.read("pulls") != "pull "+pin+"\n" || f.read("bin/chromler") != "CLI 1.1.10" || !strings.Contains(f.read("deployment/.env"), "CHROMLER_IMAGE="+pin+"\n") {
		t.Fatal("did not apply the confirmed digest")
	}
}

func TestUnmanagedCheckoutKeepsImageOverride(t *testing.T) {
	f := releaseFixture(t, "1.1.10")
	f.remove("deployment/.chromler-install")
	t.Setenv("CHROMLER_IMAGE", local)
	t.Setenv("EXPECTED_IMAGE_OVERRIDE", local)
	f.ok("validate")
	out, err := streams(t, "", func() error { return f.command("outdated") })
	check(t, err)
	if !strings.Contains(out, "1.1.1 ") || !strings.Contains(out, "1.1.10") || strings.Contains(out, "chromler update") {
		t.Fatal("unmanaged checkout received an incorrect update recommendation")
	}
	if exists(filepath.Join(f.root, "pulls")) {
		t.Fatal("outdated pulled images")
	}
}

func TestRefreshedImageDoesNotHideOlderLauncher(t *testing.T) {
	for _, running := range []bool{false, true} {
		f := releaseFixture(t, "1.1.10")
		f.write("deployment/.env", strings.Replace(f.read("deployment/.env"), ":1.1.1", ":latest", 1))
		f.write("image-version", "1.1.10")
		f.write("worker-version", "1.1.10")
		if !running {
			f.remove("worker-running")
		}
		out, err := streams(t, "", func() error { return f.command("outdated") })
		check(t, err)
		if !strings.Contains(out, "1.1.1 ") || !strings.Contains(out, "chromler update") || exists(filepath.Join(f.root, "pulls")) {
			t.Fatal("new runtime hid an outdated launcher")
		}
		_, err = streams(t, "y\n", func() error { return f.command("update") })
		check(t, err)
		if f.read("bin/chromler") != "CLI 1.1.10" {
			t.Fatal("outdated launcher was not replaced")
		}
	}
}

func TestUpdateNeverDowngradesEitherComponent(t *testing.T) {
	f := releaseFixture(t, "1.1.9")
	for _, pair := range [][2]string{{"1.1.10", "1.1.1"}, {"1.1.1", "1.1.10"}} {
		f.write("deployment/.env.example", "CHROMLER_IMAGE="+release+":"+pair[0]+"\n")
		f.write("worker-version", pair[1])
		out, err := streams(t, "", func() error { return f.command("update", "-y") })
		check(t, err)
		if !strings.Contains(out, "1.1.10 is newer") || exists(filepath.Join(f.root, "pulls")) {
			t.Fatal("older component authorized a downgrade")
		}
	}
	f.absent(" stop ")
}

func TestDecliningUpdate(t *testing.T) {
	f := releaseFixture(t, "1.1.10")
	original := f.read("deployment/.env")
	for _, answer := range []string{"n\n", "\n", ""} {
		f.write("answer", answer)
		stream, err := os.Open(filepath.Join(f.root, "answer"))
		check(t, err)
		saved := os.Stdin
		os.Stdin = stream
		err = f.command("update")
		os.Stdin = saved
		stream.Close()
		if answer == "" {
			if err == nil || !strings.Contains(err.Error(), "--yes") {
				t.Fatal("empty input authorized an upgrade")
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if f.read("deployment/.env") != original || exists(filepath.Join(f.root, "pulls")) || exists(filepath.Join(f.root, "volume-owner")) {
		t.Fatal("declining changed deployment")
	}
	f.absent(" stop ")
}

func TestRefuseMetadataErrorsAndDowngrades(t *testing.T) {
	f := releaseFixture(t, "1.1.10")
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, line := range []string{"", "sha256:a 1.1.10", digest + "   ", digest + " 1.1.10 1.1.11 ", digest + " 1.1.10  ", digest + " 1.1.10-beta "} {
		f.write("release", line)
		f.fail("update", "--yes")
	}
	f.write("release", digest+" 1.1.10 1.1.10 ")
	f.write("inspect-error", "")
	f.fail("update", "--yes")
	f.remove("inspect-error")
	f.write("worker-version", "1.2.0")
	f.ok("update", "--yes")
	if exists(filepath.Join(f.root, "pulls")) {
		t.Fatal("invalid update pulled an image")
	}
	f.absent(" stop ")
}

func TestUpdateConsidersLiveWorkerAndPrunedImage(t *testing.T) {
	f := releaseFixture(t, "1.1.1")
	f.write("image-version", "1.2.0")
	f.ok("update")
	if exists(filepath.Join(f.root, "pulls")) {
		t.Fatal("latest should not prompt or pull")
	}
	f.write("worker-version", "1.1.0")
	u, err := f.available(release, true)
	check(t, err)
	if u == nil || u.component != "Chromler runtime" {
		t.Fatal("expected runtime comparison")
	}
	f.remove("worker-running")
	f.remove("image-version")
	f.ok("update", "--yes")
	if !strings.Contains(f.read("pulls"), release+"@sha256:") {
		t.Fatal("missing image was not restored")
	}
}

func TestCustomAndSourceInstall(t *testing.T) {
	f := newFixture(t)
	f.install()
	const legacyTrack = "deployment/.chromler-track"
	if exists(filepath.Join(f.root, legacyTrack)) {
		t.Fatal("fresh install created an obsolete update marker")
	}
	f.write(legacyTrack, "latest")
	f.ok("update")
	if f.read(legacyTrack) != "latest" {
		t.Fatal("update modified the legacy marker")
	}
	if f.read("pulls") != "pull fixture\n" {
		t.Fatal("wrong update track")
	}
	f.write("Dockerfile", "fixture")
	f.ok("install", "--build", f.root)
	if f.read("deployment/.chromler-source") != f.root {
		t.Fatal("lost source directory")
	}
	f.ok("update")
	if strings.Count(f.read("pulls"), "build --tag chromler:local") != 2 {
		t.Fatal("wrong source update track")
	}
}

func TestFreshInstallUsesTargetSchemaAndParser(t *testing.T) {
	f := newFixture(t)
	args := f.installArgs("fixture")
	f.write("bundle/config.schema.json", "{}")
	f.fail(args...)
	f.write("bundle/config.schema.json", `{"properties":{}}`)
	t.Setenv("FAIL_MATCH", "inspect-config")
	f.fail(args...)
	if exists(f.dir) || exists(filepath.Join(f.bin, "chromler")) {
		t.Fatal("published an incompatible fresh installation")
	}
	t.Setenv("FAIL_MATCH", "")
	f.ok(args...)
	saved := f.read("deployment/config.jsonc")
	if strings.Contains(saved, "onFirstStart") || f.read("inspected") != saved {
		t.Fatal("published settings incompatible with the selected release")
	}
}

func TestRollbackRejectsIncompatibleConfigBeforePublishing(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("bundle/chromler", "replacement")
	for _, value := range []string{"true", "false"} {
		f.ok("config", "set", "chromler.browserUpdates.onFirstStart", value)
		original := map[string]string{}
		for _, name := range []string{"deployment/config.jsonc", "deployment/.env", "deployment/compose.yaml", "deployment/.chromler-executable", "bin/chromler", "bin/.chromler-deployment"} {
			original[name] = f.read(name)
		}
		f.write("reject-first-start", "")
		f.fail("update", "previous")
		f.remove("reject-first-start")
		if f.read("inspected") != original["deployment/config.jsonc"] {
			t.Fatal("the target did not validate the exact saved configuration")
		}
		for name, before := range original {
			if f.read(name) != before {
				t.Fatalf("changed %s after the target rejected the configuration", name)
			}
		}
		f.absent(" stop ", " up ", " run ")
	}
	f.ok("config", "unset", "chromler.browserUpdates.onFirstStart")
	f.ok("update", "previous")
	f.assertLog("exec -T worker /usr/local/bin/chromler operator check-vpn --role=browser")
}

func TestRequireGoTargetBeforeExecution(t *testing.T) {
	f := newFixture(t)
	t.Setenv("FAIL_MATCH", "config --format json")
	if err := f.command(f.installArgs("fixture")...); ExitCode(err) != 5 || exists(f.dir) {
		t.Fatalf("expected failure resolving the staged Compose model, got %v", err)
	}
	t.Setenv("FAIL_MATCH", "")
	f.write("bundle/compose.yaml", "previous runtime")
	if err := f.command(f.installArgs("previous")...); ExitCode(err) != 3 || exists(f.dir) {
		t.Fatalf("expected incompatible fresh install, got %v", err)
	}
	if exists(filepath.Join(f.root, "inspected")) {
		t.Fatal("executed the incompatible target")
	}
	f.write("bundle/compose.yaml", "compose.yaml")
	f.install()
	f.remove("inspected")
	settings := f.read("deployment/config.jsonc")
	f.write("bundle/compose.yaml", "previous runtime")
	f.write("bundle/chromler", "previous launcher")
	if err := f.command("update", "previous"); ExitCode(err) != 3 {
		t.Fatalf("expected incompatible rollback, got %v", err)
	}
	if exists(filepath.Join(f.root, "inspected")) || f.read("bin/chromler") != "chromler" || f.read("deployment/compose.yaml") != "compose.yaml" || f.read("deployment/config.jsonc") != settings {
		t.Fatal("ran or published an incompatible target")
	}
	f.absent(" stop ", " up ", " run ", " exec ")
}

func TestUpgradePreviousDeploymentToGo(t *testing.T) {
	for _, http := range []bool{false, true} {
		f := newFixture(t)
		if http {
			f.install("--http-provider", "airvpn")
			f.write("worker-running", "")
		} else {
			f.install()
		}
		f.ok("config", "unset", "chromler.browserUpdates.onFirstStart")
		settings := f.read("deployment/config.jsonc")
		f.write("deployment/compose.yaml", "previous runtime")
		for _, args := range [][]string{{"start"}, {"browser", "status"}, {"status"}, {"restart", "browser"}} {
			if err := f.command(args...); ExitCode(err) != 3 {
				t.Fatalf("expected upgrade required for %q, got %v", args, err)
			}
		}
		f.absent(" stop ", " up ", " run ", " exec ")
		f.write("settings", fmt.Sprintf(`{"browser":true,"http":%t,"wait":77}`, http))
		f.ok("update", "fixture")
		if f.read("inspected") != settings || f.read("deployment/config.jsonc") != settings {
			t.Fatal("upgrade changed the existing settings")
		}
		f.assertLog("browser-vpn-config browser", "--wait-timeout 77", "exec -T worker /usr/local/bin/chromler operator check-vpn --role=browser")
		if http {
			f.assertLog("http-vpn-config http", "check-vpn --role=http")
		} else {
			f.assertLog("vpn-release validate-disable-http", "vpn-release disable-http")
		}
	}
}
