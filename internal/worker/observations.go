package worker

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

// Observations exist only under an active dashboard lease. Retain the origin, never the path.
type observations struct {
	mu              sync.Mutex
	until, started  time.Time
	origin, step    string
	current, latest object
	browser         object
	timer           *time.Timer
}

func (d *observations) attach() {
	d.started = time.Now()
	d.current = object{"url": d.origin + "/…", "phase": d.step, "attachedAt": d.started.UnixMilli(), "timingsMs": map[string]int64{}, "resources": map[string]int{"requested": 0, "responses": 0, "failed": 0, "pageErrors": 0, "httpErrors": 0}}
	if d.browser != nil {
		d.current["browser"] = d.browser
	}
}

func (d *observations) setBrowser(runtime, profile object) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.browser = object{"name": runtime["name"], "version": runtime["version"], "profile": profile["id"]}
	if d.current != nil {
		d.current["browser"] = d.browser
	}
}
func (d *observations) begin(origin string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.origin = origin
	d.step = "readiness"
	if time.Now().Before(d.until) {
		d.attach()
	}
}
func (d *observations) advance(phase string) {
	if d.current != nil {
		now := time.Now()
		d.current["timingsMs"].(map[string]int64)[d.step] += now.Sub(d.started).Milliseconds()
		d.started = now
		d.current["phase"] = phase
	}
	d.step = phase
}
func (d *observations) phase(phase string) { d.mu.Lock(); defer d.mu.Unlock(); d.advance(phase) }
func (d *observations) observe(event string, status int, raw string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil {
		return
	}
	if event == "main" {
		d.current["response"] = object{"status": status, "url": model.CanonicalOrigin(raw) + "/…"}
		return
	}
	counts := d.current["resources"].(map[string]int)
	if _, ok := counts[event]; ok {
		counts[event]++
	}
}
func (d *observations) finish(code string, detail attempt) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current != nil {
		d.advance("finished")
		result := object{"code": code, "upstreamStatus": detail.Status}
		if detail.Phase != "" {
			result["phase"] = detail.Phase
			result["elapsedMs"] = detail.Elapsed
		}
		if detail.Ray != "" {
			result["cfRay"] = detail.Ray
		}
		d.current["outcome"] = result
		d.current["timingsMs"].(map[string]int64)["observedTotal"] = time.Now().UnixMilli() - d.current["attachedAt"].(int64)
		d.latest = d.current
	}
	d.current = nil
	d.browser = nil
	d.origin = ""
	d.step = "idle"
}
func (d *observations) snapshot(lease time.Duration) object {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.until = time.Now().Add(lease)
	if d.timer != nil {
		d.timer.Stop()
	}
	d.timer = time.AfterFunc(lease, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if !time.Now().Before(d.until) {
			d.current = nil
			d.latest = nil
		}
	})
	if d.current == nil && d.origin != "" {
		d.attach()
	}
	// Snapshot under the lock so HTTP encoding never races a browser event.
	current, _ := json.Marshal(d.current)
	return object{"active": json.RawMessage(current), "latest": d.latest}
}
