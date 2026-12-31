package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Use a local PTY so terminal detection, prompts, styling and raw keyboard
// handling run through the same file descriptors as the installed command.
func terminal(t *testing.T, run func(*os.File)) string {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no pseudo-terminal available")
	}
	defer master.Close()
	fd := int(master.Fd())
	check(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0))
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	check(t, err)
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	check(t, err)
	defer slave.Close()
	check(t, unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}))
	in, out, log := os.Stdin, os.Stdout, os.Stderr
	defer func() { os.Stdin, os.Stdout, os.Stderr = in, out, log }()
	os.Stdin, os.Stdout, os.Stderr = slave, slave, slave
	var screen strings.Builder
	done := make(chan struct{})
	go func() { defer close(done); _, _ = io.Copy(&screen, master) }()
	timer := time.AfterFunc(6*time.Second, func() { _ = master.Close() })
	defer timer.Stop()
	run(master)
	check(t, slave.Close())
	<-done
	return screen.String()
}

func TestTerminalHelp(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	for _, noColor := range []string{"1", ""} {
		t.Setenv("NO_COLOR", noColor)
		screen := terminal(t, func(_ *os.File) { showHelp() })
		if !strings.Contains(screen, "DEPLOYMENT") || strings.Contains(screen, "\033") != (noColor == "") {
			t.Error("terminal color preference ignored")
		}
	}
}

func TestSetupPrompts(t *testing.T) {
	for _, test := range []struct {
		answers         string
		onlyHTTP, valid bool
	}{
		{"", false, false}, {"airvpn\n", false, false}, {"\n\n", false, false}, {"\n\n\n", false, false},
		{"\n\nfixture.conf\n", false, false}, {"\n\nfixture.conf\n\n", false, true},
		{"\n\nfixture.conf\nairvpn\n", false, false}, {"\n\nfixture.conf\nairvpn\nSweden\n", false, false},
		{"\n\nfixture.conf\nairvpn\nSweden\n\n", false, true},
		{"", true, false}, {"airvpn\nSweden\nfixture.conf\n", true, true},
	} {
		terminal(t, func(master *os.File) {
			_, err := master.WriteString(test.answers + "\x04")
			check(t, err)
			o := installOptions{httpOnly: test.onlyHTTP}
			err = o.credentials()
			if (err == nil) != test.valid {
				t.Errorf("unexpected prompt result for %q: %v", test.answers, err)
			}
			if test.valid && (o.provider != "airvpn" || o.country != "Netherlands" || o.httpCountry != "Sweden") {
				t.Error("wrong prompt defaults")
			}
		})
	}
}

func TestInteractiveDashboard(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("dashboard", sampleSnapshot)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	screen := terminal(t, func(master *os.File) {
		done := make(chan struct{})
		defer close(done)
		go func() {
			tick := time.NewTicker(300 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
					_, _ = master.WriteString("q")
				}
			}
		}()
		check(t, f.command("dashboard"))
	})
	if !strings.Contains(screen, "CHROMLER") || !strings.Contains(screen, "Overview") {
		t.Fatal("dashboard did not render")
	}
}
