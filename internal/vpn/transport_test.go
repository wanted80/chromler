package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

func TestTransportRequiresProxyForHTTP(t *testing.T) {
	t.Setenv("NO_PROXY", "*")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	target := "example.invalid:443"
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != target {
			t.Errorf("unexpected method %s or authority %s", r.Method, r.Host)
		}
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	endpoint, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := client(endpoint)
	c.Timeout = 500 * time.Millisecond
	if _, err := c.Get("https://" + target + "/"); err == nil || attempts.Load() != 1 {
		t.Fatal("proxy failure did not fail closed")
	}
}

func TestMetadataCancelledWaitDoesNotStartLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		cfg := fixtureConfig(t)
		m := fakeMetadata(t, cfg, &calls)
		var samples atomic.Int32
		m.observe = func(ctx context.Context, _ string) (observation, error) {
			samples.Add(1)
			return native(), pause(ctx, time.Second)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		first := make(chan error, 1)
		go func() { _, err := m.Check(ctx, "browser", true); first <- err }()
		synctest.Wait()
		second := make(chan error, 1)
		go func() { _, err := m.Check(ctx, "browser", true); second <- err }()
		if !errors.Is(<-first, context.DeadlineExceeded) || !errors.Is(<-second, context.DeadlineExceeded) {
			t.Fatal("deadline lost")
		}
		time.Sleep(2 * time.Second)
		if calls.Load() != 0 || samples.Load() != 1 {
			t.Fatal("cancelled callers dispatched provider lookup or duplicated evidence")
		}
	})
}

func TestMetadataHTTPHealthTimestampAndCacheDisabled(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Chromler.ExitVerification.CacheMs = 0
	var calls atomic.Int32
	m := fakeMetadata(t, cfg, &calls)
	checked, err := m.CheckWithWait(t.Context(), "browser", 0)
	if err != nil || checked["verified"] != true || m.Snapshot("browser")["verified"] != false {
		t.Fatal(checked, err)
	}
	m.observe = func(context.Context, string) (observation, error) {
		return observation{Healthy: true, HealthySince: now() - 60001, Metadata: json.RawMessage(`{"public_ip":"","country":""}`), Countries: []string{"Netherlands"}}, nil
	}
	if _, err := m.Check(t.Context(), "http", true); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatal("missing HTTP metadata lookup")
	}
}

func TestOperatorTimeoutKeepsMetadataDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeMetadata(t, fixtureConfig(t), &calls)
		m.data.Roles["browser"].RetryAt = now() + 1000
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := m.CheckWithWait(ctx, "browser", 2000)
		var e *model.Error
		if !errors.As(err, &e) || e.Code != "VPN_UNAVAILABLE" || e.RecoveryEligible ||
			e.RetryAfterMs == nil || *e.RetryAfterMs != 800 || calls.Load() != 0 {
			t.Fatal("operator timeout lost the remaining retry delay", err)
		}
	})
}

func TestMetadataSaturatesRetryAfterAndRestoresOlderSaves(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	m.request = func(context.Context, string, string) (*http.Response, error) {
		r := response(429, "")
		r.Header.Set("Retry-After", strings.Repeat("9", 80))
		return r, nil
	}
	if _, err := m.Check(t.Context(), "browser", true); err == nil {
		t.Fatal("rate limit accepted")
	}
	m.Close()
	raw := mustRead(t, m.path)
	if !strings.Contains(raw, "9007199254740991") {
		t.Fatal("retry deadline overflowed")
	}
	mustWrite(t, m.path, []byte(strings.Replace(raw, "9007199254740991", "9007199254741000", 1)))
	m = fakeMetadata(t, cfg, &calls)
	if m.data.Roles["browser"].RetryAt != model.MaxSafeInteger {
		t.Fatal("oversized deadline was not restored")
	}
	if _, err := m.Check(t.Context(), "http", true); err == nil || calls.Load() != 0 {
		t.Fatal("provider cooldown lost after restart")
	}
}

func TestMetadataGuardFailsOnIndependentIPConflict(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.Chromler.ExitVerification.ForbiddenIPs = []string{"192.0.2.9"}
	var calls atomic.Int32
	m := fakeMetadata(t, cfg, &calls)
	if _, err := m.Check(t.Context(), "browser", true); err != nil {
		t.Fatal(err)
	}
	m.request = func(context.Context, string, string) (*http.Response, error) { return response(200, "192.0.2.9"), nil }
	if _, err := m.Check(t.Context(), "browser", true); err == nil {
		t.Fatal("conflicting IP accepted")
	}
	if _, err := m.Check(t.Context(), "browser", false); err == nil {
		t.Fatal("cached verification survived contradiction")
	}
	if _, err := m.Status("browser"); err == nil {
		t.Error("contradicted status restored before confirmation")
	}
}

func TestMetadataTickRenewsRecoveredExitOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := fixtureConfig(t)
		var calls atomic.Int32
		m := fakeMetadata(t, cfg, &calls)
		m.observe = func(_ context.Context, role string) (observation, error) {
			o := native()
			if role == "browser" {
				o.ProviderIP = ""
			}
			return o, nil
		}
		m.Start(t.Context())
		defer m.Close()
		time.Sleep(59 * time.Second)
		if calls.Load() != 0 {
			t.Fatal("evidence recovered before sustained health")
		}
		time.Sleep(2 * time.Second)
		if calls.Load() != 2 || m.Snapshot("browser")["verified"] != true {
			t.Fatal(calls.Load(), m.Snapshot("browser"))
		}
		time.Sleep(30 * time.Second)
		if calls.Load() != 3 || m.Snapshot("http")["verified"] != false {
			t.Fatal(calls.Load(), m.Snapshot("http"))
		}
	})
}
