// The image entry point never dispatches host Docker commands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/cli"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
	"github.com/wanted80/chromler/internal/vpn"
	"github.com/wanted80/chromler/internal/worker"
)

func main() { os.Exit(exitCode(os.Args[1:])) }

func exitCode(args []string) int {
	ctx := context.Background()
	if len(args) > 0 && (args[0] == "worker" || args[0] == "http-vpn-check") {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
		defer stop()
	}
	if err := run(ctx, args, "/app/config.jsonc"); err != nil {
		if !errors.Is(err, cli.ErrReported) {
			fmt.Fprintln(os.Stderr, err)
		}
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, path string) error {
	if len(args) == 0 {
		return cli.Container(args)
	}
	switch args[0] {
	case "check-browser":
		// Smoke-test the packaged binary in the production image. No worker,
		// user configuration, credentials or navigation are involved.
		if len(args) != 1 {
			return errors.New("check-browser accepts no arguments")
		}
		cfg, err := config.Parse(chromler.Example)
		if err != nil {
			return err
		}
		country, _ := config.BrowserCountry(cfg.VPNs.Browser.Countries[0])
		session, err := browser.New(ctx, cfg.Chromler.Browser, country)
		if err != nil {
			return err
		}
		return session.Close()
	case "worker", "vpn-setup", "http-vpn-check":
	default:
		return cli.Container(args)
	}
	cfg, err := config.Load(path)
	if err != nil {
		if args[0] == "http-vpn-check" {
			return reportCheck(os.Stdout, nil, err)
		}
		return err
	}
	return service(ctx, args, cfg)
}

func service(ctx context.Context, args []string, cfg config.Config) error {
	if args[0] == "http-vpn-check" {
		result, err := checkHTTP(ctx, args[1:], cfg)
		return reportCheck(os.Stdout, result, err)
	}
	if args[0] == "worker" && len(args) == 1 {
		if !cfg.VPNs.Browser.Enabled {
			return errors.New("browser VPN disabled")
		}
		return worker.Serve(ctx, cfg)
	}
	if len(args) != 2 {
		return errors.New("unexpected service arguments")
	}
	if args[0] == "vpn-setup" {
		return reportSetup(os.Stdout, vpn.Setup(cfg, args[1]))
	}
	return errors.New("invalid service arguments")
}

func checkHTTP(ctx context.Context, args []string, cfg config.Config) (map[string]any, error) {
	if len(args) != 1 || !strings.HasPrefix(args[0], "--wait-ms=") {
		return nil, errors.New("expected --wait-ms")
	}
	wait, err := strconv.ParseUint(strings.TrimPrefix(args[0], "--wait-ms="), 10, 64)
	if err != nil {
		return nil, err
	}
	m, err := vpn.NewMetadata(cfg, true)
	if err != nil {
		return nil, &model.Error{Code: "VPN_UNAVAILABLE", Message: "VPN metadata state unavailable"}
	}
	defer m.Close()
	limit := cfg.Chromler.HTTP.ControlTimeoutMs
	check, cancel := context.WithTimeout(ctx, time.Duration(limit)*time.Millisecond)
	defer cancel()
	return m.CheckWithWait(check, "http", int(min(uint64(limit), wait)))
}

func reportSetup(out io.Writer, err error) error {
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "VPN settings validated. Original files preserved.")
	return nil
}

func reportCheck(out io.Writer, result map[string]any, err error) error {
	if err != nil {
		public := model.Error{Code: "VPN_UNAVAILABLE", Message: "HTTP VPN verification failed"}
		var failure *model.Error
		if errors.As(err, &failure) {
			public.Code = failure.Code
			public.Message = failure.Message
			public.RetryAfterMs = failure.RetryAfterMs
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"error": public})
		return cli.ErrReported
	}
	return json.NewEncoder(out).Encode(result)
}
