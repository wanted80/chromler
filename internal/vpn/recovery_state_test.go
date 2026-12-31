package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

func TestDenialBudgetRestartsAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		cfg.Chromler.VPNRotation.MaxOriginRecoveryCycles = 1
		cfg.Chromler.VPNRotation.OriginFailureCooldownMs = 1000
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		if err := r.RecordDenial(origin); err != nil {
			t.Fatal(err)
		}
		if err := r.Request(t.Context(), origin, fixtureIP); err != nil {
			t.Fatal(err)
		}
		if r.OriginFailure(origin) != nil {
			t.Fatal("blocked before final denial")
		}
		var e *model.Error
		if !errors.As(r.RecordDenial(origin), &e) || e.Code != "SITE_VPN_RECOVERY_EXHAUSTED" || e.RetryAfterMs == nil || *e.RetryAfterMs != 1000 {
			t.Fatal(e)
		}
		time.Sleep(ms(250))
		restarted := fakeRecovery(t, cfg, c)
		for _, err := range []error{restarted.RecordDenial(origin), restarted.Request(t.Context(), origin, fixtureIP)} {
			if !errors.As(err, &e) || e.RetryAfterMs == nil || *e.RetryAfterMs != 750 {
				t.Fatal("deadline shifted", err)
			}
		}
		if c.stops != 1 || c.starts != 1 {
			t.Fatal("mutated tunnel during stop")
		}
		time.Sleep(ms(750))
		if err := restarted.RecordDenial(origin); err != nil {
			t.Fatal(err)
		}
		if _, ok := fakeRecovery(t, cfg, c).state.OriginBudgets[origin]; ok {
			t.Fatal("expired budget retained")
		}
	})
}

func TestRecoveryStateFailurePreventsTunnelChanges(t *testing.T) {
	cfg := recoveryConfig(t)
	c := &mockControl{}
	r := fakeRecovery(t, cfg, c)
	r.state.OriginBudgets[origin] = budget{Cycles: r.cfg.MaxOriginRecoveryCycles}
	r.hooks.Mirror = func(map[string]int64) error { return errors.New("fixture failure") }
	for _, err := range []error{r.RecordDenial(origin), r.Resume(t.Context()), r.Request(t.Context(), "", fixtureIP)} {
		var e *model.Error
		if !errors.As(err, &e) || e.Code != "STATE_UNAVAILABLE" {
			t.Fatal(err)
		}
	}
	if !r.Blocked() || c.stops != 0 || c.starts != 0 {
		t.Fatal("recovered without persisted stop")
	}
	r = fakeRecovery(t, cfg, c)
	if err := os.Mkdir(r.path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.Request(t.Context(), origin, fixtureIP); err == nil || !r.Blocked() || c.stops != 0 {
		t.Fatal("lost persistence failure")
	}
}

func TestRecoveryRejectsCorruptSavedBudgets(t *testing.T) {
	cfg := recoveryConfig(t)
	r := fakeRecovery(t, cfg, &mockControl{})
	saved, err := json.Marshal(r.state)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]any{
		"version": 3, "phase": "unknown", "deadline": -1, "retryAt": nil, "reselections": -1, "previousIp": "::1",
		"origins": []string{origin + "/path"}, "countedOrigins": []string{origin},
		"originBudgets":  map[string]any{origin: map[string]int{"cycles": 1}},
		"startNotBefore": -1, "tunnelPhase": "settling",
	} {
		var doc map[string]any
		if err := json.Unmarshal(saved, &doc); err != nil {
			t.Fatal(err)
		}
		doc[name] = value
		raw, _ := json.Marshal(doc)
		mustWrite(t, r.path, raw)
		if _, err := NewRecovery(cfg, Hooks{}); err == nil || mustRead(t, r.path) != string(raw) {
			t.Fatalf("invalid field %s accepted or overwritten", name)
		}
	}
	for _, reject := range []map[string]map[string]int64{
		{origin: nil}, {origin: {"invalid": 1}}, {origin: {fixtureIP: -1}}, {"invalid": {fixtureIP: 1}},
		{"https://CATALOG.example": {fixtureIP: 1}}, {"https://catalog.example:443": {fixtureIP: 1}},
		{"http://catalog.example:80": {fixtureIP: 1}}, {"http://[0:0:0:0:0:0:0:1]": {fixtureIP: 1}},
		{"": {fixtureIP: 1}}, {"https://catalog.example:0443": {fixtureIP: 1}},
	} {
		r.state.Rejected = reject
		raw, _ := json.Marshal(r.state)
		mustWrite(t, r.path, raw)
		if _, err := NewRecovery(cfg, Hooks{}); err == nil || mustRead(t, r.path) != string(raw) {
			t.Fatalf("invalid rejected exit accepted or overwritten: %v", reject)
		}
	}
}

func TestRecoveryInterruptedCycleBacksOffOnRestart(t *testing.T) {
	cfg := recoveryConfig(t)
	c := &mockControl{}
	r := fakeRecovery(t, cfg, c)
	r.state.Phase = "recovering"
	r.state.RecoverConnection = true
	r.state.Deadline = now() - 1
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	resumed := fakeRecovery(t, cfg, c)
	s := resumed.Snapshot(1)
	if s["phase"] != "backoff" || s["lastError"] != "RECOVERY_INTERRUPTED" || c.starts != 0 {
		t.Fatal(s)
	}
}

func TestRecoveryReconcilesUnconfirmedStart(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		stopped     bool
		want        int
	}{
		{"already running", "starting", false, 0},
		{"still stopped", "starting", true, 1},
		{"unexpected restart", "settling", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := recoveryConfig(t)
				cfg.Chromler.VPNRotation.MaxReselections = 2
				c := &mockControl{off: tc.stopped}
				r := fakeRecovery(t, cfg, c)
				s := &r.state
				s.Phase = "recovering"
				s.TunnelPhase = tc.phase
				s.RecoverConnection = true
				s.Reselections = 1
				s.NeedsReselection = false
				s.Deadline = now() + 1000
				s.SettleMs = 20
				s.StartNotBefore = now() + 10
				if err := r.save(); err != nil {
					t.Fatal(err)
				}
				resumed := fakeRecovery(t, cfg, c)
				if err := resumed.Resume(t.Context()); err != nil {
					t.Fatal(err)
				}
				if resumed.Blocked() || c.stops != tc.want || c.starts != tc.want || (tc.want > 0 && c.startedAt-c.stoppedAt < 20) {
					t.Fatal(tc.name, resumed.Snapshot(0), c)
				}
			})
		})
	}
}

func TestRecoveryBoundsHealthAndBrowserFailures(t *testing.T) {
	for _, failure := range []string{"health", "close", "launch", "verify"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := recoveryConfig(t)
				cfg.Chromler.VPNRotation.MaxReselections = 1
				c := &mockControl{}
				r := fakeRecovery(t, cfg, c)
				expected := "BROWSER_RESTART_FAILED"
				fixture := errors.New("fixture")
				switch failure {
				case "health":
					r.healthy = func(context.Context) bool { return false }
					expected = "RECOVERY_EXHAUSTED"
				case "close":
					r.hooks.CloseBrowser = func() error { return fixture }
				case "launch":
					r.hooks.Launch = func(context.Context, model.Exit) error { return fixture }
				case "verify":
					r.hooks.Verify = func(context.Context) (model.Exit, error) { return model.Exit{}, fixture }
					expected = "EXIT_VERIFICATION_FAILED"
				}
				if err := r.Request(t.Context(), "", fixtureIP); err != nil {
					t.Fatal(err)
				}
				if s := r.Snapshot(1); s["lastError"] != expected || c.starts != 1 || c.stops != 1 {
					t.Fatal(s)
				}
			})
		})
	}
}

func TestRecoveryPrunesExpiredExitsAndRefusesRejectedOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &mockControl{}
		cfg := recoveryConfig(t)
		cfg.Chromler.VPNRotation.MaxReselections = 3
		r := fakeRecovery(t, cfg, c)
		r.state.Rejected[origin] = map[string]int64{"192.0.2.2": now() + 1000}
		const other = "https://other.invalid"
		r.state.Rejected[other] = map[string]int64{"192.0.2.3": now() - 1}
		values := []string{"invalid", "192.0.2.2", "192.0.2.3"}
		r.hooks.Verify = func(context.Context) (model.Exit, error) {
			return model.Exit{IP: values[c.starts-1]}, nil
		}
		r.hooks.Launch = func(_ context.Context, e model.Exit) error {
			if e.IP != "192.0.2.3" {
				t.Error("launched on invalid or rejected exit")
			}
			return nil
		}
		if err := r.Request(t.Context(), origin, fixtureIP); err != nil {
			t.Fatal(err)
		}
		if len(r.state.Rejected) != 1 || c.starts != 3 || r.Blocked() {
			t.Fatal(r.Snapshot(1))
		}
	})
}

func TestRecoveryResumingHonorsMirroredStops(t *testing.T) {
	for _, tc := range []string{"policy", "save failure", "empty budget"} {
		t.Run(tc, func(t *testing.T) {
			c := &mockControl{}
			cfg := recoveryConfig(t)
			r := fakeRecovery(t, cfg, c)
			r.state.Phase = "recovering"
			r.state.Deadline = now() + 2000
			if tc != "empty budget" {
				r.state.Origins = []string{origin}
			}
			r.hooks.Deadline = func(string) int64 { return now() + 1000 }
			if tc == "save failure" {
				r.hooks.Deadline = nil
				r.hooks.Mirror = func(map[string]int64) error { return errors.New("fixture failure") }
				r.state.OriginBudgets[origin] = budget{Cycles: r.cfg.MaxOriginRecoveryCycles}
			}
			err := r.Resume(t.Context())
			if (err != nil) != (tc == "save failure") || c.starts != 0 || c.stops != 0 {
				t.Fatal("attempted recovery despite suspended budget", err)
			}
			if err == nil && r.Snapshot(1)["lastError"] != "SITE_VPN_RECOVERY_EXHAUSTED" {
				t.Fatal(r.Snapshot(1))
			}
		})
	}
}

func TestRecoveryCancellationWhileWaitingForCoordinator(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := recoveryConfig(t)
		c := &mockControl{}
		r := fakeRecovery(t, cfg, c)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		go func() { first <- r.Request(ctx, origin, fixtureIP) }()
		synctest.Wait()
		second, stop := context.WithCancel(t.Context())
		stop()
		if err := r.Resume(second); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if !r.Blocked() || r.Snapshot(1)["tunnelPhase"] != "settling" {
			t.Fatal("joiner changed settlement")
		}
		if err := <-first; err != nil || c.stops != 1 || c.starts != 1 || r.Blocked() {
			t.Fatal("owner failed to finish", err)
		}
	})
}

func TestRecoveryCancellationDuringVerificationAndDelay(t *testing.T) {
	for _, phase := range []string{"before stop", "verify", "after rejected exit", "before launch"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &mockControl{}
				cfg := recoveryConfig(t)
				cfg.Chromler.VPNRotation.MaxReselections = 2
				r := fakeRecovery(t, cfg, c)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch phase {
				case "before stop":
					cancel()
				case "verify":
					r.hooks.Verify = func(context.Context) (model.Exit, error) { cancel(); return model.Exit{}, ctx.Err() }
				case "after rejected exit":
					r.hooks.Verify = func(context.Context) (model.Exit, error) {
						time.AfterFunc(ms(1), cancel)
						return model.Exit{IP: fixtureIP}, nil
					}
				case "before launch":
					r.hooks.CloseBrowser = func() error { cancel(); return nil }
				}
				r.hooks.Launch = func(context.Context, model.Exit) error { t.Fatal("launch after cancellation"); return nil }
				if err := r.Request(ctx, origin, fixtureIP); err != nil {
					t.Fatal(err)
				}
				if !r.Blocked() || c.stops > 1 || (phase == "before stop" && c.stops != 0) {
					t.Fatal("continued after cancellation")
				}
			})
		})
	}
}

func TestRecoveryRefusesFailedRestoration(t *testing.T) {
	for _, phase := range []string{"mirror", "interrupted", "malformed"} {
		t.Run(phase, func(t *testing.T) {
			cfg := recoveryConfig(t)
			r := fakeRecovery(t, cfg, &mockControl{})
			if phase == "interrupted" {
				r.state.Phase = "recovering"
				r.state.Deadline = now() - 1
				r.state.Origins = []string{origin}
				r.state.OriginBudgets[origin] = budget{Cycles: r.cfg.MaxOriginRecoveryCycles}
			} else {
				r.state.OriginBudgets[origin] = budget{Cycles: 1, RetryAt: now() + 1000}
			}
			raw, _ := json.Marshal(r.state)
			if phase == "malformed" {
				raw = []byte("{")
			}
			mustWrite(t, r.path, raw)
			_, err := NewRecovery(cfg, Hooks{Mirror: func(map[string]int64) error { return errors.New("fixture failure") }})
			if err == nil || mustRead(t, r.path) != string(raw) {
				t.Fatal("lost original state")
			}
		})
	}
}

func TestRecoveringCoordinatorAndWaitersStopOnWriteFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &mockControl{}
		cfg := recoveryConfig(t)
		r := fakeRecovery(t, cfg, c)
		// Simulate a failed disk during the quiet period. Another origin must
		// not restart the tunnel when it cannot persist its rejection.
		results := make(chan error, 2)
		go func() { results <- r.Request(t.Context(), origin, fixtureIP) }()
		synctest.Wait()
		go func() { results <- r.Resume(t.Context()) }()
		synctest.Wait()
		if err := os.Rename(r.path, r.path+".backup"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(r.path, 0700); err != nil {
			t.Fatal(err)
		}
		var e *model.Error
		if !errors.As(r.Request(t.Context(), "https://other.invalid", fixtureIP), &e) || e.Code != "STATE_UNAVAILABLE" {
			t.Fatal("lost persistence error")
		}
		for range 2 {
			if err := <-results; !errors.As(err, &e) || e.Code != "STATE_UNAVAILABLE" {
				t.Fatal("waiter did not report failure", err)
			}
		}
		if c.starts != 0 || c.stops != 1 {
			t.Fatal("continued after lost write")
		}
	})
}

func TestRecoveryResumesOnlyAfterPersistingNextPhase(t *testing.T) {
	for _, stage := range []string{"new cycle", "stop", "start", "rejected exit"} {
		t.Run(stage, func(t *testing.T) {
			c := &mockControl{}
			cfg := recoveryConfig(t)
			r := fakeRecovery(t, cfg, c)
			s := &r.state
			s.Phase = "recovering"
			s.Deadline = now() + 2000
			s.Origins = []string{origin}
			switch stage {
			case "new cycle":
				s.Phase = "backoff"
			case "start":
				c.off = true
				s.TunnelPhase = "settling"
				s.StartNotBefore = now() - 1
				s.SettleMs = 20
				s.NeedsReselection = false
			case "rejected exit":
				s.NeedsReselection = false
				s.PreviousIP = new(fixtureIP)
			}
			if err := os.Mkdir(r.path, 0700); err != nil {
				t.Fatal(err)
			}
			r.hooks.Verify = func(context.Context) (model.Exit, error) { return model.Exit{IP: fixtureIP}, nil }
			var e *model.Error
			if err := r.Resume(t.Context()); !errors.As(err, &e) || e.Code != "STATE_UNAVAILABLE" || c.starts != 0 || c.stops != 0 {
				t.Fatal("unsafe tunnel mutation", err)
			}
		})
	}
}

func TestRecoveryRefusesMalformedNestedTypes(t *testing.T) {
	cfg := recoveryConfig(t)
	r := fakeRecovery(t, cfg, &mockControl{})
	initial, err := json.Marshal(r.state)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"originBudgets", "rejected"} {
		var doc map[string]any
		if err := json.Unmarshal(initial, &doc); err != nil {
			t.Fatal(err)
		}
		doc[field] = []string{"invalid"}
		bad, _ := json.Marshal(doc)
		mustWrite(t, r.path, bad)
		if _, err := NewRecovery(cfg, Hooks{}); err == nil {
			t.Fatal("accepted wrong type", field)
		}
	}
}
func TestRecoveryDeadlineDuringHealthCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &mockControl{}
		cfg := recoveryConfig(t)
		r := fakeRecovery(t, cfg, c)
		r.hooks.Mirror = nil
		r.state.Phase = "recovering"
		r.state.Deadline = now() + 25
		r.state.RecoverConnection = true
		r.state.NeedsReselection = false
		r.healthy = func(ctx context.Context) bool { <-ctx.Done(); return false }
		if err := r.Resume(t.Context()); err != nil || r.Snapshot(1)["lastError"] != "RECOVERY_FAILED" || c.starts != 0 {
			t.Fatal("expired cycle restarted the tunnel")
		}
		r.healthy = func(ctx context.Context) bool { <-ctx.Done(); return true }
		r.hooks.Verify = func(context.Context) (model.Exit, error) {
			t.Fatal("verified after deadline")
			return model.Exit{}, nil
		}
		if _, _, err := r.verify(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.outside(ctx, func() error { t.Fatal("dispatch after context cancellation"); return nil }); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}
