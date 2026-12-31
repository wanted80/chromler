package vpn

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

// Request is called by the worker coordinator with its own lifetime. A crawl's
// cancellation never owns an in-progress tunnel transition.
func (r *Recovery) Request(ctx context.Context, origin, ip string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cfg.Enabled {
		return &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "Chromler VPN recovery is disabled"}
	}
	if r.failed {
		return stateFailure()
	}
	if origin != "" {
		if !validOrigin(origin) || !ipv4(ip) {
			return errors.New("invalid recovery origin or exit")
		}
		if err := r.recordDenial(origin); err != nil {
			return err
		}
	}
	s := &r.state
	n := now()
	for o, addresses := range s.Rejected {
		for addr, expiry := range addresses {
			if expiry <= n {
				delete(addresses, addr)
			}
		}
		if len(addresses) == 0 {
			delete(s.Rejected, o)
		}
	}
	if origin != "" {
		if !slices.Contains(s.Origins, origin) {
			s.Origins = append(s.Origins, origin)
		}
		if s.Phase == "recovering" && s.Reselections > 0 {
			r.count(origin)
		}
		if s.Rejected[origin] == nil {
			s.Rejected[origin] = map[string]int64{}
		}
		s.Rejected[origin][ip] = max(s.Rejected[origin][ip], n+int64(r.cfg.RejectedExitRetentionMs))
	} else {
		s.RecoverConnection = true
	}
	if s.Phase == "idle" {
		if ip != "" {
			s.PreviousIP = &ip
		}
		s.NeedsReselection = true
	}
	if err := r.save(); err != nil {
		return err
	}
	return r.resume(ctx)
}

func (r *Recovery) Resume(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resume(ctx)
}

func (r *Recovery) resume(ctx context.Context) error {
	if r.failed {
		return stateFailure()
	}
	if !r.cfg.Enabled || r.state.RetryAt > now() {
		return nil
	}
	if ch := r.pending; ch != nil {
		r.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		r.mu.Lock()
		if r.failed {
			return stateFailure()
		}
		return ctx.Err()
	}
	if r.state.Phase == "idle" && len(r.state.Origins) == 0 && !r.state.RecoverConnection {
		return nil
	}
	r.pending = make(chan struct{})
	defer func() { close(r.pending); r.pending = nil }()
	if err := r.run(ctx); err != nil {
		if r.failed {
			return err
		}
		if ctx.Err() != nil {
			return r.backoff("RECOVERY_INTERRUPTED")
		}
		return r.backoff("RECOVERY_FAILED")
	}
	return nil
}

// The state owner releases the mutex for all external calls and timers.
// This keeps status reads and joining requests independent of tunnel latency.
func (r *Recovery) outside(ctx context.Context, operation func() error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.mu.Unlock()
	err := operation()
	r.mu.Lock()
	if r.failed {
		return stateFailure()
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (r *Recovery) run(parent context.Context) error {
	s := &r.state
	if len(s.Origins) == 0 && !s.RecoverConnection && s.TunnelPhase == "active" {
		return r.finish("SITE_VPN_RECOVERY_EXHAUSTED")
	}
	var admittedAt int64
	if s.Phase != "recovering" {
		admittedAt = now()
		s.Phase = "recovering"
		s.Deadline = admittedAt + int64(r.cfg.CycleTimeoutMs)
		if !s.NeedsReselection {
			admittedAt = 0
		}
		s.Reselections = 0
		s.RetryAt = 0
		s.CountedOrigins = []string{}
		if err := r.save(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithDeadline(parent, time.UnixMilli(s.Deadline))
	defer cancel()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.NeedsReselection {
			// Charge the initial state write to the newly admitted attempt. Later
			// attempts must fit the entire remaining settlement and verification budget.
			if admittedAt == 0 {
				admittedAt = now()
			}
			required := int64(r.cfg.TunnelSettleMs + r.cfg.ReconnectTimeoutMs + 2*r.cfg.ControlTimeoutMs)
			if s.Reselections >= r.cfg.MaxReselections || s.Deadline-admittedAt < required || s.Deadline-now() <= int64(r.cfg.TunnelSettleMs) {
				return r.backoff("RECOVERY_EXHAUSTED")
			}
			admittedAt = 0
			for _, origin := range slices.Clone(s.Origins) {
				if slices.Contains(s.CountedOrigins, origin) {
					continue
				}
				if err := r.recordDenial(origin); err != nil {
					if r.failed {
						return err
					}
					if slices.Contains(s.Origins, origin) {
						r.suspend(origin)
					}
					continue
				}
				r.count(origin)
			}
			if len(s.Origins) == 0 && !s.RecoverConnection {
				return r.finish("SITE_VPN_RECOVERY_EXHAUSTED")
			}
			s.Reselections++
			s.NeedsReselection = false
			s.TunnelPhase = "stopping"
			s.SettleMs = int64(r.cfg.TunnelSettleMs)
			if err := r.save(); err != nil {
				return err
			}
		}
		if err := r.reconnect(ctx); err != nil {
			return err
		}
		var exit model.Exit
		var healthy bool
		err := r.outside(ctx, func() error {
			var err error
			healthy, exit, err = r.verify(ctx)
			return err
		})
		if err != nil {
			if parent.Err() != nil || r.failed {
				return err
			}
			if healthy {
				return r.backoff("EXIT_VERIFICATION_FAILED")
			}
			return err
		}
		if healthy && r.accept(exit.IP) {
			err = r.outside(ctx, func() error {
				if err := r.hooks.CloseBrowser(); err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				return r.hooks.Launch(ctx, exit)
			})
			if err != nil {
				return r.backoff("BROWSER_RESTART_FAILED")
			}
			if r.accept(exit.IP) {
				return r.finish("")
			}
		}
		s.NeedsReselection = true
		if err := r.save(); err != nil {
			return err
		}
		if s.Reselections >= r.cfg.MaxReselections {
			return r.backoff("RECOVERY_EXHAUSTED")
		}
		if err := r.outside(ctx, func() error { return pause(ctx, ms(r.cfg.ReselectionDelayMs)) }); err != nil {
			return err
		}
	}
}

func (r *Recovery) accept(ip string) bool {
	if !ipv4(ip) {
		return false
	}
	if len(r.state.Origins) > 0 && r.state.PreviousIP != nil && *r.state.PreviousIP == ip {
		return false
	}
	for _, o := range r.state.Origins {
		if r.state.Rejected[o][ip] > now() {
			return false
		}
	}
	return true
}

func (r *Recovery) verify(parent context.Context) (bool, model.Exit, error) {
	ctx, cancel := context.WithTimeout(parent, ms(r.cfg.ReconnectTimeoutMs))
	defer cancel()
	for !r.healthy(ctx) {
		if pause(ctx, ms(r.cfg.PollIntervalMs)) != nil {
			return false, model.Exit{}, parent.Err()
		}
	}
	for ctx.Err() == nil {
		exit, err := r.hooks.Verify(ctx)
		if err == nil {
			return true, exit, ctx.Err()
		}
		var pending *model.Error
		if !errors.As(err, &pending) || pending.Code != "VPN_UNAVAILABLE" || pending.RecoveryEligible {
			return true, model.Exit{}, err
		}
		if err := pause(ctx, ms(r.cfg.PollIntervalMs)); err != nil {
			return true, model.Exit{}, err
		}
	}
	return true, model.Exit{}, ctx.Err()
}

func (r *Recovery) reconnect(ctx context.Context) error {
	s := &r.state
	if s.TunnelPhase == "active" {
		return nil
	}
	stopped := func() (bool, error) {
		var value bool
		err := r.outside(ctx, func() error {
			var err error
			value, err = r.control.stopped(ctx)
			return err
		})
		return value, err
	}
	activate := func() error {
		s.TunnelPhase = "active"
		s.StartNotBefore = 0
		return r.save()
	}
	if s.TunnelPhase == "starting" {
		// A prior PUT may already have reached Gluetun before a worker crash.
		off, err := stopped()
		if err != nil {
			return err
		}
		if !off {
			return activate()
		}
		s.TunnelPhase = "stopping"
		if err := r.save(); err != nil {
			return err
		}
	}
	for {
		if s.TunnelPhase == "stopping" {
			if err := r.outside(ctx, func() error { return r.control.set(ctx, "stopped") }); err != nil {
				return err
			}
			off, err := stopped()
			if err != nil {
				return err
			}
			if !off {
				return errors.New("browser tunnel shutdown unconfirmed")
			}
			s.StartNotBefore = max(s.StartNotBefore, now()+s.SettleMs)
			s.TunnelPhase = "settling"
			if err := r.save(); err != nil {
				return err
			}
		}
		off, err := stopped()
		if err != nil {
			return err
		}
		if !off {
			// Restarting during settlement invalidates the quiet interval.
			if s.Reselections >= r.cfg.MaxReselections {
				return errors.New("browser tunnel restarted during settlement")
			}
			s.Reselections++
			s.TunnelPhase = "stopping"
			if err := r.save(); err != nil {
				return err
			}
			continue
		}
		remaining := s.StartNotBefore - now()
		if remaining <= 0 {
			break
		}
		delay := ms(int(min(int64(r.cfg.PollIntervalMs), remaining)))
		if err := r.outside(ctx, func() error { return pause(ctx, delay) }); err != nil {
			return err
		}
	}
	s.TunnelPhase = "starting"
	if err := r.save(); err != nil {
		return err
	}
	if err := r.outside(ctx, func() error { return r.control.set(ctx, "running") }); err != nil {
		return err
	}
	return activate()
}
