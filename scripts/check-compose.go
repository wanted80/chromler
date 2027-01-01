// Validate the resolved development Compose model, then run its CLI with --help.
// This command receives only docker compose config output, never a secret mount.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

type volume struct {
	Type     string
	Source   string
	Target   string
	ReadOnly bool `json:"read_only"`
}
type service struct {
	Network     string         `json:"network_mode"`
	Depends     map[string]any `json:"depends_on"`
	Restart     string
	Volumes     []volume
	Entrypoint  []string
	Profiles    []string
	Healthcheck struct{ Test []string }
}

func main() {
	if err := checkCompose(os.Stdin, func(entry []string) error {
		return exec.Command(entry[0], append(entry[1:], "--help")...).Run()
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func checkCompose(input io.Reader, help func([]string) error) error {
	var failure error
	require := func(valid bool, name, field string) {
		if !valid && failure == nil {
			failure = fmt.Errorf("invalid Compose %s for %s", field, name)
		}
	}
	var cfg struct{ Services map[string]service }
	require(json.NewDecoder(input).Decode(&cfg) == nil, "project", "configuration")
	services := cfg.Services
	const binary = "/usr/local/bin/chromler"
	for name, target := range map[string]string{"worker": "vpn", "http-vpn-check": "http-vpn", "chromler": "vpn"} {
		require(services[name].Network == "service:"+target, name, "network namespace")
	}
	for name, parent := range map[string]string{"worker": "vpn", "vpn": "browser-vpn-config", "http-vpn": "http-vpn-config"} {
		s := services[name]
		_, ok := s.Depends[parent]
		require(ok && len(s.Depends) == 1, name, "dependency")
		require(s.Restart == "unless-stopped", name, "restart policy")
	}
	for _, a := range services["vpn"].Volumes {
		for _, b := range services["http-vpn"].Volumes {
			require(a.Source != b.Source, "VPN services", "shared volume")
		}
	}
	for name, s := range services {
		for _, v := range s.Volumes {
			require(!strings.HasSuffix(v.Target, "/docker.sock") && !strings.HasSuffix(v.Source, "/docker.sock"), name, "Docker socket mount")
		}
	}
	for name, want := range map[string][]string{
		"browser-vpn-config": {"/run/secrets/browser.conf"},
		"http-vpn-config":    {"/run/secrets/http.conf"},
		"vpn-config":         {"/run/secrets/browser.conf", "/run/secrets/http.conf"},
		"vpn-release":        {},
	} {
		s := services[name]
		require(s.Network == "none", name, "network isolation")
		require(slices.Equal(s.Entrypoint, []string{binary, "vpn-setup"}), name, "setup entry point")
		var targets []string
		for _, v := range s.Volumes {
			if strings.HasPrefix(v.Target, "/run/secrets/") {
				require(v.ReadOnly, name, "credential permissions")
				targets = append(targets, v.Target)
			}
		}
		slices.Sort(targets)
		require(slices.Equal(targets, want), name, "credential mounts")
		for _, path := range []string{"compose.yaml", "claimed-compose.yaml"} {
			require(slices.ContainsFunc(s.Volumes, func(v volume) bool { return v.Target == "/run/chromler-deployment/"+path && v.ReadOnly }), name, "owner evidence")
		}
	}
	require(slices.Contains(services["vpn-config"].Profiles, "http"), "vpn-config", "legacy profile")
	require(slices.ContainsFunc(services["http-vpn-config"].Volumes, func(v volume) bool { return v.Target == "/http-status" && !v.ReadOnly }), "http-vpn-config", "status volume")
	require(slices.ContainsFunc(services["worker"].Volumes, func(v volume) bool {
		return v.Type == "volume" && v.Source == "browser-installations" && v.Target == "/app/browsers" && !v.ReadOnly
	}), "worker", "persistent browser installations")
	for _, name := range []string{"worker", "http-vpn-check"} {
		require(slices.Equal(services[name].Entrypoint, []string{"/usr/bin/tini", "--", "flock", "-n", "-F", "/app/state", binary, name}), name, "state lock and command")
	}
	require(slices.Equal(services["worker"].Healthcheck.Test, []string{"CMD", binary, "health"}), "worker", "health command")
	entry := services["chromler"].Entrypoint
	require(slices.Equal(entry, []string{"/usr/bin/tini", "--", binary}), "chromler", "development entry point")
	if failure == nil {
		require(help(entry) == nil, "chromler", "help command")
	}
	return failure
}
