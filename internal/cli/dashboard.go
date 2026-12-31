package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/moby/moby/client"
	"github.com/wanted80/chromler/internal/config"
	"golang.org/x/term"
)

type vpnStatus struct {
	Healthy       bool    `json:"healthy"`
	Verified      bool    `json:"verified"`
	FailureReason *string `json:"failureReason"`
	Source        string  `json:"source"`
	Country       string  `json:"country"`
	ExitIP        string  `json:"exitIp"`
	VerifiedAt    int64   `json:"verifiedAt,omitempty"`
	NextRetryAt   int64   `json:"nextRetryAt,omitempty"`
}

type selection struct {
	Version string `json:"version"`
}

type maintenanceStatus struct {
	Phase      string     `json:"phase"`
	Active     *selection `json:"active"`
	Previous   *selection `json:"previous"`
	Staged     *selection `json:"staged"`
	LastWindow string     `json:"lastWindow,omitempty"`
	LastError  string     `json:"lastError,omitempty"`
	LastUpdate *struct {
		Operation  string `json:"operation"`
		Version    string `json:"version,omitempty"`
		FinishedAt int64  `json:"finishedAt"`
		ErrorCode  string `json:"errorCode,omitempty"`
		Reason     string `json:"reason,omitempty"`
	} `json:"lastUpdate"`
}

type workerStatus struct {
	VPNMetadata    map[string]vpnStatus `json:"vpnMetadata"`
	WorkerVersion  string               `json:"workerVersion"`
	Active         bool                 `json:"active"`
	BrowserProfile struct {
		ID       string `json:"id"`
		Locale   string `json:"locale"`
		Timezone string `json:"timezone"`
	} `json:"browserProfile"`
	LastSuccessfulCrawl *struct {
		ElapsedMs      int `json:"elapsedMs"`
		WaitingMs      int `json:"waitingMs"`
		HeadersMs      int `json:"headersMs"`
		UpstreamStatus int `json:"upstreamStatus"`
	} `json:"lastSuccessfulCrawl"`
	Ready          bool              `json:"ready"`
	ReadinessError string            `json:"readinessError,omitempty"`
	BrowserVersion string            `json:"browserVersion"`
	Queued         int               `json:"queued"`
	Completed      int               `json:"completed"`
	Failed         int               `json:"failed"`
	CoolingSites   *int              `json:"coolingSites"`
	Maintenance    maintenanceStatus `json:"maintenance"`
	Recovery       struct {
		Phase       string `json:"phase"`
		TunnelPhase string `json:"tunnelPhase"`
		LastError   string `json:"lastError,omitempty"`
		RetryAt     int64  `json:"retryAt,omitempty"`
		StateFailed bool   `json:"stateFailed"`
	} `json:"recovery"`
}

type observation struct {
	URL, Phase string
	Resources  struct{ Requested, Responses, Failed int }
	Outcome    *struct{ Code string }
}

type snapshot struct {
	HTTPEnabled     bool   `json:"httpEnabled"`
	DebugEnabled    bool   `json:"debugEnabled"`
	BrowserProvider string `json:"browserProvider"`
	HTTPProvider    string `json:"httpProvider"`
	PollIntervalMs  int    `json:"pollIntervalMs"`
	Status          struct {
		workerStatus
		Sites map[string]struct{ RetryAt int64 }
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
	data, err := d.serviceConfig(p)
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
	ctx, cancel := context.WithTimeout(ctx, d.snapshotBudget(p, observe))
	defer cancel()
	query, err := d.composeCmd(ctx, "", args...)
	if err != nil {
		return data, err
	}
	out, err := query.Output()
	if err != nil {
		return data, dockerError("Worker status unavailable.")
	}
	if json.Unmarshal(out, &data) != nil {
		return data, invalid("Invalid worker status.")
	}
	return data, nil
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
	if status.ReadinessError != "" {
		rows = append(rows, p.warning.Render(text(status.ReadinessError)))
	}
	if m := status.Maintenance; m.Staged != nil || m.LastError != "" {
		rows = append(rows, p.warning.Render(m.summary()))
	}
	if r := status.Recovery; r.Phase != "" && r.Phase != "idle" || r.LastError != "" {
		rows = append(rows, p.warning.Render("VPN recovery "+text(r.Phase)+" · "+text(r.LastError)))
	}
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

func stamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05 UTC")
}

func (data snapshot) vpnRows(p theme, width int) []string {
	var rows []string
	for _, role := range []string{"browser", "http"} {
		label, provider, enabled := "Browser VPN", data.BrowserProvider, true
		if role == "http" {
			label, provider, enabled = "HTTP VPN", data.HTTPProvider, data.HTTPEnabled
		}
		v := data.Status.VPNMetadata[role]
		rows = append(rows, p.rule(label, width), p.badge(v.label(role, enabled)))
		if !enabled {
			continue
		}
		rows = append(rows, strings.Join([]string{text(provider), text(v.Country), text(v.ExitIP)}, " · "))
		if v.VerifiedAt > 0 {
			rows = append(rows, "Last verified    "+stamp(v.VerifiedAt))
		}
		if v.FailureReason != nil {
			rows = append(rows, p.warning.Render(text(*v.FailureReason)))
		}
		if v.NextRetryAt > 0 {
			rows = append(rows, "Next retry       "+stamp(v.NextRetryAt))
		}
		rows = append(rows, "")
	}
	r := data.Status.Recovery
	if r.Phase != "" {
		rows = append(rows, p.rule("Browser recovery", width), "Phase    "+text(r.Phase)+" · Tunnel "+text(r.TunnelPhase))
		if r.LastError != "" {
			rows = append(rows, p.warning.Render(text(r.LastError)))
		}
		if r.RetryAt > 0 {
			rows = append(rows, "Next retry       "+stamp(r.RetryAt))
		}
	}
	return rows
}

func (data snapshot) browserRows(p theme, width int) []string {
	m := data.Status.Maintenance
	rows := []string{p.rule("Browser", width), "Running     " + text(data.Status.BrowserVersion), "Maintenance " + text(m.Phase)}
	if m.Previous != nil {
		rows = append(rows, "Previous    "+text(m.Previous.Version))
	}
	if m.Staged != nil {
		rows = append(rows, "Staged      "+text(m.Staged.Version))
	}
	if m.LastWindow != "" {
		rows = append(rows, "Last window "+text(m.LastWindow))
	}
	if u := m.LastUpdate; u != nil {
		rows = append(rows, "", p.rule("Last operation", width), text(u.Operation)+" · "+text(u.Version)+" · "+stamp(u.FinishedAt))
		if u.Reason != "" {
			rows = append(rows, text(u.Reason))
		}
	}
	if m.LastError != "" {
		rows = append(rows, p.warning.Render(text(m.LastError)), updateAdvice(m.LastError))
	}
	return rows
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

type tab int

const (
	overviewTab tab = iota
	diagnosticsTab
	resourcesTab
	browserTab
	vpnTab
	tabCount
)

type dashboardModel struct {
	poll                     sync.Mutex
	api                      *client.Client
	deployment               deployment
	project                  project
	ctx                      context.Context
	page                     viewport.Model
	shortcuts                help.Model
	styles                   theme
	data                     snapshot
	width, height            int
	tab                      tab
	resources                inventory
	available, loading, seen bool
	generation               int
}

type statusMessage struct {
	data      snapshot
	tab       tab
	resources inventory
	err       error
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
	d, api, p, ctx, active := m.deployment, m.api, m.project, m.ctx, m.tab
	previous := m.resources
	return func() tea.Msg {
		m.poll.Lock()
		defer m.poll.Unlock()
		if ctx.Err() != nil {
			return nil
		}
		result := statusMessage{tab: active}
		if active == resourcesTab {
			result.resources, result.err = d.resources(ctx, api, p, previous)
		} else {
			result.data, result.err = d.snapshot(ctx, p, active == diagnosticsTab)
		}
		return result
	}
}

func (m *dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = event.Width, event.Height
		m.layout()
	case tea.KeyPressMsg:
		previous := m.tab
		switch {
		case key.Matches(event, quit):
			return m, tea.Quit
		case key.Matches(event, refresh):
			return m, m.read()
		case event.String() == "shift+tab":
			m.tab = (m.tab + tabCount - 1) % tabCount
		case key.Matches(event, switchView):
			m.tab = (m.tab + 1) % tabCount
		case len(event.String()) == 1 && event.String() >= "1" && event.String() <= "5":
			m.tab = tab(event.String()[0] - '1')
		default:
			var cmd tea.Cmd
			m.page, cmd = m.page.Update(msg)
			return m, cmd
		}
		if previous != m.tab {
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
		if m.tab != event.tab {
			return m, m.read()
		}
		m.data, m.available, m.seen = event.data, event.err == nil, true
		m.resources = event.resources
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
	names := []string{"1 Overview", "2 Diagnostics", "3 Resources", "4 Browser", "5 VPN"}
	for i, label := range names {
		if tab(i) == m.tab {
			names[i] = p.selected.Render("› " + label)
		} else {
			names[i] = p.muted.Render(label)
		}
	}
	tabs := strings.Join(names, "  ")
	if lipgloss.Width(tabs) > width {
		tabs = names[m.tab]
	}
	if m.height < 6 {
		return []string{tabs}
	}
	if lipgloss.Width(p.title(width))+lipgloss.Width(tabs)+2 <= width {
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
		rows = append(rows, p.muted.Render("Loading…"))
	case !m.available && m.tab == resourcesTab:
		rows = append(rows, p.warning.Render("Docker statistics unavailable"), "Run chromler doctor.")
	case !m.available:
		rows = append(rows, p.warning.Render("Worker unavailable"), "Run chromler start or inspect", "chromler logs worker.")
	case m.tab == resourcesTab:
		rows = append(rows, m.resources.rows(p, width, true)...)
	case m.tab == browserTab:
		rows = append(rows, m.data.browserRows(p, width)...)
	case m.tab == vpnTab:
		rows = append(rows, m.data.vpnRows(p, width)...)
	case m.tab == diagnosticsTab:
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

func (d deployment) dashboard(ctx context.Context, api *client.Client, p project) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return input("The dashboard needs a terminal. Run chromler status for a plain snapshot.")
	}
	ctx, cancel := context.WithCancel(ctx)
	m := newDashboard(ctx, d, colorEnabled(os.Stdout))
	m.project, m.api = p, api
	_, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	// Bubble Tea can return while a refresh still uses the shared client.
	cancel()
	m.poll.Lock()
	m.poll.Unlock()
	return err
}
