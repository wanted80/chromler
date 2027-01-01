package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestComposeCheckerExit(t *testing.T) {
	if os.Getenv("CHROMLER_MAIN_TEST") == "compose" {
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestComposeCheckerExit$")
	cmd.Env = append(os.Environ(), "CHROMLER_MAIN_TEST=compose")
	cmd.Stdin = strings.NewReader(`{"services": "private fixture value"`)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.TrimSpace(string(output)) != "invalid Compose configuration for project" {
		t.Fatal("invalid configuration must exit with status 1 and a sanitized diagnostic")
	}
	t.Run("development CLI", func(t *testing.T) {
		if _, err := os.Stat("/usr/local/bin/chromler"); os.IsNotExist(err) {
			t.Skip("requires the Chromler test image with the compiled runtime")
		}
		input, err := os.CreateTemp(t.TempDir(), "compose-*.json")
		if err != nil {
			t.Fatal(err)
		}
		defer input.Close()
		if _, err := composeInput(t, composeFixture()).WriteTo(input); err != nil {
			t.Fatal(err)
		}
		if _, err := input.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		stdin := os.Stdin
		defer func() { os.Stdin = stdin }()
		os.Stdin = input
		main()
	})
}

func composeFixture() map[string]service {
	const binary = "/usr/local/bin/chromler"
	locked := func(name string) []string {
		return []string{"/usr/bin/tini", "--", "flock", "-n", "-F", "/app/state", binary, name}
	}
	worker := service{Network: "service:vpn", Depends: map[string]any{"vpn": true}, Restart: "unless-stopped", Entrypoint: locked("worker")}
	worker.Healthcheck.Test = []string{"CMD", binary, "health"}
	worker.Volumes = []volume{{Type: "volume", Source: "browser-installations", Target: "/app/browsers"}}
	services := map[string]service{
		"worker":         worker,
		"http-vpn-check": {Network: "service:http-vpn", Entrypoint: locked("http-vpn-check")},
		"chromler":       {Network: "service:vpn", Entrypoint: []string{"/usr/bin/tini", "--", binary}},
		"vpn":            {Restart: "unless-stopped", Depends: map[string]any{"browser-vpn-config": true}, Volumes: []volume{{Source: "browser-config"}}},
		"http-vpn":       {Restart: "unless-stopped", Depends: map[string]any{"http-vpn-config": true}, Volumes: []volume{{Source: "http-config"}}},
	}
	for name, roles := range map[string][]string{
		"browser-vpn-config": {"browser"}, "http-vpn-config": {"http"}, "vpn-config": {"http", "browser"}, "vpn-release": {},
	} {
		s := service{Network: "none", Entrypoint: []string{binary, "vpn-setup"}, Volumes: []volume{
			{Target: "/run/chromler-deployment/compose.yaml", ReadOnly: true},
			{Target: "/run/chromler-deployment/claimed-compose.yaml", ReadOnly: true},
		}}
		for _, role := range roles {
			s.Volumes = append(s.Volumes, volume{Target: "/run/secrets/" + role + ".conf", ReadOnly: true})
		}
		if name == "vpn-config" {
			s.Profiles = []string{"http"}
		}
		if name == "http-vpn-config" {
			s.Volumes = append(s.Volumes, volume{Target: "/http-status"})
		}
		services[name] = s
	}
	return services
}

func composeInput(t *testing.T, services map[string]service) *bytes.Reader {
	t.Helper()
	data, err := json.Marshal(map[string]any{"services": services})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(data)
}

func TestComposeInvokesValidatedDevelopmentCLI(t *testing.T) {
	for _, failure := range []error{nil, errors.New("fixture failure")} {
		calls := 0
		err := checkCompose(composeInput(t, composeFixture()), func(entry []string) error {
			calls++
			if !slices.Equal(entry, []string{"/usr/bin/tini", "--", "/usr/local/bin/chromler"}) {
				t.Fatal(entry)
			}
			return failure
		})
		if calls != 1 || (err == nil) != (failure == nil) {
			t.Fatal(calls, err)
		}
	}
}

func TestComposeRejectsDriftBeforeExecutingCLI(t *testing.T) {
	help := func([]string) error { t.Fatal("ran invalid configuration"); return nil }
	if err := checkCompose(strings.NewReader("{"), help); err == nil {
		t.Fatal("accepted malformed project")
	}
	for _, tc := range []struct {
		field, name string
		mutate      func(*service)
	}{
		{"network namespace", "worker", func(s *service) { s.Network = "bridge" }},
		{"dependency", "vpn", func(s *service) { s.Depends["http-vpn"] = true }},
		{"restart policy", "http-vpn", func(s *service) { s.Restart = "always" }},
		{"shared volume", "http-vpn", func(s *service) { s.Volumes[0].Source = "browser-config" }},
		{"Docker socket", "worker", func(s *service) { s.Volumes = []volume{{Source: "/var/run/docker.sock"}} }},
		{"network isolation", "vpn-release", func(s *service) { s.Network = "default" }},
		{"setup entry point", "vpn-config", func(s *service) { s.Entrypoint = nil }},
		{"credential permissions", "browser-vpn-config", func(s *service) { s.Volumes[2].ReadOnly = false }},
		{"credential mounts", "vpn-release", func(s *service) {
			s.Volumes = append(s.Volumes, volume{Target: "/run/secrets/browser.conf", ReadOnly: true})
		}},
		{"owner evidence", "vpn-config", func(s *service) { s.Volumes[1].ReadOnly = false }},
		{"legacy profile", "vpn-config", func(s *service) { s.Profiles = nil }},
		{"status volume", "http-vpn-config", func(s *service) { s.Volumes[3].ReadOnly = true }},
		{"state lock", "http-vpn-check", func(s *service) { s.Entrypoint[2] = "other" }},
		{"health command", "worker", func(s *service) { s.Healthcheck.Test = nil }},
		{"persistent browser installations", "worker", func(s *service) { s.Volumes[0].ReadOnly = true }},
		{"persistent browser installations", "worker", func(s *service) { s.Volumes[0].Type = "bind" }},
		{"development entry point", "chromler", func(s *service) { s.Entrypoint = nil }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			services := composeFixture()
			changed := services[tc.name]
			tc.mutate(&changed)
			services[tc.name] = changed
			if err := checkCompose(composeInput(t, services), help); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatal(err)
			}
		})
	}
}
