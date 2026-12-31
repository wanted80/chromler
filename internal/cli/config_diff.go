package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/vpn"
)

// Only compare the effective settings used by long-running services. In
// particular, the worker's bind mount may still refer to an older file.
func (d deployment) configDiff(ctx context.Context, p project, services inventory) error {
	source, err := d.serviceConfig(p)
	if err != nil {
		return err
	}
	cfg, err := config.Parse(source)
	if err != nil {
		return invalid("%s", err)
	}
	var rows []string
	if services.running("worker") {
		raw, err := d.composeOutput(ctx, "", "exec", "-T", "worker", runtimeCLI, "operator", "runtime-config")
		if err != nil {
			return err
		}
		var live, desired object
		if json.Unmarshal([]byte(raw), &live) != nil {
			return invalid("Cannot read the running worker configuration.")
		}
		// The typed configuration contains only JSON values.
		encoded, _ := json.Marshal(cfg)
		_ = json.Unmarshal(encoded, &desired)
		for _, group := range []string{"chromler", "debug", "httpStatus"} {
			if _, ok := live[group].(object); !ok {
				return invalid("The worker did not report %s settings.", group)
			}
			rows = append(rows, settingChanges(group, live[group], desired[group])...)
		}
	} else if cfg.VPNs.Browser.Enabled {
		rows = append(rows, "Worker stopped. Worker settings are unavailable.")
	}
	for _, role := range []string{"browser", "http"} {
		v := cfg.VPNs.Browser
		if role == "http" {
			v = cfg.VPNs.HTTP
		}
		name := service(role)
		if !services.running(name) {
			if v.Enabled {
				rows = append(rows, name+" stopped. VPN settings are unavailable.")
			}
			continue
		}
		prefix := "vpns." + role + "."
		if !v.Enabled {
			rows = append(rows, prefix+"enabled  true -> false")
			continue
		}
		changes, err := d.vpnChanges(ctx, role, v)
		if err != nil {
			return err
		}
		rows = append(rows, changes...)
	}
	if len(rows) == 0 {
		fmt.Println("No differences in running services.")
	} else {
		fmt.Println("Running -> configured")
		fmt.Println(strings.Join(rows, "\n"))
	}
	return nil
}

var vpnSettingNames = map[string]string{
	"VPN_SERVICE_PROVIDER": "provider", "SERVER_COUNTRIES": "countries", "SERVER_REGIONS": "regions",
	"SERVER_CITIES": "cities", "SERVER_NAMES": "names", "SERVER_HOSTNAMES": "hostnames",
	"UPDATER_PERIOD": "serverUpdates.intervalHours", "UPDATER_MIN_RATIO": "serverUpdates.minRatio",
}

func (d deployment) vpnChanges(ctx context.Context, role string, v config.VPN) ([]string, error) {
	// Read only the listed Gluetun settings and the bounded applied state.
	// A NUL separates the environment lines from the JSON in one Compose exec.
	const script = `tr "\000" "\n" < /proc/1/environ | grep -E "^($1)="
printf '\000'
head -c 16385 /run/vpn-status/applied.json 2>/dev/null || :`
	name := service(role)
	keys := slices.Sorted(maps.Keys(vpnSettingNames))
	raw, err := d.composeOutput(ctx, "", "exec", "-T", name, "sh", "-ec", script, "sh", strings.Join(keys, "|"))
	if err != nil {
		return nil, err
	}
	env, record, _ := strings.Cut(raw, "\x00")
	applied := map[string]string{}
	for line := range strings.SplitSeq(env, "\n") {
		key, value, _ := strings.Cut(line, "=")
		applied[key] = value
	}
	// Parse already validated the provider and all of its filters.
	expected, _ := vpn.ConfiguredSettings(v)
	prefix := "vpns." + role + "."
	var rows []string
	for _, key := range keys {
		value, ok := applied[key]
		if !ok {
			return nil, invalid("Cannot read %s settings from %s.", key, name)
		}
		rows = append(rows, settingChanges(prefix+vpnSettingNames[key], value, expected[key])...)
	}
	// Windscribe can map different country pools to identical region filters.
	// Avoid repeating a change already shown by the country filter.
	provider, countries, err := vpn.AppliedPool([]byte(record))
	if err != nil || len(record) > 16384 || provider != applied["VPN_SERVICE_PROVIDER"] {
		rows = append(rows, prefix+"countries  applied pool unavailable")
	} else if applied["SERVER_COUNTRIES"] == expected["SERVER_COUNTRIES"] && !maps.Equal(vpn.CountrySet(countries), vpn.CountrySet(v.Countries)) {
		rows = append(rows, settingChanges(prefix+"countries", countries, v.Countries)...)
	}
	return rows, nil
}

func settingChanges(key string, current, desired any) []string {
	if fields, ok := desired.(object); ok {
		live, _ := current.(object)
		var rows []string
		for _, k := range slices.Sorted(maps.Keys(fields)) {
			path := key + "." + k
			if _, exists := live[k]; !exists {
				rows = append(rows, path+"  unavailable on the running worker")
				continue
			}
			rows = append(rows, settingChanges(path, live[k], fields[k])...)
		}
		return rows
	}
	from, _ := json.Marshal(current)
	to, _ := json.Marshal(desired)
	if string(from) == string(to) {
		return nil
	}
	if strings.HasSuffix(key, "Ips") {
		return []string{key + "  changed (addresses hidden)"}
	}
	return []string{fmt.Sprintf("%s  %s -> %s", key, from, to)}
}
