// Package cli manages the host deployment. Only the host launcher runs Docker.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/wanted80/chromler"
)

const runtimeCLI = "/usr/local/bin/chromler"

const usage = `Chromler · browser automation with Docker

Usage: chromler [--dir DIRECTORY] COMMAND [OPTIONS]

  install                Install from an image or source checkout
  update [IMAGE]         Refresh a deployment or install a specific image
  outdated               Check the latest stable version without pulling
  uninstall              Remove launcher and services, keeping your data
  config [ACTION]        Inspect, diff or edit the JSONC configuration
  start                  Apply the configuration and verify the VPNs
  apply [GROUP]          Apply settings or preview changes with --dry-run
  validate               Check configuration and credentials offline
  check [ROLE]           Verify the browser or http VPN
  crawl URL              Submit a request through the running worker
  restart [ROLE]         Reconnect the browser or http VPN
  swap-pools             Stop both tunnels and swap their country pools
  status [--json]        Show services and cached worker status
  doctor [--json]        Diagnose the deployment without making changes
  vpn status             Show cached tunnel and verification details
  stats                  Show container resource usage
  events                 Follow deployment container events
  dashboard              Open the terminal dashboard
  logs [SERVICE]         Follow worker, vpn or http-vpn logs
  browser ACTION         Run status, check --staged, download, update or rollback
  stop [GROUP]           Stop all, browser or http services
  down                   Remove containers and networks, keeping volumes
  pull                   Download the selected images
  prune-images           Prune unused Docker images on this daemon

Use chromler COMMAND --help for options. Use chromler config list to explore settings.`

// ExitCode preserves the host CLI's input, configuration, I/O and Docker categories.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var f *failure
	if errors.As(err, &f) {
		return f.ExitCode()
	}
	return 4
}

type options struct {
	installOptions
	dir, cmd, group                                               string
	args                                                          []string
	yes, orphans, prune, all, force, outside, effective, envelope bool
	dryRun, staged                                                bool
	hours                                                         uint64
	since                                                         string
	request                                                       []byte
}

func (o *options) parse(args []string) (bool, error) {
	// Allow the deployment selector before the command or among its flags.
	selectDirectory := func(dir string) error {
		if dir == "" {
			return input("--dir requires a directory")
		}
		if o.dir != "" {
			return input("Supply --dir only once.")
		}
		o.dir = dir
		return nil
	}
	for len(args) > 0 {
		var dir string
		switch {
		case args[0] == "--dir":
			if len(args) < 2 {
				return false, input("--dir requires a directory")
			}
			dir = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--dir="):
			dir = args[0][6:]
			args = args[1:]
		default:
			o.cmd = args[0]
			args = args[1:]
			goto flags
		}
		if err := selectDirectory(dir); err != nil {
			return false, err
		}
	}
flags:
	if o.cmd == "help" && len(args) > 0 {
		o.cmd = args[0]
		args = append(args[1:], "--help")
	}
	f := pflag.NewFlagSet("chromler "+o.cmd, pflag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Func("dir", "Deployment directory", selectDirectory)
	help := f.BoolP("help", "h", false, "Show help")
	var origins, extra []string
	var selector, response, timeout, age string
	var choices []string
	var syntax string
	minArgs, maxArgs := 0, 0
	switch o.cmd {
	case "-V", "--version":
		fmt.Println("chromler", chromler.Version)
		return false, nil
	case "", "-h", "--help", "help":
		showHelp()
		return false, nil
	case "install":
		o.installOptions.flags(f)
	case "update":
		maxArgs = 1
		syntax = "[IMAGE]"
		f.BoolVarP(&o.yes, "yes", "y", false, "Accept the latest release without prompting")
	case "prune-images":
		f.BoolVar(&o.all, "all", false, "Include all unused images")
		f.BoolVar(&o.force, "force", false, "Skip Docker confirmation")
		f.StringVar(&age, "older-than", "168", "Minimum age in hours")
	case "down":
		f.BoolVar(&o.orphans, "remove-orphans", false, "Remove orphaned containers")
		f.BoolVar(&o.prune, "prune-images", false, "Prune dangling images older than 168 hours")
	case "crawl":
		syntax = "URL --allow-origin ORIGIN"
		minArgs, maxArgs = 1, 1
		f.StringArrayVar(&origins, "allow-origin", nil, "Exact HTTPS origin, repeat for redirects")
		f.StringVar(&selector, "expected-selector", "", "Required CSS selector")
		f.StringVar(&response, "response-type", "", "Use json for the original JSON document")
		f.StringVar(&timeout, "timeout-ms", "", "Navigation timeout in milliseconds")
		f.StringArrayVar(&extra, "extra-block-status", nil, "Additional blocked HTTP status, repeat to select several")
		f.BoolVar(&o.envelope, "json", false, "Wrap content and metadata in JSON")
	case "config":
		syntax = "[list | diff | example | describe KEY | show [--effective] | get KEY | set KEY VALUE | unset KEY | edit]"
		maxArgs = 3
		f.BoolVar(&o.effective, "effective", false, "Resolve all defaults for config show")
	case "browser":
		minArgs = 1
		choices = []string{"status", "check", "download", "update", "rollback"}
		f.BoolVar(&o.staged, "staged", false, "Test the downloaded browser with check, without activating it")
		f.BoolVar(&o.outside, "outside-window", false, "Allow update or rollback outside the maintenance window")
	case "apply":
		f.BoolVar(&o.dryRun, "dry-run", false, "Preview service changes without applying them")
		choices = []string{"all", "browser", "http", "chromler", "debug"}
	case "stop":
		choices = []string{"all", "browser", "http"}
	case "restart", "check":
		choices = []string{"browser", "http"}
	case "logs":
		choices = monitoredServices
		f.StringVar(&o.since, "since", "", "Show logs since a duration ago, e.g. 30m")
	case "events":
		f.StringVar(&o.since, "since", "", "Include recent Docker events, e.g. 30m")
	case "vpn", "status", "doctor", "stats":
		if o.cmd == "vpn" {
			choices = []string{"status"}
			minArgs = 1
		}
		f.BoolVar(&o.envelope, "json", false, "Print a JSON snapshot")
	case "start", "outdated", "uninstall", "pull", "validate", "dashboard", "swap-pools":
	default:
		return false, input("Unknown command. Run chromler --help.")
	}
	if len(choices) > 0 {
		maxArgs = 1
		syntax = strings.Join(choices, " | ")
		if minArgs == 0 {
			syntax = "[" + syntax + "]"
		}
	}
	if err := f.Parse(args); err != nil {
		return false, input("%s", err)
	}
	if *help {
		fmt.Printf("Usage: chromler %s %s\n\n%s", o.cmd, syntax, f.FlagUsages())
		return false, nil
	}
	o.args = f.Args()
	if f.NArg() < minArgs || f.NArg() > maxArgs {
		return false, input("Usage: chromler %s %s", o.cmd, syntax)
	}
	if len(choices) > 0 {
		if f.NArg() > 0 {
			o.group = f.Arg(0)
			if !slices.Contains(choices, o.group) {
				return false, input("Choose %s", syntax)
			}
		} else if o.cmd != "logs" {
			o.group = choices[0]
		}
	}
	switch o.cmd {
	case "events", "logs":
		if n, err := time.ParseDuration(o.since); f.Changed("since") && (err != nil || n <= 0) {
			return false, input("--since requires a positive duration such as 30m.")
		}
	case "browser":
		if o.staged != (o.group == "check") {
			return false, input("Use chromler browser check --staged")
		}
		if o.outside && o.group != "update" && o.group != "rollback" {
			return false, input("--outside-window requires update or rollback")
		}
	case "install":
		if f.Changed("image") && f.Changed("build") {
			return false, input("Choose either --image or --build.")
		}
		for _, name := range []string{"image", "build", "bin-dir", "provider", "country", "wireguard", "http-provider", "http-country", "http-wireguard"} {
			if f.Changed(name) && f.Lookup(name).Value.String() == "" {
				return false, input("Supply a nonempty value for --%s.", name)
			}
		}
		if o.httpOnly && (f.Changed("provider") || f.Changed("country") || f.Changed("wireguard")) {
			return false, input("--http-only accepts only HTTP credential options.")
		}
	case "update":
		o.image = f.Arg(0)
		if f.NArg() != 0 && o.image == "" {
			return false, input("An explicit update image must not be empty.")
		}
		o.nonInteractive = o.yes
	case "prune-images":
		hours, err := strconv.ParseUint(age, 10, 64)
		if err != nil || hours == 0 {
			return false, input("--older-than must be a positive decimal integer")
		}
		o.hours = hours
	case "config":
		count, ok := map[string]int{"": 0, "list": 1, "diff": 1, "example": 1, "describe": 2, "show": 1, "get": 2, "set": 3, "unset": 2, "edit": 1}[f.Arg(0)]
		if !ok || count != f.NArg() || (o.effective && f.Arg(0) != "show") {
			return false, input("Usage: chromler config %s", syntax)
		}
		o.group = f.Arg(0)
	case "crawl":
		if len(origins) == 0 {
			return false, input("At least one --allow-origin is required.")
		}
		body := map[string]any{"url": f.Arg(0), "allowedOrigins": origins}
		if f.Changed("expected-selector") {
			body["expectedSelector"] = selector
		}
		if f.Changed("response-type") {
			if response != "json" || f.Changed("expected-selector") {
				return false, input("--response-type accepts json and cannot be combined with --expected-selector.")
			}
			body["responseType"] = response
		}
		if f.Changed("timeout-ms") {
			ms, err := strconv.ParseUint(timeout, 10, 32)
			if err != nil || ms < 1000 {
				return false, input("--timeout-ms must be a decimal integer of at least 1000")
			}
			body["timeoutMs"] = ms
		}
		if len(extra) > 0 {
			statuses := make([]int, len(extra))
			for i, s := range extra {
				n, err := strconv.ParseUint(s, 10, 16)
				if err != nil {
					return false, input("Invalid --extra-block-status.")
				}
				statuses[i] = int(n)
			}
			body["extraBlockStatuses"] = statuses
		}
		bodyBytes, err := requestBody(body)
		if err != nil {
			return false, err
		}
		o.request = bodyBytes
	}
	return true, nil
}

// Run executes a host command. args excludes the executable name.
func Run(args []string) error {
	var o options
	if ready, err := o.parse(args); !ready || err != nil {
		return err
	}
	d, err := resolveDeployment(o.dir, o.cmd == "install", os.Executable)
	if err != nil {
		return err
	}
	switch o.cmd {
	case "install", "update":
		return d.install(o.installOptions, o.cmd == "update")
	case "uninstall":
		return d.uninstall()
	case "config":
		if o.group == "diff" {
			return d.monitor(o)
		}
		return d.configure(o)
	case "prune-images":
		return prune(o.all, o.hours, o.force)
	case "doctor", "status", "stats", "events", "vpn", "dashboard":
		return d.monitor(o)
	}
	if err := d.requireFiles(); err != nil {
		return err
	}
	if !o.dryRun && !slices.Contains([]string{"logs", "crawl", "outdated"}, o.cmd) {
		lock, err := d.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	mode := checkOwner
	switch o.cmd {
	case "start", "apply", "validate", "check", "restart", "swap-pools":
		mode = reserve
		if o.dryRun {
			mode = previewReservation
		}
	case "down":
		mode = preserve
	}
	p, err := d.project("")
	if err != nil {
		return err
	}
	// Older deployments can still be inspected, stopped and upgraded.
	switch o.cmd {
	case "outdated", "logs", "stop", "down", "pull":
	default:
		if err := p.requireRuntime(); err != nil {
			return err
		}
	}
	if err := d.ownProject(p, mode); err != nil {
		return err
	}
	switch o.cmd {
	case "outdated":
		return d.outdated(p)
	case "crawl":
		format := "raw"
		if o.envelope {
			format = "json"
		}
		return d.pipe(o.request, "exec", "-T", "worker", runtimeCLI, "submit", format)
	default:
		return d.operate(p, o)
	}
}
