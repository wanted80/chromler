// Package model defines shared data crossing browser, VPN and coordinator boundaries.
package model

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	MaxRequestBytes  = 16 << 10
	MaxSnapshotBytes = 64 << 10
	MaxDocumentBytes = 5 << 20

	// Persisted JSON timestamps and counters must round-trip through JavaScript.
	MaxSafeInteger = 1<<53 - 1
)

type Country struct {
	Code           string `json:"code"`
	Name           string `json:"name"`
	Locale         string `json:"locale,omitempty"`
	TimezoneID     string `json:"timezoneId,omitempty"`
	LanguageFamily string `json:"languageFamily,omitempty"`
}

type Exit struct {
	IP      string  `json:"ip"`
	Country Country `json:"country"`
}

type Request struct {
	URL                string   `json:"url"`
	AllowedOrigins     []string `json:"allowedOrigins"`
	ExtraBlockStatuses []int    `json:"extraBlockStatuses,omitempty"`
	ExpectedSelector   string   `json:"expectedSelector,omitempty"`
	ResponseType       string   `json:"responseType,omitempty"`
	TimeoutMs          int      `json:"timeoutMs,omitempty"`
}

type Hooks struct {
	Observe         func(event string, status int, url string)
	MainResponse    func(status int, reason, ray string)
	Navigation      func(string) error
	Resource        func(string) bool
	OnError         func(string, *Error) error
	RetryAfter      func(source, destination string, delayMs int64, main bool) error
	Phase           func(string)
	ReadyExpression string
	Diagnostic      bool // Restrict operator reports to read-only requests on approved origins.
}

// ReportEvents is private to the operator. Never retain script URLs, subdomains
// or exception text. Observed sites never grant access to new origins.
type ReportEvents struct {
	BlockedScripts     int      `json:"blockedScripts"`
	BlockedScriptSites []string `json:"blockedScriptSites,omitempty"`
	FailedScripts      int      `json:"failedScripts"`
	PageErrors         int      `json:"pageErrors"`
}

type Result struct {
	ReportEvents                             ReportEvents `json:"-"`
	Content                                  []byte
	ContentType, FinalURL, CFRay, StatusText string
	Status                                   int
	HeadersMs                                int64
}

// ErrorDetail carries only public, bounded information about the underlying failure.
type ErrorDetail struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

type Error struct {
	Original           *ErrorDetail `json:"originalError,omitempty"`
	Code               string       `json:"code"`
	Message            string       `json:"message"`
	RetryAfterMs       *int64       `json:"retryAfterMs"`
	UpstreamStatus     int          `json:"upstreamStatus,omitempty"`
	UpstreamStatusText string       `json:"upstreamStatusText,omitempty"`
	CFRay              string       `json:"cfRay,omitempty"`
	Phase              string       `json:"phase,omitempty"`
	Status             int          `json:"-"`
	URL                string       `json:"-"`
	RecoveryEligible   bool         `json:"-"`
	Retryable          bool         `json:"-"`
	Incomplete         bool         `json:"-"`
}

func (e *Error) Error() string { return e.Message }

func RetryAfter(h string) *int64 {
	h = strings.TrimSpace(h)
	if h == "" {
		return nil
	}
	if strings.Trim(h, "0123456789") == "" {
		n, err := strconv.ParseUint(h, 10, 64)
		d := int64(MaxSafeInteger)
		if err == nil && n <= MaxSafeInteger/1000 {
			d = int64(n) * 1000
		}
		return &d
	}
	if t, err := http.ParseTime(h); err == nil {
		d := max(int64(0), t.UnixMilli()-time.Now().UnixMilli())
		return &d
	}
	return nil
}

// WriteAtomic persists a complete JSON document before replacing the previous revision.
func WriteAtomic(path string, value any) error {
	return writeAtomic(path, func(f *os.File) error {
		return json.NewEncoder(f).Encode(value)
	})
}

func writeAtomic(path string, write func(*os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".chromler-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// The rename is visible at this point. It is durable only once the parent
// directory has also been synchronized.
func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
