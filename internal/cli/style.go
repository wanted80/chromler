package cli

import (
	"fmt"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/wanted80/chromler"
	"golang.org/x/term"
)

func colorEnabled(stream *os.File) bool {
	return term.IsTerminal(int(stream.Fd())) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

type theme struct {
	brand, heading, secondary, selected, positive, warning, negative, muted, key lipgloss.Style
}

func palette(color bool) theme {
	if !color {
		return theme{}
	}
	style := lipgloss.NewStyle()
	return theme{
		brand:     style.Bold(true).Background(lipgloss.Color("14")).Foreground(lipgloss.Color("0")),
		heading:   style.Bold(true).Foreground(lipgloss.Color("14")),
		secondary: style.Foreground(lipgloss.Color("6")),
		selected:  style.Bold(true).Underline(true).Foreground(lipgloss.Color("14")),
		positive:  style.Foreground(lipgloss.Color("10")),
		warning:   style.Foreground(lipgloss.Color("11")),
		negative:  style.Foreground(lipgloss.Color("9")),
		muted:     style.Foreground(lipgloss.Color("8")),
		key:       style.Bold(true),
	}
}

func (p theme) title(width int) string {
	wordmark := p.brand.Render(" CHROMLER ")
	if width < 26 {
		return wordmark
	}
	return wordmark + "  " + p.muted.Render("v"+chromler.Version)
}

func (p theme) rule(label string, width int) string {
	heading := p.secondary.Render(strings.ToUpper(label))
	return heading + "  " + p.muted.Render(strings.Repeat("─", max(0, width-lipgloss.Width(heading)-2)))
}

func (p theme) badge(state string) string {
	style := p.warning
	marker := "● "
	switch state {
	case "Verified", "Healthy (Gluetun)", "Ready", "PASS", "SUCCESS", "OK":
		style = p.positive
	case "Disabled":
		style = p.muted
		marker = "○ "
	case "Verification failed", "FAIL":
		style = p.negative
	}
	return style.Render(marker + state)
}

func progress(label, detail string) {
	p := palette(colorEnabled(os.Stderr))
	fmt.Fprintf(os.Stderr, "  %s  %s\n", p.heading.Render(fmt.Sprintf("%10s", label)), detail)
}

// Keep the full command reference for redirected output. In a terminal,
// group actions by purpose and wrap the description on small screens.
func helpText(p theme, width int) string {
	width = max(24, min(width, 92))
	var out strings.Builder
	title := p.title(width)
	if width >= 52 {
		title += "  Browser automation with Docker"
	}
	wrap := lipgloss.NewStyle().Width(width)
	fmt.Fprintf(&out, "%s\n\n%s\n", title, wrap.Render(p.heading.Render("chromler")+" [--dir DIRECTORY] COMMAND [OPTIONS]"))
	for line := range strings.SplitSeq(usage, "\n") {
		name, detail, ok := strings.Cut(strings.TrimSpace(line), "  ")
		if !ok || !strings.HasPrefix(line, "  ") {
			continue
		}
		switch strings.Fields(name)[0] {
		case "install":
			fmt.Fprintf(&out, "\n%s\n", p.rule("Deployment", width))
		case "config":
			fmt.Fprintf(&out, "\n%s\n", p.rule("Configuration and VPN", width))
		case "crawl":
			fmt.Fprintf(&out, "\n%s\n", p.rule("Worker and services", width))
		}
		desc := strings.TrimSpace(detail)
		if width >= 60 {
			cmd := p.key.Width(24).Render(name)
			fmt.Fprintln(&out, lipgloss.JoinHorizontal(lipgloss.Top, cmd, lipgloss.NewStyle().Width(width-24).Render(desc)))
		} else {
			fmt.Fprintln(&out, p.key.Render(name))
			fmt.Fprintln(&out, p.muted.PaddingLeft(2).Width(width).Render(desc))
		}
	}
	sep := "   "
	if width < 46 {
		sep = "\n"
	}
	fmt.Fprintf(&out, "\n%s%s%s", p.heading.Render("chromler COMMAND --help"), sep, p.heading.Render("chromler config list"))
	return out.String()
}

func showHelp() {
	width, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		fmt.Println(usage)
		return
	}
	fmt.Println(helpText(palette(colorEnabled(os.Stdout)), width-1))
}
