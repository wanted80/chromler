package vpn

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/wanted80/chromler/internal/config"
)

// Executed by the Gluetun container from its root-owned read-only volume.
const startScript = `#!/bin/sh
set -eu
test -f /gluetun/wireguard/ready
set -a
. /gluetun/wireguard/settings.env
set +a
cp /gluetun/wireguard/staged.json /run/vpn-status/applied.json.tmp
chmod 644 /run/vpn-status/applied.json.tmp
mv /run/vpn-status/applied.json.tmp /run/vpn-status/applied.json
rm -f /run/vpn-status/ip /run/vpn-status/disabled /run/vpn-status/http-healthy-since
rm -f /run/http-vpn-health/healthy-since
exec /gluetun-entrypoint
`
const healthScript = `#!/bin/sh
set -eu
stamp=/run/http-vpn-health/healthy-since
if /gluetun-entrypoint healthcheck; then
  if [ ! -s "$stamp" ] || [ /run/vpn-status/applied.json -nt "$stamp" ] || [ /run/vpn-status/ip -nt "$stamp" ]; then
    temporary="$stamp.$$"
    trap 'rm -f "$temporary"' EXIT
    date +%s > "$temporary"
    mv "$temporary" "$stamp"
  fi
else
  rm -f "$stamp"
  exit 1
fi
`
const browserAuth = `[[roles]]
name = "browser-country"
routes = ["GET /v1/publicip/ip"]
auth = "none"

[[roles]]
name = "browser-recovery"
routes = ["GET /v1/vpn/status", "PUT /v1/vpn/status"]
auth = "apikey"
apikey = "%s"
`
const httpAuth = `[[roles]]
name = "http-status"
routes = ["GET /v1/publicip/ip"]
auth = "none"
`

// ConfiguredSettings contains only the non-secret Gluetun values derived
// from config.jsonc. The CLI compares these with the running service.
func ConfiguredSettings(v config.VPN) (map[string]string, error) {
	values, err := config.ProviderFilters(v)
	if err != nil {
		return nil, err
	}
	values["VPN_SERVICE_PROVIDER"] = v.Provider
	values["UPDATER_PERIOD"] = strconv.Itoa(v.ServerUpdates.IntervalHours) + "h"
	values["UPDATER_MIN_RATIO"] = strconv.FormatFloat(float64(v.ServerUpdates.MinRatio)/100, 'f', -1, 64)
	return values, nil
}

func settings(v config.VPN, role string) (string, error) {
	values, err := ConfiguredSettings(v)
	if err != nil {
		return "", err
	}
	maps.Copy(values, map[string]string{
		"VPN_TYPE": "wireguard", "FIREWALL": "on",
		"HEALTH_RESTART_VPN": "on", "HEALTH_SERVER_ADDRESS": "0.0.0.0:9999",
		"UPDATER_VPN_SERVICE_PROVIDERS": v.Provider,
		"PUBLICIP_FILE":                 "/run/vpn-status/ip",
		"FIREWALL_INPUT_PORTS":          "3000,3002,9999",
		"HTTPPROXY":                     "off", "HTTPPROXY_LOG": "off", "HTTPPROXY_LISTENING_ADDRESS": ":8888",
		"HTTPPROXY_STEALTH":                        "on",
		"HTTP_CONTROL_SERVER_ADDRESS":              "127.0.0.1:8000",
		"HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH": "/gluetun/wireguard/control-auth.toml",
	})
	if role == "http" {
		values["FIREWALL_INPUT_PORTS"] = "8000,8888,9999"
		values["HTTPPROXY"] = "on"
		values["HTTP_CONTROL_SERVER_ADDRESS"] = "0.0.0.0:8000"
	}
	var out strings.Builder
	for _, name := range slices.Sorted(maps.Keys(values)) {
		value := values[name]
		if strings.ContainsAny(value, "\r\n\x00") {
			return "", errors.New("unsafe Gluetun setting")
		}
		fmt.Fprintf(&out, "%s='%s'\n", name, strings.ReplaceAll(value, "'", "'\\''"))
	}
	return out.String(), nil
}

func remove(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

var revisionName = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")

func prune(dir, active string) error {
	entries, err := os.ReadDir(dir + "/revisions")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return removeStaleRevisions(dir, active, entries)
}

func removeStaleRevisions(dir, active string, entries []os.DirEntry) error {
	for _, entry := range entries {
		name := entry.Name()
		if revisionName.MatchString(name) && name != active {
			if err := os.RemoveAll(dir + "/revisions/" + name); err != nil {
				return err
			}
		}
	}
	return nil
}

func releasePool(root, role string) error {
	dir := root + "/" + role + "-config"
	if role == "http" {
		if err := remove(root + "/http-health/healthy-since"); err != nil {
			return err
		}
		if err := os.WriteFile(root+"/http-status/disabled", []byte("disabled\n"), 0644); err != nil {
			return err
		}
	}
	for _, path := range []string{dir + "/ready", root + "/" + role + "-status/applied.json", dir + "/staged.json", dir + "/current"} {
		if err := remove(path); err != nil {
			return err
		}
	}
	return prune(dir, "")
}

func swapLink(path, target string) error {
	if err := remove(path + ".next"); err != nil {
		return err
	}
	if err := os.Symlink(target, path+".next"); err != nil {
		return err
	}
	return os.Rename(path+".next", path)
}

// Never publish a partial start wrapper or readiness marker.
func publishFile(path, contents string) error {
	tmp := path + ".tmp"
	if err := remove(tmp); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, []byte(contents), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeRevision(path string, files map[string]string, state applied) error {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	for name, contents := range files {
		if err := os.WriteFile(path+"/"+name, []byte(contents), 0600); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path+"/staged.json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(state), f.Close())
}

func stage(root, role string, v config.VPN, p prepared, key string) error {
	env, err := settings(v, role)
	if err != nil {
		return err
	}
	files := map[string]string{"wg0.conf": p.wireguard, "settings.env": env}
	if role == "browser" {
		files["control-auth.toml"] = fmt.Sprintf(browserAuth, key)
	} else {
		files["control-auth.toml"] = httpAuth
		files["health.sh"] = healthScript
	}
	dir := root + "/" + role + "-config"
	if err := os.MkdirAll(dir+"/revisions", 0700); err != nil {
		return err
	}
	var id [16]byte
	rand.Read(id[:])
	revision := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	return publishRevision(dir, revision, files, p.applied)
}

func publishRevision(dir, revision string, files map[string]string, state applied) error {
	if err := writeRevision(dir+"/revisions/"+revision, files, state); err != nil {
		return err
	}
	for _, name := range append(slices.Sorted(maps.Keys(files)), "staged.json") {
		if err := swapLink(dir+"/"+name, "current/"+name); err != nil {
			return err
		}
	}
	if err := publishFile(dir+"/start.sh", startScript); err != nil {
		return err
	}
	// A single rename publishes the matching credentials, settings and pool.
	if err := swapLink(dir+"/current", "revisions/"+revision); err != nil {
		return err
	}
	return prune(dir, revision)
}
