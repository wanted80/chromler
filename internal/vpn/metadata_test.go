package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

const fixtureIP = "192.0.2.1"

func native() observation {
	return observation{Healthy: true, Version: "one", Countries: []string{"Netherlands"}, ProviderIP: fixtureIP, Metadata: json.RawMessage(`{"public_ip":"192.0.2.1","country":"Netherlands"}`)}
}

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func fakeMetadata(t *testing.T, cfg config.Config, calls *atomic.Int32) *Metadata {
	t.Helper()
	cfg.Chromler.VPNMetadata.IpifyIntervalMs = 1
	m, err := NewMetadata(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	m.observe = func(context.Context, string) (observation, error) { return native(), nil }
	m.request = func(_ context.Context, _, service string) (*http.Response, error) {
		calls.Add(1)
		if service == "ipify" {
			return response(200, fixtureIP), nil
		}
		return response(200, `{"ip":"192.0.2.1","country":"Netherlands","country_iso":"NL"}`), nil
	}
	return m
}

func TestMetadataUsesNativeHTTPAndVerifiedBrowser(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	ctx := t.Context()
	if _, err := m.Check(ctx, "http", false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || m.Snapshot("http")["verified"] != false {
		t.Error("unexpected provider lookup")
	}
	for i := 0; i < 2; i++ {
		e, err := m.Check(ctx, "browser", false)
		if err != nil || e.IP != fixtureIP || e.Country.Code != "nl" {
			t.Fatal(e, err)
		}
	}
	if calls.Load() != 1 || m.Snapshot("browser")["verified"] != true {
		t.Error("cache miss")
	}
	for _, host := range []string{"localhost:3002", "127.0.0.1", "outside.example"} {
		req := httptest.NewRequest("GET", "http://"+host+"/status", nil)
		rec := httptest.NewRecorder()
		m.HTTPHandler().ServeHTTP(rec, req)
		if host == "outside.example" {
			if rec.Code != 403 {
				t.Fatal("unexpected external status response")
			}
		} else if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"exitIp":"192.0.2.1"`) {
			t.Fatal(rec.Body)
		}
	}
	if calls.Load() != 1 {
		t.Error("status sent a request")
	}
}

func TestMetadataMissingFieldsAndSustainedHealth(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	o := native()
	o.ProviderIP = ""
	o.Metadata = json.RawMessage(`{"public_ip":"","country":""}`)
	m.observe = func(context.Context, string) (observation, error) { return o, nil }
	if _, err := m.Check(t.Context(), "browser", false); err == nil || calls.Load() != 0 {
		t.Fatal("missing verification started early")
	}
	m.states["browser"].healthySince -= int64(cfg.Chromler.VPNMetadata.RecoveryDelayMs)
	for range 2 {
		e, err := m.Check(t.Context(), "browser", false)
		if err != nil || e.IP != fixtureIP || e.Country.Code != "nl" {
			t.Fatal(e, err)
		}
	}
	if calls.Load() != 2 || m.Snapshot("browser")["source"] != "recovered" {
		t.Fatal("recovered country not reused")
	}
	m.states["browser"].verifiedAt -= int64(cfg.Chromler.VPNMetadata.MaxAgeMs)
	if _, err := m.Status("browser"); err == nil {
		t.Error("stale exit accepted")
	}
}

func TestMetadataSamplesTunnelDuringSlowRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := fixtureConfig(t)
		timing := &cfg.Chromler.VPNMetadata
		timing.HealthIntervalMs, timing.RecoveryDelayMs = 25, 0
		timing.RevalidateMs, timing.MaxAgeMs = 40, 1000
		var calls, refreshes atomic.Int32
		var offline atomic.Bool
		m := fakeMetadata(t, cfg, &calls)
		defer m.Close()
		m.observe = func(_ context.Context, role string) (observation, error) {
			o := native()
			if role == "http" {
				o.ProviderIP = ""
				o.Healthy = !offline.Load()
			}
			return o, nil
		}
		request := m.request
		m.request = func(ctx context.Context, role, service string) (*http.Response, error) {
			if service == "ipify" && calls.Load() >= 2 {
				refreshes.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return request(ctx, role, service)
		}
		m.Start(t.Context())
		time.Sleep(ms(155))
		if exit, err := m.Status("http"); err != nil || exit.IP != fixtureIP || refreshes.Load() != 1 {
			t.Fatalf("healthy exit expired during refresh: %v, %v, refreshes=%d", exit, err, refreshes.Load())
		}
		offline.Store(true)
		time.Sleep(ms(30))
		if _, err := m.Status("http"); err == nil {
			t.Fatal("local tunnel failure missed during slow refresh")
		}
	})
}

func TestVerificationEligibility(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	o := native()
	var observed error
	m.observe = func(context.Context, string) (observation, error) { return o, observed }
	for _, tc := range []struct {
		o        observation
		err      error
		eligible bool
	}{
		{observation{}, nil, true}, {observation{}, errors.New("lost control"), false},
		{observation{Healthy: true, Metadata: json.RawMessage(`{}`)}, nil, false},
		{observation{Healthy: true, ProviderIP: "192.0.2.9", Metadata: native().Metadata}, nil, false},
		{observation{Healthy: true, Countries: []string{"Canada"}, Metadata: native().Metadata}, nil, false},
	} {
		o, observed = tc.o, tc.err
		_, err := m.Check(t.Context(), "browser", false)
		var e *model.Error
		if !errors.As(err, &e) || e.RecoveryEligible != tc.eligible {
			t.Fatal(err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("provider contacted for malformed or untrusted evidence")
	}
}

func TestMetadataSharedCooldownAfterRestart(t *testing.T) {
	for _, code := range []int{200, 403, 429, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var calls atomic.Int32
			cfg := fixtureConfig(t)
			m := fakeMetadata(t, cfg, &calls)
			m.request = func(context.Context, string, string) (*http.Response, error) {
				r := response(code, fixtureIP)
				r.Header.Set("Retry-After", "180")
				return r, nil
			}
			_, err := m.Check(t.Context(), "browser", true)
			if (err == nil) != (code == 200) {
				t.Fatal(err)
			}
			m.Close()
			m = fakeMetadata(t, cfg, &calls)
			_, err = m.Check(t.Context(), "http", true)
			var e *model.Error
			if !errors.As(err, &e) || e.RetryAfterMs == nil || *e.RetryAfterMs < 170000 || calls.Load() != 0 {
				t.Fatalf("metadata cooldown lost: %v", err)
			}
		})
	}
}

func TestMetadataConcurrentCancellation(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	started := make(chan struct{})
	release := make(chan struct{})
	m.request = func(ctx context.Context, _, _ string) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return response(200, fixtureIP), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := m.Check(ctx, "browser", true); first <- err }()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { _, err := m.Check(t.Context(), "browser", false); second <- err }()
	close(release)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected lookup count")
	}
}

func TestMetadataGenerationChanges(t *testing.T) {
	var calls atomic.Int32
	cfg := fixtureConfig(t)
	m := fakeMetadata(t, cfg, &calls)
	var generation atomic.Int32
	m.observe = func(context.Context, string) (observation, error) {
		o := native()
		if generation.Add(1) > 1 {
			o.Version = "two"
		}
		return o, nil
	}
	if _, err := m.Check(t.Context(), "browser", true); err == nil {
		t.Fatal("published old evidence")
	}
	if m.Snapshot("browser")["verified"] != false {
		t.Error("stale verification")
	}
}

func TestMetadataBadStateAndFileIdentity(t *testing.T) {
	cfg := fixtureConfig(t)
	path := cfg.Chromler.StatePath + ".vpn-metadata"
	before, err := evidence(path)
	if err != nil || before.version != "absent" {
		t.Fatal(err)
	}
	mustWrite(t, path, nil)
	first, err := evidence(path)
	if err != nil || first.version == before.version {
		t.Fatal(err)
	}
	mustWrite(t, path+".new", nil)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	after, err := evidence(path)
	if err != nil || after.version == first.version {
		t.Fatal("same-content replacement invisible")
	}
	for _, data := range []string{"", "{}", `{"version":1,"roles":{},"services":{}}`} {
		mustWrite(t, path, []byte(data))
		if m, err := NewMetadata(cfg, false); err == nil {
			m.Close()
			t.Fatal("malformed metadata state accepted")
		}
	}
}

func TestLocalMetadataReadIsBounded(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"redirect":  func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/other", 302) },
		"oversized": func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, strings.Repeat("x", 4097)) },
		"stalled":   func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	}
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(handler)
			defer s.Close()
			start := time.Now()
			if _, err := localRead(t.Context(), strings.TrimPrefix(s.URL, "http://"), 100); err == nil || time.Since(start) > time.Second {
				t.Fatal("unbounded local read")
			}
		})
	}
}
