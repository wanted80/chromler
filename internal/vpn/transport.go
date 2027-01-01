package vpn

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wanted80/chromler/internal/config"
)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }
func now() int64             { return time.Now().UnixMilli() }
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

var services = map[string]string{"ipify": "https://api.ipify.org", "ifconfig": "https://ifconfig.co/json"}

func client(proxy *url.URL) *http.Client {
	t := &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", address)
		},
		DisableKeepAlives: true, MaxResponseHeaderBytes: 16384,
	}
	if proxy != nil {
		t.Proxy = http.ProxyURL(proxy)
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var localClient = client(nil)

func readBounded(r io.Reader, n int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if int64(len(b)) > n {
		return nil, errors.New("VPN evidence exceeded limit")
	}
	return b, err
}

func localRead(ctx context.Context, address string, timeout int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ms(timeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := localClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("VPN local service unavailable")
	}
	return readBounded(resp.Body, 4096)
}

type tunnel struct {
	keyPath, address string
	timeout          int
}

func browserTunnel(cfg config.Config, runtimeDir string) tunnel {
	return tunnel{runtimeDir + "/browser-control/key", "http://127.0.0.1:8000/v1/vpn/status", cfg.Chromler.VPNRotation.ControlTimeoutMs}
}

func (t tunnel) command(ctx context.Context, status string) (string, error) {
	key, err := controlKey(t.keyPath)
	if err != nil {
		return "", err
	}
	method := "GET"
	var body io.Reader
	if status != "" {
		method = "PUT"
		raw, _ := json.Marshal(map[string]string{"status": status})
		body = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, t.address, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := localClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errors.New("browser tunnel control failed")
	}
	if status != "" {
		return status, nil
	}
	raw, err := readBounded(resp.Body, 4096)
	if err != nil {
		return "", err
	}
	var out struct{ Status string }
	if json.Unmarshal(raw, &out) != nil || (out.Status != "stopped" && out.Status != "running") {
		return "", errors.New("invalid browser tunnel status")
	}
	return out.Status, nil
}

func (t tunnel) set(ctx context.Context, status string) error {
	ctx, cancel := context.WithTimeout(ctx, ms(t.timeout))
	defer cancel()
	_, err := t.command(ctx, status)
	return err
}

func socketCode(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNRESET):
		return "ECONNRESET"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "ECONNREFUSED"
	case errors.Is(err, syscall.EPIPE):
		return "EPIPE"
	case errors.Is(err, syscall.ETIMEDOUT):
		return "ETIMEDOUT"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "EOF"
	}
	return ""
}

// Only interrupted reads may retry, all within the original timeout.
func (t tunnel) stopped(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, ms(t.timeout))
	defer cancel()
	start := time.Now()
	var first, status string
	retries := 0
	defer func() {
		if first == "" {
			return
		}
		outcome := "failed"
		switch {
		case status != "":
			outcome = "success"
		case ctx.Err() == context.DeadlineExceeded:
			outcome = "timeout"
		case ctx.Err() == context.Canceled:
			outcome = "cancelled"
		}
		data, _ := json.Marshal(map[string]any{
			"outcome": outcome, "tunnelStatus": nullable(status), "firstSocketCode": first,
			"retries": retries, "elapsedMs": time.Since(start).Milliseconds(),
		})
		log.Printf("Gluetun browser status read: %s", data)
	}()
	delays := [...]int{100, 300, 900}
	for {
		var err error
		status, err = t.command(ctx, "")
		if err == nil {
			return status == "stopped", nil
		}
		code := socketCode(err)
		if code == "" || ctx.Err() != nil || retries == len(delays) {
			return false, err
		}
		if first == "" {
			first = code
			log.Printf("Retrying Gluetun browser status read (%s)", first)
		}
		if err := pause(ctx, ms(delays[retries])); err != nil {
			return false, err
		}
		retries++
	}
}

type transport struct {
	cfg    config.Config
	inHTTP bool
	root   string
}

func (t transport) httpAddress(ctx context.Context) (string, error) {
	if t.inHTTP {
		return "127.0.0.1", nil
	}
	// Only the fixed Compose name uses Docker DNS. Destination DNS belongs to Gluetun.
	ctx, cancel := context.WithTimeout(ctx, ms(t.cfg.HTTPStatus.DNSTimeoutMs))
	defer cancel()
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.11:53")
	}}
	return privateAddress(resolver.LookupNetIP(ctx, "ip4", "http-vpn."))
}

func privateAddress(ips []netip.Addr, err error) (string, error) {
	if err != nil || len(ips) == 0 || !ips[0].Is4() || !ips[0].IsPrivate() {
		return "", errors.New("HTTP VPN service address unavailable")
	}
	return ips[0].String(), nil
}

func (t transport) request(ctx context.Context, role, service string) (*http.Response, error) {
	var proxy *url.URL
	if role == "http" {
		addr, err := t.httpAddress(ctx)
		if err != nil {
			return nil, err
		}
		proxy = &url.URL{Scheme: "http", Host: addr + ":8888"}
	} else if role != "browser" || t.inHTTP {
		return nil, errors.New("incorrect VPN role or namespace")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", services[service], nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "chromler-vpn-metadata/1")
	return client(proxy).Do(req)
}

type evidenceFile struct {
	text, version string
	modified      int64
}

func evidence(path string) (evidenceFile, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return evidenceFile{version: "absent"}, nil
	}
	if err != nil {
		return evidenceFile{}, err
	}
	defer f.Close()
	return readEvidence(f)
}

func readEvidence(f fs.File) (evidenceFile, error) {
	stamp := func() (evidenceFile, error) {
		info, err := f.Stat()
		if err != nil {
			return evidenceFile{}, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return evidenceFile{}, errors.New("missing VPN evidence file identity")
		}
		return evidenceFile{version: fmt.Sprint(st.Dev, st.Ino, st.Size, st.Mtim, st.Ctim), modified: info.ModTime().UnixNano()}, nil
	}
	before, err := stamp()
	if err != nil {
		return evidenceFile{}, err
	}
	data, err := readBounded(f, 16384)
	if err != nil {
		return evidenceFile{}, err
	}
	after, err := stamp()
	if err != nil || after != before {
		return evidenceFile{}, errors.New("VPN evidence changed while reading")
	}
	after.version += fmt.Sprintf(":%x", sha256.Sum256(data))
	after.text = strings.TrimSpace(string(data))
	return after, nil
}

type observation struct {
	Healthy             bool
	HealthySince        int64
	Version, ProviderIP string
	Countries           []string
	Metadata            json.RawMessage
}

func (t transport) observe(ctx context.Context, role string) (observation, error) {
	var out observation
	stampPath := t.root + "/http-vpn-health/healthy-since"
	dir := t.root + "/vpn-status"
	if role == "http" {
		dir = t.root + "/http-vpn-status"
	}
	paths := []string{dir + "/applied.json", dir + "/ip"}
	if role == "http" && t.inHTTP {
		paths = append(paths, stampPath)
	}
	files := make([]evidenceFile, len(paths))
	for i, path := range paths {
		var err error
		files[i], err = evidence(path)
		if err != nil {
			return out, err
		}
	}
	a, err := parseApplied([]byte(files[0].text))
	if err != nil {
		return out, err
	}
	timeout := t.cfg.Chromler.ExitVerification.HealthTimeoutMs
	address := "127.0.0.1"
	if role == "http" {
		address, err = t.httpAddress(ctx)
		if err != nil {
			return out, err
		}
		timeout = t.cfg.HTTPStatus.ReadTimeoutMs
	} else if a.Provider != t.cfg.VPNs.Browser.Provider {
		return out, errors.New("applied browser provider differs from configuration")
	}
	var stopped bool
	if role == "browser" && t.cfg.Chromler.VPNRotation.Enabled {
		stopped, err = browserTunnel(t.cfg, t.root).stopped(ctx)
		if err != nil {
			return out, err
		}
	}
	_, err = localRead(ctx, address+":9999/", timeout)
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	out.Healthy = err == nil && !stopped
	if err != nil && role == "http" {
		if err := remove(stampPath); err != nil {
			return out, err
		}
	}
	if out.Healthy {
		if role == "browser" {
			timeout = t.cfg.Chromler.ExitVerification.MetadataTimeoutMs
		}
		out.Metadata, err = localRead(ctx, address+":8000/v1/publicip/ip", timeout)
		if err != nil || !json.Valid(out.Metadata) {
			return out, errors.New("VPN local metadata unavailable")
		}
	}
	out.Version = address
	for i, path := range paths {
		after, err := evidence(path)
		if err != nil || ((i < 2 || out.Healthy) && after.version != files[i].version) {
			return out, errors.New("VPN changed during observation")
		}
		out.Version += ":" + after.version
		if i == 2 && after.modified >= max(files[0].modified, files[1].modified) {
			// Gluetun writes canonical positive whole seconds only.
			if n, err := strconv.ParseUint(after.text, 10, 40); err == nil && n != 0 && len(after.text) <= 12 && after.text[0] != '0' {
				out.HealthySince = int64(n+1) * 1000
			}
		}
	}
	out.ProviderIP = files[1].text
	out.Countries = a.Countries
	return out, nil
}

func ipv4(s string) bool { ip, err := netip.ParseAddr(s); return err == nil && ip.Is4() }
