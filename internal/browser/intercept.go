package browser

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/fetch"
	"github.com/wanted80/chromler/internal/model"
	"golang.org/x/net/publicsuffix"
)

var (
	validRay      = regexp.MustCompile(`(?i)^[0-9a-f]{16}(?:-[a-z]{3})?$`)
	validImage    = regexp.MustCompile(`^image/[a-z0-9.+-]+$`)
	privateReason = regexp.MustCompile(`(?i)(https?:|cookie|authorization|token|password|secret|api[-_]?key|[[:cntrl:]])`)
)

func readResponse(raw string, status int, phrase string, h map[string]string, start time.Time) response {
	if privateReason.MatchString(phrase) || len(phrase) > 1024 {
		phrase = ""
	}
	mime, _, _ := strings.Cut(h["content-type"], ";")
	r := model.Result{FinalURL: raw, Status: status, StatusText: phrase, HeadersMs: time.Since(start).Milliseconds(), ContentType: strings.ToLower(strings.TrimSpace(mime))}
	if ray := h["cf-ray"]; validRay.MatchString(ray) {
		r.CFRay = ray
	}
	return response{r, model.RetryAfter(h["retry-after"]), h["refresh"] != ""}
}

func (r response) contentError(code, message string) *model.Error {
	return &model.Error{Code: code, Message: message, URL: r.result.FinalURL, Status: 422,
		UpstreamStatus: r.result.Status, UpstreamStatusText: r.result.StatusText, CFRay: r.result.CFRay, RetryAfterMs: r.wait}
}

func (r response) httpError(maxDelay int) *model.Error {
	out := r.contentError("UPSTREAM_HTTP_ERROR", fmt.Sprintf("Failed to load page: %d %s", r.result.Status, r.result.StatusText))
	out.Status = 502
	switch r.result.Status {
	case 403:
		out.Code = "SITE_BLOCKED"
	case 429:
		out.Code = "SITE_RATE_LIMITED"
	case 500, 502, 503, 504, 522:
		out.Retryable = r.wait == nil || *r.wait <= int64(maxDelay)
	}
	return out
}

func (c *capture) abort(id fetch.RequestID) error {
	return c.send("Fetch.failRequest", fetch.FailRequestParams{RequestID: id, ErrorReason: "BlockedByClient"}, nil)
}
func (c *capture) resume(id fetch.RequestID) error {
	return c.send("Fetch.continueRequest", fetch.ContinueRequestParams{RequestID: id}, nil)
}

// Keep only the registrable domain of a blocked read-only script request.
// The suffix lookup uses an embedded list, without resolving the hostname.
func (c *capture) noteBlockedScript(raw, method string) {
	c.reportEvents.BlockedScripts++
	sites := c.reportEvents.BlockedScriptSites
	if len(sites) >= 8 || method != "GET" && method != "HEAD" {
		return
	}
	host, ok := strings.CutPrefix(model.CanonicalOrigin(raw), "https://")
	if !ok || len(host) > 253 || strings.ContainsAny(host, ":[]") {
		return
	}
	if _, icann := publicsuffix.PublicSuffix(host); !icann {
		return
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err == nil && !slices.Contains(sites, site) {
		c.reportEvents.BlockedScriptSites = append(sites, site)
	}
}

func (c *capture) request(e *fetch.EventRequestPaused, main bool) error {
	raw := e.Request.URL
	if main && c.replay != nil {
		if raw != c.replayURL {
			return errors.New("unexpected document while delivering local response")
		}
		params := c.replay
		c.replay = nil
		params.RequestID = e.RequestID
		return c.send("Fetch.fulfillRequest", params, nil)
	}
	if main && c.transfer != nil {
		return c.abort(e.RequestID)
	}
	// Internal reports authorize one document and read-only assets. The local
	// replay above fulfills a captured response without sending a second request.
	if c.hooks.Diagnostic {
		if main {
			if c.diagnosticStarted || raw != c.req.URL || e.Request.Method != "GET" {
				return &model.Error{Code: "TARGET_NOT_ALLOWED", Status: 400, Message: "Unexpected diagnostic navigation"}
			}
			c.diagnosticStarted = true
		} else if (e.Request.Method != "GET" && e.Request.Method != "HEAD") || !slices.Contains(c.req.AllowedOrigins, model.CanonicalOrigin(raw)) {
			if e.ResourceType == "Script" {
				c.noteBlockedScript(raw, e.Request.Method)
			}
			return c.abort(e.RequestID)
		}
	}
	c.observe("requested", 0, raw)
	if slices.Contains(c.session.cfg.BlockedResourceTypes, strings.ToLower(string(e.ResourceType))) {
		return c.abort(e.RequestID)
	}
	if main {
		if err := c.hooks.Navigation(raw); err != nil {
			return err
		}
	} else if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		if c.denied[raw] || c.denied[model.CanonicalOrigin(raw)] || !c.hooks.Resource(raw) {
			return c.abort(e.RequestID)
		}
	}
	return c.resume(e.RequestID)
}

func (c *capture) paused(e *fetch.EventRequestPaused) error {
	if e.Request == nil {
		return errors.New("missing intercepted request")
	}
	main := e.ResourceType == "Document" && e.FrameID == c.frame
	status := int(e.ResponseStatusCode)
	if e.ResponseErrorReason != "" {
		if main && c.transfer != nil {
			return c.abort(e.RequestID)
		}
		return c.resume(e.RequestID)
	}
	if status == 0 {
		return c.request(e, main)
	}
	h := map[string]string{}
	for _, v := range e.ResponseHeaders {
		h[strings.ToLower(v.Name)] = v.Value
	}
	raw := e.Request.URL
	r := readResponse(raw+e.Request.URLFragment, status, e.ResponseStatusText, h, c.started)
	c.observe("responses", status, raw)
	if status >= 400 {
		if e.ResourceType == "Script" {
			c.reportEvents.FailedScripts++
		}
		c.observe("httpErrors", status, raw)
	}
	if main {
		if c.hooks.MainResponse != nil {
			c.hooks.MainResponse(status, r.result.StatusText, r.result.CFRay)
		}
		c.observe("main", status, raw)
		c.main = r
		c.pending = nil
		if status >= 400 {
			// A stalled body must not convert a denial to a transport retry.
			c.pending = r.httpError(c.session.cfg.MaxRetryDelayMs)
			c.pending.Incomplete = true
			c.pending.Retryable = false
		}
	}
	var refusal *model.Error
	if h["cf-mitigated"] == "challenge" {
		refusal = r.challenge()
	} else if status == 403 || status == 429 || (!main && status >= 400 && r.wait != nil) {
		refusal = r.httpError(c.session.cfg.MaxRetryDelayMs)
	}
	if refusal != nil {
		if main {
			return refusal
		}
		c.denied[raw] = true
		if status == 429 || refusal.Code == "SITE_CHALLENGE" || r.wait != nil && *r.wait > 0 {
			c.denied[model.CanonicalOrigin(raw)] = true
		}
		if err := c.hooks.OnError(raw, refusal); err != nil {
			return err
		}
		return c.abort(e.RequestID)
	}
	redirect := h["location"] != "" && (status == 301 || status == 302 || status == 303 || status == 307 || status == 308)
	if r.wait != nil && *r.wait > 0 {
		to := ""
		if redirect {
			if u, err := url.Parse(raw); err == nil {
				if next, err := u.Parse(h["location"]); err == nil {
					to = next.String()
				}
			}
		}
		if err := c.hooks.RetryAfter(raw, to, *r.wait, main); err != nil {
			return err
		}
		if redirect {
			if to == "" {
				return errors.New("invalid redirect destination")
			}
			// Never overflow time.Duration, even on a many-digit server delay.
			delay := time.Duration(min(*r.wait, int64(model.MaxSafeInteger)/1000)) * time.Millisecond
			c.delayRedirect(e.RequestID, delay)
			return nil
		}
	}
	jsonMode := c.req.ResponseType == "json"
	direct := jsonMode || validImage.MatchString(r.result.ContentType)
	if main && direct && status >= 200 && status < 300 {
		_, partial := h["content-range"]
		if status == 204 || status == 205 || status == 206 || partial {
			if jsonMode {
				return r.contentError("CONTENT_MISMATCH", "Missing or incomplete JSON document")
			}
			return r.contentError("CONTENT_MISMATCH", "Missing or incomplete image")
		}
	}
	if !main || status < 200 || status == 204 || status == 205 || status == 304 || redirect {
		return c.resume(e.RequestID)
	}
	if direct {
		c.setPhase("response-body")
		// A stalled download cannot satisfy an HTML selector. Keep this
		// terminal fallback while checking a complete body for a challenge.
		if status < 300 && c.req.ExpectedSelector != "" {
			c.pending = r.contentError("CONTENT_MISMATCH", "A download cannot satisfy an HTML selector")
		}
	}
	length, err := strconv.ParseUint(h["content-length"], 10, 63)
	encoding := h["content-encoding"]
	if err != nil || h["transfer-encoding"] != "" || (!jsonMode && encoding != "" && encoding != "identity") {
		return c.beginDownload(e, r, encoding)
	}
	if length > model.MaxDocumentBytes {
		return r.contentError("CONTENT_TOO_LARGE", tooLarge.Error())
	}
	data, err := c.stream(e.RequestID, int(length))
	if err != nil {
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		if errors.Is(err, tooLarge) {
			return r.contentError("CONTENT_TOO_LARGE", tooLarge.Error())
		}
		return r.contentError("CONTENT_MISMATCH", "The response is incomplete")
	}
	return c.deliver(e, r, encoding, data, false)
}

// The browser must never navigate to the original SVG or execute its scripts.
// Returning the bytes directly also preserves whitespace and numeric JSON spelling.
func (c *capture) deliver(e *fetch.EventRequestPaused, r response, encoding string, b []byte, local bool) error {
	jsonMode := c.req.ResponseType == "json"
	status := r.result.Status
	if jsonMode || validImage.MatchString(r.result.ContentType) {
		if jsonMode {
			decoded, err := decodeJSON(b, encoding)
			if errors.Is(err, tooLarge) {
				return r.contentError("CONTENT_TOO_LARGE", err.Error())
			}
			if err != nil {
				return r.contentError("CONTENT_MISMATCH", invalidEncoding.Error())
			}
			b = decoded
			if !utf8.Valid(b) || !json.Valid(b) {
				if _, err := r.checkedDocument(bytes.NewReader(b)); err != nil {
					return err
				}
				if status < 300 {
					return r.contentError("CONTENT_MISMATCH", "Expected a valid UTF-8 JSON response")
				}
			}
			r.result.ContentType = "application/json"
		} else {
			if r.result.ContentType == "image/svg+xml" || bytes.HasPrefix(bytes.TrimLeftFunc(b, documentSpace), []byte("<")) {
				if _, err := r.checkedDocument(bytes.NewReader(b)); err != nil {
					return err
				}
			}
			if len(b) == 0 && status < 300 {
				return r.contentError("CONTENT_MISMATCH", "The image response is empty")
			}
		}
		if status >= 300 {
			return r.httpError(c.session.cfg.MaxRetryDelayMs)
		}
		if c.pending != nil {
			return c.pending
		}
		r.result.Content = b
		c.direct = &r.result
		return nil
	}
	// Both transfer paths verified completion before reaching deliver.
	// Chromium rejects empty HTTP error pages before committing a document.
	if len(b) == 0 && status >= 300 {
		return r.httpError(c.session.cfg.MaxRetryDelayMs)
	}
	headers := make([]*fetch.HeaderEntry, 0, len(e.ResponseHeaders)+1)
	for _, h := range e.ResponseHeaders {
		switch strings.ToLower(h.Name) {
		case "content-length", "transfer-encoding", "content-encoding":
			continue
		}
		headers = append(headers, h)
	}
	policy := "sandbox allow-same-origin allow-forms allow-modals allow-downloads allow-pointer-lock allow-presentation allow-orientation-lock allow-top-navigation allow-scripts"
	if status >= 300 {
		policy = "default-src 'none'; sandbox"
	}
	headers = append(headers, &fetch.HeaderEntry{Name: "Content-Security-Policy", Value: policy})
	phrase := e.ResponseStatusText
	if phrase == "" {
		phrase = " "
	}
	params := fetch.FulfillRequestParams{RequestID: e.RequestID, ResponseCode: int64(status), ResponsePhrase: phrase, ResponseHeaders: headers, Body: b}
	if local {
		c.replay = &params
		c.replayURL = e.Request.URL
		c.navigate(r.result.FinalURL)
		return nil
	}
	if len(b) == 0 {
		// cdproto omits empty bodies. After takeResponseBodyAsStream the
		// protocol requires an explicit body, including a zero-byte one.
		return c.send("Fetch.fulfillRequest", struct {
			fetch.FulfillRequestParams
			Body string `json:"body"`
		}{params, ""}, nil)
	}
	return c.send("Fetch.fulfillRequest", params, nil)
}
