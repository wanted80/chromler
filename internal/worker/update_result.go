package worker

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/wanted80/chromler/internal/model"
)

// Keep the last completed operation separate from the selection manifest.
// Creating that manifest also consumes the one-time first-start check.
type updateResult struct {
	FormatVersion int    `json:"formatVersion"`
	Operation     string `json:"operation"`
	Version       string `json:"version,omitempty"`
	FinishedAt    int64  `json:"finishedAt"`
	ErrorCode     string `json:"errorCode,omitempty"`
}

var updateCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// Never persist raw launch errors, HTTP bodies or provider messages.
var updateReasons = map[string]string{
	"BROWSER_WEBGL_FAILED":       "WebGL rendering failed the browser compatibility check",
	"BROWSER_CANVAS_FAILED":      "2D canvas rendering failed the browser compatibility check",
	"BROWSER_INCOMPATIBLE":       "Browser runtime, headers, locale or layout failed the compatibility check",
	"BROWSER_UPDATE_FAILED":      "The browser update could not be completed",
	"BROWSER_ROLLBACK_PENDING":   "The previous browser is selected but has not restarted",
	"BROWSER_CLEANUP_FAILED":     "Older browser installations could not be removed",
	"BROWSER_DOWNLOAD_FAILED":    "The Chrome download service returned an unsuccessful response",
	"BROWSER_DOWNLOAD_TIMEOUT":   "The Chrome download timed out",
	"BROWSER_UNSUPPORTED":        "Stable has no supported build for this platform",
	"BUSY_WINDOW_SKIPPED":        "The worker was busy or the activation window ended",
	"AUTOMATIC_UPDATE_FAILED":    "The automatic update window could not be saved",
	"MAINTENANCE_BUSY":           "The worker did not finish its active job in time",
	"NO_PREVIOUS_BROWSER":        "There is no previous browser to restore",
	"OUTSIDE_MAINTENANCE_WINDOW": "The activation window is closed",
	"SITE_CHALLENGE":             "The download service returned a challenge",
	"SITE_COOLDOWN":              "The download service is cooling down",
	"VPN_UNAVAILABLE":            "Browser VPN verification failed",
	"VPN_RECOVERING":             "Browser VPN recovery took priority",
	"STATE_UNAVAILABLE":          "Persistent state is unavailable",
}

func (u *updater) loadResult() error {
	data, err := os.ReadFile(filepath.Join(u.root, "last-update.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var result updateResult
	if err != nil || strict(data, []string{"formatVersion", "operation", "version", "finishedAt", "errorCode"}, &result) == nil ||
		result.FormatVersion != 1 ||
		!slices.Contains([]string{"scheduled", "first-start", "update", "download", "rollback"}, result.Operation) || result.FinishedAt <= 0 ||
		result.Version != "" && result.Version != "image" && !versionPattern.MatchString(result.Version) ||
		result.ErrorCode != "" && !updateCode.MatchString(result.ErrorCode) {
		return errors.New("invalid or unreadable browser update result")
	}
	u.lastUpdate = &result
	u.lastError = result.ErrorCode
	return nil
}

// Called with the coordinator locked, before another operation can start.
func (u *updater) recordLocked(result updateResult) error {
	result.FormatVersion = 1
	result.FinishedAt = time.Now().UnixMilli()
	result.ErrorCode = u.lastError
	u.lastUpdate = &result
	if err := model.WriteAtomic(filepath.Join(u.root, "last-update.json"), result); err != nil {
		u.lastError = "BROWSER_STATUS_WRITE_FAILED"
		return problem(u.lastError, "Could not save the browser update result", 503)
	}
	return nil
}

func (r *updateResult) snapshot() any {
	if r == nil {
		return nil
	}
	out := object{"operation": r.Operation, "finishedAt": r.FinishedAt}
	if r.Version != "" {
		out["version"] = r.Version
	}
	if r.ErrorCode != "" {
		out["errorCode"] = r.ErrorCode
		reason := updateReasons[r.ErrorCode]
		if reason == "" {
			reason = "The browser operation failed"
		}
		out["reason"] = reason
	}
	return out
}
