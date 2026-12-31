package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

// Simulate Gluetun's local listeners without binding the production ports.
type localResponder func(*http.Request) (*http.Response, error)

func (f localResponder) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func observationFixture(t *testing.T, role string) transport {
	t.Helper()
	root := t.TempDir()
	cfg := fixtureConfig(t)
	cfg.Chromler.VPNRotation.Enabled = false
	for _, dir := range []string{"vpn-status", "http-vpn-status", "http-vpn-health"} {
		if err := os.Mkdir(root+"/"+dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dir := root + "/vpn-status"
	if role == "http" {
		dir = root + "/http-vpn-status"
	}
	raw, err := json.Marshal(applied{Version: 2, Provider: "airvpn", Identity: strings.Repeat("a", 64), Countries: []string{"Netherlands"}})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, dir+"/applied.json", raw)
	mustWrite(t, dir+"/ip", []byte(fixtureIP+"\n"))
	previous := localClient
	t.Cleanup(func() { localClient = previous })
	localClient = &http.Client{Transport: localResponder(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "http://127.0.0.1:9999/":
			return response(200, "healthy"), nil
		case "http://127.0.0.1:8000/v1/publicip/ip":
			return response(200, string(native().Metadata)), nil
		}
		t.Fatalf("unexpected local endpoint %s", req.URL)
		return nil, nil
	})}
	return transport{cfg, role == "http", root}
}

func TestIndependentHTTPObservation(t *testing.T) {
	tr := observationFixture(t, "http")
	stamp := tr.root + "/http-vpn-health/healthy-since"
	mustWrite(t, stamp, []byte("1700000000\n"))
	observed, err := tr.observe(t.Context(), "http")
	if err != nil || !observed.Healthy || observed.ProviderIP != fixtureIP || observed.HealthySince != 1700000001000 ||
		string(observed.Metadata) != string(native().Metadata) || len(observed.Countries) != 1 || observed.Countries[0] != "Netherlands" {
		t.Fatal(observed, err)
	}
	old := time.Unix(1, 0)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	if o, err := tr.observe(t.Context(), "http"); err != nil || o.HealthySince != 0 || o.Version == observed.Version {
		t.Fatal("stale health timestamp reused", err)
	}
	localClient.Transport = localResponder(func(req *http.Request) (*http.Response, error) {
		if req.URL.Port() != "9999" {
			t.Error("metadata requested for unhealthy tunnel")
		}
		return response(503, "unhealthy"), nil
	})
	if o, err := tr.observe(t.Context(), "http"); err != nil || o.Healthy {
		t.Fatal(o, err)
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Fatal("stale health stamp retained")
	}
}

func TestBrowserObservationRequiresStableLocalEvidence(t *testing.T) {
	tr := observationFixture(t, "browser")
	ctx := t.Context()
	if o, err := tr.observe(ctx, "browser"); err != nil || !o.Healthy || o.Version == "" {
		t.Fatal(o, err)
	}
	tr.cfg.VPNs.Browser.Provider = "mullvad"
	if _, err := tr.observe(ctx, "browser"); err == nil {
		t.Fatal("different applied provider")
	}
	tr.cfg.VPNs.Browser.Provider = "airvpn"
	localClient.Transport = localResponder(func(req *http.Request) (*http.Response, error) {
		return response(200, "<html>"), nil
	})
	if _, err := tr.observe(ctx, "browser"); err == nil {
		t.Fatal("non-JSON metadata accepted")
	}
	localClient.Transport = localResponder(func(req *http.Request) (*http.Response, error) {
		if req.URL.Port() == "8000" {
			mustWrite(t, tr.root+"/vpn-status/ip", []byte("192.0.2.2"))
		}
		return response(200, string(native().Metadata)), nil
	})
	if _, err := tr.observe(ctx, "browser"); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatal("published conflicting generations", err)
	}
	mustWrite(t, tr.root+"/vpn-status/applied.json", []byte("{}"))
	if _, err := tr.observe(ctx, "browser"); err == nil {
		t.Fatal("missing provider state")
	}
	mustWrite(t, tr.root+"/vpn-status/applied.json", []byte(strings.Repeat("x", 16385)))
	if _, err := tr.observe(ctx, "browser"); err == nil {
		t.Fatal("oversized provider state")
	}
}

func TestMetadataTransportNamespaceAndHeaders(t *testing.T) {
	tr := observationFixture(t, "browser")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("User-Agent") != "chromler-vpn-metadata/1" || r.Header.Get("Accept") != "application/json" || r.Header.Get("X-API-Key") != "" {
			t.Error("invalid provider headers")
		}
		http.Redirect(w, r, "/other", 302)
	}))
	defer server.Close()
	services["fixture"] = server.URL
	defer delete(services, "fixture")
	resp, err := tr.request(t.Context(), "browser", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatal("followed provider redirect")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, inHTTP := range []bool{false, true} {
		tr.inHTTP = inHTTP
		if _, err := tr.request(ctx, "http", "fixture"); err == nil {
			t.Fatal("request despite cancellation")
		}
	}
	for _, role := range []string{"browser", "unknown"} {
		if _, err := tr.request(t.Context(), role, "fixture"); err == nil {
			t.Fatalf("direct %s lookup from HTTP namespace", role)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected direct metadata request")
	}
}

func TestControlRetryClassification(t *testing.T) {
	for err, code := range map[error]string{
		syscall.ECONNRESET: "ECONNRESET", syscall.ECONNREFUSED: "ECONNREFUSED", syscall.ETIMEDOUT: "ETIMEDOUT", syscall.EPIPE: "EPIPE", context.DeadlineExceeded: "", errors.New("ECONNRESET"): "",
	} {
		if got := socketCode(&os.SyscallError{Syscall: "read", Err: err}); got != code {
			t.Fatalf("%v classified as %q", err, got)
		}
	}
}

func TestInvalidTransportAndCancelledEvidence(t *testing.T) {
	tr := observationFixture(t, "http")
	services["malformed"] = "http://["
	defer delete(services, "malformed")
	if _, err := tr.request(t.Context(), "http", "malformed"); err == nil {
		t.Fatal("invalid provider endpoint accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tr.observe(ctx, "http"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	tr.inHTTP = false
	if _, err := tr.observe(ctx, "http"); err == nil {
		t.Fatal("accepted unavailable Docker resolver")
	}
	if err := os.Symlink("evidence-loop", tr.root+"/evidence-loop"); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence(tr.root + "/evidence-loop"); err == nil {
		t.Fatal("unreadable evidence treated as missing")
	}
}

func TestHTTPObservationCannotSilentlyRetainStaleHealth(t *testing.T) {
	tr := observationFixture(t, "http")
	stamp := tr.root + "/http-vpn-health/healthy-since"
	// The health volume becomes unusable while the local listener is unavailable.
	localClient.Transport = localResponder(func(*http.Request) (*http.Response, error) {
		if err := os.Mkdir(stamp, 0700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, stamp+"/unrelated", []byte("preserved"))
		return response(503, "unhealthy"), nil
	})
	if _, err := tr.observe(t.Context(), "http"); err == nil {
		t.Fatal("hidden stale health evidence")
	}
	if mustRead(t, stamp+"/unrelated") != "preserved" {
		t.Fatal("unrelated file modified")
	}
}

func TestVPNResolverRestrictsDockerBridgeAddresses(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "172.32.0.1", "10.0.0.1", "172.16.0.1", "172.31.0.1", "192.168.10.1", "fd00::1", "192.0.2.1"} {
		address := netip.MustParseAddr(ip)
		got, err := privateAddress([]netip.Addr{address}, nil)
		if address.Is4() && address.IsPrivate() {
			if err != nil || got != ip {
				t.Fatal(ip, err)
			}
		} else if err == nil {
			t.Fatal("untrusted proxy address", ip)
		}
	}
	if _, err := privateAddress([]netip.Addr{netip.MustParseAddr("10.0.0.1")}, context.DeadlineExceeded); err == nil {
		t.Fatal("accepted failed DNS resolution")
	}
}

type changingEvidence struct{ *os.File }

func (f changingEvidence) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if n > 0 {
		if err := f.Truncate(0); err != nil {
			return n, err
		}
	}
	return n, err
}

func TestEvidenceChecksFileIdentityBeforeAndAfterReading(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "evidence")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(fixtureIP), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := readEvidence(changingEvidence{f}); err == nil {
		t.Fatal("accepted evidence that changed during read")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readEvidence(f); err == nil {
		t.Fatal("ignored failed stat")
	}
	virtual, err := fstest.MapFS{"ip": {Data: []byte(fixtureIP)}}.Open("ip")
	if err != nil {
		t.Fatal(err)
	}
	defer virtual.Close()
	if _, err := readEvidence(virtual); err == nil {
		t.Fatal("trusted unidentifiable evidence")
	}
}

func TestObservationRequiresAuthenticatedRunningTunnel(t *testing.T) {
	tr := observationFixture(t, "browser")
	tr.cfg.Chromler.VPNRotation.Enabled = true
	if _, err := tr.observe(t.Context(), "browser"); err == nil {
		t.Fatal("unavailable control should fail the observation")
	}
	if err := os.Mkdir(tr.root+"/browser-control", 0700); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("a", 64)
	mustWrite(t, tr.root+"/browser-control/key", []byte(key))
	ordinary := localClient.Transport
	status := "stopped"
	localClient.Transport = localResponder(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/vpn/status" {
			if req.Header.Get("X-API-Key") != key || req.Method != "GET" {
				t.Fatal("wrong control authentication or method")
			}
			return response(200, `{"status":"`+status+`"}`), nil
		}
		if req.Header.Get("X-API-Key") != "" {
			t.Fatal("control key escaped status endpoint")
		}
		return ordinary.RoundTrip(req)
	})
	if o, err := tr.observe(t.Context(), "browser"); err != nil || o.Healthy || len(o.Metadata) != 0 {
		t.Fatal("trusted stopped tunnel", err)
	}
	status = "running"
	if o, err := tr.observe(t.Context(), "browser"); err != nil || !o.Healthy || len(o.Metadata) == 0 {
		t.Fatal("missing verified control observation", err)
	}
}

func TestHTTPObservationIgnoresNoncanonicalHealthStamp(t *testing.T) {
	tr := observationFixture(t, "http")
	for _, invalid := range []string{"0", "0001", "1234567890123", "-1", "1.5"} {
		mustWrite(t, tr.root+"/http-vpn-health/healthy-since", []byte(invalid))
		if o, err := tr.observe(t.Context(), "http"); err != nil || o.HealthySince != 0 {
			t.Fatal("accepted invalid timestamp", invalid, err)
		}
	}
}
