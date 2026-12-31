package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
)

// The command fixture never reaches a Docker daemon. Preserve the argument
// checks from the launcher lifecycle tests, including the two-way owner labels.
const fakeDocker = `#!/bin/sh
set -eu
if test -n "${FAIL_MATCH:-}"; then
  case "$*" in *"$FAIL_MATCH"*) exit 42 ;; esac
fi
if test -n "${REPLY_MATCH:-}"; then
  case "$*" in *"$REPLY_MATCH"*) printf '%s\n' "$REPLY"; exit 0 ;; esac
fi
case "$1" in
  buildx)
    test "$2 $3 $4" = 'imagetools inspect ghcr.io/wanted80/chromler:latest'
    cat "$FIXTURE/release" ;;
  container|image)
    case "$*" in
      *".RepoDigests"*) cat "$FIXTURE/digests" ;;
      "image prune "*) echo "$*" >>"$FIXTURE/prune" ;;
      "image inspect chromler:local") test ! -f "$FIXTURE/no-local-image" ;;
      *org.opencontainers.image.version*)
        if test -f "$FIXTURE/inspect-error"; then echo 'permission denied' >&2; exit 1; fi
        if test "$1" = container; then
          cat "$FIXTURE/worker-version"
        elif test -f "$FIXTURE/image-version"; then
          cat "$FIXTURE/image-version"
        else
          echo "Error response from daemon: No such image: $5" >&2
          exit 1
        fi ;;
    esac ;;
  pull|build) echo "$*" >>"$FIXTURE/pulls" ;;
  rm) ;;
  ps)
    case "$*" in
      *"--filter label=com.docker.compose.project.working_dir="*)
        if test -f "$FIXTURE/old-name"; then echo old-name; fi ;;
      *"--filter label=com.docker.compose.project=fixture"*)
        if test -f "$FIXTURE/other-directory"; then echo /another-directory;
        elif test -f "$FIXTURE/legacy-container"; then cat "$FIXTURE/legacy-container"; fi ;;
      *) exit 8 ;;
    esac
    ;;
  volume)
    case "$2" in
      ls)
        case "$*" in
          *'label=io.chromler.owner.project=fixture'*)
            if test -f "$FIXTURE/volume-owner"; then cat "$FIXTURE/volume-owner"; fi ;;
          *'label=io.chromler.owner.directory='*)
            if test -f "$FIXTURE/volume-owner" && test "$4" = "label=io.chromler.owner.directory=$(cat "$FIXTURE/volume-owner")"; then echo fixture; fi ;;
          *'label=com.docker.compose.project=fixture'*)
            if test -f "$FIXTURE/legacy-volumes"; then echo fixture_chromler-state; fi ;;
          *) exit 8 ;;
        esac ;;
      create)
        if test ! -f "$FIXTURE/volume-owner"; then
          printf '%s\n' "${6#io.chromler.owner.directory=}" > "$FIXTURE/volume-owner"
        fi
        echo chromler-owner-fixture ;;
      *) exit 8 ;;
    esac ;;
  create) printf '%064d\n' 1 ;;
  run)
    case "$*" in
      "run --rm --pull never --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true -i --entrypoint "*) ;;
      *) exit 20 ;;
    esac
    test "$#" = 16 && test "${14}" = /usr/local/bin/chromler && test "${16}" = inspect-config || exit 21
    cat > "$FIXTURE/inspected"
    if test -f "$FIXTURE/reject-first-start" && grep -q '"onFirstStart"' "$FIXTURE/inspected"; then exit 24; fi
    if test -f "$FIXTURE/settings"; then
      cat "$FIXTURE/settings"
    else
      echo '{"browser":true,"http":false,"wait":120}'
    fi ;;
  cp)
    cp -R "$FIXTURE/bundle/." "$3/"
    ;;

  compose)
    test -z "${COMPOSE_PROJECT_NAME:-}" || exit 7
    test "${CHROMLER_IMAGE:-}" = "${EXPECTED_IMAGE_OVERRIDE:-}" || exit 7
    echo "$*" >>"$FIXTURE/compose-log"
    case "$*" in
      *'config --images vpn') echo fixture-vpn ;;
      *'config --format json')
        image=$(sed -n 's/^CHROMLER_IMAGE=//p' "$5")
        image=${CHROMLER_IMAGE:-$image}
        worker='"/usr/local/bin/chromler","worker"'
        if grep -q 'previous runtime' "$7"; then worker='"/app/previous-worker"'; fi
        printf '{"name":"fixture","services":{"vpn":{},"http-vpn":{},'
        for service in vpn-config browser-vpn-config http-vpn-config vpn-release; do
          if test -f "$FIXTURE/broken" && test "$service" = vpn-release; then continue; fi
          printf '"%s":{"image":"%s","entrypoint":["/usr/local/bin/chromler","vpn-setup"]},' "$service" "$image"
        done
        printf '"http-vpn-check":{"entrypoint":["/usr/local/bin/chromler","http-vpn-check"]},'
        printf '"worker":{"entrypoint":["/usr/bin/tini","--",%s],"volumes":[{"type":"bind","target":"/app/config.jsonc","source":"config.jsonc"}]}}}\n' "$worker" ;;
      *'vpn-config validate-both') test ! -f "$FIXTURE/invalid-pair" ;;
      *'vpn-config validate-http'|*'vpn-config validate-browser'|*'vpn-config validate')
        test ! -f "$FIXTURE/invalid-input" ;;
      *'ps --status running --quiet worker'|*'ps --status running -q worker')
        if test -f "$FIXTURE/worker-running"; then echo worker-container; fi ;;
      *'ps -q vpn'|*'ps -q http-vpn')
        if test -f "$FIXTURE/vpn-running"; then echo vpn-container; fi ;;
      *'exec -T vpn sh -ec '*|*'exec -T http-vpn sh -ec '*)
        test ! -f "$FIXTURE/settings-missing" ;;
      *'down --remove-orphans') test ! -f "$FIXTURE/down-fails" ;;
      *"exec -T worker /usr/local/bin/chromler submit "*) cat >"$FIXTURE/crawl-body" ;;
      *"exec -T worker /usr/local/bin/chromler dashboard-data"*) cat "$FIXTURE/dashboard" ;;
    esac
    ;;
  *) exit 9 ;;
esac
`

type fixture struct {
	t    *testing.T
	root string
	deployment
	bin string
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f fixture) write(name, text string) {
	f.t.Helper()
	check(f.t, os.WriteFile(filepath.Join(f.root, name), []byte(text), 0600))
}

func (f fixture) read(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, name))
	check(f.t, err)
	return string(data)
}

func (f fixture) remove(name string) {
	f.t.Helper()
	check(f.t, os.Remove(filepath.Join(f.root, name)))
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	f := fixture{t, root, deployment{filepath.Join(root, "deployment")}, filepath.Join(root, "bin")}
	check(t, os.WriteFile(filepath.Join(root, "docker"), []byte(fakeDocker), 0755))
	t.Setenv("PATH", root+":/usr/bin:/bin")
	t.Setenv("FIXTURE", root)
	t.Setenv("COMPOSE_PROJECT_NAME", "unrelated")
	t.Setenv("CHROMLER_IMAGE", "unrelated")
	check(t, os.Mkdir(filepath.Join(root, "bundle"), 0700))
	for _, name := range []string{"compose.yaml", "resolv.conf", "chromler"} {
		f.write("bundle/"+name, name)
	}
	f.write("bundle/config.schema.json", string(chromler.Schema))
	f.write("bundle/config.example.jsonc", string(chromler.Example))
	f.write("bundle/.env.example", "CHROMLER_IMAGE="+release+":1.1.1 # template\nCOMPOSE_PROJECT_NAME=fixture\nHTTP_WIREGUARD_CONFIG=\n")
	sample := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	f.write("provider.conf", "[Interface]\nPrivateKey = "+sample+"\nAddress = 10.1.1.1/32\n[Peer]\nPresharedKey = "+sample+"\n")
	return f
}

func (f fixture) command(args ...string) error { return Run(append([]string{"--dir", f.dir}, args...)) }
func (f fixture) ok(args ...string)            { f.t.Helper(); check(f.t, f.command(args...)) }
func (f fixture) fail(args ...string) {
	f.t.Helper()
	if f.command(args...) == nil {
		f.t.Fatalf("unexpected success of %s", args[0])
	}
}

func (f fixture) installArgs(image string, extra ...string) []string {
	return append([]string{"install", "--non-interactive", "--image", image, "--bin-dir", f.bin, "--wireguard", filepath.Join(f.root, "provider.conf")}, extra...)
}

func (f fixture) install(extra ...string) { f.t.Helper(); f.ok(f.installArgs("fixture", extra...)...) }
func (f fixture) assertLog(parts ...string) {
	f.t.Helper()
	log := f.read("compose-log")
	for _, part := range parts {
		i := strings.Index(log, part)
		if i < 0 {
			f.t.Fatalf("missing ordered operation %q in %s", part, log)
		}
		log = log[i+len(part):]
	}
}

func (f fixture) absent(parts ...string) {
	f.t.Helper()
	log := f.read("compose-log")
	for _, part := range parts {
		if strings.Contains(log, part) {
			f.t.Fatalf("unexpected operation %q", part)
		}
	}
}

func TestLifecycle(t *testing.T) {
	f := newFixture(t)
	f.install()
	for name, mode := range map[string]os.FileMode{"bin/chromler": 0755, "bin/.chromler-deployment": 0600, "deployment/secrets/wireguard.conf": 0600, "deployment/.env": 0600} {
		info, err := os.Stat(filepath.Join(f.root, name))
		check(t, err)
		if info.Mode().Perm() != mode {
			t.Errorf("%s permissions %o", name, info.Mode().Perm())
		}
	}
	configText := f.read("deployment/config.jsonc")
	cfg, err := config.Parse([]byte(configText))
	if err != nil || !cfg.Chromler.BrowserUpdates.OnFirstStart || !cfg.Chromler.BrowserUpdates.Automatic {
		t.Fatal("new installations must check Stable on first start and on schedule", err)
	}
	if f.read("inspected") != configText {
		t.Fatal("the target did not validate the fresh configuration")
	}
	f.remove("inspected")
	f.ok("start")
	f.assertLog("browser-vpn-config validate", "vpn-release validate-disable-http", "stop http-vpn", "vpn-release disable-http", "stop worker vpn", "browser-vpn-config browser", "check-vpn --role=browser")
	f.write("bundle/chromler", "replacement")
	f.ok("update", "fixture")
	if f.read("inspected") != configText {
		t.Fatal("the target didn't receive the original configuration")
	}
	if f.read("bin/chromler") != "replacement" {
		t.Fatal("launcher was not updated")
	}
	f.ok("uninstall")
	f.assertLog("down --remove-orphans")
	f.absent("--volumes", "PrivateKey", "PresharedKey")
	if exists(filepath.Join(f.bin, "chromler")) || exists(f.path("compose.yaml")) {
		t.Fatal("launcher or compose file retained")
	}
	if configText != f.read("deployment/config.jsonc") || f.read("provider.conf") != f.read("deployment/secrets/wireguard.conf") {
		t.Fatal("configuration or credentials changed")
	}
	f.install()
	if configText != f.read("deployment/config.jsonc") {
		t.Fatal("reinstall changed saved settings")
	}
}

func TestHTTPOnly(t *testing.T) {
	f := newFixture(t)
	f.ok("install", "--non-interactive", "--image", "fixture", "--bin-dir", f.bin, "--http-only", "--http-wireguard", filepath.Join(f.root, "provider.conf"))
	if !strings.Contains(f.read("deployment/.env"), "HTTP_WIREGUARD_CONFIG=./secrets/http-wireguard.conf\n") || exists(f.path("secrets/wireguard.conf")) {
		t.Fatal("incorrect standalone HTTP credential")
	}
	f.ok("validate")
	f.ok("start")
	f.write("settings", `{"browser":false,"http":true,"wait":120}`)
	f.ok("update", "fixture")
	f.fail("swap-pools")
	f.assertLog("http-vpn-config validate", "vpn-release disable-browser", "http-vpn-check --wait-ms=120000", "http-vpn-check --wait-ms=120000")
	f.absent(" browser-vpn-config ", " vpn-config ", "exec -T worker")
}

func TestApplyEachVPN(t *testing.T) {
	f := newFixture(t)
	f.install("--http-provider", "airvpn")
	if exists(f.path("secrets/http-wireguard.conf")) {
		t.Fatal("duplicated shared credential")
	}
	for _, role := range []string{"browser", "http"} {
		f.write("compose-log", "")
		f.write("invalid-input", "")
		f.fail("apply", role)
		f.absent(" stop ")
		f.remove("invalid-input")
		f.ok("apply", role)
		f.ok("stop", role)
		f.absent(" vpn-config ")
		if role == "browser" {
			f.assertLog("browser-vpn-config validate-browser", "stop worker vpn", "check-vpn --role=browser")
			f.absent("http-vpn")
		} else {
			f.assertLog("http-vpn-config validate-http", "stop http-vpn", "http-vpn-check --wait-ms=120000")
			f.absent("stop worker", "exec -T worker", "browser-vpn-config")
		}
	}
	f.write("worker-running", "")
	f.ok("start")
	f.assertLog("vpn-config validate", "check-vpn --role=browser", "check-vpn --role=http")
	f.write("compose-log", "")
	f.write("invalid-pair", "")
	f.fail("swap-pools")
	f.absent(" stop ")
	f.remove("invalid-pair")
	f.ok("swap-pools")
	f.assertLog("vpn-config validate-both", "stop worker vpn http-vpn", "vpn-config offline-both", "check-vpn --role=browser", "check-vpn --role=http")
	f.remove("deployment/secrets/wireguard.conf")
	f.ok("check", "http")
	f.remove("worker-running")
	f.ok("check", "http")
	f.assertLog("exec -T http-vpn /bin/sh /gluetun/wireguard/health.sh", "check-vpn --role=http", "http-vpn-check --wait-ms=120000")
}

func TestRetainDeploymentOnFailure(t *testing.T) {
	f := newFixture(t)
	f.install()
	for _, marker := range []string{"other-directory", "old-name", "down-fails"} {
		f.write(marker, "")
		f.fail("uninstall")
		f.remove(marker)
		if !exists(f.path("compose.yaml")) || !exists(filepath.Join(f.bin, "chromler")) {
			t.Fatal("files removed despite failure")
		}
	}
	f.write("compose-log", "")
	f.write("bundle/chromler", "replacement")
	f.write("broken", "")
	f.fail("update", "broken")
	if f.read("bin/chromler") != "chromler" {
		t.Fatal("incompatible bundle installed")
	}
	f.remove("deployment/compose.yaml")
	if ExitCode(f.command("uninstall")) != 2 {
		t.Fatal("expected input error on missing compose file")
	}
	f.absent(" stop ", "down --remove-orphans")
}

func TestRefuseUnmanagedFiles(t *testing.T) {
	f := newFixture(t)
	check(t, os.Mkdir(f.dir, 0700))
	f.write("deployment/private", "keep")
	f.fail(f.installArgs("fixture")...)
	if f.read("deployment/private") != "keep" {
		t.Fatal("private file overwritten")
	}
	f.remove("deployment/private")
	check(t, os.Mkdir(f.bin, 0700))
	f.write("bin/chromler", "another program")
	f.fail(f.installArgs("fixture")...)
	if f.read("bin/chromler") != "another program" {
		t.Fatal("unmanaged launcher overwritten")
	}
	f.remove("bin/chromler")
	check(t, os.Symlink(filepath.Join(f.root, "provider.conf"), filepath.Join(f.bin, "chromler")))
	f.fail(f.installArgs("fixture")...)
}

func TestStateOwnership(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("legacy-volumes", "")
	f.fail("start")
	f.absent(" stop ")
	f.write("legacy-container", f.dir+"\n")
	f.ok("start")
	f.ok("down")
	if strings.TrimSpace(f.read("volume-owner")) != f.dir {
		t.Fatal("missing reservation")
	}
	f.write("volume-owner", "/another-directory\n")
	for _, cmd := range []string{"status", "start", "stop", "down", "uninstall"} {
		f.fail(cmd)
	}
}

func TestRollbackRestoresFiles(t *testing.T) {
	f := newFixture(t)
	f.install()
	stage := t.TempDir()
	tx := transaction{stage: stage}
	payload := deployment{filepath.Join(stage, "files")}
	check(t, os.Mkdir(payload.dir, 0700))
	for _, group := range [][]string{bundle, records} {
		for _, name := range group {
			if name != ".chromler-executable" {
				check(t, os.WriteFile(payload.path(name), []byte("new"), 0600))
			}
		}
	}
	before := f.read("deployment/.env")
	if tx.commit(f.deployment, payload, f.bin, true) == nil {
		t.Fatal("expected replacement failure")
	}
	if f.read("deployment/.env") != before || f.read("deployment/compose.yaml") != "compose.yaml" || f.read("bin/chromler") != "chromler" {
		t.Fatal("rollback incomplete")
	}
}

func TestCrawlUsesStdin(t *testing.T) {
	f := newFixture(t)
	f.install()
	args := []string{"crawl", "https://fixture.test/doc?token=test-only", "--allow-origin", "https://fixture.test", "--allow-origin", "https://other.test", "--timeout-ms", "1200", "--extra-block-status", "406", "--response-type", "json"}
	f.ok(args...)
	f.ok(append(args, "--json")...)
	var body struct {
		URL, ResponseType  string
		AllowedOrigins     []string
		TimeoutMs          int
		ExtraBlockStatuses []int
	}
	check(t, json.Unmarshal([]byte(f.read("crawl-body")), &body))
	if body.URL != args[1] || body.ResponseType != "json" || len(body.AllowedOrigins) != 2 || body.TimeoutMs != 1200 || len(body.ExtraBlockStatuses) != 1 || body.ExtraBlockStatuses[0] != 406 {
		t.Fatal("request contract changed")
	}
	f.assertLog("submit raw", "submit json")
	f.absent("test-only")
	f.fail(append(args, "--expected-selector", "main")...)
	f.fail("crawl", args[1])
}

func TestConfigEdits(t *testing.T) {
	f := newFixture(t)
	f.install()
	source := "// Keep this comment\r\n" + strings.ReplaceAll(f.read("deployment/config.jsonc"), "\n", "\r\n")
	f.write("deployment/config.jsonc", source)
	f.ok("config", "show", "--effective")
	f.ok("config", "get", "debug.enabled")
	if f.read("deployment/config.jsonc") != source {
		t.Fatal("reading effective settings modified configuration")
	}
	f.ok("config", "set", "debug.enabled", "true")
	f.ok("config", "set", "chromler.browserUpdates.timezone", "UTC")
	edited := f.read("deployment/config.jsonc")
	if !strings.HasPrefix(edited, "// Keep this comment\r\n") || strings.Contains(strings.ReplaceAll(edited, "\r\n", ""), "\n") {
		t.Fatal("comments or newlines changed")
	}
	c, err := config.Parse([]byte(edited))
	check(t, err)
	if !c.Debug.Enabled || c.Chromler.BrowserUpdates.Timezone != "UTC" {
		t.Fatal("failed to set values")
	}
	f.fail("config", "set", "debug.enabled", "bad")
	f.fail("config", "unset", "version")
	if edited != f.read("deployment/config.jsonc") {
		t.Fatal("invalid setting written")
	}
	f.ok("config", "unset", "debug.enabled")
	c, err = config.Load(f.path("config.jsonc"))
	check(t, err)
	if c.Debug.Enabled {
		t.Fatal("failed to restore default")
	}
}
