package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type installation struct {
	Version string `json:"version"`
	Path    string `json:"executablePath"`
}
type manifest struct {
	Version  int           `json:"version"`
	Active   installation  `json:"active"`
	Previous *installation `json:"previous"`
	Staged   *installation `json:"staged"`
	Window   *string       `json:"lastWindow"`
}

type updater struct {
	w                 *worker
	root, image       string
	cfg               config.Updates
	policy            *model.Policy
	mu                sync.Mutex
	state             manifest
	lastUpdate        *updateResult
	firstStartPending bool
	phase, lastError  string
	cancel            context.CancelFunc
	done              chan struct{}
	transport         http.RoundTripper
	compatible        func(context.Context, config.Browser, model.Country) error
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)

func usable(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return false
	}
	f, err := os.Stat(path)
	return err == nil && f.Mode().IsRegular() && f.Size() > 0 && f.Mode().Perm()&0500 == 0500 && f.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid())
}

// The image may be the only working rollback copy. Check both its configured
// and resolved location again before replacing or pruning an installation.
func checkImage(root, image string) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	resolvedImage, err := filepath.EvalSymlinks(image)
	if err != nil {
		return err
	}
	managed := func(base, file string) bool {
		rel, err := filepath.Rel(base, file)
		name, _, _ := strings.Cut(rel, string(filepath.Separator))
		return err != nil || config.Managed(file) || name == "installations" || name == "staging" || strings.HasPrefix(name, "staging-")
	}
	if managed(root, image) || managed(resolvedRoot, resolvedImage) {
		return errors.New("invalid image browser path")
	}
	return nil
}

func (u *updater) openRoot() (*os.Root, error) {
	if err := checkImage(u.root, u.image); err != nil {
		return nil, err
	}
	return os.OpenRoot(u.root)
}

func newUpdater(w *worker, root string) (*updater, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	p, err := model.NewPolicy(filepath.Join(root, "download-policy.json"), 0, w.cfg.RateLimitCooldownMs, w.cfg.ChallengeCooldownMs)
	if err != nil {
		return nil, err
	}
	image := w.cfg.Browser.ExecutablePath
	if err := checkImage(root, image); err != nil {
		return nil, err
	}
	u := &updater{root: root, image: image, w: w, cfg: w.cfg.BrowserUpdates, policy: p, phase: "idle", compatible: browser.Compatible, transport: &http.Transport{DisableKeepAlives: true}}
	if err := u.loadResult(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if os.IsNotExist(err) {
		u.state = manifest{Version: 1, Active: installation{"image", image}}
		u.firstStartPending = u.cfg.Enabled && u.cfg.Automatic && u.cfg.OnFirstStart
		return u, nil
	}
	if err != nil {
		return nil, err
	}
	valid := func(i *installation) bool {
		if i == nil {
			return true
		}
		if i.Version == "image" && filepath.IsAbs(i.Path) {
			i.Path = image
			return true
		}
		return versionPattern.MatchString(i.Version) && filepath.Clean(i.Path) == i.Path && filepath.Dir(filepath.Dir(i.Path)) == filepath.Join(root, "installations", i.Version) && filepath.Base(i.Path) == "chrome"
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) != 5 || fields["previous"] == nil || fields["staged"] == nil || fields["lastWindow"] == nil ||
		json.Unmarshal(data, &u.state) != nil || u.state.Version != 1 || !valid(&u.state.Active) || !valid(u.state.Previous) || !valid(u.state.Staged) ||
		u.state.Active.Version != "image" && !usable(u.state.Active.Path) {
		return nil, errors.New("invalid browser manifest, retaining installed versions")
	}
	return u, nil
}
func (u *updater) save(state manifest) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.saveLocked(state)
}
func (u *updater) saveLocked(state manifest) error {
	if err := model.WriteAtomic(filepath.Join(u.root, "manifest.json"), state); err != nil {
		return err
	}
	u.state = state
	u.firstStartPending = false
	return nil
}
func (u *updater) read() manifest        { u.mu.Lock(); defer u.mu.Unlock(); return u.state }
func (u *updater) executable() string    { return u.read().Active.Path }
func (u *updater) setPhase(phase string) { u.mu.Lock(); u.phase = phase; u.mu.Unlock() }
func (u *updater) snapshot() object {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.snapshotLocked()
}

func (u *updater) snapshotLocked() object {
	var last any
	if u.lastError != "" {
		last = u.lastError
	} else if u.lastUpdate != nil && u.lastUpdate.ErrorCode != "" {
		last = u.lastUpdate.ErrorCode
	}
	return object{
		"version": 1, "active": u.state.Active, "previous": u.state.Previous, "staged": u.state.Staged, "lastWindow": u.state.Window,
		"enabled": u.cfg.Enabled, "automatic": u.cfg.Automatic, "phase": u.phase, "lastError": last,
		"lastUpdate":   u.lastUpdate.snapshot(),
		"onFirstStart": u.cfg.OnFirstStart, "firstStartPending": u.firstStartPending,
		"schedule": object{"weekday": u.cfg.Weekday, "time": u.cfg.Time, "timezone": u.cfg.Timezone, "windowMs": u.cfg.WindowMs},
	}
}

// Stop download traffic and wait for cleanup before requesting a tunnel change.
// The caller already owns the browser slot, so activation cannot start concurrently.
func (w *worker) interruptUpdates() <-chan struct{} {
	if u := w.updates; u != nil {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.cancel != nil {
			u.cancel()
		}
		return u.done
	}
	return nil
}

func (w *worker) recoverTunnel(ctx context.Context, origin, ip string) error {
	if done := w.interruptUpdates(); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return w.recovery.Request(ctx, origin, ip)
}

// scheduledWindow returns the current or next unclaimed weekly interval [start, end).
func scheduledWindow(cfg config.Updates, last *string, now time.Time) (time.Time, time.Time) {
	zone, err := time.LoadLocation(cfg.Timezone)
	clock, parseErr := time.Parse("15:04", cfg.Time)
	if err != nil || parseErr != nil || cfg.Weekday < 1 || cfg.Weekday > 5 {
		return time.Time{}, time.Time{}
	}
	local := now.In(zone)
	days := (cfg.Weekday - int(local.Weekday()) + 7) % 7
	for ; ; days += 7 {
		start := time.Date(local.Year(), local.Month(), local.Day()+days, clock.Hour(), clock.Minute(), 0, 0, zone)
		// A clock change can skip the requested local time. Rebuild next
		// week's start from the configured clock, not the adjusted time.
		if int(start.Weekday()) != cfg.Weekday || start.Hour() != clock.Hour() || start.Minute() != clock.Minute() {
			continue
		}
		end := start.Add(ms(cfg.WindowMs))
		// A shorter day must still respect the local midnight limit.
		if end.Day() != start.Day() {
			end = time.Date(start.Year(), start.Month(), start.Day()+1, 0, 0, 0, 0, zone)
		}
		if now.Before(end) && (last == nil || *last != start.Format(time.DateOnly)) {
			return start, end
		}
	}
}

func window(cfg config.Updates, now time.Time) string {
	start, _ := scheduledWindow(cfg, nil, now)
	if start.IsZero() || now.Before(start) {
		return ""
	}
	return start.Format(time.DateOnly)
}

// Report the next unclaimed weekly window, independently of any first-start check.
func nextWindow(cfg config.Updates, last *string, now time.Time) any {
	if !cfg.Enabled || !cfg.Automatic {
		return nil
	}
	start, end := scheduledWindow(cfg, last, now)
	if start.IsZero() {
		return nil
	}
	wait := max(time.Duration(0), start.Sub(now))
	return object{
		"startsAt": start.Format(time.RFC3339Nano), "endsAt": end.Format(time.RFC3339Nano),
		"inMs": wait.Milliseconds(), "remaining": wait.Round(time.Second).String(),
	}
}

func (u *updater) schedule(ctx context.Context) {
	if !u.cfg.Automatic || !u.cfg.Enabled {
		return
	}
	ticker := time.NewTicker(ms(u.cfg.PollIntervalMs))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case t := <-ticker.C:
			u.automatic(ctx, t)
		}
	}
}

func (u *updater) automatic(ctx context.Context, now time.Time) {
	_, _ = u.runUpdate(ctx, command{Command: "update"}, now)
}

// Claim the window and the coordinator under the same lock. On first install
// the presence of the manifest itself records the one-time attempt, even if
// the download fails. Existing manifests retain their original format.
func (u *updater) claimLocked(date string, result *updateResult) bool {
	next := u.state
	if date == "" {
		if !u.firstStartPending {
			return false
		}
		blocked := u.w.recovery.Blocked()
		u.w.mu.Lock()
		ready, _ := u.w.readinessLocked(blocked)
		idle := !u.w.active && len(u.w.queue) == 0 && ready
		u.w.mu.Unlock()
		if !idle {
			return false
		}
		result.Operation = "first-start"
	} else {
		if next.Window != nil && *next.Window == date {
			return false
		}
		next.Window = &date
		result.Operation = "scheduled"
	}
	if err := u.saveLocked(next); err != nil {
		u.lastError = "AUTOMATIC_UPDATE_FAILED"
		_ = u.recordLocked(*result)
		return false
	}
	if u.busy() || u.w.recovery.Blocked() {
		u.lastError = "BUSY_WINDOW_SKIPPED"
		_ = u.recordLocked(*result)
		return false
	}
	return true
}
func (u *updater) busy() bool {
	u.w.mu.Lock()
	defer u.w.mu.Unlock()
	return u.w.active || len(u.w.queue) > 0 || u.w.broken
}

func (u *updater) update(parent context.Context, cmd command) (reply object, err error) {
	return u.runUpdate(parent, cmd, time.Time{})
}

func (u *updater) runUpdate(parent context.Context, cmd command, tick time.Time) (reply object, err error) {
	if !u.cfg.Enabled {
		return nil, problem("BROWSER_UPDATES_DISABLED", "Browser updates are disabled", 409)
	}
	result := updateResult{Operation: cmd.Command}
	downloadOnly := cmd.Command == "update" && cmd.DownloadOnly
	if downloadOnly {
		result.Operation = "download"
	}
	u.mu.Lock()
	if !tick.IsZero() {
		if !u.cfg.Automatic || u.cancel != nil || !u.claimLocked(window(u.cfg, tick), &result) {
			u.mu.Unlock()
			return nil, nil
		}
	} else if u.cancel != nil || u.w.recovery.Blocked() {
		u.mu.Unlock()
		return nil, problem("MAINTENANCE_BUSY", "Browser coordinator is busy", 409)
	}
	ctx, cancel := context.WithCancel(parent)
	u.cancel = cancel
	u.done = make(chan struct{})
	checking := cmd.Command == "check-staged"
	if !checking {
		u.lastError = ""
	}
	u.mu.Unlock()
	defer func() {
		cancel()
		u.mu.Lock()
		defer u.mu.Unlock()
		u.phase = "idle"
		u.cancel = nil
		defer close(u.done)
		u.done = nil
		if checking {
			return
		}
		if err != nil {
			var e *model.Error
			if !errors.As(err, &e) || !updateCode.MatchString(e.Code) {
				e = problem("BROWSER_UPDATE_FAILED", "Browser update failed, working installation retained", 503)
				err = e
			}
			if u.lastError == "" {
				u.lastError = e.Code
			}
		}
		if saveErr := u.recordLocked(result); err == nil {
			err = saveErr
		}
		if err == nil {
			reply = u.snapshotLocked()
		}
	}()
	if checking {
		return u.checkStaged(ctx)
	}
	withinWindow := func() bool {
		return cmd.OutsideWindow || result.Operation == "first-start" || window(u.cfg, time.Now()) != ""
	}
	if !downloadOnly && !withinWindow() {
		return nil, problem("OUTSIDE_MAINTENANCE_WINDOW", "Use --outside-window to explicitly activate outside the maintenance window", 409)
	}
	var candidate installation
	if cmd.Command == "rollback" {
		previous := u.read().Previous
		if previous == nil {
			return nil, problem("NO_PREVIOUS_BROWSER", "No previous browser installation is retained", 409)
		}
		candidate = *previous
		result.Version = candidate.Version
	} else {
		candidate, err = u.download(ctx, &result)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, problem("BROWSER_DOWNLOAD_TIMEOUT", "The Chrome download timed out", 504)
		}
		if err != nil || downloadOnly {
			return nil, err
		}
		if !withinWindow() || !cmd.OutsideWindow && u.busy() {
			return nil, problem("BUSY_WINDOW_SKIPPED", "Candidate staged, activation window is busy or ended", 409)
		}
	}
	return nil, u.activate(ctx, candidate)
}

// Test the staged binary only on an idle worker. Keep the live session, its
// cookies, the manifest and the outcome of the last real update untouched.
func (u *updater) checkStaged(ctx context.Context) (object, error) {
	m := u.read()
	if m.Staged == nil || m.Staged.Version == "image" || !usable(m.Staged.Path) {
		return nil, problem("NO_STAGED_BROWSER", "No usable staged browser. Run chromler browser download", 409)
	}
	w := u.w
	busy := problem("MAINTENANCE_BUSY", "The worker must be ready and idle to check a staged browser", 409)
	select {
	case w.slot <- struct{}{}:
		defer func() { <-w.slot; w.signal() }()
	default:
		return nil, busy
	}
	blocked := w.recovery.Blocked()
	w.mu.Lock()
	ready, _ := w.readinessLocked(blocked)
	if !ready || w.active || len(w.queue) != 0 || w.stopping {
		w.mu.Unlock()
		return nil, busy
	}
	w.maintenance = true
	country := w.exit.Country
	active := w.browser.Runtime()["version"]
	w.mu.Unlock()
	defer func() { w.mu.Lock(); w.maintenance = false; w.mu.Unlock() }()

	u.setPhase("checking")
	b := w.cfg.Browser
	b.ExecutablePath = m.Staged.Path
	check, cancel := context.WithTimeout(ctx, ms(u.cfg.CompatibilityTimeoutMs))
	defer cancel()
	result, err := browser.Probe(check, b, country)
	if err != nil {
		var e *model.Error
		if !errors.As(err, &e) {
			e = problem("BROWSER_CHECK_FAILED", "The staged browser could not complete its local compatibility check", 503)
		}
		return nil, e
	}
	if result.Version != m.Staged.Version {
		return nil, problem("BROWSER_VERSION_MISMATCH", "The staged browser version differs from the manifest", 503)
	}
	return object{"activeVersion": active, "staged": result, "compatible": true, "activated": false}, nil
}

// Activation owns the same slot as a crawl. Cancellation gives rollback its own bounded budget.
func (u *updater) activate(parent context.Context, candidate installation) error {
	old := u.read()
	if candidate == old.Active {
		return nil
	}
	if candidate.Version != "image" && !usable(candidate.Path) {
		return errors.New("invalid browser executable")
	}
	w := u.w
	ctx, cancel := context.WithTimeout(parent, ms(u.cfg.InterruptionMs-u.cfg.RollbackTimeoutMs))
	defer cancel()
	u.setPhase("draining")
	w.mu.Lock()
	w.maintenance = true
	w.mu.Unlock()
	defer func() { w.mu.Lock(); w.maintenance = false; w.mu.Unlock(); w.signal() }()
	select {
	case w.slot <- struct{}{}:
		defer func() { <-w.slot }()
	case <-ctx.Done():
	case <-time.After(ms(u.cfg.DrainTimeoutMs)):
		return problem("MAINTENANCE_BUSY", "Worker did not drain before the deadline", 409)
	}
	// Cancellation and an available slot can be observed at the same time.
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.recovery.Blocked() {
		return problem("VPN_RECOVERING", "VPN recovery has priority", 503)
	}
	exit, err := w.check(ctx, true)
	if err != nil {
		return err
	}
	if err = w.recycle(); err != nil {
		return err
	}
	u.setPhase("checking")
	b := w.cfg.Browser
	b.ExecutablePath = candidate.Path
	check, done := context.WithTimeout(ctx, ms(u.cfg.CompatibilityTimeoutMs))
	err = u.compatible(check, b, exit.Country)
	done()
	if err == nil {
		u.setPhase("activating")
		// Always sample the tunnel again. Unchanged evidence can reuse
		// the still-valid verification obtained before compatibility.
		exit, err = w.check(ctx, false)
	}
	if err == nil {
		// Only publish the new manifest after the candidate can actually serve crawls.
		var s session
		s, err = w.launch(ctx, b, exit.Country)
		if err == nil {
			next := old
			next.Active = candidate
			next.Previous = &old.Active
			next.Staged = nil
			if candidate.Version != "image" && s.Runtime()["version"] != candidate.Version {
				err = errors.New("launched browser version differs from the Stable manifest")
			} else if err = ctx.Err(); err == nil {
				err = u.save(next)
			}
			if err == nil {
				w.mu.Lock()
				w.browser = s
				w.jobs = 0
				w.starts++
				w.sessionExit = exit
				w.mu.Unlock()
				u.prune(next)
				return nil
			}
			_ = s.Close()
		}
	}
	u.setPhase("rolling-back")
	rollback, finish := context.WithTimeout(context.Background(), ms(u.cfg.RollbackTimeoutMs))
	defer finish()
	if e := u.save(old); e != nil {
		w.mu.Lock()
		w.broken = true
		w.mu.Unlock()
		return stateError()
	}
	if current, e := w.check(rollback, false); e != nil || w.ensure(rollback, current) != nil {
		u.mu.Lock()
		u.lastError = "BROWSER_ROLLBACK_PENDING"
		u.mu.Unlock()
	}
	return err
}
func (u *updater) prune(m manifest) {
	root, err := u.openRoot()
	if err == nil {
		defer root.Close()
		var files []fs.DirEntry
		files, err = fs.ReadDir(root.FS(), "installations")
		for _, f := range files {
			name := f.Name()
			if !versionPattern.MatchString(name) || name == m.Active.Version || m.Previous != nil && m.Previous.Version == name || m.Staged != nil && m.Staged.Version == name {
				continue
			}
			err = errors.Join(err, root.RemoveAll(filepath.Join("installations", name)))
		}
	}
	if err != nil {
		u.mu.Lock()
		u.lastError = "BROWSER_CLEANUP_FAILED"
		u.mu.Unlock()
	}
}
