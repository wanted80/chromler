package worker

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

// A response or redirect can add a wait while the HTTP handler is taking
// the deadline snapshot. Protect these additions with the attempt details.
func (j *job) waitFor(origins ...string) {
	j.progress.Lock()
	defer j.progress.Unlock()
	for _, origin := range origins {
		if !slices.Contains(j.origins, origin) {
			j.origins = append(j.origins, origin)
		}
	}
}

func (w *worker) try(shutdown context.Context, j *job) (outcome, bool, string, string) {
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	stop := context.AfterFunc(shutdown, cancel)
	defer stop()
	start := time.Now()
	origin := j.origins[0]
	visited := []string{origin}
	req := j.request
	var mu sync.Mutex
	phase := "vpn-check"
	j.progress.Lock()
	j.started = start
	j.current = &attempt{Phase: phase}
	j.statusText = ""
	j.progress.Unlock()
	w.diag.begin(origin)
	progress := func(p string) {
		mu.Lock()
		phase = p
		mu.Unlock()
		j.progress.Lock()
		if j.current != nil {
			j.current.Phase = p
		}
		j.progress.Unlock()
		w.diag.phase(p)
	}
	observe := func(event string, status int, raw string) {
		if event == "main" {
			j.progress.Lock()
			if j.current != nil {
				j.current.Status = status
			}
			j.progress.Unlock()
		}
		w.diag.observe(event, status, raw)
	}
	progress(phase)
	var persisted error
	save := func(err error) error {
		if err != nil {
			mu.Lock()
			persisted = stateError()
			mu.Unlock()
			return stateError()
		}
		return nil
	}
	var r outcome
	var ip string
	run := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		exit, err := w.check(ctx, false)
		if err != nil {
			return err
		}
		if w.recovery.Rejected(origin, exit.IP) {
			return problem("VPN_EXIT_REJECTED", "This origin has rejected the current browser exit", 503)
		}
		j.attempts++
		progress("browser-readiness")
		if err := w.ensure(ctx, exit); err != nil {
			e := failure(err)
			e.Original = startupError(err)
			e.Retryable = true
			return e
		}
		ip = exit.IP
		timeout, done := context.WithTimeout(ctx, ms(req.TimeoutMs+w.cfg.ProcessingAllowanceMs))
		defer done()
		end, _ := timeout.Deadline()
		req.TimeoutMs = max(1, min(req.TimeoutMs, int(time.Until(end).Milliseconds())))
		progress("browser-crawl")
		w.jobs++
		hooks := model.Hooks{
			Phase: progress, Observe: observe, ReadyExpression: j.expression, Diagnostic: j.expression != "",
			MainResponse: func(status int, reason, ray string) {
				j.progress.Lock()
				defer j.progress.Unlock()
				if j.current != nil {
					j.current.Status = status
					j.current.Ray = ray
					j.statusText = reason
				}
			},
			Navigation: func(raw string) error {
				if err := timeout.Err(); err != nil {
					return err
				}
				o, err := guard(raw, req.AllowedOrigins)
				if err != nil {
					return err
				}
				if e := w.originFailure(o); e != nil {
					return e
				}
				if w.recovery.Rejected(o, ip) {
					return problem("VPN_EXIT_REJECTED", "This origin has rejected the current browser exit", 503)
				}
				mu.Lock()
				defer mu.Unlock()
				if d := w.policy.Wait(o); d > 0 {
					j.waitFor(o)
					return &model.Error{Code: "SITE_COOLDOWN", Message: "A permitted origin is cooling down", Status: 429, RetryAfterMs: &d}
				}
				if !slices.Contains(visited, o) {
					visited = append(visited, o)
				}
				return nil
			},
			Resource: func(raw string) bool {
				o := resourceOrigin(raw)
				return timeout.Err() == nil && o != "" && w.originFailure(o) == nil && !w.recovery.Rejected(o, ip) && !w.policy.Cooling(o)
			},
			OnError: func(raw string, e *model.Error) error {
				o := resourceOrigin(raw)
				if o == "" {
					return problem("TARGET_NOT_ALLOWED", "Invalid resource origin", 400)
				}
				return save(w.policy.Record(o, e))
			},
			RetryAfter: func(source, dest string, d int64, main bool) error {
				o := resourceOrigin(source)
				if o == "" {
					return problem("TARGET_NOT_ALLOWED", "Invalid response origin", 400)
				}
				origins := []string{o}
				if next := resourceOrigin(dest); next != "" && (!main || slices.Contains(req.AllowedOrigins, next)) {
					origins = append(origins, next)
				}
				if main {
					origins = append(origins, origin)
					j.waitFor(origins...)
				}
				reason := "server-cooldown"
				if dest != "" {
					reason = "redirect-retry-after"
				}
				if err := save(w.policy.Cooldown(origins, d, reason)); err != nil {
					return err
				}
				if dest != "" && main {
					if _, err := guard(dest, req.AllowedOrigins); err != nil {
						return err
					}
					if d >= min(int64(req.TimeoutMs), time.Until(end).Milliseconds()) {
						return &model.Error{Code: "SITE_COOLDOWN", Message: "Redirect requires a longer wait", Status: 429, RetryAfterMs: &d}
					}
				}
				return nil
			},
		}
		r.runtime = w.browser.Runtime()
		r.profile = w.browser.Profile()
		w.diag.setBrowser(r.runtime, r.profile)
		r.Result, err = w.browser.Crawl(timeout, req, hooks)
		if err != nil {
			return err
		}
		progress("result-processing")
		if len(r.Content) > 5<<20 {
			return problem("CONTENT_TOO_LARGE", "Response content exceeds 5 MiB", 422)
		}
		return ctx.Err()
	}
	err := run()
	mu.Lock()
	defer mu.Unlock()
	if persisted != nil {
		err = persisted
	}
	var e *model.Error
	if err != nil {
		e = failure(err)

		if e.Phase == "" {
			e.Phase = phase
		}
		if errors.Is(err, context.DeadlineExceeded) {
			e.Retryable = true
		}
		if o := resourceOrigin(e.URL); slices.Contains(req.AllowedOrigins, o) && !slices.Contains(visited, o) {
			visited = append(visited, o)
		}
	}
	for _, o := range visited {
		var observed *model.Error
		if e != nil && (e.UpstreamStatus != 0 || e.Code == "SITE_CHALLENGE") {
			observed = e
		}
		if w.policy.Record(o, observed) != nil {
			e = stateError()
		}
	}
	if e == nil && w.recovery.RecordSuccess(visited) != nil {
		e = stateError()
	}
	// Persist a complete denial independently of the caller's lifetime. The
	// client may have disconnected while Chromium was closing the page.
	rotation := w.cfg.VPNRotation
	var blockedOrigin string
	if e != nil && (e.Code == "UPSTREAM_HTTP_ERROR" || e.Code == "SITE_BLOCKED") && slices.Contains(req.ExtraBlockStatuses, e.UpstreamStatus) {
		e.Code = "SITE_BLOCKED"
		if o := resourceOrigin(e.URL); !e.Incomplete && ip != "" && rotation.Enabled && slices.Contains(req.AllowedOrigins, o) {
			var wait int64
			if e.RetryAfterMs != nil {
				wait = *e.RetryAfterMs
			}
			if err := w.recordDenial(j, visited, o, wait); err != nil {
				e = failure(err)
			} else {
				blockedOrigin = o
			}
		}
	}
	j.progress.Lock()
	current := j.current
	j.current = nil
	if e == nil {
		j.progress.Unlock()
		w.diag.finish("OK", attempt{Status: r.Status})
		return r, false, "", ""
	}
	if j.ctx.Err() != nil && e.Code != "STATE_UNAVAILABLE" {
		deadline := w.requestError(j.ctx, j.origins)
		deadline.Phase = current.Phase
		deadline.UpstreamStatus = current.Status
		deadline.UpstreamStatusText = j.statusText
		deadline.CFRay = current.Ray
		deadline.Original = e.Original
		j.interrupted = deadline
		e = deadline
	}
	e.RetryAfterMs = w.policy.Delay(e)
	// A guard can reject a redirect before the next response. Fill in the
	// observed document for diagnostics only, after policy and recovery.
	if e.UpstreamStatus == 0 && current.Status != 0 {
		e.UpstreamStatus = current.Status
		e.UpstreamStatusText = j.statusText
		e.CFRay = current.Ray
	}
	detail := attempt{e.Phase, time.Since(start).Milliseconds(), e.UpstreamStatus, e.RetryAfterMs, e.CFRay}
	w.diag.finish(e.Code, detail)
	j.history = append(j.history, detail)
	if len(j.history) > 16 {
		j.history = j.history[1:]
	}
	j.progress.Unlock()
	r.err = e
	mayRetry := j.attempts < w.cfg.MaxNavigationAttempts && ctx.Err() == nil && j.expression == ""
	delay := int64(0)
	if e.RetryAfterMs != nil {
		delay = *e.RetryAfterMs
	}
	if blockedOrigin != "" {
		return r, mayRetry, blockedOrigin, ip
	}
	if e.RecoveryEligible && rotation.Enabled && mayRetry {
		return r, true, "", w.sessionExit.IP
	}
	if e.Code == "SITE_COOLDOWN" {
		return r, mayRetry, "", ""
	}
	if mayRetry && e.Retryable && e.Code != "SITE_CHALLENGE" && e.Code != "SITE_BLOCKED" && e.Code != "SITE_RATE_LIMITED" && delay <= int64(w.cfg.Browser.MaxRetryDelayMs) {
		j.retry = time.Now().Add(ms(max(int(delay), w.cfg.Browser.RetryDelayMs)))
		deadline, _ := ctx.Deadline()
		if j.retry.Before(deadline) {
			return r, true, "", ""
		}
	}
	return r, false, "", ""
}

// Record the required wait before allowing any change of exit.
func (w *worker) recordDenial(j *job, visited []string, origin string, delay int64) error {
	if w.policy.Cooldown(visited, max(delay, int64(w.cfg.VPNRotation.CooldownMs)), "configured-recovery") != nil {
		return stateError()
	}
	j.waitFor(visited...)
	return w.recovery.RecordDenial(origin)
}

func resourceOrigin(raw string) string {
	return model.CanonicalOrigin(raw)
}
