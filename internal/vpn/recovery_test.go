package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

const origin = "https://fixture.example"

type mockControl struct {
	off                  bool
	stops, starts        int
	stoppedAt, startedAt int64
	stopFailure          bool
	start                func()
}

func (c *mockControl) stopped(context.Context) (bool, error) { return c.off, nil }
func (c *mockControl) set(_ context.Context, status string) error {
	if status == "stopped" {
		c.off = !c.stopFailure
		c.stops++
		c.stoppedAt = now()
	} else {
		c.off = false
		c.starts++
		c.startedAt = now()
		if c.start != nil {
			c.start()
		}
	}
	return nil
}

func recoveryConfig(t *testing.T) config.Config {
	cfg := fixtureConfig(t)
	s := &cfg.Chromler.VPNRotation
	s.Enabled = true
	s.CycleTimeoutMs = 2000
	s.ControlTimeoutMs = 10
	s.TunnelSettleMs = 20
	s.ReconnectTimeoutMs = 100
	s.PollIntervalMs = 5
	s.ReselectionDelayMs = 5
	s.BackoffMs = 200
	return cfg
}
func fakeRecovery(t *testing.T, cfg config.Config, c *mockControl) *Recovery {
	t.Helper()
	p, err := model.NewPolicy(cfg.Chromler.StatePath, 0, 60000, 60000)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRecovery(cfg, Hooks{
		Deadline: p.Deadline, Mirror: p.Mirror,
		Verify:       func(context.Context) (model.Exit, error) { return model.Exit{IP: "192.0.2.2"}, nil },
		CloseBrowser: func() error { return nil },
		Launch:       func(context.Context, model.Exit) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.control = c
	r.healthy = func(context.Context) bool { return true }
	return r
}

func TestRecoveryResumesPersistedSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		cfg.Chromler.VPNRotation.TunnelSettleMs = 500
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		go func() { first <- r.Request(ctx, origin, fixtureIP) }()
		synctest.Wait()
		if snapshot := r.Snapshot(1); snapshot["tunnelPhase"] != "settling" {
			t.Fatal(snapshot)
		}
		cancel()
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if c.starts != 0 || c.stops != 1 {
			t.Fatal("interrupted settlement restarted tunnel")
		}
		cfg.Chromler.VPNRotation.TunnelSettleMs = 1
		resumed := fakeRecovery(t, cfg, c)
		time.Sleep(ms(201))
		if err := resumed.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		if c.stops != 1 || c.starts != 1 || c.startedAt-c.stoppedAt < 500 || resumed.Blocked() {
			t.Fatal("saved quiet interval lost", resumed.Snapshot(1))
		}
		if !resumed.Rejected(origin, fixtureIP) {
			t.Fatal("rejected IP forgotten")
		}
	})
}

func TestRecoveryCoalescesWhileReservingPerOriginBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		const other = "https://other.example"
		done := make(chan error, 3)
		for _, o := range []string{origin, origin, other} {
			go func() { done <- r.Request(t.Context(), o, fixtureIP) }()
			synctest.Wait()
		}
		for range 3 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if c.starts != 1 || c.stops != 1 || r.Blocked() {
			t.Fatal(r.Snapshot(2))
		}
		resumed := fakeRecovery(t, cfg, c)
		for _, o := range []string{origin, other} {
			if !resumed.Rejected(o, fixtureIP) || resumed.state.OriginBudgets[o].Cycles != 1 {
				t.Fatal(resumed.Snapshot(2))
			}
		}
		if err := resumed.RecordSuccess([]string{origin}); err != nil {
			t.Fatal(err)
		}
		if len(resumed.state.OriginBudgets) != 1 || resumed.state.OriginBudgets[other].Cycles != 1 {
			t.Fatal("unrelated budget changed")
		}
	})
}

func TestRecoveryVerificationFailureOnlyRechecksSameTunnel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		calls := 0
		r.hooks.Verify = func(context.Context) (model.Exit, error) {
			calls++
			return model.Exit{}, &model.Error{Code: "VPN_UNAVAILABLE", Status: 503}
		}
		if err := r.Request(t.Context(), origin, fixtureIP); err != nil {
			t.Fatal(err)
		}
		if calls < 2 || c.starts != 1 || r.Snapshot(0)["lastError"] != "EXIT_VERIFICATION_FAILED" {
			t.Fatal(r.Snapshot(1))
		}
		resumed := fakeRecovery(t, cfg, c)
		if err := resumed.Resume(t.Context()); err != nil || !resumed.Blocked() {
			t.Error("backoff lost")
		}
		time.Sleep(ms(201))
		if err := resumed.Resume(t.Context()); err != nil || resumed.Blocked() || c.starts != 1 {
			t.Error("verification changed healthy tunnel")
		}
	})
}

func TestRecoveryExhaustionSurvivesMissingRecoveryFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		cfg.Chromler.VPNRotation.MaxOriginRecoveryCycles = 1
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		r.hooks.Verify = func(context.Context) (model.Exit, error) { return model.Exit{IP: fixtureIP}, nil }
		if err := r.Request(t.Context(), origin, fixtureIP); err != nil {
			t.Fatal(err)
		}
		if c.starts != cfg.Chromler.VPNRotation.MaxReselections || r.Blocked() || r.OriginFailure(origin) == nil {
			t.Fatal(r.Snapshot(1))
		}
		if err := os.Remove(r.path); err != nil {
			t.Fatal(err)
		}
		resumed := fakeRecovery(t, cfg, c)
		if err := resumed.RecordSuccess([]string{origin}); err != nil {
			t.Fatal(err)
		}
		var e *model.Error
		if !errors.As(resumed.OriginFailure(origin), &e) || e.Code != "SITE_VPN_RECOVERY_EXHAUSTED" {
			t.Fatal("lost absolute stop")
		}
		if err := resumed.Request(t.Context(), "https://other.example", fixtureIP); err != nil {
			t.Fatal(err)
		}
		time.Sleep(ms(cfg.Chromler.VPNRotation.OriginFailureCooldownMs))
		if err := resumed.OriginFailure(origin); err != nil {
			t.Error("timed stop did not expire")
		}
	})
}

func TestRecoveryGuardsAndState(t *testing.T) {
	cfg := recoveryConfig(t)
	cfg.Chromler.VPNRotation.Enabled = false
	c := &mockControl{}
	r := fakeRecovery(t, cfg, c)
	if err := r.Request(t.Context(), origin, fixtureIP); err == nil {
		t.Fatal("recovery disabled")
	}
	cfg.Chromler.VPNRotation.Enabled = true
	cfg.Chromler.VPNRotation.CycleTimeoutMs = 50
	r = fakeRecovery(t, cfg, c)
	if err := r.Request(t.Context(), origin, fixtureIP); err != nil {
		t.Fatal(err)
	}
	if c.stops != 0 || r.Snapshot(0)["lastError"] != "RECOVERY_EXHAUSTED" {
		t.Fatal("insufficient cycle admitted")
	}
	saved := mustRead(t, r.path)
	for _, key := range []string{"originBudgets", "countedOrigins", "startNotBefore", "tunnelPhase", "recoverConnection", "rejected", "previousIp", "version"} {
		var obj map[string]any
		if err := json.Unmarshal([]byte(saved), &obj); err != nil {
			t.Fatal(err)
		}
		delete(obj, key)
		malformed, _ := json.Marshal(obj)
		mustWrite(t, r.path, malformed)
		if _, err := NewRecovery(cfg, Hooks{}); err == nil || mustRead(t, r.path) != string(malformed) {
			t.Errorf("dropped missing field %s", key)
		}
	}
}

func TestRecoveryRequiresConfirmedStop(t *testing.T) {
	cfg := recoveryConfig(t)
	c := &mockControl{stopFailure: true}
	r := fakeRecovery(t, cfg, c)
	if err := r.Request(t.Context(), "", fixtureIP); err != nil {
		t.Fatal(err)
	}
	if c.starts != 0 || r.Snapshot(0)["phase"] != "backoff" || len(r.state.OriginBudgets) != 0 {
		t.Fatal(r.Snapshot(1))
	}
}

func TestAuthenticatedControl(t *testing.T) {
	keyPath := t.TempDir() + "/key"
	key := strings.Repeat("a", 64)
	mustWrite(t, keyPath, []byte(key))
	var reads, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != key || !r.Close {
			t.Error("authenticated nonpooled connection required")
		}
		switch r.Method {
		case "GET":
			if reads.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			fmt.Fprint(w, `{"status":"stopped"}`)
		case "PUT":
			data, _ := io.ReadAll(r.Body)
			if string(data) != `{"status":"running"}` {
				t.Error("unexpected command")
			}
			writes.Add(1)
			panic(http.ErrAbortHandler)
		default:
			t.Error("unexpected HTTP method")
		}
	}))
	defer server.Close()
	var logged strings.Builder
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logged)
	tr := tunnel{keyPath, server.URL, 2000}
	if off, err := tr.stopped(t.Context()); !off || err != nil || reads.Load() != 2 {
		t.Fatal(off, err)
	}
	if err := tr.set(t.Context(), "running"); err == nil || writes.Load() != 1 {
		t.Fatal("mutation retried")
	}
	mustWrite(t, keyPath, nil)
	if _, err := tr.stopped(t.Context()); err == nil || reads.Load() != 2 {
		t.Fatal("invalid control key sent")
	}
	output := logged.String()
	if strings.Count(output, "Gluetun browser status read: ") != 1 || strings.Contains(output, key) ||
		!strings.Contains(output, `"outcome":"success"`) || !strings.Contains(output, `"tunnelStatus":"stopped"`) ||
		!strings.Contains(output, `"retries":1`) {
		t.Fatal("missing or unsafe control summary")
	}
}
