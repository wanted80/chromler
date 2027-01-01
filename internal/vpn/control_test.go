package vpn

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

func controlFixture(t *testing.T, respond localResponder) tunnel {
	t.Helper()
	previous := localClient
	t.Cleanup(func() { localClient = previous })
	localClient = &http.Client{Transport: respond}
	tr := tunnel{t.TempDir() + "/key", "http://127.0.0.1:8000/v1/vpn/status", 2000}
	mustWrite(t, tr.keyPath, []byte(strings.Repeat("a", 64)))
	return tr
}

func TestControlRejectsPermanentFailuresWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"rejected", 401, "denied"},
		{"unknown", 200, `{"status":"unknown"}`},
		{"truncated", 200, `{"status":`},
		{"oversized", 200, strings.Repeat("x", 4097)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tr := controlFixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" {
					t.Error("mutation during status read")
				}
				return response(tc.status, tc.body), nil
			})
			if _, err := tr.stopped(t.Context()); err == nil || calls != 1 {
				t.Fatal("invalid status retried or accepted", calls, err)
			}
		})
	}
}

func TestControlCommandsAndInvalidEndpoints(t *testing.T) {
	var bodies []string
	tr := controlFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != "PUT" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-API-Key") == "" {
			t.Error("missing control authentication")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, string(body))
		return response(204, ""), nil
	})
	for _, status := range []string{"stopped", "running"} {
		if err := tr.set(t.Context(), status); err != nil {
			t.Fatal(err)
		}
	}
	tr.address = "http://["
	if err := tr.set(t.Context(), "running"); err == nil {
		t.Fatal("malformed endpoint accepted")
	}
	if _, err := localRead(t.Context(), "[", 100); err == nil {
		t.Fatal("malformed local address accepted")
	}
	if len(bodies) != 2 || bodies[0] != `{"status":"stopped"}` || bodies[1] != `{"status":"running"}` {
		t.Fatal("unexpected mutations")
	}
}

func TestTransientStatusFailuresShareOneDeadline(t *testing.T) {
	for _, tc := range []struct {
		outcome                    string
		timeout, attempts, elapsed int
	}{
		{"timeout", 350, 2, 350}, {"cancelled", 1000, 1, 20}, {"failed", 2000, 4, 1300},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs strings.Builder
				defer log.SetOutput(log.Writer())
				log.SetOutput(&logs)
				calls := 0
				tr := controlFixture(t, func(r *http.Request) (*http.Response, error) {
					calls++
					return nil, io.ErrUnexpectedEOF
				})
				tr.timeout = tc.timeout
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.outcome == "cancelled" {
					time.AfterFunc(ms(tc.elapsed), cancel)
				}
				start := now()
				_, err := tr.stopped(ctx)
				if err == nil || calls != tc.attempts || now()-start != int64(tc.elapsed) {
					t.Fatal(calls, now()-start, err)
				}
				text := logs.String()
				if !strings.Contains(text, `"outcome":"`+tc.outcome+`"`) || !strings.Contains(text, `"tunnelStatus":null`) || strings.Count(text, "Retrying Gluetun") != 1 {
					t.Error("missing bounded failure summary")
				}
			})
		})
	}
}

func TestControlVerificationRequiresHealthyListener(t *testing.T) {
	status := 200
	controlFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "http://127.0.0.1:9999/" {
			t.Error("unexpected health endpoint")
		}
		return response(status, ""), nil
	})
	cfg := recoveryConfig(t)
	cfg.Chromler.StatePath = ""
	r, err := NewRecovery(cfg, Hooks{})
	if err != nil || !r.healthy(t.Context()) {
		t.Fatal(err)
	}
	status = 503
	if r.healthy(t.Context()) {
		t.Fatal("unhealthy tunnel")
	}
	if err := r.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ site, ip string }{{origin + "/path", fixtureIP}, {origin, "invalid"}} {
		if err := r.Request(t.Context(), bad.site, bad.ip); err == nil {
			t.Fatal("bad recovery request accepted")
		}
	}
}

func TestRecoveryControlFailureDoesNotRepeatMutations(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		attempts    int
	}{
		{"unconfirmed start", "starting", 1}, {"stop command", "stopping", 1}, {"stop confirmation", "stopping", 2},
		{"settlement", "settling", 1}, {"restart command", "settling", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tr := controlFixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == tc.attempts {
					return response(503, ""), nil
				}
				return response(200, `{"status":"stopped"}`), nil
			})
			cfg := recoveryConfig(t)
			r := fakeRecovery(t, cfg, &mockControl{})
			r.control = tr
			r.state.Phase = "recovering"
			r.state.TunnelPhase = tc.phase
			r.state.RecoverConnection = true
			r.state.NeedsReselection = false
			r.state.StartNotBefore = now() - 1
			r.state.SettleMs = 20
			r.state.Deadline = now() + 2000
			if err := r.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			if calls != tc.attempts || !r.Blocked() || r.Snapshot(0)["lastError"] != "RECOVERY_FAILED" {
				t.Fatal("unexpected mutation or successful activation", calls)
			}
		})
	}
}

func TestRecoveryRestartLimitAndLostState(t *testing.T) {
	cfg := recoveryConfig(t)
	r := fakeRecovery(t, cfg, &mockControl{})
	r.state.Phase = "recovering"
	r.state.TunnelPhase = "settling"
	r.state.RecoverConnection = true
	r.state.NeedsReselection = false
	r.state.Reselections = r.cfg.MaxReselections
	r.state.StartNotBefore = now() + 1000
	r.state.SettleMs = 20
	r.state.Deadline = now() + 2000
	if err := r.Resume(t.Context()); err != nil || r.Snapshot(0)["lastError"] != "RECOVERY_FAILED" {
		t.Fatal("unexpected restart ignored")
	}
	for _, phase := range []string{"stopping", "starting", "settling"} {
		t.Run(phase, func(t *testing.T) {
			c := &mockControl{off: phase == "starting"}
			r := fakeRecovery(t, recoveryConfig(t), c)
			r.state.Phase = "recovering"
			r.state.TunnelPhase = phase
			r.state.RecoverConnection = true
			r.state.NeedsReselection = false
			r.state.StartNotBefore = now() + 1000
			r.state.SettleMs = 20
			r.state.Deadline = now() + 2000
			if err := os.Mkdir(r.path, 0700); err != nil {
				t.Fatal(err)
			}
			var e *model.Error
			if !errors.As(r.Resume(t.Context()), &e) || e.Code != "STATE_UNAVAILABLE" || c.starts != 0 {
				t.Fatal("continued after losing persistent state")
			}
		})
	}
}
