package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

var errUnused = errors.New("no longer needed")

func (v *verification) needed() bool {
	for _, ctx := range v.waiters {
		if ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (m *Metadata) reserveService(v *verification, service, origin string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !v.needed() {
		return errUnused
	}
	if m.failed {
		return errors.New("metadata state unavailable")
	}
	t := m.cfg.Chromler.VPNMetadata
	previous := m.data.Services[service]
	spacing := previous - now()
	if cooldown := m.policy.Wait(origin); cooldown > 0 || (service == "ifconfig" && spacing > 0) {
		wait := max(cooldown, spacing)
		return &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "metadata service cooling down", RetryAfterMs: &wait}
	}
	if spacing > 0 {
		m.mu.Unlock()
		err := pause(m.shutdown, ms(int(min(spacing, 2147483647))))
		m.mu.Lock()
		if err != nil {
			return err
		}
		if previous > now() {
			return errors.New("metadata service cooling down")
		}
		if !v.needed() {
			return errUnused
		}
	}
	interval := t.IpifyIntervalMs
	if service == "ifconfig" {
		interval = t.IfconfigIntervalMs
	}
	m.data.Services[service] = now() + int64(interval)
	if err := m.save(); err != nil {
		return err
	}
	if !v.needed() {
		m.data.Services[service] = previous
		if err := m.save(); err != nil {
			return err
		}
		return errUnused
	}
	return nil
}

// The two roles share a single provider gate. Once sent, the check belongs to
// this coordinator so a disconnected caller cannot erase a server cooldown.
func (m *Metadata) lookup(role, service string, v *verification) (string, error) {
	gate := m.gates[service]
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-m.shutdown.Done():
		return "", m.shutdown.Err()
	}
	u, _ := url.Parse(services[service])
	origin := u.Scheme + "://" + u.Host
	if err := m.reserveService(v, service, origin); err != nil {
		return "", err
	}
	c := m.cfg.Chromler
	timeout := c.VPNMetadata.RequestTimeoutMs
	if role == "browser" && service == "ipify" {
		timeout = min(timeout, c.ExitVerification.LookupTimeoutMs)
	}
	ctx, cancel := context.WithTimeout(m.shutdown, ms(timeout))
	defer cancel()
	response, err := m.request(ctx, role, service)
	if err != nil {
		return "", errors.New("metadata service unavailable")
	}
	defer response.Body.Close()
	denied := response.StatusCode == 403 || response.StatusCode == 429 || response.Header.Get("cf-mitigated") == "challenge"
	var wait int64
	if retry := model.RetryAfter(response.Header.Get("Retry-After")); retry != nil {
		wait = *retry
	}
	if denied {
		wait = max(wait, int64(c.ExitVerification.DeniedCooldownMs))
	}
	if wait > 0 {
		if err := m.policy.Cooldown([]string{origin}, wait, "metadata-cooldown"); err != nil {
			m.mu.Lock()
			m.failed = true
			m.mu.Unlock()
			return "", errors.New("metadata state unavailable")
		}
	}
	if denied || response.StatusCode < 200 || response.StatusCode >= 300 {
		if wait > 0 {
			return "", &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "metadata service cooling down", RetryAfterMs: &wait}
		}
		return "", errors.New("metadata service refused the request")
	}
	body, err := readBounded(response.Body, 16384)
	if err != nil {
		return "", errors.New("invalid or oversized metadata response")
	}
	return strings.TrimSpace(string(body)), nil
}

func (m *Metadata) confirm(role string, e evidenceState, v *verification) (model.Exit, error) {
	ip, err := m.lookup(role, "ipify", v)
	if err != nil {
		return model.Exit{}, err
	}
	s := m.states[role]
	m.mu.Lock()
	if s.exit.IP != ip {
		s.clear()
	}
	contradicted := e.IP != "" && e.IP != ip
	if contradicted {
		s.contradiction = e.fingerprint
	}
	useCached := s.fingerprint == e.fingerprint && m.usable(s)
	checked := s.exit
	m.mu.Unlock()
	if contradicted {
		return model.Exit{}, errors.New("independent IP conflicts with Gluetun")
	}
	if !m.allowedIP(role, ip) {
		return model.Exit{}, errors.New("invalid or disallowed IPv4 exit")
	}
	if e.complete {
		return e.Exit, nil
	}
	if useCached {
		return checked, nil
	}
	data, err := m.lookup(role, "ifconfig", v)
	if err != nil {
		return model.Exit{}, err
	}
	var raw struct {
		IP, Country string
		Code        string `json:"country_iso"`
	}
	if json.Unmarshal([]byte(data), &raw) != nil || raw.IP != ip {
		return model.Exit{}, errors.New("independent metadata is malformed or has a different exit")
	}
	c, err := country(role, raw.Country, e.pool)
	if err != nil || !strings.EqualFold(c.Code, raw.Code) || (e.Country.Code != "" && e.Country.Code != c.Code) {
		return model.Exit{}, errors.New("independent country conflicts with tunnel evidence")
	}
	return model.Exit{IP: ip, Country: c}, nil
}

func (m *Metadata) verify(role string, e evidenceState, v *verification) {
	m.mu.Lock()
	retry := m.data.Roles[role]
	previous := retry.RetryAt
	t := m.cfg.Chromler.VPNMetadata
	backoff := int64(min(t.RetryMaxMs, t.RetryInitialMs<<min(20, retry.Failures)))
	retry.RetryAt = now() + backoff
	err := m.save()
	m.mu.Unlock()

	var result model.Exit
	if err == nil {
		result, err = m.confirm(role, e, v)
	}
	if err == nil {
		_, err = m.sample(m.shutdown, role)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.states[role]
	if err == nil && (s.generation != e.generation || s.fingerprint != e.fingerprint || m.shutdown.Err() != nil) {
		err = errors.New("tunnel changed during verification")
	}
	if err == nil {
		retry.Failures, retry.RetryAt = 0, 0
		s.contradiction = ""
		s.exit = result
		s.verifiedAt = now()
		s.source = "gluetun"
		if !e.complete {
			s.source = "recovered"
		}
		s.reason = ""
	} else if errors.Is(err, errUnused) {
		retry.RetryAt = previous
		v.err = errUnused
	} else {
		var pending *model.Error
		if errors.As(err, &pending) && pending.RetryAfterMs != nil {
			retry.RetryAt = max(previous, min(model.MaxSafeInteger, now()+*pending.RetryAfterMs))
		} else {
			retry.Failures = min(20, retry.Failures+1)
			retry.RetryAt = max(retry.RetryAt, now()+backoff)
		}
		s.reason = "verification failed: " + err.Error()
		v.err = m.unavailable(role)
	}
	if m.save() != nil {
		v.err = m.unavailable(role)
	}
	s.pending = nil
	m.log(role)
	close(v.done)
}

func (m *Metadata) Check(ctx context.Context, role string, fresh bool) (model.Exit, error) {
	s := m.states[role]
	if s == nil {
		return model.Exit{}, errors.New("unknown VPN role")
	}
	if err := m.shutdown.Err(); err != nil {
		return model.Exit{}, err
	}
	_, err := m.sample(ctx, role)
	if err != nil {
		return model.Exit{}, err
	}
	return m.checkSampled(ctx, role, fresh)
}

func (m *Metadata) checkSampled(ctx context.Context, role string, fresh bool) (model.Exit, error) {
	s := m.states[role]
	m.mu.Lock()
	if ctx.Err() != nil {
		m.mu.Unlock()
		return model.Exit{}, ctx.Err()
	}
	if m.failed || m.shutdown.Err() != nil || s.healthySince == 0 {
		e := m.unavailable(role)
		m.mu.Unlock()
		return model.Exit{}, e
	}
	pending := s.pending
	if pending == nil {
		t := m.cfg.Chromler.VPNMetadata
		cached := m.verified(s)
		if s.source == "recovered" {
			cached = cached && now()-s.verifiedAt < int64(t.RevalidateMs)
		}
		if !fresh && (cached || (s.source == "gluetun" && role == "http" && m.usable(s))) {
			result := s.exit
			m.mu.Unlock()
			return result, nil
		}
		if !s.complete && now() < s.healthySince+int64(t.RecoveryDelayMs) {
			s.reason = "metadata pending; waiting for sustained tunnel health"
			m.log(role)
			e := m.unavailable(role)
			m.mu.Unlock()
			return model.Exit{}, e
		}
		if now() < m.data.Roles[role].RetryAt {
			if !fresh && m.verified(s) {
				result := s.exit
				m.mu.Unlock()
				return result, nil
			}
			e := m.unavailable(role)
			m.mu.Unlock()
			return model.Exit{}, e
		}
		pending = &verification{done: make(chan struct{})}
		s.pending = pending
		e := s.evidenceState
		m.wg.Go(func() { m.verify(role, e, pending) })
	}
	pending.waiters = append(pending.waiters, ctx)
	m.mu.Unlock()
	select {
	case <-pending.done:
	case <-ctx.Done():
		return model.Exit{}, ctx.Err()
	case <-m.shutdown.Done():
		return model.Exit{}, m.shutdown.Err()
	}
	return m.checkedExit(ctx, role, fresh, pending)
}

// Recheck evidence after a shared lookup. An observation or the caller's
// deadline may invalidate the result before the waiter is scheduled.
func (m *Metadata) checkedExit(ctx context.Context, role string, fresh bool, pending *verification) (model.Exit, error) {
	if ctx.Err() != nil {
		return model.Exit{}, ctx.Err()
	}
	if errors.Is(pending.err, errUnused) {
		return m.Check(ctx, role, fresh)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.states[role]
	if pending.err != nil && (fresh || !m.verified(s)) {
		return model.Exit{}, pending.err
	}
	if !m.usable(s) || s.verifiedAt == 0 {
		return model.Exit{}, m.unavailable(role)
	}
	return s.exit, nil
}

// Do not label an exit as verified if the guard observed a tunnel change
// after the operator's verification finished.
func (m *Metadata) checkedSnapshot(role string, result model.Exit) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot := m.snapshot(role)
	if snapshot["exitIp"] != result.IP || snapshot["verifiedAt"] == nil || snapshot["failureReason"] != nil {
		return nil, m.unavailable(role)
	}
	snapshot["verified"] = true
	return snapshot, nil
}

func (m *Metadata) CheckWithWait(ctx context.Context, role string, waitMS int) (map[string]any, error) {
	if m.states[role] == nil {
		return nil, &model.Error{Code: "VPN_UNAVAILABLE", Status: 503, Message: "Unknown VPN role"}
	}
	deadline := now() + int64(waitMS)
	if waitMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(deadline))
		defer cancel()
	}
	for ctx.Err() == nil {
		result, err := m.Check(ctx, role, true)
		if err == nil {
			var snapshot map[string]any
			snapshot, err = m.checkedSnapshot(role, result)
			if err == nil {
				return snapshot, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
		delay := int64(m.cfg.Chromler.VPNMetadata.HealthIntervalMs)
		var e *model.Error
		if errors.As(err, &e) && e.RetryAfterMs != nil {
			delay = *e.RetryAfterMs
		}
		if now()+delay >= deadline {
			return nil, err
		}
		if err := pause(ctx, ms(int(delay))); err != nil {
			break
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.unavailable(role)
	e.Message = "VPN verification timed out"
	e.RecoveryEligible = false
	return nil, e
}
