package vpn

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestSetupRejectsUnverifiedClaimsAndRetainedState(t *testing.T) {
	cfg := fixtureConfig(t)
	t.Setenv("CHROMLER_DEPLOYMENT_DIR", "relative")
	if err := Setup(cfg, "validate"); err == nil {
		t.Fatal("accepted relative deployment claim")
	}
	root := newVolume(t)
	for _, action := range []string{"unknown", "disable-browser", "disable-http"} {
		if err := setup(cfg, action, root, "/here", false); err == nil {
			t.Fatal("accepted action", action)
		}
	}
	policy := root + "/app/state/sites.json"
	mustWrite(t, policy, []byte("retained policy"))
	if err := setup(cfg, "validate", root, "/here", false); err == nil {
		t.Fatal("claimed unowned volume")
	}
	if err := setup(cfg, "validate", root, "/here", true); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, policy) != "retained policy" || strings.TrimSpace(mustRead(t, root+"/app/state/.deployment-owner.json")) != `"/here"` {
		t.Fatal("incorrect legacy ownership adoption")
	}
	if err := os.Remove(root + "/run/secrets/browser.conf"); err != nil {
		t.Fatal(err)
	}
	if err := setup(cfg, "validate-browser", root, "/here", false); err == nil {
		t.Fatal("accepted missing VPN input")
	}
}

func TestSetupPreflightPreservesReadyPools(t *testing.T) {
	cfg := fixtureConfig(t)
	root := newVolume(t)
	if err := setup(cfg, "offline-both", root, "/here", false); err != nil {
		t.Fatal(err)
	}
	browser := mustRead(t, root+"/browser-config/staged.json")
	http := mustRead(t, root+"/http-config/staged.json")
	// Reject overlap before writing either staged revision.
	cfg.VPNs.HTTP.Countries = []string{"nl"}
	if err := setup(cfg, "offline-both", root, "/here", false); err == nil {
		t.Fatal("overlap accepted")
	}
	cfg.VPNs.HTTP.Countries = []string{"Sweden"}
	mustWrite(t, root+"/browser-control/key", []byte("corrupt"))
	if err := setup(cfg, "validate-both", root, "/here", false); err == nil {
		t.Fatal("invalid control credential accepted")
	}
	if mustRead(t, root+"/browser-config/staged.json") != browser || mustRead(t, root+"/http-config/staged.json") != http {
		t.Fatal("partial pool update")
	}
	for _, role := range []string{"browser", "http"} {
		if mustRead(t, root+"/"+role+"-config/ready") != "validated\n" {
			t.Fatal("preflight cleared ready pool")
		}
	}
	mustWrite(t, root+"/browser-status/applied.json", []byte("{}"))
	if err := setup(cfg, "http", root, "/here", false); err == nil {
		t.Fatal("malformed active pool ignored")
	}
}

func TestInterruptedSetupLeavesBothRolesUnready(t *testing.T) {
	cfg := fixtureConfig(t)
	root := newVolume(t)
	if err := setup(cfg, "offline-both", root, "/here", false); err != nil {
		t.Fatal(err)
	}
	// An interrupted previous stage left a nonempty directory at the temporary link.
	obstacle := root + "/http-config/current.next"
	if err := os.Mkdir(obstacle, 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, obstacle+"/unrelated", []byte("untouched"))
	if err := setup(cfg, "offline-both", root, "/here", false); err == nil {
		t.Fatal("partial setup succeeded")
	}
	for _, role := range []string{"browser", "http"} {
		if _, err := os.Stat(root + "/" + role + "-config/ready"); !os.IsNotExist(err) {
			t.Fatal(role, "still ready")
		}
	}
	if mustRead(t, obstacle+"/unrelated") != "untouched" {
		t.Fatal("unrelated file changed")
	}
}

func TestSetupSanitizesGluetunSettings(t *testing.T) {
	v := fixtureConfig(t).VPNs.HTTP
	v.Cities = []string{"O'Brien"}
	env, err := settings(v, "http")
	if err != nil || !strings.Contains(env, `SERVER_CITIES='O'\''Brien'`) || !strings.Contains(env, "HTTPPROXY='on'") {
		t.Fatal(err)
	}
	v.Cities = []string{"invalid\nsetting"}
	if _, err := settings(v, "http"); err == nil {
		t.Fatal("accepted multiline setting")
	}
	v.Provider = "unsupported"
	if _, err := settings(v, "http"); err == nil {
		t.Fatal("unsupported provider")
	}
}

func TestCredentialValidationByEnabledRole(t *testing.T) {
	cfg := fixtureConfig(t)
	for before, after := range map[string]string{
		"MTU = 1350": "MTU = 575", "PersistentKeepalive = 25": "PersistentKeepalive = 65536",
		"[Interface]": "invalid", "10.1.1.1/32, ": "", "[Peer]": "[Peer] ; comment\ninvalid",
	} {
		data := bytes.Replace(credential(1), []byte(before), []byte(after), 1)
		if err := ValidateCredentials(cfg, data, credential(2)); err == nil {
			t.Errorf("accepted malformed browser input at %s", before)
		}
		if err := ValidateCredentials(cfg, credential(2), data); err == nil {
			t.Errorf("accepted malformed HTTP input at %s", before)
		}
	}
	cfg.VPNs.Browser.Enabled = false
	if err := ValidateCredentials(cfg, nil, credential(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(cfg.VPNs.Browser, credential(1)); err == nil {
		t.Fatal("disabled browser prepared")
	}
	cfg.VPNs.HTTP.Enabled = false
	if err := ValidateCredentials(cfg, nil, nil); err == nil {
		t.Fatal("no enabled tunnel")
	}
}

func TestStagingRejectsDamagedVolumeLayout(t *testing.T) {
	for _, rel := range []string{
		"app/state/.deployment-owner.json", "http-status/applied.json", "browser-config/ready",
		"browser-config/staged.json", "browser-config/start.sh.tmp", "browser-config/start.sh",
	} {
		t.Run(rel, func(t *testing.T) {
			cfg := fixtureConfig(t)
			root := newVolume(t)
			target := root + "/" + rel
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, target+"/unrelated", []byte("preserved"))
			if err := setup(cfg, "browser", root, "/here", true); err == nil {
				t.Fatal("overwrote unknown volume layout")
			}
			if mustRead(t, target+"/unrelated") != "preserved" {
				t.Fatal("replaced unrelated file")
			}
		})
	}
}

func TestReleaseRefusesIncompleteCleanup(t *testing.T) {
	for _, rel := range []string{"http-health/healthy-since", "http-status/disabled", "http-config/ready"} {
		t.Run(rel, func(t *testing.T) {
			root := newVolume(t)
			dir := root + "/" + rel
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, dir+"/saved", []byte("saved"))
			if err := releasePool(root, "http"); err == nil {
				t.Fatal("incomplete release accepted")
			}
			if mustRead(t, dir+"/saved") != "saved" {
				t.Fatal("unexpected deletion")
			}
		})
	}
	root := newVolume(t)
	if err := releasePool(root, "browser"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, root+"/browser-config/revisions", []byte("not a directory"))
	if err := releasePool(root, "browser"); err == nil {
		t.Fatal("lost revisions")
	}
}

func TestSetupRejectsMissingOrUnsafeInputs(t *testing.T) {
	cfg := fixtureConfig(t)
	root := newVolume(t)
	mustWrite(t, root+"/run/secrets/browser.conf", []byte("[Interface]"))
	if err := setup(cfg, "browser", root, "/here", false); err == nil {
		t.Fatal("empty provider accepted")
	}
	cfg.VPNs.Browser.Enabled = false
	if err := setup(cfg, "validate", root, "/here", false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root + "/http-health"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, root+"/http-health", nil)
	if err := setup(cfg, "http", root, "/here", false); err == nil {
		t.Fatal("invalid health directory accepted")
	}
	if _, err := ensureControl(root, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureControl(root, ""); err == nil {
		t.Fatal("replaced existing control credential")
	}
	if _, err := ensureControl(root+"/run/secrets/browser.conf", ""); err == nil {
		t.Fatal("invalid control directory accepted")
	}
	if _, err := setupLock(cfg, root+"/run/secrets/browser.conf"); err == nil {
		t.Fatal("invalid lock directory accepted")
	}
	if err := reserve(t.TempDir(), "/here", false, false); err == nil {
		t.Fatal("missing retained-state mounts treated as empty")
	}
	cfg.VPNs.HTTP.Regions = []string{"invalid\nsetting"}
	if err := stage(root, "http", cfg.VPNs.HTTP, prepared{}, ""); err == nil {
		t.Fatal("invalid setting staged")
	}
	cfg.VPNs.HTTP.Regions = nil
	mustWrite(t, root+"/http-config/revisions", nil)
	if err := stage(root, "http", cfg.VPNs.HTTP, prepared{}, ""); err == nil {
		t.Fatal("invalid revision layout accepted")
	}
}

func TestAppliedPoolsRejectMissingOrAliasedCountries(t *testing.T) {
	a := applied{Version: 2, Provider: "airvpn", Identity: strings.Repeat("a", 64), Countries: []string{"Custom territory"}}
	b := a
	b.Countries = []string{"  CUSTOM TERRITORY  "}
	if err := independent(a, b); err == nil {
		t.Fatal("case-only difference bypassed shared pool guard")
	}
	b.Countries = nil
	if err := independent(a, b); err == nil {
		t.Fatal("unrestricted shared pool accepted")
	}
	if name, countries, err := AppliedPool([]byte(`{"version":2,"provider":"airvpn","identity":"` + a.Identity + `","countries":[" "]}`)); err == nil || name != "" || countries != nil {
		t.Fatal("blank country accepted")
	}
}

func TestSetupVerifiesMountedDeploymentIdentity(t *testing.T) {
	cfg := fixtureConfig(t)
	root := newVolume(t)
	t.Setenv("CHROMLER_DEPLOYMENT_DIR", "/deployed")
	dir := root + "/run/chromler-deployment"
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	actual, claim := dir+"/compose.yaml", dir+"/claimed-compose.yaml"
	mustWrite(t, actual, []byte("fixture"))
	mustWrite(t, claim, []byte("fixture"))
	if err := setupFromMounts(cfg, "validate", root); err == nil {
		t.Fatal("different files with same content accepted")
	}
	if err := os.Remove(claim); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(actual, claim); err != nil {
		t.Fatal(err)
	}
	if err := setupFromMounts(cfg, "validate", root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROMLER_DEPLOYMENT_DIR", "/different")
	if err := setupFromMounts(cfg, "validate", root); err == nil {
		t.Fatal("changed owner")
	}
}

func TestFailedReadinessPublicationRevokesBothMarkers(t *testing.T) {
	root := newVolume(t)
	if err := os.Mkdir(root+"/http-config/ready", 0700); err != nil {
		t.Fatal(err)
	}
	if err := markReady(root, []string{"browser", "http"}); err == nil {
		t.Fatal("partial publication")
	}
	if _, err := os.Stat(root + "/browser-config/ready"); !os.IsNotExist(err) {
		t.Fatal("first pool became usable despite failed swap")
	}
}

func TestSetupWithBrokenRuntimeMounts(t *testing.T) {
	cfg := fixtureConfig(t)
	root := newVolume(t)
	absent := root + "/missing"
	if err := runtimePermissions(absent, 0700); err == nil {
		t.Fatal("missing owner-only mount")
	}
	if f, err := lockVolume(absent, cfg.Setup); err == nil {
		f.Close()
		t.Fatal("locked absent mount")
	}
	if err := swapLink(absent+"/active", "new"); err == nil {
		t.Fatal("published absent link")
	}
	if err := publishFile(absent+"/start.sh", startScript); err == nil {
		t.Fatal("published absent wrapper")
	}
	if err := os.Remove(root + "/browser-control"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(absent, root+"/browser-control"); err != nil {
		t.Fatal(err)
	}
	if err := setup(cfg, "browser", root, "/here", true); err == nil {
		t.Fatal("accepted missing control mount")
	}
}

func TestRevisionRejectsCollisionsAndWriteFailures(t *testing.T) {
	root := newVolume(t)
	for name, files := range map[string]map[string]string{
		"missing-subdirectory": {"missing/settings.env": "value"},
		"duplicate-metadata":   {"staged.json": "untrusted"},
		"existing":             {},
	} {
		path := root + "/" + name
		if name == "existing" {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeRevision(path, files, applied{}); err == nil {
			t.Fatal("published invalid revision", name)
		}
	}
}

func TestWireGuardLegacyNumericFieldsAndInvalidKeySizes(t *testing.T) {
	cfg := fixtureConfig(t)
	v := cfg.VPNs.Browser
	raw := strings.NewReplacer("/32", "/032", "MTU = 1350", "MTU = 01350", "PersistentKeepalive = 25", "PersistentKeepalive = 025").Replace(string(credential(1)))
	out, err := prepare(v, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"10.1.1.1/032", "MTU = 01350", "PersistentKeepalive = 025"} {
		if !strings.Contains(out.wireguard, expected) {
			t.Fatal("changed legacy numeric setting", expected)
		}
	}
	// A 44-character base64 encoding can represent 31, 32 or 33 bytes.
	for _, bad := range []string{strings.Repeat("A", 42) + "==", strings.Repeat("A", 44)} {
		if _, err := prepare(v, []byte("[Interface]\nPrivateKey = "+bad)); err == nil || strings.Contains(err.Error(), bad) {
			t.Fatal("invalid private key accepted or leaked")
		}
	}
	if _, err := deviceIdentity([]byte("not a public key")); err == nil {
		t.Fatal("hashed unsupported public key representation")
	}
}

func TestStaleRevisionCleanupFailsWhenMountChanges(t *testing.T) {
	dir := t.TempDir()
	const current = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const stale = "11111111-2222-3333-4444-555555555555"
	revisions := dir + "/revisions"
	for _, name := range []string{current, stale, "unrelated"} {
		if err := os.MkdirAll(revisions+"/"+name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("revisions/"+current, dir+"/current"); err != nil {
		t.Fatal(err)
	}
	if err := publishRevision(dir, current, nil, applied{}); err == nil {
		t.Fatal("overwrote an existing revision")
	}
	entries, err := os.ReadDir(revisions)
	if err != nil {
		t.Fatal(err)
	}
	// Replace the directory after enumeration. A failed cleanup must not be
	// reported as a successful credential release.
	if err := os.Rename(revisions, revisions+".saved"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, revisions, []byte("changed"))
	if err := removeStaleRevisions(dir, current, entries); err == nil {
		t.Fatal("ignored changed revision mount")
	}
	if err := os.Remove(revisions); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(revisions+".saved", revisions); err != nil {
		t.Fatal(err)
	}
	if err := prune(dir, current); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{current, "unrelated"} {
		if _, err := os.Stat(revisions + "/" + name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(revisions + "/" + stale); !os.IsNotExist(err) {
		t.Fatal("old credentials retained")
	}
}
