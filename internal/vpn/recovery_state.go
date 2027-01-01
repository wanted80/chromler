package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type budget struct {
	Cycles  int   `json:"cycles"`
	RetryAt int64 `json:"retryAt"`
}

type recoveryState struct {
	Version           int                         `json:"version"`
	Phase             string                      `json:"phase"`
	Deadline          int64                       `json:"deadline"`
	RetryAt           int64                       `json:"retryAt"`
	Reselections      int                         `json:"reselections"`
	NeedsReselection  bool                        `json:"needsReselection"`
	PreviousIP        *string                     `json:"previousIp"`
	Origins           []string                    `json:"origins"`
	Rejected          map[string]map[string]int64 `json:"rejected"`
	LastError         *string                     `json:"lastError"`
	OriginBudgets     map[string]budget           `json:"originBudgets"`
	CountedOrigins    []string                    `json:"countedOrigins"`
	RecoverConnection bool                        `json:"recoverConnection"`
	TunnelPhase       string                      `json:"tunnelPhase"`
	StartNotBefore    int64                       `json:"startNotBefore"`
	SettleMs          int64                       `json:"settleMs"`
}

func validOrigin(raw string) bool {
	return raw != "" && model.CanonicalOrigin(raw) == raw
}

func validTime(v int64) bool { return v >= 0 && v <= model.MaxSafeInteger }

func (s *recoveryState) decode(data []byte) bool {
	// Require even zero-valued fields. A missing counter or deadline cannot reset a budget.
	var values map[string]json.RawMessage
	if json.Unmarshal(data, &values) != nil {
		return false
	}
	for _, name := range []string{"version", "phase", "deadline", "retryAt", "reselections", "needsReselection", "previousIp", "origins", "rejected", "lastError", "originBudgets", "countedOrigins", "recoverConnection", "tunnelPhase", "startNotBefore", "settleMs"} {
		if raw, ok := values[name]; !ok || (string(raw) == "null" && name != "lastError" && name != "previousIp") {
			return false
		}
	}
	// Validate the nested counters before populating the live maps. In Go,
	// decoding a null number into an integer otherwise silently leaves zero.
	var origins map[string]struct {
		Cycles  *int
		RetryAt *int64
	}
	if json.Unmarshal(values["originBudgets"], &origins) != nil {
		return false
	}
	for origin, b := range origins {
		if !validOrigin(origin) || b.Cycles == nil || b.RetryAt == nil || !validTime(int64(*b.Cycles)) || !validTime(*b.RetryAt) {
			return false
		}
	}
	var rejected map[string]map[string]*int64
	if json.Unmarshal(values["rejected"], &rejected) != nil {
		return false
	}
	for origin, addresses := range rejected {
		if !validOrigin(origin) || addresses == nil {
			return false
		}
		for ip, until := range addresses {
			if !ipv4(ip) || until == nil || !validTime(*until) {
				return false
			}
		}
	}
	if json.Unmarshal(data, s) != nil || s.Version != 2 || !slices.Contains([]string{"idle", "recovering", "backoff"}, s.Phase) ||
		!validTime(s.Deadline) || !validTime(s.RetryAt) || !validTime(int64(s.Reselections)) ||
		(s.PreviousIP != nil && !ipv4(*s.PreviousIP)) {
		return false
	}
	for _, o := range s.Origins {
		if !validOrigin(o) {
			return false
		}
	}
	for _, o := range s.CountedOrigins {
		if !slices.Contains(s.Origins, o) {
			return false
		}
	}
	if !validTime(s.StartNotBefore) || !validTime(s.SettleMs) {
		return false
	}
	if s.TunnelPhase == "active" {
		return s.StartNotBefore == 0
	}
	if s.Phase == "idle" || s.SettleMs == 0 || s.NeedsReselection {
		return false
	}
	return s.TunnelPhase == "stopping" || ((s.TunnelPhase == "settling" || s.TunnelPhase == "starting") && s.StartNotBefore > 0)
}

type Hooks struct {
	CloseBrowser func() error
	Verify       func(context.Context) (model.Exit, error)
	Launch       func(context.Context, model.Exit) error
	Mirror       func(map[string]int64) error
	Deadline     func(string) int64
}

type control interface {
	stopped(context.Context) (bool, error)
	set(context.Context, string) error
}

type Recovery struct {
	mu      sync.Mutex
	state   recoveryState
	path    string
	cfg     config.Rotation
	hooks   Hooks
	control control
	healthy func(context.Context) bool
	failed  bool
	pending chan struct{}
}

func NewRecovery(cfg config.Config, h Hooks) (*Recovery, error) {
	r := &Recovery{
		cfg: cfg.Chromler.VPNRotation, hooks: h, control: browserTunnel(cfg, "/run"),
		state: recoveryState{Version: 2, Phase: "idle", NeedsReselection: true, Origins: []string{}, Rejected: map[string]map[string]int64{}, OriginBudgets: map[string]budget{}, CountedOrigins: []string{}, TunnelPhase: "active"},
		healthy: func(ctx context.Context) bool {
			_, err := localRead(ctx, "127.0.0.1:9999/", cfg.Chromler.ExitVerification.HealthTimeoutMs)
			return err == nil
		},
	}
	if cfg.Chromler.StatePath == "" {
		return r, nil
	}
	r.path = cfg.Chromler.StatePath + ".recovery"
	b, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil || !r.state.decode(b) {
		return nil, errors.New("invalid recovery state; refusing to discard persisted deadlines")
	}
	if err := r.mirror(); err != nil {
		return nil, err
	}
	if r.state.Phase == "recovering" && r.state.Deadline <= now() {
		if err := r.backoff("RECOVERY_INTERRUPTED"); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Recovery) Snapshot(limit int) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.state
	origins := map[string]budget{}
	for o, b := range s.OriginBudgets {
		if len(origins) >= limit {
			break
		}
		origins[o] = b
	}
	var last any
	if s.LastError != nil {
		last = *s.LastError
	}
	return map[string]any{"enabled": r.cfg.Enabled, "phase": s.Phase, "deadline": nullable(s.Deadline), "retryAt": nullable(s.RetryAt), "reselections": s.Reselections, "lastError": last, "running": r.pending != nil, "stateFailed": r.failed, "tunnelPhase": s.TunnelPhase, "startNotBefore": nullable(s.StartNotBefore), "origins": origins}
}

func (r *Recovery) Blocked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return (r.cfg.Enabled && (r.state.Phase != "idle" || r.state.RecoverConnection || len(r.state.Origins) != 0)) || r.pending != nil || r.failed
}

func (r *Recovery) Rejected(origin, ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state.Rejected[origin][ip] > now()
}

func (r *Recovery) OriginFailure(origin string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.originFailure(origin)
}

func (r *Recovery) originFailure(origin string) error {
	at := r.state.OriginBudgets[origin].RetryAt
	if r.hooks.Deadline != nil {
		at = max(at, r.hooks.Deadline(origin))
	}
	if wait := at - now(); wait > 0 {
		return &model.Error{Code: "SITE_VPN_RECOVERY_EXHAUSTED", Status: 503, Message: "Recovery did not restore access to this origin; stop its batch until the supplied delay expires", RetryAfterMs: &wait}
	}
	return nil
}

func (r *Recovery) RecordSuccess(origins []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, o := range origins {
		if _, ok := r.state.OriginBudgets[o]; ok && r.originFailure(o) == nil {
			delete(r.state.OriginBudgets, o)
			changed = true
		}
	}
	if changed {
		return r.save()
	}
	return nil
}

func (r *Recovery) RecordDenial(origin string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordDenial(origin)
}

func (r *Recovery) recordDenial(origin string) error {
	if err := r.originFailure(origin); err != nil {
		return err
	}
	b := r.state.OriginBudgets[origin]
	if b.RetryAt > 0 && b.RetryAt <= now() {
		delete(r.state.OriginBudgets, origin)
		return r.save()
	}
	if b.Cycles >= r.cfg.MaxOriginRecoveryCycles && !slices.Contains(r.state.CountedOrigins, origin) {
		r.suspend(origin)
		if err := r.save(); err != nil {
			return err
		}
		return r.originFailure(origin)
	}
	return nil
}

func (r *Recovery) suspend(origin string) {
	s := &r.state
	b := s.OriginBudgets[origin]
	b.RetryAt = max(b.RetryAt, now()+int64(r.cfg.OriginFailureCooldownMs))
	s.OriginBudgets[origin] = b
	remove := func(o string) bool { return o == origin }
	s.Origins = slices.DeleteFunc(s.Origins, remove)
	s.CountedOrigins = slices.DeleteFunc(s.CountedOrigins, remove)
}

func (r *Recovery) count(origin string) {
	if slices.Contains(r.state.CountedOrigins, origin) {
		return
	}
	b := r.state.OriginBudgets[origin]
	b.Cycles++
	r.state.OriginBudgets[origin] = b
	r.state.CountedOrigins = append(r.state.CountedOrigins, origin)
}

func (r *Recovery) mirror() error {
	if r.hooks.Mirror == nil {
		return nil
	}
	deadlines := map[string]int64{}
	for o, b := range r.state.OriginBudgets {
		if b.RetryAt > now() {
			deadlines[o] = b.RetryAt
		}
	}
	if len(deadlines) == 0 {
		return nil
	}
	return r.hooks.Mirror(deadlines)
}

func stateFailure() *model.Error {
	return &model.Error{Code: "STATE_UNAVAILABLE", Status: 503, Message: "Recovery state could not be persisted"}
}

func (r *Recovery) save() error {
	if r.failed || r.mirror() != nil || (r.path != "" && model.WriteAtomic(r.path, r.state) != nil) {
		r.failed = true
		return stateFailure()
	}
	return nil
}

func (r *Recovery) backoff(code string) error {
	s := &r.state
	for _, o := range slices.Clone(s.Origins) {
		if s.OriginBudgets[o].Cycles >= r.cfg.MaxOriginRecoveryCycles {
			r.suspend(o)
		}
	}
	if len(s.Origins) == 0 && !s.RecoverConnection && s.TunnelPhase == "active" {
		return r.finish("SITE_VPN_RECOVERY_EXHAUSTED")
	}
	s.Phase = "backoff"
	s.RetryAt = max(s.RetryAt, now()+int64(r.cfg.BackoffMs))
	s.LastError = &code
	return r.save()
}

func (r *Recovery) finish(code string) error {
	s := &r.state
	s.Phase = "idle"
	s.Deadline, s.RetryAt = 0, 0
	s.Origins, s.CountedOrigins = []string{}, []string{}
	s.RecoverConnection = false
	s.PreviousIP = nil
	s.NeedsReselection = true
	s.LastError = nil
	if code != "" {
		s.LastError = &code
	}
	return r.save()
}
