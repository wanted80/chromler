package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/wanted80/chromler/internal/config"
)

type finding struct {
	Level  string `json:"level"`
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

// Keep Docker inspect responses, site URLs, diagnostics and the contents of
// the configuration out of the host report.
type report struct {
	Services        inventory     `json:"services"`
	Worker          *workerStatus `json:"worker"`
	BrowserProvider string        `json:"browserProvider,omitempty"`
	HTTPProvider    string        `json:"httpProvider,omitempty"`
	HTTPEnabled     bool          `json:"httpEnabled"`
	Checks          []finding     `json:"checks,omitempty"`
	Result          string        `json:"result,omitempty"`
}

func (r *report) add(level, name, detail string) {
	r.Checks = append(r.Checks, finding{level, name, detail})
	if r.Result == "" || level == "error" || level == "warning" && r.Result == "ok" {
		r.Result = level
	}
}

func (m maintenanceStatus) summary() string {
	var parts []string
	if m.Staged != nil {
		parts = append(parts, "Staged "+text(m.Staged.Version))
	}
	if m.LastError != "" {
		parts = append(parts, "Last error "+text(m.LastError))
	}
	return strings.Join(parts, " · ")
}

func updateAdvice(code string) string {
	switch code {
	case "BROWSER_DOWNLOAD_TIMEOUT":
		return "Check chromler.browserUpdates.downloadTimeoutMs and the maintenance window."
	case "BROWSER_WEBGL_FAILED", "BROWSER_CANVAS_FAILED":
		return "Check the graphics backend before trying another activation."
	case "BUSY_WINDOW_SKIPPED":
		return "Check the update window against the workload."
	default:
		return "Inspect chromler browser status."
	}
}

func (r *report) diagnose(cfg config.Config) {
	r.add("ok", "Configuration", "config.jsonc is valid")
	for _, name := range monitoredServices {
		enabled := cfg.VPNs.Browser.Enabled
		if name == "http-vpn" {
			enabled = cfg.VPNs.HTTP.Enabled
		}
		item := r.Services[name]
		switch {
		case !enabled:
			if r.Services.running(name) {
				r.add("warning", name, "Running but disabled in config.jsonc. Review pending changes.")
			}
		case !r.Services.running(name):
			r.add("error", name, "Not running. Check chromler logs "+name+" before starting services.")
		case item.Health == "unhealthy":
			r.add("error", name, "Unhealthy. Inspect chromler logs "+name+".")
		case item.Health != "healthy":
			r.add("warning", name, "Health check pending or unavailable.")
		default:
			r.add("ok", name, "Running and healthy")
		}
		if item != nil && item.OOMKilled {
			r.add("warning", name, "Docker reported an out-of-memory kill. Check the container memory limit.")
		}
	}
	if !cfg.VPNs.Browser.Enabled || !r.Services.running("worker") {
		return
	}
	item := r.Services["worker"]
	if r.Services.sharesBrowserVPN() {
		r.add("ok", "Worker network", "Attached to the current browser VPN")
	} else {
		r.add("error", "Worker network", "Check the browser VPN and the worker network in compose.yaml. Use chromler apply chromler to reattach the worker.")
	}
	if v := item.Usage; v != nil {
		r.add("ok", "Worker usage", fmt.Sprintf("%.1f MiB RAM · %d PIDs", float64(v.Memory)/(1<<20), v.PIDs))
	}
	if item.MemoryLimit > 0 && item.SharedMemory > 0 {
		r.add("ok", "Worker limits", fmt.Sprintf("%d MiB RAM · %d MiB shared memory", item.MemoryLimit>>20, item.SharedMemory>>20))
	}
	for _, target := range []string{"/app/state", "/app/browsers"} {
		if r.Services["worker"].mounts[target] {
			r.add("ok", target, "Writable mount present")
		} else {
			r.add("error", target, "Missing or read-only mount. Check compose.yaml.")
		}
	}
	w := r.Worker
	if w == nil {
		r.add("error", "Worker status", "Cached status unavailable. Inspect chromler logs worker.")
		return
	}
	if w.Ready {
		r.add("ok", "Worker readiness", "Ready · Chrome "+text(w.BrowserVersion))
	} else {
		r.add("error", "Worker readiness", "Unavailable · "+text(w.ReadinessError)+". Inspect chromler logs worker.")
	}
	for _, role := range []string{"browser", "http"} {
		provider, applied := cfg.VPNs.Browser.Provider, r.BrowserProvider
		if role == "http" {
			if r.HTTPEnabled != cfg.VPNs.HTTP.Enabled {
				r.add("warning", "HTTP VPN", "Applied state differs from config.jsonc. Review chromler apply http.")
			}
			if !r.HTTPEnabled {
				continue
			}
			provider, applied = cfg.VPNs.HTTP.Provider, r.HTTPProvider
		}
		if provider != applied {
			r.add("warning", role+" provider", "Applied provider differs or is pending. Review chromler apply "+role+".")
		}
		v := w.VPNMetadata[role]
		label := v.label(role, true)
		level := "ok"
		if !v.Healthy || v.FailureReason != nil || !v.Verified && (role != "http" || v.Source != "gluetun") {
			level = "warning"
			label += ". Verify with chromler check " + role + "."
		}
		r.add(level, role+" VPN", label)
	}
	rec := w.Recovery
	if rec.StateFailed {
		r.add("error", "VPN recovery", "Cannot persist recovery state. Check the state volume.")
	} else if rec.LastError != "" || rec.Phase != "" && rec.Phase != "idle" {
		r.add("warning", "VPN recovery", text(rec.Phase)+" · "+text(rec.LastError))
	}
	m := w.Maintenance
	if m.Previous != nil {
		r.add("ok", "Previous browser", text(m.Previous.Version))
	}
	if m.LastError != "" {
		r.add("warning", "Browser maintenance", m.summary()+". "+updateAdvice(m.LastError))
	} else if m.Staged != nil {
		r.add("ok", "Browser maintenance", m.summary()+" · awaiting activation")
	}
}

func (d deployment) monitor(o options) error {
	var result report
	err := d.inspect(o, &result)
	if o.cmd != "doctor" {
		return err
	}
	if err != nil {
		result.add("error", "Deployment", "Cannot inspect the deployment. Check the selected directory, Docker context and ownership.")
	}
	var outputErr error
	if o.envelope {
		outputErr = printJSON(result)
	} else {
		var rows []string
		for _, c := range result.Checks {
			rows = append(rows, fmt.Sprintf("%-7s  %-20s  %s", strings.ToUpper(c.Level), c.Check, c.Detail))
		}
		_, outputErr = fmt.Println(strings.Join(rows, "\n") + "\n\nOverall  " + strings.ToUpper(result.Result))
	}
	if outputErr != nil {
		return outputErr
	}
	if err == nil && result.Result == "error" {
		return &failure{1, "Chromler reported a deployment problem."}
	}
	return err
}

func (d deployment) inspect(o options, r *report) error {
	run, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(run, 20*time.Second)
	defer cancel()
	p, err := d.projectContext(ctx, "")
	if err != nil {
		return err
	}
	if err = p.requireRuntime(); err != nil {
		return err
	}
	api, err := openEngine(ctx)
	if err != nil {
		return err
	}
	defer api.Close()
	containers, err := d.ownedContainers(ctx, api, p, checkOwner)
	if err != nil {
		return err
	}
	switch o.cmd {
	case "events":
		return d.events(run, api, p, o.since)
	case "dashboard":
		return d.dashboard(run, api, p)
	}
	r.Services, err = inspectServices(ctx, api, containers)
	if err != nil {
		return err
	}
	if o.cmd == "config" {
		return d.configDiff(ctx, p, r.Services)
	}
	r.HTTPEnabled = r.Services.running("http-vpn")
	if o.cmd == "stats" {
		r.Services.sample(ctx, api, nil)
		if o.envelope {
			return printJSON(r.Services)
		}
		_, err = fmt.Println(strings.Join(r.Services.rows(palette(false), 80, true), "\n"))
		return err
	}
	var data snapshot
	if r.Services.running("worker") {
		data, err = d.snapshot(ctx, p, false)
		if err == nil {
			r.Worker = &data.Status.workerStatus
			r.HTTPEnabled, r.BrowserProvider, r.HTTPProvider = data.HTTPEnabled, data.BrowserProvider, data.HTTPProvider
		} else if o.cmd != "doctor" {
			return err
		}
	}
	if o.cmd == "doctor" {
		r.add("ok", "Docker", "Engine reachable · Compose project and ownership checked")
		raw, err := d.serviceConfig(p)
		if err != nil {
			return err
		}
		cfg, err := config.Parse(raw)
		if err != nil {
			r.add("error", "Configuration", "Invalid config.jsonc. Check chromler config show --effective.")
			return nil
		}
		if o.envelope {
			r.Services.sample(ctx, api, nil)
		} else if cfg.VPNs.Browser.Enabled && r.Services.running("worker") {
			// The text report only shows worker RAM and PIDs.
			r.Services["worker"].sample(ctx, api, false, nil)
		}
		r.diagnose(cfg)
		return nil
	}
	if o.envelope {
		return printJSON(r)
	}
	pal := palette(false)
	rows := r.Services.rows(pal, 80, false)
	switch {
	case r.Worker == nil:
		rows = append(rows, "Worker stopped. Use chromler check http to verify a running HTTP VPN.")
	case o.cmd == "vpn":
		rows = append(rows, data.vpnRows(pal, 80)...)
	default:
		rows = append(rows, data.overview(pal, 80)...)
	}
	_, err = fmt.Println(strings.Join(rows, "\n"))
	return err
}
