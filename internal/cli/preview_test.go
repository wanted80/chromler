package cli

import (
	"path/filepath"
	"strings"
	"testing"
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
	for _, args := range [][]string{{"browser", "check"}, {"browser", "status", "--staged"}, {"browser", "check", "--staged", "--outside-window"}, {"start", "--dry-run"}} {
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
