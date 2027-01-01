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

func (d deployment) serviceConfig(p project) ([]byte, error) {
	path, err := d.configMount(p)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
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
		name = "browser-vpn-config"
	case !s.browser:
		name = "http-vpn-config"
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

func (s services) enabled(role string) bool {
	if role == "http" {
		return s.http
	}
	return s.browser
}

func (s services) apply(role string, validate bool) error {
	enabled := s.enabled(role)
	name, action := role+"-vpn-config", role
	if !enabled {
		name, action = "vpn-release", "disable-"+role
	}
	if validate || !enabled {
		if err := s.setup(name, "validate-"+action); err != nil {
			return err
		}
	}
	if err := s.stop(role); err != nil {
		return err
	}
	if err := s.setup(name, action); err != nil || !enabled {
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

// Release disabled reservations first so an enabled pool can take those countries.
func (s services) applyOrder() []string {
	if !s.http {
		return []string{"http", "browser"}
	}
	return []string{"browser", "http"}
}

func (s services) applyAll() error {
	if err := s.validate(); err != nil {
		return err
	}
	for _, role := range s.applyOrder() {
		if err := s.apply(role, false); err != nil {
			return err
		}
	}
	return nil
}

func (s services) preview(group string) error {
	workerOnly := group == "debug" || group == "chromler"
	if workerOnly && !s.browser {
		return invalid("The browser VPN is disabled.")
	}
	fmt.Println("Dry run. No services will change. Credentials and connectivity have not been checked.")
	if group != "http" {
		fmt.Println("Applying this change interrupts open worker requests.")
	}
	if workerOnly {
		fmt.Println("Check vpn health, recreate worker and verify the browser VPN.")
		return nil
	}
	roles := s.applyOrder()
	if group != "all" {
		roles = []string{group}
	}
	for _, role := range roles {
		names := service(role)
		if role == "browser" {
			names += " and worker"
		}
		if s.enabled(role) {
			fmt.Printf("Recreate %s and verify the %s VPN.\n", names, role)
		} else {
			fmt.Printf("Stop %s and release the %s VPN country pool.\n", names, role)
		}
	}
	return nil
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

func (d deployment) operate(p project, o options) error {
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
		names := monitoredServices
		if o.group != "" {
			names = []string{o.group}
		}
		args := []string{"logs", "--follow", "--tail", "100"}
		if o.since != "" {
			args = []string{"logs", "--follow", "--since", o.since}
		}
		return d.compose(append(args, names...)...)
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
	source, err := d.serviceConfig(p)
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
		if o.dryRun {
			return s.preview(o.group)
		}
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
