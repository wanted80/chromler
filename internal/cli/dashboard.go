package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/wanted80/chromler/internal/config"
	"golang.org/x/term"
)

type vpnStatus struct {
	Healthy, Verified       bool
	FailureReason           *string
	Source, Country, ExitIP string
}

type observation struct {
	URL, Phase string
	Resources  struct{ Requested, Responses, Failed int }
	Outcome    *struct{ Code string }
}

type snapshot struct {
	HTTPEnabled, DebugEnabled     bool
	BrowserProvider, HTTPProvider string
	PollIntervalMs                int
	Status                        struct {
		VPNMetadata               map[string]vpnStatus
		WorkerVersion             string
		Active                    bool
		BrowserProfile            struct{ ID, Locale, Timezone string }
		LastSuccessfulCrawl       *struct{ ElapsedMs, WaitingMs, HeadersMs, UpstreamStatus int }
		Ready                     bool
		BrowserVersion            string
		Queued, Completed, Failed int
		CoolingSites              *int
		Maintenance               struct{ Phase string }
		Sites                     map[string]struct{ RetryAt int64 }
	}
	Observations *struct {
		Active, Latest         *observation
		Unavailable, Truncated bool
	}
}

const statusTimeoutMs = 2000

// The helper reads status and then, on the diagnostics tab, observations.
// Allow time for Docker itself in addition to both endpoint deadlines.
func (d deployment) snapshotBudget(p project, observe bool) time.Duration {
	const base = 10*time.Second + statusTimeoutMs*time.Millisecond
	if !observe {
		return base
	}
	path, err := d.configMount(p)
	if err != nil {
		return base
	}
	data, err := readMountedConfig(path)
	if err != nil {
		return base
	}
	cfg, err := config.Parse(data)
	if err != nil {
		// The running worker may still have the previous file mounted.
		return base
	}
	return base + time.Duration(cfg.Debug.HTTPTimeoutMs)*time.Millisecond
}

func (d deployment) snapshot(ctx context.Context, p project, observe bool) (snapshot, error) {
	var data snapshot
	args := []string{"exec", "-T", "worker", runtimeCLI, "dashboard-data"}
	if observe {
		args = append(args, "--observe")
	}
	cmd, err := d.composeCmd(d.path("compose.yaml"), args...)
	if err != nil {
		return data, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.snapshotBudget(p, observe))
	defer cancel()
	query := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	query.Env = cmd.Env
	// A Compose plugin may retain the output pipes if the parent is killed.
	query.WaitDelay = time.Second
	out, err := query.Output()
	if err != nil {
		return data, dockerError("Worker status unavailable.")
	}
	if json.Unmarshal(out, &data) != nil {
		return data, invalid("Invalid worker status.")
	}
	return data, nil
}

func (d deployment) status() error {
	if err := d.compose("ps", "-a"); err != nil {
		return err
	}
	id, err := d.output("ps", "--status", "running", "-q", "worker")
	if err != nil {
		return err
	}
	if strings.TrimSpace(id) == "" {
		fmt.Println("Worker stopped. Use chromler check http to verify a running HTTP VPN.")
		return nil
	}
	data, err := d.snapshot(context.Background(), project{}, false)
	if err != nil {
		return err
	}
	for _, line := range data.overview(palette(false), 80) {
		if _, err = fmt.Println(line); err != nil {
			return err
		}
	}
	return nil
}

func text(value string) string {
	var result strings.Builder
	for _, r := range value {
		if !unicode.IsControl(r) {
			result.WriteRune(r)
		}
	}
	if result.Len() == 0 {
		return "—"
	}
	return fmt.Sprintf("%.100s", result.String())
}

func (v vpnStatus) label(role string, enabled bool) string {
	switch {
	case !enabled:
		return "Disabled"
	case !v.Healthy:
		return "Unavailable"
	case role == "http" && v.FailureReason != nil:
		return "Verification failed"
	case v.Verified:
		return "Verified"
	case role == "http" && v.Source == "gluetun":
		return "Healthy (Gluetun)"
	default:
		return "Awaiting verification"
	}
}

func (data snapshot) overview(p theme, width int) []string {
	status := data.Status
	cooling := 0
	if status.CoolingSites != nil {
		cooling = *status.CoolingSites
	} else {
		now := time.Now().UnixMilli()
		for _, site := range status.Sites {
			if site.RetryAt > now {
				cooling++
			}
		}
	}
	state := "Unavailable"
	if status.Ready {
		state = "Ready"
	}
	rows := []string{p.rule("Worker", width)}
	detail := "Chromium " + text(status.BrowserVersion)
	if status.WorkerVersion != "" && width >= 56 {
		detail += "   ·   Worker " + text(status.WorkerVersion)
	}
	rows = append(rows, fit(p.badge(state), detail, width)...)
	if profile := status.BrowserProfile; profile.ID != "" {
		rows = append(rows, p.muted.Render(text(profile.ID)+"   ·   "+text(profile.Locale)+"   ·   "+text(profile.Timezone)))
	}
	rows = append(rows, "", p.rule("Connections", width))
	for _, role := range []string{"browser", "http"} {
		name, provider, enabled := "Browser VPN", data.BrowserProvider, true
		if role == "http" {
			name, provider, enabled = "HTTP VPN", data.HTTPProvider, data.HTTPEnabled
		}
		vpn := status.VPNMetadata[role]
		summary := p.key.Render(fmt.Sprintf("%-12s", name)) + " " + p.badge(vpn.label(role, enabled))
		if enabled {
			endpoint := text(provider) + "  ·  " + text(vpn.Country) + "  ·  " + text(vpn.ExitIP)
			rows = append(rows, fit(summary, endpoint, width)...)
		} else {
			rows = append(rows, summary)
		}
	}
	rows = append(rows, "", p.rule("Activity", width))
	cols := 4
	if width < 48 {
		cols = 2
	}
	var counters []string
	for _, metric := range []struct {
		name  string
		value int
	}{
		{"Queued", status.Queued}, {"Completed", status.Completed}, {"Failed", status.Failed}, {"Cooldowns", cooling},
	} {
		style := p.key
		if metric.value > 0 {
			switch metric.name {
			case "Failed":
				style = p.negative
			case "Completed":
				style = p.positive
			case "Cooldowns":
				style = p.warning
			}
		}
		counter := fmt.Sprint(metric.value)
		label := metric.name
		if width < 28 {
			label = label[:min(4, len(label))]
		}
		counters = append(counters, lipgloss.NewStyle().Width(width/cols).Render(p.muted.Render(label)+"\n"+style.Render(counter)))
		if len(counters) == cols {
			rows = append(rows, strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, counters...), "\n")...)
			counters = nil
		}
	}
	activity := "Queue empty"
	switch {
	case status.Active:
		activity = "Crawling"
	case status.Queued > 0:
		activity = "Waiting"
	}
	if status.Maintenance.Phase != "" {
		activity += "   ·   Maintenance " + text(status.Maintenance.Phase)
	}
	rows = append(rows, "", activity)
	if last := status.LastSuccessfulCrawl; last != nil {
		elapsed := fmt.Sprintf("Last success    HTTP %d    %d ms", last.UpstreamStatus, last.ElapsedMs)
		waiting := fmt.Sprintf("%d ms waiting    %d ms to headers", last.WaitingMs, last.HeadersMs)
		rows = append(rows, fit(elapsed, p.muted.Render(waiting), width)...)
	}
	return rows
}

func fit(left, right string, width int) []string {
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 2 {
		return []string{left, "  " + right}
	}
	return []string{left + strings.Repeat(" ", gap) + right}
}

func (data snapshot) observations(p theme, width int) []string {
	if !data.DebugEnabled {
		return []string{p.warning.Render("Diagnostics disabled"), "Set debug.enabled to true and run", "chromler apply debug."}
	}
	obs := data.Observations
	if obs == nil || obs.Truncated || obs.Unavailable {
		return []string{p.warning.Render("Diagnostic snapshot unavailable.")}
	}
	var rows []string
	for i, item := range []*observation{obs.Active, obs.Latest} {
		rows = append(rows, p.rule([]string{"Active crawl", "Latest outcome"}[i], width))
		if item == nil {
			rows = append(rows, p.muted.Render("No activity observed"))
		} else {
			r := item.Resources
			rows = append(rows, p.key.Render(text(item.URL)))
			state := p.secondary.Render(text(item.Phase))
			if item.Outcome != nil {
				state += "    " + p.badge(text(item.Outcome.Code))
			}
			rows = append(rows, state, fmt.Sprintf("%d requests   ·   %d responses   ·   %d failed", r.Requested, r.Responses, r.Failed))
		}
		rows = append(rows, "")
	}
	return append(rows, p.muted.Render("Observations expire after you leave this tab."))
}

var (
	quit       = key.NewBinding(key.WithKeys("q", "Q", "esc", "ctrl+c"), key.WithHelp("Q", "Quit"))
	refresh    = key.NewBinding(key.WithKeys("r", "R"), key.WithHelp("R", "Refresh"))
	switchView = key.NewBinding(key.WithKeys("tab", "shift+tab"), key.WithHelp("Tab", "Switch view"))
	scroll     = key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑↓", "Scroll"))
)

type dashboardModel struct {
	deployment                      deployment
	project                         project
	ctx                             context.Context
	page                            viewport.Model
	shortcuts                       help.Model
	styles                          theme
	data                            snapshot
	width, height                   int
	debug, available, loading, seen bool
	generation                      int
}

type statusMessage struct {
	data  snapshot
	debug bool
	err   error
}

type pollMessage int

func newDashboard(ctx context.Context, d deployment, color bool) *dashboardModel {
	p := palette(color)
	m := &dashboardModel{ctx: ctx, deployment: d, page: viewport.New(), shortcuts: help.New(), styles: p}
	m.shortcuts.Styles = help.Styles{ShortKey: p.heading, ShortDesc: p.key, ShortSeparator: p.muted, Ellipsis: p.muted}
	m.page.SoftWrap = true
	m.page.FillHeight = true
	return m
}

func (m *dashboardModel) Init() tea.Cmd { return m.read() }
func (m *dashboardModel) read() tea.Cmd {
	if m.loading {
		return nil
	}
	m.loading = true
	m.generation++
	d, p, ctx, debug := m.deployment, m.project, m.ctx, m.debug
	return func() tea.Msg {
		data, err := d.snapshot(ctx, p, debug)
		return statusMessage{data, debug, err}
	}
}

func (m *dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = event.Width, event.Height
		m.layout()
	case tea.KeyPressMsg:
		previous := m.debug
		switch {
		case key.Matches(event, quit):
			return m, tea.Quit
		case key.Matches(event, refresh):
			return m, m.read()
		case key.Matches(event, switchView):
			m.debug = !m.debug
		case event.String() == "1":
			m.debug = false
		case event.String() == "2":
			m.debug = true
		default:
			var cmd tea.Cmd
			m.page, cmd = m.page.Update(msg)
			return m, cmd
		}
		if previous != m.debug {
			m.seen = false
			m.page.GotoTop()
			m.layout()
		}
		return m, m.read()
	case pollMessage:
		if int(event) == m.generation {
			return m, m.read()
		}
	case statusMessage:
		m.loading = false
		if m.debug != event.debug {
			return m, m.read()
		}
		m.data, m.available, m.seen = event.data, event.err == nil, true
		m.layout()
		interval := m.data.PollIntervalMs
		if interval == 0 {
			interval = 2000
		}
		id := m.generation
		return m, tea.Tick(time.Duration(max(1000, min(interval, 5000)))*time.Millisecond, func(time.Time) tea.Msg { return pollMessage(id) })
	}
	return m, nil
}

func (m *dashboardModel) dimensions() (int, string) {
	pad := ""
	if m.width >= 44 {
		pad = "  "
	}
	return max(1, min(104, m.width-2*len(pad))), pad
}

func (m *dashboardModel) header(width int) []string {
	p := m.styles
	active, inactive := p.selected, p.muted
	a, b := "1 Overview", "2 Diagnostics"
	if width < 28 {
		a, b = "1 View", "2 Debug"
	}
	if m.debug {
		active, inactive = inactive, active
		b = "› " + b
	} else {
		a = "› " + a
	}
	tabs := active.Render(a) + "   " + inactive.Render(b)
	if m.height < 6 {
		return []string{tabs}
	}
	if width >= 56 {
		return fit(p.title(width), tabs, width)
	}
	return []string{p.title(width), tabs}
}

func (m *dashboardModel) layout() {
	width, _ := m.dimensions()
	p := m.styles
	m.page.SetWidth(width)
	m.shortcuts.SetWidth(width)
	m.page.SetHeight(max(1, m.height-len(m.header(width))-1))
	var rows []string
	if m.height > 12 {
		rows = append(rows, "")
	}
	switch {
	case !m.seen:
		rows = append(rows, p.muted.Render("Connecting to worker…"))
	case !m.available:
		rows = append(rows, p.warning.Render("Worker unavailable"), "Run chromler start or inspect", "chromler logs worker.")
	case m.debug:
		rows = append(rows, m.data.observations(p, width)...)
	default:
		rows = append(rows, m.data.overview(p, width)...)
	}
	m.page.SetContentLines(rows)
}

func (m *dashboardModel) View() tea.View {
	width, pad := m.dimensions()
	rows := m.header(width)
	if m.height > 2 {
		rows = append(rows, strings.Split(m.page.View(), "\n")...)
	}
	keys := []key.Binding{quit, refresh, switchView}
	if m.page.TotalLineCount() > m.page.Height() {
		keys = []key.Binding{quit, scroll, refresh, switchView}
	}
	rows = append(rows, m.shortcuts.ShortHelpView(keys))
	clip := lipgloss.NewStyle().MaxWidth(width).MaxHeight(1)
	for i, line := range rows {
		rows[i] = pad + clip.Render(strings.TrimRight(line, " "))
	}
	view := tea.NewView(strings.Join(rows[:min(len(rows), max(0, m.height))], "\n"))
	view.AltScreen = true
	return view
}

func (d deployment) dashboard(p project) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return input("The dashboard needs a terminal. Run chromler status for a plain snapshot.")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newDashboard(ctx, d, colorEnabled(os.Stdout))
	m.project = p
	_, err := tea.NewProgram(m).Run()
	return err
}
