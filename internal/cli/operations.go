package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wanted80/chromler/internal/config"
)

// Verify applied settings inside Gluetun before trusting its health check.
var vpnSettings = `
test -f /gluetun/wireguard/ready
test -s /run/vpn-status/applied.json
address=127.0.0.1:8000
if [ "$1" = http ]; then address=0.0.0.0:8000; fi
for setting in VPN_TYPE=wireguard HEALTH_RESTART_VPN=on PUBLICIP_FILE=/run/vpn-status/ip HTTP_CONTROL_SERVER_ADDRESS=$address; do
  tr "\000" "\n" < /proc/1/environ | grep -Fqx "$setting"
done
tr "\000" "\n" < /proc/1/environ | grep -Eq '^VPN_SERVICE_PROVIDER=(` + strings.Join(config.Providers(), "|") + `)$'
test -f /gluetun/wireguard/control-auth.toml
if [ "$1" = browser ]; then
  grep -Fq 'routes = ["GET /v1/vpn/status", "PUT /v1/vpn/status"]' /gluetun/wireguard/control-auth.toml
else
  test -r /gluetun/wireguard/health.sh
fi
tr "\000" "\n" < /proc/1/environ | grep -Fqx HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH=/gluetun/wireguard/control-auth.toml
`

type services struct {
	deployment
	browser, http bool
	wait          int
}

func (d deployment) serviceConfig(file string) ([]byte, error) {
	path, err := d.configPath(file)
	if err != nil {
		return nil, err
	}
	return readMountedConfig(path)
}

func readMountedConfig(path string) ([]byte, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	data, _, err := readSettings(path)
	return data, err
}

func (s *services) parse(source []byte) error {
	cfg, err := config.Parse(source)
	if err != nil {
		return invalid("%s", err)
	}
	s.browser, s.http = cfg.VPNs.Browser.Enabled, cfg.VPNs.HTTP.Enabled
	s.wait = (cfg.Setup.ServiceWaitTimeoutMs + 999) / 1000
	return nil
}

// Resolve target defaults before publishing anything. The Go runtime
// receives only JSONC on stdin, with no network or host mounts.
func (s *services) inspectTarget(image string, source []byte) error {
	cmd := docker("run", "--rm", "--pull", "never", "--network", "none", "--read-only",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"-i", "--entrypoint", runtimeCLI, image, "inspect-config")
	cmd.Stdin = bytes.NewReader(source)
	raw, err := capture(cmd)
	if err != nil {
		return fmt.Errorf("cannot validate the configuration with the target image: %w", err)
	}
	var result struct {
		Browser, HTTP *bool
		Wait          int
	}
	const maxWaitSeconds = (math.MaxInt32 + 999) / 1000
	if json.Unmarshal([]byte(raw), &result) != nil || result.Browser == nil || result.HTTP == nil || result.Wait < 1 || result.Wait > maxWaitSeconds {
		return invalid("Invalid service settings from the target image.")
	}
	s.browser, s.http, s.wait = *result.Browser, *result.HTTP, result.Wait
	return nil
}

// The same executable path was a script in earlier images. Check the
// resolved service commands before running any code from the target.
func (p project) requireRuntime() error {
	for _, name := range []string{"worker", "http-vpn-check", "browser-vpn-config", "http-vpn-config", "vpn-config", "vpn-release", "vpn", "http-vpn"} {
		s, ok := p.Services[name]
		if !ok {
			return invalid("Incompatible deployment bundle, missing %s.", name)
		}
		command := "vpn-setup"
		switch name {
		case "vpn", "http-vpn":
			continue
		case "worker", "http-vpn-check":
			command = name
		}
		entry := s.Entrypoint
		if len(entry) < 2 || entry[len(entry)-2] != runtimeCLI || entry[len(entry)-1] != command {
			return invalid("Incompatible %s entry point. Use a Chromler Go image and its matching deployment bundle.", name)
		}
	}
	return nil
}

func service(role string) string {
	if role == "http" {
		return "http-vpn"
	}
	return "vpn"
}

func setupService(role string) string {
	if role == "http" {
		return "http-vpn-config"
	}
	return "browser-vpn-config"
}

func (s services) up(replace bool, names ...string) error {
	mode := "--no-recreate"
	if replace {
		mode = "--force-recreate"
	}
	args := []string{"up", "-d", "--no-deps", mode, "--no-build", "--pull", "never", "--wait", "--wait-timeout", strconv.Itoa(s.wait)}
	return s.compose(append(args, names...)...)
}

func (s services) verify(role string) error {
	if err := s.compose("exec", "-T", service(role), "sh", "-ec", vpnSettings, "sh", role); err != nil {
		return dockerError("The %s VPN lacks required runtime settings. Run chromler apply %s.", role, role)
	}
	return nil
}

func (s services) health(role string) error {
	if err := s.verify(role); err != nil {
		return err
	}
	if role == "http" {
		return s.compose("exec", "-T", "http-vpn", "/bin/sh", "/gluetun/wireguard/health.sh")
	}
	return s.compose("exec", "-T", "vpn", "/gluetun-entrypoint", "healthcheck")
}

func (s services) check(role string) error {
	if err := s.health(role); err != nil {
		return err
	}
	wait := fmt.Sprintf("--wait-ms=%d", s.wait*1000)
	if role == "http" {
		worker, err := s.output("ps", "--status", "running", "--quiet", "worker")
		if err != nil {
			return err
		}
		if strings.TrimSpace(worker) == "" {
			return s.compose("run", "--rm", "--no-deps", "-T", "--pull", "never", "http-vpn-check", wait)
		}
	}
	return s.operator("check-vpn", "--role="+role, wait)
}

func (d deployment) operator(args ...string) error {
	command := []string{"exec", "-T", "worker", runtimeCLI, "operator"}
	return d.compose(append(command, args...)...)
}

func (d deployment) setup(name, action string) error {
	return d.compose("run", "--rm", "--no-deps", "-T", "--env", "CHROMLER_ADOPT_LEGACY=1", "--pull", "never", name, action)
}

func (s services) validate() error {
	name := "vpn-config"
	switch {
	case !s.browser && !s.http:
		name = "vpn-release"
	case !s.http:
		name = setupService("browser")
	case !s.browser:
		name = setupService("http")
	}
	return s.setup(name, "validate")
}

func (d deployment) stop(group string) error {
	switch group {
	case "browser":
		return d.compose("stop", "worker", "vpn")
	case "http":
		return d.compose("stop", "http-vpn")
	default:
		return d.compose("stop", "worker", "vpn", "http-vpn")
	}
}

func (s services) apply(role string, validate bool) error {
	enabled := s.browser
	if role == "http" {
		enabled = s.http
	}
	if !enabled {
		if err := s.setup("vpn-release", "validate-disable-"+role); err != nil {
			return err
		}
	} else if validate {
		if err := s.setup(setupService(role), "validate-"+role); err != nil {
			return err
		}
	}
	if err := s.stop(role); err != nil {
		return err
	}
	if !enabled {
		return s.setup("vpn-release", "disable-"+role)
	}
	if err := s.setup(setupService(role), role); err != nil {
		return err
	}
	return s.waitAndCheck(role, true)
}

func (s services) waitAndCheck(role string, replace bool) error {
	if err := s.up(replace, service(role)); err != nil {
		return err
	}
	if role == "browser" {
		if err := s.up(true, "worker"); err != nil {
			return err
		}
	}
	return s.check(role)
}

func (s services) applyAll() error {
	// Release disabled reservations first, so an enabled pool can take those countries.
	if err := s.validate(); err != nil {
		return err
	}
	first, second := "browser", "http"
	if !s.http {
		first, second = second, first
	}
	if err := s.apply(first, false); err != nil {
		return err
	}
	return s.apply(second, false)
}

func (s services) restart(role string) error {
	id, err := s.output("ps", "-q", service(role))
	if err != nil {
		return err
	}
	if strings.TrimSpace(id) == "" {
		return dockerError("VPN is not running. Use chromler start or apply.")
	}
	if err = s.verify(role); err != nil {
		return err
	}
	if role == "browser" {
		if err = s.compose("stop", "worker"); err != nil {
			return err
		}
	}
	if err = s.compose("restart", "--no-deps", service(role)); err != nil {
		return err
	}
	return s.waitAndCheck(role, false)
}

func (s services) swap() error {
	if !s.browser || !s.http {
		return invalid("swap-pools requires both VPNs to be enabled.")
	}
	if err := s.setup("vpn-config", "validate-both"); err != nil {
		return err
	}
	if err := s.stop("all"); err != nil {
		return err
	}
	if err := s.setup("vpn-config", "offline-both"); err != nil {
		return err
	}
	if err := s.up(true, "vpn", "http-vpn"); err != nil {
		return err
	}
	if err := s.up(true, "worker"); err != nil {
		return err
	}
	if err := s.check("browser"); err != nil {
		return err
	}
	return s.check("http")
}

func prune(all bool, hours uint64, force bool) error {
	fmt.Printf("Pruning Docker images more than %d hours old across all projects.\n", hours)
	args := []string{"image", "prune", "--filter", fmt.Sprintf("until=%dh", hours)}
	if all {
		args = append(args, "--all")
	}
	if force {
		args = append(args, "--force")
	}
	return run(docker(args...))
}

func (d deployment) operate(o options) error {
	switch o.cmd {
	case "pull":
		return d.compose("pull", "vpn-config", "vpn", "worker", "http-vpn-config", "http-vpn")
	case "stop":
		return d.stop(o.group)
	case "down":
		args := []string{"down"}
		if o.orphans {
			args = append(args, "--remove-orphans")
		}
		if err := d.compose(args...); err != nil {
			return err
		}
		if o.prune {
			return prune(false, 168, false)
		}
		return nil
	case "logs":
		names := []string{"worker", "vpn", "http-vpn"}
		if o.group != "" {
			names = []string{o.group}
		}
		return d.compose(append([]string{"logs", "--follow", "--tail", "100"}, names...)...)
	case "browser":
		args := []string{o.group}
		if o.staged {
			args = []string{"check-staged"}
		} else if o.group == "download" {
			args = []string{"update", "--download-only"}
		}
		if o.outside {
			args = append(args, "--outside-window")
		}
		return d.operator(args...)
	}
	source, err := d.serviceConfig("")
	if err != nil {
		return err
	}
	s := services{deployment: d}
	if err := s.parse(source); err != nil {
		return err
	}
	switch o.cmd {
	case "validate":
		return s.validate()
	case "check":
		return s.check(o.group)
	case "restart":
		return s.restart(o.group)
	case "swap-pools":
		return s.swap()
	case "start", "apply":
		switch o.group {
		case "browser", "http":
			return s.apply(o.group, true)
		case "debug", "chromler":
			if !s.browser {
				return invalid("The browser VPN is disabled.")
			}
			if err = s.health("browser"); err != nil {
				return err
			}
			if err = s.up(true, "worker"); err != nil {
				return err
			}
			return s.check("browser")
		default:
			return s.applyAll()
		}
	}
	return input("Unknown command")
}
