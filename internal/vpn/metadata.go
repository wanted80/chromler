package vpn

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type retry struct {
	Failures int   `json:"failures"`
	RetryAt  int64 `json:"retryAt"`
}

type metadataState struct {
	Version  int               `json:"version"`
	Roles    map[string]*retry `json:"roles"`
	Services map[string]int64  `json:"services"`
}

type evidenceState struct {
	model.Exit
	complete    bool
	pool        []string
	generation  uint64
	fingerprint string
}

type roleState struct {
	sampling *sample
	evidenceState
	exit                                      model.Exit
	observedAt, healthySince, verifiedAt      int64
	source, reason, contradiction, transition string
	tunnelFailed                              bool
	pending                                   *verification
}

type sample struct {
	done  chan struct{}
	state evidenceState
	err   error
}

type verification struct {
	done    chan struct{}
	waiters []context.Context
	err     error
}

// Metadata shares pacing, saved provider deadlines and lookups between callers.
// Positive evidence is deliberately kept in memory only.
type Metadata struct {
	mu       sync.Mutex
	states   map[string]*roleState
	gates    map[string]chan struct{}
	cfg      config.Config
	path     string
	data     metadataState
	policy   *model.Policy
	failed   bool
	shutdown context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	write    func(string, any) error
	observe  func(context.Context, string) (observation, error)
	request  func(context.Context, string, string) (*http.Response, error)
}

func NewMetadata(cfg config.Config, inHTTP bool) (*Metadata, error) {
	t := transport{cfg, inHTTP, "/run"}
	m := &Metadata{cfg: cfg, observe: t.observe, request: t.request, write: model.WriteAtomic,
		states: map[string]*roleState{"browser": {reason: "metadata pending"}, "http": {reason: "metadata pending"}},
		gates:  map[string]chan struct{}{"ipify": make(chan struct{}, 1), "ifconfig": make(chan struct{}, 1)},
		data:   metadataState{1, map[string]*retry{"browser": {}, "http": {}}, map[string]int64{"ipify": 0, "ifconfig": 0}}}
	base := cfg.Chromler.StatePath
	var policyPath string
	if base != "" {
		policyPath = base + ".vpn-lookup"
		m.path = base + ".vpn-metadata"
		if err := m.load(); err != nil {
			return nil, err
		}
	}
	var err error
	m.policy, err = model.NewPolicy(policyPath, 2000, 60000, 60000)
	if err != nil {
		return nil, err
	}
	m.shutdown, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

func (m *Metadata) load() error {
	b, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	invalid := errors.New("invalid VPN metadata deadlines; refusing to discard them")
	var data struct {
		Version int
		Roles   map[string]struct {
			Failures *int
			RetryAt  *int64
		}
		Services map[string]*int64
	}
	if err != nil || json.Unmarshal(b, &data) != nil || data.Version != 1 {
		return invalid
	}
	for role, r := range m.data.Roles {
		v := data.Roles[role]
		if v.Failures == nil || *v.Failures < 0 || *v.Failures > model.MaxSafeInteger || v.RetryAt == nil || *v.RetryAt < 0 {
			return invalid
		}
		// Older saves can exceed Number.MAX_SAFE_INTEGER by the current Unix time.
		r.Failures, r.RetryAt = *v.Failures, min(model.MaxSafeInteger, *v.RetryAt)
	}
	for service := range m.data.Services {
		n := data.Services[service]
		if n == nil || *n < 0 || *n > model.MaxSafeInteger {
			return invalid
		}
		m.data.Services[service] = *n
	}
	return nil
}

// Call under mu so that both transports commit one timeline.
func (m *Metadata) save() error {
	if m.path != "" && !m.failed && m.write(m.path, m.data) != nil {
		m.failed = true
	}
	if m.failed {
		return errors.New("metadata state unavailable")
	}
	return nil
}

func (m *Metadata) allowedIP(role, ip string) bool {
	v := m.cfg.Chromler.ExitVerification
	return ipv4(ip) && (role != "browser" || (!slices.Contains(v.ForbiddenIPs, ip) && (len(v.ExpectedIPs) == 0 || slices.Contains(v.ExpectedIPs, ip))))
}

func country(role, name string, pool []string) (model.Country, error) {
	resolve := config.HTTPCountry
	if role == "browser" {
		resolve = config.BrowserCountry
	}
	if c, ok := resolve(name); ok {
		for _, v := range pool {
			if other, ok := config.HTTPCountry(v); ok && other.Code == c.Code {
				return c, nil
			}
		}
	}
	return model.Country{}, errors.New("country outside applied pool or browser profiles")
}

func (m *Metadata) parse(role string, o observation) (evidenceState, error) {
	var data struct {
		PublicIP *string `json:"public_ip"`
		Country  *string `json:"country"`
	}
	var e evidenceState
	if json.Unmarshal(o.Metadata, &data) != nil || data.PublicIP == nil || data.Country == nil {
		return e, errors.New("malformed Gluetun metadata")
	}
	e.pool = o.Countries
	ip, provider := strings.TrimSpace(*data.PublicIP), strings.TrimSpace(o.ProviderIP)
	if (ip != "" && !m.allowedIP(role, ip)) || (provider != "" && !m.allowedIP(role, provider)) {
		return e, errors.New("invalid or disallowed IPv4 exit")
	}
	if ip != "" && provider != "" && ip != provider {
		return e, errors.New("conflicting Gluetun IP evidence")
	}
	e.IP = ip
	if e.IP == "" {
		e.IP = provider
	}
	if strings.TrimSpace(*data.Country) != "" {
		var err error
		e.Country, err = country(role, *data.Country, e.pool)
		if err != nil {
			return e, err
		}
	}
	e.complete = ip != "" && provider != "" && e.Country.Code != ""
	raw, _ := json.Marshal([]any{o.Version, o.ProviderIP, o.Countries, o.Metadata})
	e.fingerprint = fmt.Sprintf("%x", sha256.Sum256(raw))
	return e, nil
}

func (s *roleState) clear() {
	s.exit = model.Exit{}
	s.verifiedAt = 0
	s.source = ""
}

func (m *Metadata) sample(ctx context.Context, role string) (evidenceState, error) {
	if err := ctx.Err(); err != nil {
		return evidenceState{}, err
	}
	m.mu.Lock()
	if err := m.shutdown.Err(); err != nil {
		m.mu.Unlock()
		return evidenceState{}, err
	}
	s := m.states[role]
	flight := s.sampling
	if flight == nil {
		flight = &sample{done: make(chan struct{})}
		s.sampling = flight
		// Each caller owns its wait deadline. A short operator check must
		// not cancel a shared local observation or the worker's guard.
		m.wg.Go(func() {
			o, err := m.observe(m.shutdown, role)
			m.mu.Lock()
			defer m.mu.Unlock()
			flight.state, flight.err = m.publish(role, o, err)
			s.sampling = nil
			close(flight.done)
		})
	}
	m.mu.Unlock()
	select {
	case <-flight.done:
		return flight.state, flight.err
	case <-ctx.Done():
		return evidenceState{}, ctx.Err()
	case <-m.shutdown.Done():
		return evidenceState{}, m.shutdown.Err()
	}
}

func (m *Metadata) publish(role string, o observation, err error) (evidenceState, error) {
	s := m.states[role]
	defer m.log(role)
	s.tunnelFailed = err == nil && !o.Healthy
	var next evidenceState
	if err != nil || !o.Healthy {
		err = errors.New("tunnel or local evidence unavailable")
	} else {
		next, err = m.parse(role, o)
	}
	next.generation = s.generation
	if err != nil || next.fingerprint != s.fingerprint {
		next.generation++
		s.clear()
		s.healthySince = 0
		s.reason = "metadata pending"
	}
	s.evidenceState = next
	s.observedAt = now()
	if err != nil {
		s.reason = err.Error()
		return evidenceState{}, m.unavailable(role)
	}
	if s.healthySince == 0 {
		s.healthySince = s.observedAt
		if role == "http" && o.HealthySince > 0 && o.HealthySince < s.observedAt {
			s.healthySince = o.HealthySince
		}
	}
	if next.complete && s.contradiction != next.fingerprint && s.source != "gluetun" {
		s.source = "gluetun"
		s.exit = next.Exit
		s.reason = ""
	}
	return next, nil
}

func (m *Metadata) usable(s *roleState) bool {
	t := m.cfg.Chromler.VPNMetadata
	return !m.failed && m.shutdown.Err() == nil && s.exit.IP != "" && now()-s.observedAt <= int64(t.HealthIntervalMs)*2 &&
		(s.source != "recovered" || now()-s.verifiedAt < int64(t.MaxAgeMs))
}

func (m *Metadata) verified(s *roleState) bool {
	ttl := m.cfg.Chromler.ExitVerification.CacheMs
	if s.source == "recovered" {
		ttl = m.cfg.Chromler.VPNMetadata.MaxAgeMs
	}
	return m.usable(s) && s.verifiedAt != 0 && now()-s.verifiedAt < int64(ttl)
}

func (m *Metadata) retryAt(role string) int64 {
	s := m.states[role]
	at := m.data.Roles[role].RetryAt
	if s.healthySince != 0 && s.source != "gluetun" {
		at = max(at, s.healthySince+int64(m.cfg.Chromler.VPNMetadata.RecoveryDelayMs))
	}
	return at
}

func (m *Metadata) unavailable(role string) *model.Error {
	s := m.states[role]
	reason := s.reason
	if reason == "" {
		reason = "metadata pending"
	}
	if m.failed {
		reason = "metadata state unavailable"
	}
	label := "Browser"
	if role == "http" {
		label = "HTTP"
	}
	e := &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: label + " VPN " + reason, RecoveryEligible: s.tunnelFailed && !m.failed}
	if wait := m.retryAt(role) - now(); wait > 0 && !e.RecoveryEligible {
		e.RetryAfterMs = &wait
	}
	return e
}

func (m *Metadata) Status(role string) (model.Exit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.states[role]
	if s == nil {
		return model.Exit{}, errors.New("unknown VPN role")
	}
	if !m.usable(s) {
		return model.Exit{}, m.unavailable(role)
	}
	return s.exit, nil
}

func nullable[T comparable](v T) any {
	var empty T
	if v == empty {
		return nil
	}
	return v
}

func (m *Metadata) snapshot(role string) map[string]any {
	s := m.states[role]
	valid := m.usable(s)
	out := map[string]any{"healthy": valid, "verified": m.verified(s), "exitIp": nil, "country": nil, "countryCode": nil, "source": nil, "verifiedAt": nullable(s.verifiedAt), "failureReason": nil, "nextRetryAt": nil}
	if valid {
		out["exitIp"] = s.exit.IP
		out["country"] = s.exit.Country.Name
		out["countryCode"] = s.exit.Country.Code
		out["source"] = s.source
	}
	if s.reason != "" || !valid {
		reason := s.reason
		if reason == "" {
			reason = "metadata expired or pending"
		}
		if m.failed {
			reason = "metadata state unavailable"
		}
		out["failureReason"] = reason
		out["nextRetryAt"] = nullable(m.retryAt(role))
	}
	return out
}

func (m *Metadata) Snapshot(role string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states[role] == nil {
		return nil
	}
	return m.snapshot(role)
}

func (m *Metadata) log(role string) {
	s := m.states[role]
	snapshot := m.snapshot(role)
	transition := fmt.Sprint(snapshot["source"], snapshot["healthy"], s.verifiedAt != 0, snapshot["failureReason"], snapshot["nextRetryAt"])
	if transition != s.transition {
		s.transition = transition
		raw, _ := json.Marshal(snapshot)
		log.Printf("VPN metadata %s: %s", role, raw)
	}
}

func (m *Metadata) Start(ctx context.Context) {
	for _, role := range []string{"browser", "http"} {
		m.wg.Go(func() { m.poll(ctx, role) })
	}
}

// Keep sampling local tunnel health while one shared provider lookup is in
// flight. Its completion may move the next revalidation ahead of the next tick.
func (m *Metadata) poll(ctx context.Context, role string) {
	t := m.cfg.Chromler.VPNMetadata
	timer := time.NewTimer(0)
	defer timer.Stop()
	var healthAt time.Time
	var refreshing <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.shutdown.Done():
			return
		case <-refreshing:
			refreshing = nil
		case <-timer.C:
			e, err := m.sample(ctx, role)
			healthAt = time.Now().Add(ms(t.HealthIntervalMs))
			if err == nil && !e.complete && refreshing == nil {
				done := make(chan struct{})
				refreshing = done
				m.wg.Go(func() {
					defer close(done)
					_, _ = m.checkSampled(ctx, role, false)
				})
			}
		}
		wait := time.Until(healthAt)
		if refreshing == nil {
			m.mu.Lock()
			s := m.states[role]
			// A latched storage failure prevents verification from advancing
			// verifiedAt. Keep only the normal local health cadence in that case.
			if !m.failed && s.source == "recovered" {
				due := max(s.verifiedAt+int64(t.RevalidateMs), m.data.Roles[role].RetryAt)
				wait = min(wait, max(time.Millisecond, time.Until(time.UnixMilli(due))))
			}
			m.mu.Unlock()
		}
		timer.Reset(wait)
	}
}

func (m *Metadata) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}

var loopback = regexp.MustCompile(`(?i)^(localhost|127\.0\.0\.1|\[::1\])(:[0-9]{1,5})?$`)

func (m *Metadata) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		var e *model.Error
		site := r.Header.Get("Sec-Fetch-Site")
		if !loopback.MatchString(r.Host) || r.Header.Values("Origin") != nil || site == "cross-site" || site == "same-site" {
			e = &model.Error{Code: "LOCAL_CLIENT_REQUIRED", Status: 403, Message: "Use this service from a local server-side client"}
		} else if r.Method != "GET" || r.URL.RequestURI() != "/status" {
			e = &model.Error{Code: "NOT_FOUND", Status: 404, Message: "Unknown endpoint"}
		} else {
			result, err := m.Status("http")
			if err == nil {
				json.NewEncoder(w).Encode(map[string]any{"healthy": true, "exitIp": result.IP, "country": result.Country.Name, "countryCode": result.Country.Code})
				return
			}
			if !errors.As(err, &e) {
				e = &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "HTTP VPN status unavailable"}
			}
		}
		if e.RetryAfterMs != nil {
			w.Header().Set("Retry-After", strconv.FormatInt((*e.RetryAfterMs+999)/1000, 10))
		}
		w.WriteHeader(e.Status)
		json.NewEncoder(w).Encode(map[string]any{"error": e})
	})
}
