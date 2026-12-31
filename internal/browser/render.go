package browser

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

var deniedHeading = regexp.MustCompile(`(?i)^(access denied|just a moment(?:\.\.\.)?|attention required!?|verify (?:that )?you are human|robot or human\??|pardon our interruption|request (?:blocked|rejected))$`)

var (
	titleSelector     = cascadia.MustCompile("title")
	headingSelector   = cascadia.MustCompile("h1")
	challengeSelector = cascadia.MustCompile(`#challenge-form, #cf-challenge-running, #px-captcha, form[action*="/cdn-cgi/challenge-platform/"]`)
)

func (r response) challenge() *model.Error {
	return r.contentError("SITE_CHALLENGE", "The site returned a browser challenge; stop requests and review access with the site operator")
}

// JavaScript trim and whitespace matching include the byte order mark.
func documentSpace(r rune) bool { return r == '\uFEFF' || unicode.IsSpace(r) }

func (r response) checkedDocument(data io.Reader) (*goquery.Document, error) {
	doc, err := goquery.NewDocumentFromReader(data)
	if err != nil {
		return nil, r.contentError("CONTENT_MISMATCH", "Could not read the HTML document")
	}
	if deniedHeading.MatchString(strings.TrimFunc(doc.FindMatcher(titleSelector).Text(), documentSpace)) ||
		deniedHeading.MatchString(strings.TrimFunc(doc.FindMatcher(goquery.SingleMatcher(headingSelector)).Text(), documentSpace)) ||
		doc.FindMatcher(goquery.SingleMatcher(challengeSelector)).Length() > 0 {
		return nil, r.challenge()
	}
	return doc, nil
}

func selectorMismatch(doc *goquery.Document, selector string) string {
	if selector != "" {
		match, err := matchesSelector(doc, selector)
		if err != nil {
			return "The expected content selector is invalid"
		}
		if !match {
			return "The page does not contain the expected content"
		}
	}
	return ""
}

// Match document serialization including the doctype and top-level comments.
// Return null from the renderer before sending an obviously oversized string.
var serializeDocument = `(()=>{
 const html=Array.from(document.childNodes,n=>n===document.documentElement?n.outerHTML:new XMLSerializer().serializeToString(n)).join("");
 return html.length>` + strconv.Itoa(model.MaxDocumentBytes) + `?null:html;
})()`

func (c *capture) html() (string, error) {
	ctx, cancel := context.WithTimeout(c.ctx, ms(c.session.cfg.DocumentTimeoutMs))
	defer cancel()
	data, err := chromedp.Run(ctx, chromedp.Evaluate[*string](serializeDocument))
	if err != nil {
		return "", err
	}
	if data == nil || len(*data) > model.MaxDocumentBytes {
		return "", c.main.contentError("CONTENT_TOO_LARGE", tooLarge.Error())
	}
	return *data, nil
}

func (c *capture) wait(optional int, networkIdle bool) error {
	loader := c.committed
	start := time.Now()
	deadline := start.Add(ms(optional))
	if networkIdle {
		// Time spent running scripts before this phase is not quiet time.
		c.lastActivity = start
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for c.direct == nil && c.committed == loader {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		if networkIdle {
			if len(c.inFlight) == 0 {
				idle := ms(c.session.cfg.NetworkIdleTimeMs) - time.Since(c.lastActivity)
				if idle <= 0 {
					return nil
				}
				remaining = min(remaining, idle)
			}
		} else if c.loaded {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(remaining)
		} else {
			timer.Reset(remaining)
		}
		err := c.next(timer.C)
		if err != nil {
			return err
		}
	}
	return nil
}

// Operator expressions are selected by internal code, never supplied by /crawl.
func (c *capture) readyForReport() (bool, error) {
	for c.direct == nil {
		done, err := chromedp.Run(c.ctx, chromedp.Evaluate[bool](c.hooks.ReadyExpression))
		if err != nil {
			return false, err
		}
		if done {
			return true, nil
		}
		// Reserve the processing allowance for validating the final document.
		// A partial diagnostic must remain distinguishable from a ready report.
		if c.hooks.Diagnostic && time.Since(c.started) >= ms(c.req.TimeoutMs) {
			return false, nil
		}
		if err = c.next(time.After(100 * time.Millisecond)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (c *capture) render() (model.Result, error) {
	var empty model.Result
	c.setPhase("initial-content")
	initial, err := c.html()
	if err != nil {
		return empty, err
	}
	r := c.main
	doc, err := r.checkedDocument(strings.NewReader(initial))
	if err != nil {
		return empty, err
	}
	if r.result.Status >= 400 {
		return empty, r.httpError(c.session.cfg.MaxRetryDelayMs)
	}
	// Keep only the selector result while waiting. A late script can still
	// add the requested element, remove it or replace the entire page.
	mismatch := selectorMismatch(doc, c.req.ExpectedSelector)
	// Each committed replacement gets its own settling interval. Its transfer
	// still uses the original navigation deadline and the same attempt budget.
	for c.direct == nil {
		loader := c.committed
		c.setPhase("dom-ready")
		if err = c.wait(c.session.cfg.DocumentTimeoutMs, false); err != nil {
			return empty, err
		}
		if c.committed == loader && (r.result.ContentType != "application/json" || c.req.ExpectedSelector != "" || r.refresh || c.hooks.ReadyExpression != "") {
			c.setPhase("network-idle")
			if err = c.wait(c.session.cfg.NetworkIdleTimeoutMs, true); err != nil {
				return empty, err
			}
		}
		// Optional settling can end while a replacement is still transferring.
		for c.loading != "" && c.direct == nil {
			if err = c.next(nil); err != nil {
				return empty, err
			}
		}
		if c.committed == loader {
			break
		}
		r = c.main
	}
	ready := true
	if c.hooks.ReadyExpression != "" {
		c.setPhase("page-ready")
		if ready, err = c.readyForReport(); err != nil {
			return empty, err
		}
	}
	if c.direct != nil {
		return *c.direct, nil
	}
	c.setPhase("final-content")
	before, err := c.frameInfo()
	if err != nil {
		return empty, err
	}
	body, err := c.html()
	if err != nil {
		return empty, err
	}
	after, err := c.frameInfo()
	if err != nil {
		return empty, err
	}
	if before.LoaderID != after.LoaderID || before.URL != after.URL || before.URLFragment != after.URLFragment {
		return empty, errors.New("main document changed during capture")
	}
	r, ok := c.docs[after.LoaderID]
	if !ok {
		return empty, errors.New("missing response for committed document")
	}
	c.setPhase("validation")
	// Reuse validation only for byte-identical snapshots of this capture.
	// Response status and errors always belong to the committed loader.
	if body != initial {
		doc, err := r.checkedDocument(strings.NewReader(body))
		if err != nil {
			return empty, err
		}
		mismatch = selectorMismatch(doc, c.req.ExpectedSelector)
	}
	if r.result.Status != 304 && (r.result.Status < 200 || r.result.Status >= 300) {
		return empty, r.httpError(c.session.cfg.MaxRetryDelayMs)
	}
	if mismatch != "" {
		return empty, r.contentError("CONTENT_MISMATCH", mismatch)
	}
	if err = c.ctx.Err(); err != nil {
		return empty, err
	}
	r.result.Content = []byte(body)
	r.result.ContentType = "text/html"
	r.result.FinalURL = after.URL + after.URLFragment
	if !ready {
		e := r.contentError("DIAGNOSTIC_NOT_READY", "The diagnostic report did not finish in time")
		e.Phase = "page-ready"
		return r.result, e
	}
	return r.result, nil
}
