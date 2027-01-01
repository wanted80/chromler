package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/model"
)

const resultType = "application/vnd.chromler.crawl+json"

var localHost = regexp.MustCompile(`(?i)^(localhost|127\.0\.0\.1|\[::1\])(:[0-9]{1,5})?$`)
var domain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]$`)

func publicOrigin(s string) bool {
	name, ok := strings.CutPrefix(s, "https://")
	_, err := netip.ParseAddr(name)
	return ok && len(s) <= 256 && err != nil && domain.MatchString(name) && !strings.HasSuffix(name, ".localhost")
}
func guard(raw string, allowed []string) (string, error) {
	o := model.CanonicalOrigin(raw)
	if !publicOrigin(o) || !slices.Contains(allowed, o) {
		return "", problem("TARGET_NOT_ALLOWED", "Target or redirect origin is not in this request's allowedOrigins", 400)
	}
	return o, nil
}

// Reject unknown, differently cased, duplicate and null properties before Go struct decoding.
func strict(body []byte, keys []string, dst any) map[string]bool {
	d := json.NewDecoder(bytes.NewReader(body))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil
		}
		k, ok := t.(string)
		if !ok || seen[k] || !slices.Contains(keys, k) {
			return nil
		}
		seen[k] = true
		var raw json.RawMessage
		if d.Decode(&raw) != nil || string(raw) == "null" {
			return nil
		}
	}
	if json.Unmarshal(body, dst) != nil {
		return nil
	}
	return seen
}

// The original API counts UTF-16 code units within the 16 KiB HTTP body.
func exceedsLimit(value string, limit int) bool {
	if len(value) <= limit {
		return false
	}
	for _, r := range value {
		limit -= utf16.RuneLen(r)
	}
	return limit < 0
}

func (w *worker) parse(body []byte) (model.Request, error) {
	req := model.Request{TimeoutMs: w.cfg.NavigationTimeoutMs}
	bad := func(reason string) (model.Request, error) {
		return model.Request{}, problem("INVALID_REQUEST", reason, 400)
	}
	fields := strict(body, []string{"url", "allowedOrigins", "extraBlockStatuses", "expectedSelector", "responseType", "timeoutMs"}, &req)
	if fields == nil || req.URL == "" || exceedsLimit(req.URL, 8192) {
		return bad("Invalid crawl request")
	}
	if len(req.AllowedOrigins) == 0 || len(req.AllowedOrigins) > 100 {
		return bad("Supply 1–100 allowed origins")
	}
	for i, o := range req.AllowedOrigins {
		if !publicOrigin(o) || slices.Contains(req.AllowedOrigins[:i], o) {
			return bad("allowedOrigins must contain unique public HTTPS origins")
		}
	}
	if len(req.ExtraBlockStatuses) > 100 {
		return bad("Too many extraBlockStatuses")
	}
	for i, n := range req.ExtraBlockStatuses {
		if n < 400 || n > 599 || n == 403 || n == 429 || slices.Contains(req.ExtraBlockStatuses[:i], n) {
			return bad("extraBlockStatuses must be unique statuses 400–599 excluding 403 and 429")
		}
	}
	if fields["expectedSelector"] && (strings.TrimSpace(req.ExpectedSelector) == "" || exceedsLimit(req.ExpectedSelector, 1024)) {
		return bad("Invalid expectedSelector")
	}
	if fields["responseType"] && (req.ResponseType != "json" || req.ExpectedSelector != "") {
		return bad("JSON responses cannot use expectedSelector and responseType must be json")
	}
	if req.TimeoutMs < 1000 || req.TimeoutMs > w.cfg.MaxRequestTimeoutMs {
		return bad("Invalid timeoutMs")
	}
	if target := model.WebURL(req.URL); target != nil {
		req.URL = target.String()
	}
	return req, nil
}

func send(out http.ResponseWriter, status int, value any) {
	out.Header().Set("Content-Type", "application/json; charset=utf-8")
	out.WriteHeader(status)
	_ = json.NewEncoder(out).Encode(value)
}

func sendSnapshot(out http.ResponseWriter, data object) {
	// Check the exact response size, including the encoder's trailing newline.
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(data); err != nil {
		send(out, 200, object{"unavailable": true})
		return
	}
	if buf.Len() > model.MaxSnapshotBytes {
		send(out, 200, object{"truncated": true, "message": "Snapshot exceeded 64 KiB"})
		return
	}
	out.Header().Set("Content-Type", "application/json; charset=utf-8")
	out.WriteHeader(200)
	_, _ = out.Write(buf.Bytes())
}

var sensitive = regexp.MustCompile(`(?i)https?://[^\s<>"']+|\b(proxy-authorization|authorization|set-cookie|cookie|password|passwd|secret|token|api[_-]?key)\s*[:=][^\r\n]*`)
var controls = regexp.MustCompile(`\p{Cc}+`)

func sanitize(s string) string {
	text := []rune(controls.ReplaceAllString(sensitive.ReplaceAllString(s, "[redacted]"), " "))
	return string(text[:min(len(text), 1024)])
}

func sendError(out http.ResponseWriter, err error, history []attempt) {
	e := failure(err)
	if e.Status < 400 || e.Status > 599 {
		e.Status = 503
	}
	if e.RetryAfterMs != nil {
		out.Header().Set("Retry-After", fmt.Sprint((*e.RetryAfterMs+999)/1000))
	}
	e.Message = sanitize(e.Message)
	e.UpstreamStatusText = sanitize(e.UpstreamStatusText)
	if e.Original != nil {
		e.Original = &model.ErrorDetail{Name: e.Original.Name, Message: sanitize(e.Original.Message)}
	} else if e.Code == "CRAWL_FAILED" {
		e.Original = &model.ErrorDetail{Name: "Error", Message: e.Message}
	}
	payload := struct {
		*model.Error
		Failed []attempt `json:"failedAttempts,omitempty"`
	}{Error: e, Failed: history}
	send(out, e.Status, object{"error": payload})
}

func sendContent(out http.ResponseWriter, accept string, req model.Request, r outcome) {
	image := strings.HasPrefix(r.ContentType, "image/")
	if accept == resultType || slices.ContainsFunc(strings.Split(accept, ","), func(s string) bool {
		media, _, _ := strings.Cut(s, ";")
		return strings.EqualFold(strings.TrimSpace(media), "application/json")
	}) {
		data := object{"finalUrl": r.FinalURL, "status": r.Status, "elapsedMs": r.elapsed}
		if image {
			// encoding/json encodes []byte as base64 directly into its output buffer.
			data["content"] = r.Content
			data["encoding"] = "base64"
			data["contentType"] = r.ContentType
		} else {
			data["content"] = string(r.Content)
		}
		if accept == resultType {
			data["targetUrl"] = req.URL
			data["browserRuntimeInfo"] = r.runtime
			data["browserFingerprintProfile"] = r.profile
			if req.ResponseType == "json" {
				data["contentType"] = "application/json"
			}
		}
		send(out, 200, data)
		return
	}
	media := "text/html; charset=utf-8"
	if image {
		media = r.ContentType
		out.Header().Set("Content-Disposition", "attachment")
	} else if req.ResponseType == "json" {
		media = "application/json"
	}
	out.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'")
	out.Header().Set("Content-Type", media)
	_, _ = out.Write(r.Content)
}

func (w *worker) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	out.Header().Set("Cache-Control", "no-store")
	out.Header().Set("X-Content-Type-Options", "nosniff")
	site := r.Header.Get("Sec-Fetch-Site")
	if !localHost.MatchString(r.Host) || r.Header.Values("Origin") != nil || site == "cross-site" || site == "same-site" {
		sendError(out, problem("LOCAL_CLIENT_REQUIRED", "Use this service from a local server-side client", 403), nil)
		return
	}
	switch r.Method + " " + r.URL.RequestURI() {
	case "GET /status":
		send(out, 200, w.status())
	case "GET /healthz":
		blocked := w.recovery.Blocked()
		w.mu.Lock()
		ready, _ := w.readinessLocked(blocked)
		failure := w.vpnFailure
		w.mu.Unlock()
		if !ready {
			if failure == nil {
				failure = problem("WORKER_UNAVAILABLE", "Worker is not healthy", 503)
			}
			sendError(out, failure, nil)
			return
		}
		send(out, 200, object{"status": "ok"})
	case "GET /debug/snapshot":
		if !w.debug.Enabled {
			sendError(out, problem("NOT_FOUND", "Unknown endpoint", 404), nil)
			return
		}
		data := w.diag.snapshot(ms(w.debug.DemandRetentionMs))
		status, connected := w.statusAndConnection()
		data["sites"] = status["sites"]
		data["vpnMetadata"] = status["vpnMetadata"]
		data["browserProfile"] = status["browserProfile"]
		data["vpn"] = object{"independentlyVerifiedExit": status["exitIp"], "country": status["country"], "countryCode": status["countryCode"], "lastGuardCheckAt": status["lastGuardCheckAt"]}
		data["queue"] = object{"active": status["active"], "queued": status["queued"], "completed": status["completed"], "failed": status["failed"], "browserStarts": status["browserStarts"], "connected": connected}
		sendSnapshot(out, data)
	case "POST /crawl":
		media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
		if !strings.EqualFold(strings.TrimSpace(media), "application/json") {
			sendError(out, problem("INVALID_REQUEST", "Use application/json", 415), nil)
			return
		}
		b, err := io.ReadAll(http.MaxBytesReader(out, r.Body, model.MaxRequestBytes))
		if err != nil {
			sendError(out, problem("INVALID_REQUEST", "Request body exceeds 16 KiB", 413), nil)
			return
		}
		req, err := w.parse(b)
		if err != nil {
			sendError(out, err, nil)
			return
		}
		result := w.submit(r.Context(), req, "")
		if result.err != nil {
			sendError(out, result.err, result.history)
			return
		}
		sendContent(out, r.Header.Get("Accept"), req, result)
	default:
		sendError(out, problem("NOT_FOUND", "Unknown endpoint", 404), nil)
	}
}

// Read the recovery state before taking w.mu, as in status.
func (w *worker) readinessLocked(blocked bool) (ready, connected bool) {
	connected = w.browser != nil && w.browser.Connected()
	ready = connected && w.readiness == "" && w.exit.IP != "" && !blocked && !w.broken && !w.maintenance && w.sessionExit == w.exit
	return ready, connected
}

func (w *worker) status() object {
	status, _ := w.statusAndConnection()
	return status
}

func (w *worker) statusAndConnection() (object, bool) {
	rec := w.recovery.Snapshot(100)
	blocked := w.recovery.Blocked()
	meta := object{"browser": w.metadata.Snapshot("browser"), "http": w.metadata.Snapshot("http")}
	sites, count := w.policy.Snapshot(100)
	var maintenance object
	if w.updates != nil {
		maintenance = w.updates.snapshot()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ready, connected := w.readinessLocked(blocked)
	status := object{"workerVersion": chromler.Version, "lastSuccessfulCrawl": w.last, "ready": ready, "readinessError": nil, "recovery": rec, "maintenance": maintenance,
		"vpnMetadata": meta, "browserVersion": nil, "lastGuardCheckAt": nil, "exitIp": nil, "country": nil, "countryCode": nil, "browserProfile": nil,
		"active": w.active, "queued": len(w.queue), "completed": w.completed, "failed": w.failed, "browserStarts": w.starts, "sites": sites, "coolingSites": count}
	if w.readiness != "" {
		status["readinessError"] = w.readiness
	}
	if w.exit.IP != "" {
		status["exitIp"] = w.exit.IP
		status["country"] = w.exit.Country.Name
		status["countryCode"] = w.exit.Country.Code
		status["lastGuardCheckAt"] = w.lastCheck
	}
	if w.browser != nil {
		status["browserVersion"] = w.browser.Runtime()["version"]
		profile := w.browser.Profile()
		category, _ := profile["category"].(map[string]string)
		system := category["osFamily"]
		if system == "" {
			system = w.cfg.Browser.OS
		}
		status["browserProfile"] = object{"id": profile["id"], "locale": w.sessionExit.Country.Locale, "timezone": w.sessionExit.Country.TimezoneID, "os": system}
	}
	return status, connected
}
