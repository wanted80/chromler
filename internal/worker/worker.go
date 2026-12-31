// Package worker coordinates one reusable browser, independent VPN checks and the crawl queue.
package worker

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type object = map[string]any
type session interface {
	Close() error
	Connected() bool
	Runtime() object
	Profile() object
	Crawl(context.Context, model.Request, model.Hooks) (model.Result, error)
}

type metadata interface {
	Check(context.Context, string, bool) (model.Exit, error)
	CheckWithWait(context.Context, string, int) (object, error)
	Snapshot(string) object
}

type recovery interface {
	Blocked() bool
	Rejected(string, string) bool
	OriginFailure(string) error
	RecordSuccess([]string) error
	RecordDenial(string) error
	Request(context.Context, string, string) error
	Resume(context.Context) error
	Snapshot(int) object
}

type worker struct {
	cfg        config.Chromler
	debug      config.Debug
	httpStatus config.HTTPStatus
	metadata   metadata
	policy     *model.Policy
	recovery   recovery
	launch     func(context.Context, config.Browser, model.Country) (session, error)
	updates    *updater
	// One owner at a time for browser operations, including activation and recovery.
	slot                            chan struct{}
	wake                            chan struct{}
	mu                              sync.Mutex
	commands                        sync.WaitGroup
	stopping                        bool
	queue                           []*job
	active, maintenance, broken     bool
	completed, failed, starts, jobs int
	last                            object
	exit, sessionExit               model.Exit
	lastCheck                       int64
	readiness                       string
	checking                        int
	vpnFailure                      *model.Error
	launching                       bool
	launchFailure                   *model.ErrorDetail
	browser                         session
	diag                            observations
}

type job struct {
	ctx                                context.Context
	request                            model.Request
	expression                         string
	accepted, queued, accounted, retry time.Time
	remaining, waiting                 time.Duration
	eligible                           bool
	attempts                           int
	progress                           sync.Mutex
	current                            *attempt
	interrupted                        *model.Error
	started                            time.Time
	history                            []attempt
	statusText                         string
	origins                            []string
	result                             chan outcome
}

type attempt struct {
	Phase   string `json:"phase"`
	Elapsed int64  `json:"elapsedMs"`
	Status  int    `json:"upstreamStatus,omitempty"`
	Retry   *int64 `json:"retryAfterMs,omitempty"`
	Ray     string `json:"cfRay,omitempty"`
}

type outcome struct {
	model.Result
	runtime, profile object
	err              *model.Error
	history          []attempt
	elapsed          int64
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }
func problem(code, message string, status int) *model.Error {
	return &model.Error{Code: code, Message: message, Status: status}
}
func failure(err error) *model.Error {
	var e *model.Error
	if errors.As(err, &e) {
		v := *e
		return &v
	}
	return problem("CRAWL_FAILED", "The crawl failed or timed out", 502)
}

func newWorker(cfg config.Config, p *model.Policy, m metadata) *worker {
	return &worker{cfg: cfg.Chromler, debug: cfg.Debug, httpStatus: cfg.HTTPStatus, metadata: m, policy: p, slot: make(chan struct{}, 1), wake: make(chan struct{}, 1), readiness: "STARTING"}
}

func (w *worker) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *worker) check(ctx context.Context, fresh bool) (model.Exit, error) {
	// Exit verification uses the accepted deadline, never the ordinary queue
	// budget. A check may begin and finish entirely between scheduler ticks.
	w.mu.Lock()
	w.checking++
	now := time.Now()
	for _, j := range w.queue {
		if j.eligible {
			j.remaining -= now.Sub(j.accounted)
			j.eligible = false
		}
	}
	w.mu.Unlock()
	e, err := w.metadata.Check(ctx, "browser", fresh)
	if err == nil {
		country, ok := config.BrowserCountry(e.Country.Code)
		if !ok || e.IP == "" {
			err = problem("VPN_UNAVAILABLE", "Browser exit verification failed", 503)
		} else {
			e.Country = country
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checking--
	if err != nil || w.exit != e {
		w.launchFailure = nil
	}
	if err != nil {
		w.exit = model.Exit{}
		w.lastCheck = 0
		var typed *model.Error
		if !errors.As(err, &typed) {
			err = problem("VPN_UNAVAILABLE", "VPN verification is unavailable", 503)
		}
		w.vpnFailure = failure(err)
		w.readiness = w.vpnFailure.Code
		return model.Exit{}, err
	}
	w.vpnFailure = nil
	w.exit = e
	w.lastCheck = time.Now().UnixMilli()
	w.readiness = ""
	return e, nil
}

func (w *worker) recycle() error {
	w.mu.Lock()
	s := w.browser
	w.browser = nil
	w.mu.Unlock()
	if s != nil {
		return s.Close()
	}
	return nil
}

func (w *worker) ensure(ctx context.Context, e model.Exit) error {
	if w.browser != nil && w.browser.Connected() && w.sessionExit == e && w.jobs < w.cfg.MaxJobsPerBrowser {
		return nil
	}
	if err := w.recycle(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg := w.cfg.Browser
	if w.updates != nil {
		cfg.ExecutablePath = w.updates.executable()
	}
	w.mu.Lock()
	w.launching = true
	w.mu.Unlock()
	s, err := w.launch(ctx, cfg, e.Country)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.launching = false
	if err != nil {
		w.readiness = "BROWSER_UNAVAILABLE"
		w.launchFailure = startupError(err)
		return err
	}
	w.launchFailure = nil
	w.browser = s
	w.sessionExit = e
	w.jobs = 0
	w.starts++
	w.readiness = ""
	return nil
}

func startupError(err error) *model.ErrorDetail {
	if errors.Is(err, context.DeadlineExceeded) {
		return &model.ErrorDetail{Name: "TimeoutError", Message: "Chromium startup timed out"}
	}
	return &model.ErrorDetail{Name: "Error", Message: sanitize(err.Error())}
}

func (w *worker) submit(parent context.Context, req model.Request, expression string) outcome {
	origin, err := guard(req.URL, req.AllowedOrigins)
	if err != nil {
		return outcome{err: failure(err)}
	}
	ctx, cancel := context.WithTimeout(parent, ms(w.cfg.CrawlDeadlineMs))
	defer cancel()
	now := time.Now()
	j := &job{ctx: ctx, request: req, expression: expression, accepted: now, queued: now, accounted: now, remaining: ms(w.cfg.QueueTimeoutMs), origins: []string{origin}, result: make(chan outcome, 1)}
	w.mu.Lock()
	if w.broken {
		w.mu.Unlock()
		return outcome{err: stateError()}
	}
	// A batch stop carries the origin's full deadline even at capacity.
	if e := w.originFailure(origin); e != nil {
		w.mu.Unlock()
		return outcome{err: e}
	}
	if len(w.queue) >= w.cfg.MaxQueue {
		w.mu.Unlock()
		d := int64(w.cfg.QueueFullRetryMs)
		return outcome{err: &model.Error{Code: "QUEUE_FULL", Message: "The crawl queue is full", RetryAfterMs: &d, Status: 503}}
	}
	w.queue = append(w.queue, j)
	w.mu.Unlock()
	w.signal()
	select {
	case result := <-j.result:
		return result
	case <-ctx.Done():
		w.mu.Lock()
		defer w.mu.Unlock()
		// Readiness and recovery can hold up the scheduler. Free the
		// waiting slot now. An active or finished job has its own owner.
		if i := slices.Index(w.queue, j); i >= 0 {
			w.queue = slices.Delete(w.queue, i, i+1)
			w.failed++
		}
		return w.expired(j)
	}
}

// The HTTP deadline can expire while Chromium is still releasing a page.
// The caller holds w.mu. Snapshot progress without waiting for browser cleanup.
func (w *worker) expired(j *job) outcome {
	j.progress.Lock()
	defer j.progress.Unlock()
	history := slices.Clone(j.history)
	// The attempt may already have finalized the same deadline while the
	// HTTP handler was waiting for the progress lock. Keep its full error.
	if j.interrupted != nil {
		return outcome{err: j.interrupted, elapsed: time.Since(j.accepted).Milliseconds(), history: history}
	}
	e := w.requestError(j.ctx, j.origins)
	if j.current != nil {
		a := *j.current
		a.Elapsed = time.Since(j.started).Milliseconds()
		a.Retry = e.RetryAfterMs
		history = append(history, a)
		e.UpstreamStatusText = j.statusText
		e.CFRay = a.Ray
	} else if len(history) == 0 && e.Status == 504 && e.RetryAfterMs == nil && !w.active && !w.maintenance &&
		w.exit.IP != "" && (w.launching || w.launchFailure != nil) {
		e.Phase = "browser-readiness"
		e.Original = w.launchFailure
	}
	if n := len(history); n > 0 {
		e.Phase = history[n-1].Phase
		e.UpstreamStatus = history[n-1].Status
		history = history[max(0, n-16):]
	}
	return outcome{err: e, elapsed: time.Since(j.accepted).Milliseconds(), history: history}
}

func (w *worker) requestError(ctx context.Context, origins []string) *model.Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return problem("CANCELLED", "Request ended", 499)
	}
	e := problem("CRAWL_DEADLINE_EXCEEDED", "The total accepted crawl deadline was exceeded", 504)
	var d int64
	for _, origin := range origins {
		d = max(d, w.policy.Wait(origin))
	}
	if d > 0 {
		e.RetryAfterMs = &d
	}
	return e
}

func (w *worker) finishLocked(j *job, r outcome) {
	r.elapsed = time.Since(j.accepted).Milliseconds()
	if r.history == nil {
		r.history = j.history
	}
	if r.err != nil {
		w.failed++
		if r.err.Code == "STATE_UNAVAILABLE" {
			w.broken = true
		}
	} else {
		w.completed++
		if j.expression == "" {
			safe := append([]attempt{}, j.history...)
			for i := range safe {
				safe[i].Ray = ""
			}
			w.last = object{"finishedAt": time.Now().UnixMilli(), "elapsedMs": r.elapsed, "waitingMs": j.waiting.Milliseconds(), "headersMs": r.HeadersMs, "upstreamStatus": r.Status, "failedAttempts": safe}
		}
	}
	j.result <- r
}

func stateError() *model.Error {
	return problem("STATE_UNAVAILABLE", "Persistent policy or recovery state is unavailable", 503)
}

func (w *worker) originFailure(origin string) *model.Error {
	if err := w.recovery.OriginFailure(origin); err != nil {
		e := failure(err)
		if d := w.policy.Wait(origin); d > 0 && (e.RetryAfterMs == nil || d > *e.RetryAfterMs) {
			e.RetryAfterMs = &d
		}
		return e
	}
	return nil
}

// Queue time is charged only while eligible. A different origin can use the browser during a cooldown.
func (w *worker) next(now time.Time) *job {
	blocked := w.recovery.Blocked()
	w.mu.Lock()
	defer w.mu.Unlock()
	var chosen *job
	keep := w.queue[:0]
	for _, j := range w.queue {
		eligible := !blocked && !w.maintenance && w.checking == 0 && w.readiness == "" && !now.Before(j.retry)
		var e *model.Error
		for _, o := range j.origins {
			if e = w.originFailure(o); e != nil {
				break
			}
			if w.policy.Wait(o) > 0 {
				eligible = false
			}
		}
		if j.eligible && eligible {
			j.remaining -= now.Sub(j.accounted)
		}
		j.eligible = eligible
		j.accounted = now
		switch {
		case w.broken:
			e = stateError()
		case j.ctx.Err() != nil:
			w.finishLocked(j, w.expired(j))
			continue
		case e == nil && j.remaining <= 0:
			e = problem("QUEUE_TIMEOUT", "The ordinary queue wait budget was exhausted", 503)
		}
		if e != nil {
			w.finishLocked(j, outcome{err: e})
			continue
		}
		if eligible && !w.active && chosen == nil {
			chosen = j
			w.active = true
			j.waiting += now.Sub(j.queued)
		} else {
			keep = append(keep, j)
		}
	}
	clear(w.queue[len(keep):])
	w.queue = keep
	return chosen
}

func (w *worker) run(ctx context.Context) {
	ticker := time.NewTicker(ms(w.cfg.SchedulerIntervalMs))
	defer ticker.Stop()
	defer func() {
		w.slot <- struct{}{}
		_ = w.recycle()
		<-w.slot
	}()
	var refresh time.Time
	for {
		now := time.Now()
		j := w.next(now)
		w.mu.Lock()
		busy := w.active || w.maintenance || w.broken
		w.mu.Unlock()
		if j != nil {
			w.slot <- struct{}{}
			go w.execute(ctx, j)
		} else if !busy && (now.After(refresh) || w.recovery.Blocked()) {
			select {
			case w.slot <- struct{}{}:
				refresh = now.Add(ms(w.cfg.ExitVerification.StatusIntervalMs))
				var err error
				w.mu.Lock()
				hasJobs := len(w.queue) > 0
				// Only a retry owns its replacement launch. A first request
				// waiting on a saved cooldown must not prevent readiness.
				hasRetry := slices.ContainsFunc(w.queue, func(j *job) bool { return j.attempts > 0 })
				w.mu.Unlock()
				if w.recovery.Blocked() {
					if retryAt, _ := w.recovery.Snapshot(0)["retryAt"].(int64); retryAt <= now.UnixMilli() {
						err = w.recovery.Resume(ctx)
					}
				} else {
					var e model.Exit
					e, err = w.check(ctx, false)
					if err == nil && !hasRetry {
						err = w.ensure(ctx, e)
					} else if err != nil && failure(err).RecoveryEligible && w.cfg.VPNRotation.Enabled {
						err = w.recoverTunnel(ctx, "", w.sessionExit.IP)
					}
				}
				if err == nil && hasJobs && !w.recovery.Blocked() {
					w.signal()
				}
				if err != nil {
					w.mu.Lock()
					if failure(err).Code == "STATE_UNAVAILABLE" {
						w.broken = true
					}
					if w.exit.IP == "" && !w.recovery.Blocked() {
						for _, q := range w.queue {
							w.finishLocked(q, outcome{err: failure(err)})
						}
						w.queue = nil
					}
					w.mu.Unlock()
				}
				<-w.slot
			default:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.wake:
			w.mu.Lock()
			if w.readiness != "" {
				refresh = time.Time{}
			}
			w.mu.Unlock()
		}
	}
}

func (w *worker) execute(ctx context.Context, j *job) {
	defer func() { <-w.slot; w.signal() }()
	r, retry, rotate, ip := w.try(ctx, j)
	w.mu.Lock()
	if retry && j.ctx.Err() == nil && ctx.Err() == nil {
		j.eligible = false
		j.queued = time.Now()
		j.accounted = j.queued
		w.queue = append(w.queue, j)
	} else {
		w.finishLocked(j, r)
	}
	w.mu.Unlock()
	if ip != "" && ctx.Err() == nil {
		if err := w.recoverTunnel(ctx, rotate, ip); err != nil {
			w.mu.Lock()
			if failure(err).Code == "STATE_UNAVAILABLE" {
				w.broken = true
			}
			if i := slices.Index(w.queue, j); i >= 0 {
				w.queue = slices.Delete(w.queue, i, i+1)
				w.finishLocked(j, outcome{err: failure(err)})
			}
			w.mu.Unlock()
		}
	}
	w.mu.Lock()
	w.active = false
	w.mu.Unlock()
}
