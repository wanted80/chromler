package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/cli"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestServiceReportContracts(t *testing.T) {
	var out bytes.Buffer
	if err := reportSetup(&out, os.ErrPermission); !errors.Is(err, os.ErrPermission) || out.Len() != 0 {
		t.Fatal("announced a failed setup")
	}
	if err := reportSetup(&out, nil); err != nil || out.String() != "VPN settings validated. Original files preserved.\n" {
		t.Fatal(err, out.String())
	}
	out.Reset()
	check := map[string]any{"verified": true, "countryCode": "nl", "exitIp": "192.0.2.1"}
	if err := reportCheck(&out, check, nil); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || result["verified"] != true ||
		result["exitIp"] != check["exitIp"] || result["countryCode"] != "nl" || result["error"] != nil {
		t.Fatal("invalid HTTP verification report", out.String())
	}
	out.Reset()
	e := &model.Error{Code: "VPN_UNAVAILABLE", Message: "cooldown", RetryAfterMs: new(int64(2500)), RecoveryEligible: true, Phase: "internal"}
	if err := reportCheck(&out, nil, e); !errors.Is(err, cli.ErrReported) ||
		out.String() != `{"error":{"code":"VPN_UNAVAILABLE","message":"cooldown","retryAfterMs":2500}}`+"\n" {
		t.Fatal("unexpected operator failure envelope", out.String())
	}
	out.Reset()
	if err := reportCheck(&out, nil, errors.New("private data")); !errors.Is(err, cli.ErrReported) || out.String() != checkFailure {
		t.Fatal("unexpected ordinary error", out.String())
	}
}

const checkFailure = `{"error":{"code":"VPN_UNAVAILABLE","message":"HTTP VPN verification failed","retryAfterMs":null}}` + "\n"

func TestStandaloneCheckFailure(t *testing.T) {
	if os.Getenv("CHROMLER_MAIN_TEST") == "http-vpn-check" {
		os.Args = []string{"chromler", "http-vpn-check", "--wait-ms=invalid"}
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStandaloneCheckFailure$")
	cmd.Env = append(os.Environ(), "CHROMLER_MAIN_TEST=http-vpn-check")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || string(stdout) != checkFailure || stderr.Len() != 0 {
		t.Fatalf("standalone check: %v, stdout=%q stderr=%q", err, stdout, stderr.String())
	}
}

func TestRuntimeCommands(t *testing.T) {
	if exitCode([]string{"worker", "invalid"}) != 1 {
		t.Fatal("invalid worker command")
	}
	if exitCode([]string{"--version"}) != 0 || exitCode(nil) != 0 || exitCode([]string{"install"}) != 1 {
		t.Fatal("invalid container command dispatch")
	}
	path := t.TempDir() + "/config"
	if err := run(t.Context(), []string{"worker"}, path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"http-vpn-check", "--wait-ms=0"}, path); !errors.Is(err, cli.ErrReported) {
		t.Fatal("missing configuration was not reported as JSON", err)
	}
	if err := os.WriteFile(path, chromler.Example, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"vpn-setup"}, {"vpn-setup", "invalid"}, {"worker", "extra"}} {
		if err := run(t.Context(), args, path); err == nil {
			t.Fatal(args)
		}
	}
	for _, args := range [][]string{{"http-vpn-check"}, {"http-vpn-check", "--wait-ms=-1"}, {"http-vpn-check", "--wait-ms=invalid"}} {
		if err := run(t.Context(), args, path); !errors.Is(err, cli.ErrReported) {
			t.Fatal("invalid standalone arguments were not reported as JSON", args, err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Chromler.StatePath = path
	cfg.VPNs.Browser.Enabled = false
	if err := service(t.Context(), []string{"worker"}, cfg); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatal(err)
	}
	cfg.VPNs.Browser.Enabled = true
	if err := service(t.Context(), []string{"worker"}, cfg); err == nil || !strings.Contains(err.Error(), "invalid policy") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	args := []string{"http-vpn-check", "--wait-ms=0"}
	if err := service(ctx, args, cfg); !errors.Is(err, cli.ErrReported) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".vpn-metadata", []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := service(ctx, args, cfg); !errors.Is(err, cli.ErrReported) {
		t.Fatal("corrupt metadata was not reported as JSON", err)
	}
	if data, err := os.ReadFile(path + ".vpn-metadata"); err != nil || string(data) != "corrupt" {
		t.Fatal("invalid metadata was overwritten", err)
	}
}

func TestCheckBrowser(t *testing.T) {
	// The production check uses the packaged settings alone. No mounted
	// deployment config, provider data or user-supplied URL is necessary.
	if err := run(t.Context(), []string{"check-browser"}, "absent"); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"check-browser", "https://catalog.example/"}, "absent"); err == nil {
		t.Fatal("startup check accepted a target")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"check-browser"}, "absent"); err == nil {
		t.Fatal("cancelled browser startup reported success")
	}
	original := chromler.Example
	t.Cleanup(func() { chromler.Example = original })
	chromler.Example = []byte("{}")
	if err := run(t.Context(), []string{"check-browser"}, "absent"); err == nil {
		t.Fatal("accepted a damaged packaged configuration")
	}
}

func TestRuntimeEntrypoint(t *testing.T) {
	if os.Getenv("CHROMLER_MAIN_TEST") == "runtime" {
		os.Args = []string{"chromler", "--version"}
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRuntimeEntrypoint$")
	cmd.Env = append(os.Environ(), "CHROMLER_MAIN_TEST=runtime")
	b, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(b), chromler.Version) {
		t.Fatal(err, string(b))
	}
}
