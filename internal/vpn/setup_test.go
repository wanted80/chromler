package vpn

import (
	"bytes"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/wanted80/chromler/internal/config"
)

func fixtureConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`{"version":1,"vpns":{"browser":{"provider":"airvpn","countries":["Netherlands"]},"http":{"provider":"airvpn","countries":["Sweden"],"enabled":true}},"chromler":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Chromler.StatePath = t.TempDir() + "/sites.json"
	return cfg
}

func credential(seed byte) []byte {
	key := func(n byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{n}, 32)) }
	return []byte("[Interface]\nPrivateKey = " + key(seed) + "\nAddress = 10.1.1.1/32, fd00::2/128\nMTU = 1350\nPostUp = forbidden\n[Peer]\nPublicKey = " + key(3) + "\nPresharedKey = " + key(4) + "\nEndpoint = example.invalid:1234\nAllowedIPs = 0.0.0.0/0, ::/0\nPersistentKeepalive = 25\n")
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProviders(t *testing.T) {
	v := fixtureConfig(t).VPNs.Browser
	for _, provider := range []string{"airvpn", "fastestvpn", "ivpn", "mullvad", "nordvpn", "protonvpn", "surfshark", "windscribe"} {
		v.Provider = provider
		t.Run(provider, func(t *testing.T) {
			env, err := settings(v, "browser")
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"VPN_TYPE='wireguard'", "FIREWALL='on'", "HEALTH_RESTART_VPN='on'", "VPN_SERVICE_PROVIDER='" + provider + "'", "HTTPPROXY_LOG='off'", "HTTP_CONTROL_SERVER_ADDRESS='127.0.0.1:8000'"} {
				if !strings.Contains(env, line) {
					t.Errorf("missing %s", line)
				}
			}
			if _, err := prepare(v, credential(1)); err != nil {
				t.Fatal(err)
			}
			minimal := bytes.Split(credential(1), []byte("Address"))[0]
			_, err = prepare(v, minimal)
			if (err == nil) != (provider == "nordvpn" || provider == "protonvpn") {
				t.Error("wrong default address")
			}
		})
	}
	v.Provider = "windscribe"
	v.Countries = []string{"Canada", "United States", "United Kingdom", "Japan", "Bosnia and Herzegovina"}
	filters, err := config.ProviderFilters(v)
	if err != nil || filters["SERVER_COUNTRIES"] != "" || filters["SERVER_REGIONS"] != "Canada East,Canada West,WINDFLIX CA,US Central,US East,US West,WINDFLIX US,United Kingdom,WINDFLIX UK,Japan,WINDFLIX JP,Bosnia" {
		t.Fatal(filters, err)
	}
	v.Regions = []string{"Germany"}
	if _, err := config.ProviderFilters(v); err == nil {
		t.Fatal("foreign region accepted")
	}
	for value, code := range map[string]string{" SE ": "se", "Czechia": "cz", "Canada": "ca", "United States of America": "us", "New Zealand": "nz", "Japan": "jp"} {
		if c, ok := config.HTTPCountry(value); !ok || c.Code != code {
			t.Errorf("%s: %v", value, c)
		}
	}
}

func TestWireGuardCredentials(t *testing.T) {
	cfg := fixtureConfig(t)
	first, err := prepare(cfg.VPNs.Browser, credential(1))
	if err != nil {
		t.Fatal(err)
	}
	marked := append([]byte("\ufeff"), credential(1)...)
	original := bytes.Clone(marked)
	same, err := prepare(cfg.VPNs.Browser, marked)
	if err != nil || same.Identity != first.Identity || same.wireguard != first.wireguard || !bytes.Equal(marked, original) {
		t.Fatal("leading UTF-8 marker changed the provider file or prepared credentials", err)
	}
	for _, field := range []string{"PostUp", "Endpoint", "PublicKey", "::/0", "fd00:"} {
		if strings.Contains(first.wireguard, field) {
			t.Errorf("unsafe field retained %s", field)
		}
	}
	for _, bad := range []string{"[Other]", "[Interface]", "PresharedKey = invalid", "PersistentKeepalive = 25"} {
		if _, err := prepare(cfg.VPNs.Browser, append(credential(1), bad...)); err == nil {
			t.Fatal("malformed input accepted")
		}
	}
	split := bytes.ReplaceAll(credential(1), []byte("0.0.0.0/0"), []byte("10.0.0.0/8"))
	if _, err := prepare(cfg.VPNs.Browser, split); err == nil {
		t.Error("split tunnel accepted")
	}
	if err := ValidateCredentials(cfg, credential(1), nil); err != nil {
		t.Fatal(err)
	}
	cfg.VPNs.HTTP.Countries = []string{"nl"}
	if err := ValidateCredentials(cfg, credential(1), credential(2)); err != nil {
		t.Fatal(err)
	}
	// Two encodings that produce the same clamped device identity.
	changed := bytes.Repeat([]byte{1}, 32)
	changed[0] ^= 7
	clamped := bytes.Replace(credential(1), []byte(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))), []byte(base64.StdEncoding.EncodeToString(changed)), 1)
	if err := ValidateCredentials(cfg, credential(1), clamped); err == nil {
		t.Fatal("overlap accepted")
	}
}

func newVolume(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"run/secrets", "browser-config", "http-config", "browser-status", "http-status", "app/state", "browser-control", "http-health"} {
		if err := os.MkdirAll(root+"/"+dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"browser", "http"} {
		mustWrite(t, root+"/run/secrets/"+role+".conf", credential(1))
	}
	return root
}

func TestPrepareAndRelease(t *testing.T) {
	root := newVolume(t)
	cfg := fixtureConfig(t)
	run := func(action string) {
		t.Helper()
		if err := setup(cfg, action, root, "/here", false); err != nil {
			t.Fatal(err)
		}
	}
	run("validate-both")
	if _, err := os.Stat(root + "/browser-control/key"); !os.IsNotExist(err) {
		t.Fatal("preflight changed credential")
	}
	run("offline-both")
	key := mustRead(t, root+"/browser-control/key")
	if !validHash.MatchString(key) || !strings.Contains(mustRead(t, root+"/browser-config/control-auth.toml"), key) {
		t.Fatal("control credential mismatch")
	}
	if strings.Contains(mustRead(t, root+"/http-config/control-auth.toml"), "PUT") {
		t.Fatal("HTTP mutation route")
	}
	if mustRead(t, root+"/run/secrets/browser.conf") != string(credential(1)) {
		t.Fatal("credential modified")
	}
	if err := setup(cfg, "browser", root, "/other", true); err == nil {
		t.Fatal("ownership changed")
	}
	mustWrite(t, root+"/http-status/applied.json", []byte(mustRead(t, root+"/http-config/staged.json")))
	cfg.VPNs.HTTP.Enabled = false
	cfg.VPNs.Browser.Countries = []string{"Sweden"}
	if err := setup(cfg, "browser", root, "/here", false); err == nil {
		t.Fatal("overlap with applied pool")
	}
	run("validate-disable-http")
	run("disable-http")
	run("browser")
	if key != mustRead(t, root+"/browser-control/key") {
		t.Fatal("control key changed")
	}
	for role, want := range map[string]int{"http": 0, "browser": 1} {
		rev, err := os.ReadDir(root + "/" + role + "-config/revisions")
		if err != nil || len(rev) != want {
			t.Fatal(role, err, len(rev))
		}
	}
	if _, err := os.Stat(root + "/http-config/ready"); !os.IsNotExist(err) {
		t.Fatal("released pool still ready")
	}
}

func TestSetupLockAndHTTPOnly(t *testing.T) {
	root := newVolume(t)
	cfg := fixtureConfig(t)
	cfg.VPNs.Browser.Enabled = false
	cfg.Setup.LockTimeoutMs = 5
	if err := os.Remove(root + "/run/secrets/browser.conf"); err != nil {
		t.Fatal(err)
	}
	lock, err := setupLock(cfg, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup(cfg, "http", root, "/here", false); err == nil {
		t.Error("setup lock ignored")
	}
	lock.Close()
	if err := setup(cfg, "http", root, "/here", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root + "/browser-control/key"); !os.IsNotExist(err) {
		t.Fatal("HTTP-only setup touched control key")
	}
	if err := setup(cfg, "browser", root, "/here", false); err == nil {
		t.Fatal("inactive browser accepted")
	}
}
