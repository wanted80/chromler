package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"
)

const exhausted = "origin-recovery-exhausted"

type Site struct {
	RetryAt int64  `json:"retryAt"`
	NextAt  int64  `json:"nextAt"`
	Reason  string `json:"reason"`
}

type Policy struct {
	mu                       sync.Mutex
	sites                    map[string]Site
	path                     string
	encoded                  bytes.Buffer
	spacing, rate, challenge int64
	failure                  error
}

func NewPolicy(path string, spacing, rate, challenge int) (*Policy, error) {
	p := &Policy{sites: map[string]Site{}, path: path, spacing: int64(spacing), rate: int64(rate), challenge: int64(challenge)}
	if path == "" {
		return p, nil
	}
	found := false
	now := time.Now().UnixMilli()
	bad := errors.New("invalid policy state, refusing to discard site cooldowns")
	for _, file := range []string{path, path + ".mirror"} {
		b, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = true
		var stored struct {
			Version int
			Sites   map[string]map[string]json.RawMessage
		}
		if json.Unmarshal(b, &stored) != nil || stored.Version != 2 || stored.Sites == nil {
			return nil, bad
		}
		for origin, entry := range stored.Sites {
			var site Site
			if origin == "" || CanonicalOrigin(origin) != origin || len(entry) != 3 {
				return nil, bad
			}
			for k, ptr := range map[string]any{"retryAt": &site.RetryAt, "nextAt": &site.NextAt, "reason": &site.Reason} {
				if bytes.Equal(entry[k], []byte("null")) || json.Unmarshal(entry[k], ptr) != nil {
					return nil, bad
				}
			}
			if site.RetryAt < 0 || site.RetryAt > MaxSafeInteger || site.NextAt < 0 || site.NextAt > MaxSafeInteger {
				return nil, bad
			}
			p.merge(origin, site, now)
		}
	}
	if found {
		if err := p.save(now); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *Policy) merge(origin string, next Site, now int64) {
	old := p.sites[origin]
	if old.Reason == exhausted && old.RetryAt > now || next.Reason == exhausted && next.RetryAt > now {
		old.Reason = exhausted
	} else if next.RetryAt >= old.RetryAt {
		old.Reason = next.Reason
	}
	old.NextAt = max(old.NextAt, next.NextAt)
	old.RetryAt = max(old.RetryAt, next.RetryAt)
	p.sites[origin] = old
}

func (p *Policy) Delay(e *Error) *int64 {
	if e == nil {
		return nil
	}
	d := int64(0)
	if e.RetryAfterMs != nil {
		d = *e.RetryAfterMs
	}
	if e.UpstreamStatus == 429 {
		d = max(d, p.rate)
	}
	if e.Code == "SITE_CHALLENGE" {
		d = max(d, p.challenge)
	}
	if d == 0 && e.RetryAfterMs == nil {
		return nil
	}
	return &d
}

func (p *Policy) Record(origin string, e *Error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().UnixMilli()
	site := Site{NextAt: now + p.spacing}
	if d := p.Delay(e); d != nil && *d > 0 {
		site.RetryAt = min(MaxSafeInteger, now+min(*d, MaxSafeInteger))
		site.Reason = "server-cooldown"
		if e.UpstreamStatus == 429 {
			site.Reason = "rate-limited"
		} else if e.Code == "SITE_CHALLENGE" {
			site.Reason = "challenge"
		}
	}
	p.merge(origin, site, now)
	return p.save(now)
}

func (p *Policy) Cooldown(origins []string, delayMs int64, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().UnixMilli()
	for _, origin := range origins {
		p.merge(origin, Site{RetryAt: min(MaxSafeInteger, now+min(delayMs, MaxSafeInteger)), Reason: reason}, now)
	}
	return p.save(now)
}

// Err reports a latched write failure, even after a site's wait expires.
func (p *Policy) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failure
}

func (p *Policy) Wait(origin string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sites[origin]
	return max(0, max(s.RetryAt, s.NextAt)-time.Now().UnixMilli())
}

func (p *Policy) Deadline(origin string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if site := p.sites[origin]; site.Reason == exhausted {
		return site.RetryAt
	}
	return 0
}

func (p *Policy) Mirror(stops map[string]int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().UnixMilli()
	for key, t := range stops {
		if t > now {
			p.merge(key, Site{RetryAt: t, Reason: exhausted}, now)
		}
	}
	return p.save(now)
}

func (p *Policy) Snapshot(limit int) (map[string]Site, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := map[string]Site{}
	count := 0
	now := time.Now().UnixMilli()
	for key, s := range p.sites {
		if s.RetryAt > now {
			count++
		}
		if len(result) < limit && max(s.RetryAt, s.NextAt) > now {
			result[key] = s
		}
	}
	return result, count
}

// All callers hold the lock. A failed write must prevent later jobs from resuming automatically.
func (p *Policy) save(now int64) error {
	if p.failure != nil {
		return p.failure
	}
	for key, s := range p.sites {
		if s.NextAt <= now && s.RetryAt <= now {
			delete(p.sites, key)
		}
	}
	if p.path == "" {
		return nil
	}
	// Encode once under the policy lock. Commit the mirror before replacing
	// the primary so a failed second write still preserves the new deadlines.
	p.encoded.Reset()
	p.failure = json.NewEncoder(&p.encoded).Encode(map[string]any{"version": 2, "sites": p.sites})
	for _, path := range []string{p.path + ".mirror", p.path} {
		if p.failure != nil {
			break
		}
		p.failure = writeAtomic(path, func(f *os.File) error {
			_, err := f.Write(p.encoded.Bytes())
			return err
		})
	}
	// Avoid holding a large buffer for the lifetime of the worker.
	if p.encoded.Cap() > 64<<10 {
		p.encoded = bytes.Buffer{}
	}
	return p.failure
}

func (p *Policy) Cooling(origin string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sites[origin].RetryAt > time.Now().UnixMilli()
}
