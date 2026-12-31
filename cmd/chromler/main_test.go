package main

import (
	"github.com/wanted80/chromler"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHostLauncher(t *testing.T) {
	if os.Getenv("CHROMLER_MAIN_TEST") == "host" {
		os.Args = []string{"chromler", "--version"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHostLauncher$")
	cmd.Env = append(os.Environ(), "CHROMLER_MAIN_TEST=host")
	b, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(b), chromler.Version) {
		t.Fatal(string(b), err)
	}
	if run([]string{"--version"}) != 0 || run([]string{"invalid-command"}) != 2 {
		t.Fatal("host exit codes changed")
	}
}
