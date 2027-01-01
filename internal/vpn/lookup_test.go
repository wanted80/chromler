package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

func TestSharedProviderPacingAndCancelledWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeMetadata(t, fixtureConfig(t), &calls)
		m.cfg.Chromler.VPNMetadata.IpifyIntervalMs = 200
		start := now()
		if _, err := m.Check(t.Context(), "browser", true); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if _, err := m.Check(ctx, "http", true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		time.Sleep(ms(190))
		synctest.Wait()
		if calls.Load() != 1 || m.data.Services["ipify"] != start+200 || m.data.Roles["http"].RetryAt != 0 {
			t.Fatal("cancelled caller reserved another lookup")
		}
		if _, err := m.Check(t.Context(), "http", true); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Check(t.Context(), "browser", true); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 3 || now() != start+410 {
			t.Fatal("browser and HTTP provider pacing diverged", calls.Load(), now()-start)
		}
	})
}

func TestMetadataPersistenceFailureStopsProviderRequests(t *testing.T) {
	var calls atomic.Int32
	m := fakeMetadata(t, fixtureConfig(t), &calls)
	m.path = t.TempDir()
	for _, role := range []string{"browser", "http"} {
		_, err := m.Check(t.Context(), role, true)
		var e *model.Error
		if !errors.As(err, &e) || e.RecoveryEligible || !strings.Contains(e.Message, "state unavailable") {
			t.Fatal("failed open after metadata write error", err)
		}
		if got := m.Snapshot(role); got["healthy"] != false || got["failureReason"] != "metadata state unavailable" {
			t.Fatal(got)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("lookup started despite lost reservations")
	}
	m.Close()
	if _, err := m.Check(t.Context(), "browser", true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMetadataPersistenceFailureStopsOverdueRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := fixtureConfig(t)
		cfg.Chromler.VPNMetadata.RecoveryDelayMs = 0
		var calls, samples atomic.Int32
		m := fakeMetadata(t, cfg, &calls)
		defer m.Close()
		m.observe = func(_ context.Context, role string) (observation, error) {
			o := native()
			if role == "http" {
				o.ProviderIP = ""
				samples.Add(1)
			}
			return o, nil
		}
		m.Start(t.Context())
		synctest.Wait()
		if m.Snapshot("http")["source"] != "recovered" || calls.Load() != 2 {
			t.Fatal("expected a verified fallback exit")
		}
		m.mu.Lock()
		m.write = func(string, any) error { return os.ErrPermission }
		m.mu.Unlock()
		if _, err := m.Check(t.Context(), "browser", true); err == nil {
			t.Fatal("ignored failed provider reservation")
		}
		before := samples.Load()
		time.Sleep(31 * time.Second)
		if _, err := m.Status("http"); err == nil || calls.Load() != 2 || samples.Load()-before > 3 {
			t.Fatalf("failed coordinator continued revalidation: status=%v requests=%d samples=%d", err, calls.Load(), samples.Load()-before)
		}
	})
}

func TestVerifiedBrowserExitDuringProviderCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, change := range []string{"changed", "expired", "offline"} {
			var calls atomic.Int32
			m := fakeMetadata(t, fixtureConfig(t), &calls)
			o := native()
			m.observe = func(context.Context, string) (observation, error) { return o, nil }
			m.request = func(context.Context, string, string) (*http.Response, error) {
				calls.Add(1)
				r := response(200, fixtureIP)
				r.Header.Set("Retry-After", "180")
				return r, nil
			}
			initial, err := m.Check(t.Context(), "browser", true)
			if err != nil || initial.IP != fixtureIP {
				t.Fatal("preflight failed", err)
			}
			var pending *model.Error
			if _, err = m.Check(t.Context(), "browser", true); !errors.As(err, &pending) || pending.RetryAfterMs == nil || *pending.RetryAfterMs != 180000 {
				t.Fatal("provider cooldown lost", err)
			}
			if current, err := m.Check(t.Context(), "browser", false); err != nil || current != initial {
				t.Fatal("lost valid verification under unchanged local evidence", err)
			}
			switch change {
			case "changed":
				o.Version = "replacement"
			case "expired":
				time.Sleep(ms(m.cfg.Chromler.ExitVerification.CacheMs))
			case "offline":
				o.Healthy = false
			}
			if _, err := m.Check(t.Context(), "browser", false); err == nil || calls.Load() != 1 {
				t.Fatalf("%s exit used stale evidence or retried a cooling provider: %v, %d calls", change, err, calls.Load())
			}
			m.Close()
		}
	})
}

func TestMetadataRejectsInvalidProviderResponses(t *testing.T) {
	for _, tc := range []struct {
		name, service string
		code          int
		body          string
	}{
		{"transient", "ipify", 0, ""},
		{"oversized", "ipify", 200, strings.Repeat("x", 16385)},
		{"redirect", "ipify", 302, ""},
		{"disallowed IP", "ipify", 200, "not an address"},
		{"fallback denial", "ifconfig", 429, ""},
		{"conflicting IP", "ifconfig", 200, `{"ip":"192.0.2.3","country":"Netherlands","country_iso":"NL"}`},
		{"foreign country", "ifconfig", 200, `{"ip":"192.0.2.1","country":"Canada","country_iso":"CA"}`},
		{"conflicting code", "ifconfig", 200, `{"ip":"192.0.2.1","country":"Netherlands","country_iso":"DE"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			m := fakeMetadata(t, fixtureConfig(t), &calls)
			m.cfg.Chromler.VPNMetadata.RecoveryDelayMs = 0
			m.observe = func(context.Context, string) (observation, error) {
				return observation{Healthy: true, Countries: []string{"Netherlands"}, Metadata: json.RawMessage(`{"public_ip":"","country":""}`)}, nil
			}
			m.request = func(_ context.Context, _, service string) (*http.Response, error) {
				calls.Add(1)
				if service != tc.service {
					return response(200, fixtureIP), nil
				}
				if tc.code == 0 {
					return nil, errors.New("fixture failure")
				}
				return response(tc.code, tc.body), nil
			}
			for range 2 {
				_, err := m.Check(t.Context(), "browser", true)
				var e *model.Error
				if !errors.As(err, &e) || e.RecoveryEligible || e.RetryAfterMs == nil || *e.RetryAfterMs <= 0 {
					t.Fatal(err)
				}
			}
			want := int32(1)
			if tc.service == "ifconfig" {
				want++
			}
			if calls.Load() != want {
				t.Fatal("provider contacted during backoff")
			}
		})
	}
}

func TestHTTPStatusFailureBoundaries(t *testing.T) {
	var calls atomic.Int32
	m := fakeMetadata(t, fixtureConfig(t), &calls)
	m.data.Roles["http"].RetryAt = now() + 60000
	handler := m.HTTPHandler()
	for _, tc := range []struct {
		method, path, header string
		status               int
	}{
		{"GET", "/status", "", 503}, {"GET", "/status?refresh", "", 404}, {"POST", "/status", "", 404},
		{"GET", "/status", "Origin", 403}, {"GET", "/status", "Sec-Fetch-Site", 403},
	} {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:3002"+tc.path, nil)
		if tc.header != "" {
			req.Header.Set(tc.header, "cross-site")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.status || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if tc.status == 503 && rec.Header().Get("Retry-After") == "" {
			t.Fatal("lost provider cooldown")
		}
	}
	if m.Snapshot("unknown") != nil {
		t.Fatal("unknown role accepted")
	}
	if _, err := m.Status("unknown"); err == nil {
		t.Fatal("unknown status accepted")
	}
	if _, err := m.Check(t.Context(), "unknown", false); err == nil {
		t.Fatal("unknown check accepted")
	}
	if _, err := m.CheckWithWait(t.Context(), "unknown", 50); err == nil {
		t.Fatal("unknown operator role accepted")
	}
	if calls.Load() != 0 {
		t.Fatal("cached endpoint sent provider traffic")
	}
}

func TestCooldownPersistenceFailureDisablesBothRoles(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	if err := os.Mkdir(cfg.Chromler.StatePath+".vpn-lookup.mirror", 0700); err != nil {
		t.Fatal(err)
	}
	m.request = func(context.Context, string, string) (*http.Response, error) {
		calls.Add(1)
		return response(429, ""), nil
	}
	for _, role := range []string{"browser", "http"} {
		_, err := m.Check(t.Context(), role, true)
		var e *model.Error
		if !errors.As(err, &e) || e.RecoveryEligible || !strings.Contains(e.Message, "state unavailable") {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("retried with failed policy mirror")
	}
	m.Close()
	if next, err := NewMetadata(cfg, false); err == nil {
		next.Close()
		t.Fatal("accepted unreadable policy mirror")
	}
}

func TestMetadataCorruptServiceDeadlines(t *testing.T) {
	cfg := fixtureConfig(t)
	path := cfg.Chromler.StatePath + ".vpn-metadata"
	raw := []byte(`{"version":1,"roles":{"browser":{"failures":0,"retryAt":0},"http":{"failures":0,"retryAt":0}},"services":{"ipify":0,"ifconfig":-1}}`)
	mustWrite(t, path, raw)
	if m, err := NewMetadata(cfg, false); err == nil {
		m.Close()
		t.Fatal("accepted corrupt service deadline")
	}
	if mustRead(t, path) != string(raw) {
		t.Fatal("replaced saved state")
	}
}

func TestMetadataShutdownCancelsWaitingLookups(t *testing.T) {
	for _, stage := range []string{"sample", "gate", "spacing"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				m := fakeMetadata(t, fixtureConfig(t), &calls)
				switch stage {
				case "sample":
					m.observe = func(ctx context.Context, _ string) (observation, error) {
						<-ctx.Done()
						return observation{}, ctx.Err()
					}
				case "gate":
					m.gates["ipify"] <- struct{}{}
				case "spacing":
					m.data.Services["ipify"] = now() + 1000
				}
				done := make(chan error, 1)
				go func() { _, err := m.Check(t.Context(), "browser", true); done <- err }()
				synctest.Wait()
				m.Close()
				if err := <-done; err == nil || calls.Load() != 0 {
					t.Fatal("shutdown dispatched a lookup")
				}
				if _, err := m.sample(t.Context(), "browser"); !errors.Is(err, context.Canceled) {
					t.Fatal("observer outlived metadata", err)
				}
			})
		})
	}
}

func TestMetadataOperatorCannotOverrideCooldownOrDisallowedIP(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Chromler.ExitVerification.ForbiddenIPs = []string{fixtureIP}
	var calls atomic.Int32
	m := fakeMetadata(t, cfg, &calls)
	if _, err := m.CheckWithWait(t.Context(), "browser", 0); err == nil || calls.Load() != 0 {
		t.Fatal("operator accepted forbidden IP")
	}
	m.data.Roles["http"].RetryAt = now() + 60000
	var e *model.Error
	if _, err := m.CheckWithWait(t.Context(), "http", 100); !errors.As(err, &e) || e.RetryAfterMs == nil || *e.RetryAfterMs < 59000 || calls.Load() != 0 {
		t.Fatal("operator ignored metadata cooldown", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.Check(ctx, "browser", true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := m.checkSampled(ctx, "browser", true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestMetadataRestoredCacheExpiresDuringProviderBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		cfg := fixtureConfig(t)
		cfg.Chromler.VPNMetadata.RecoveryDelayMs = 0
		m := fakeMetadata(t, cfg, &calls)
		m.observe = func(context.Context, string) (observation, error) {
			return observation{Healthy: true, Countries: []string{"Netherlands"}, Metadata: json.RawMessage(`{"public_ip":"","country":""}`)}, nil
		}
		if _, err := m.Check(t.Context(), "browser", true); err != nil {
			t.Fatal(err)
		}
		s := m.states["browser"]
		s.verifiedAt = now() - int64(cfg.Chromler.VPNMetadata.RevalidateMs)
		m.data.Roles["browser"].RetryAt = now() + 60000
		if _, err := m.Check(t.Context(), "browser", false); err != nil {
			t.Fatal("discarded usable verified cache", err)
		}
		s.verifiedAt = now() - int64(cfg.Chromler.VPNMetadata.MaxAgeMs)
		if _, err := m.Check(t.Context(), "browser", false); err == nil || calls.Load() != 2 {
			t.Fatal("reused expired cache or retried early")
		}
	})
}

func TestMetadataReservationRequiresActiveWaiterAndWritableState(t *testing.T) {
	var calls atomic.Int32
	m := fakeMetadata(t, fixtureConfig(t), &calls)
	if err := m.reserveService(&verification{}, "ipify", origin); !errors.Is(err, errUnused) {
		t.Fatal(err)
	}
	if m.data.Services["ipify"] != 0 {
		t.Fatal("unobserved reservation charged")
	}
	interested := &verification{waiters: []context.Context{t.Context()}}
	m.path = t.TempDir()
	for range 2 {
		if err := m.reserveService(interested, "ipify", origin); err == nil {
			t.Fatal("continued after lost reservation state")
		}
	}
}

func TestMetadataOperatorTimesOutDuringObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeMetadata(t, fixtureConfig(t), &calls)
		m.observe = func(ctx context.Context, _ string) (observation, error) {
			return native(), pause(ctx, time.Second)
		}
		var e *model.Error
		if _, err := m.CheckWithWait(t.Context(), "browser", 50); !errors.As(err, &e) || e.Message != "VPN verification timed out" || e.RecoveryEligible {
			t.Fatal(err)
		}
		if calls.Load() != 0 {
			t.Fatal("provider contacted after timeout")
		}
	})
}

func TestMetadataRollbackWhenCancellationArrivesDuringSave(t *testing.T) {
	for _, writeFailure := range []bool{false, true} {
		var calls atomic.Int32
		m := fakeMetadata(t, fixtureConfig(t), &calls)
		ctx, cancel := context.WithCancel(t.Context())
		writes := 0
		m.write = func(path string, data any) error {
			writes++
			if writes == 1 {
				cancel()
			} else if writeFailure {
				return errors.New("fixture write failure")
			}
			return model.WriteAtomic(path, data)
		}
		err := m.reserveService(&verification{waiters: []context.Context{ctx}}, "ipify", origin)
		cancel()
		if writes != 2 || err == nil || errors.Is(err, errUnused) == writeFailure || m.failed != writeFailure || calls.Load() != 0 {
			t.Fatal("cancelled lookup lost rollback outcome", err, writes)
		}
		if !writeFailure {
			var saved metadataState
			if err := json.Unmarshal([]byte(mustRead(t, m.path)), &saved); err != nil || saved.Services["ipify"] != 0 {
				t.Fatal("persisted charge without a request", err)
			}
		}
	}
}

func TestMetadataVeryLongSpacingCannotShortenProviderWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeMetadata(t, fixtureConfig(t), &calls)
		target := now() + 2147484647
		m.data.Services["ipify"] = target
		_, err := m.Check(t.Context(), "browser", true)
		if err == nil || now() >= target || calls.Load() != 0 || m.data.Services["ipify"] != target {
			t.Fatal("long provider reservation was lost")
		}
	})
}

func TestMetadataSharedResultRechecksDeadlineAndEvidence(t *testing.T) {
	var calls atomic.Int32
	m := fakeMetadata(t, fixtureConfig(t), &calls)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.checkedExit(ctx, "browser", true, &verification{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// The final caller left the old flight between persistence and dispatch.
	// A still-active waiter must recheck the evidence before issuing a lookup.
	exit, err := m.checkedExit(t.Context(), "browser", true, &verification{err: errUnused})
	if err != nil || exit.IP != fixtureIP || calls.Load() != 1 {
		t.Fatal(err)
	}
	if _, err := m.checkedSnapshot("browser", exit); err != nil {
		t.Fatal(err)
	}
	m.observe = func(context.Context, string) (observation, error) { return observation{}, nil }
	if _, err := m.sample(t.Context(), "browser"); err == nil {
		t.Fatal("expected loss of tunnel health")
	}
	if _, err := m.checkedExit(t.Context(), "browser", true, &verification{}); err == nil {
		t.Fatal("stale verified result accepted")
	}
	if _, err := m.checkedSnapshot("browser", exit); err == nil {
		t.Fatal("operator published stale evidence")
	}
}

func TestMetadataPollerStopsWithEitherOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, shutdown := range []bool{false, true} {
			var calls atomic.Int32
			m := fakeMetadata(t, fixtureConfig(t), &calls)
			ctx, cancel := context.WithCancel(t.Context())
			m.Start(ctx)
			synctest.Wait()
			if shutdown {
				m.Close()
			} else {
				cancel()
			}
			synctest.Wait()
			cancel()
			m.Close()
			if calls.Load() != 0 {
				t.Fatal("healthy native evidence should need no scheduled requests")
			}
		}
	})
}

func TestHTTPStatusSanitizesUnexpectedRoleFailure(t *testing.T) {
	// An unavailable status source must not expose internal diagnostics.
	m := &Metadata{}
	req := httptest.NewRequest("GET", "http://127.0.0.1/status", nil)
	rec := httptest.NewRecorder()
	m.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "HTTP VPN status unavailable") || strings.Contains(rec.Body.String(), "unknown VPN role") {
		t.Fatal(rec.Code, rec.Body.String())
	}
}
