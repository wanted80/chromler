package browser

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

// One goroutine processes the ordered event stream, including all policy writes.
// CDP callbacks must not issue commands because they share the connection reader.
type capture struct {
	session               *Session
	target                cdp.Session
	ctx                   context.Context
	attempt               context.Context
	navigationCtx         context.Context
	req                   model.Request
	hooks                 model.Hooks
	phase                 string
	frame                 cdp.FrameID
	events                chan any
	tasks                 sync.WaitGroup
	inFlight              map[network.RequestID]bool
	denied                map[string]bool
	docs                  map[cdp.LoaderID]response
	main                  response
	pending               *model.Error
	started, lastActivity time.Time
	direct                *model.Result
	transfer              *download
	replay                *fetch.FulfillRequestParams
	replayURL             string
	navigation            int
	committed             cdp.LoaderID
	loading               cdp.LoaderID
	loadingRequest        network.RequestID
	ready, loaded         bool
	diagnosticStarted     bool
	reportEvents          model.ReportEvents
}

type response struct {
	result  model.Result
	wait    *int64
	refresh bool
}

func newCapture(s *Session, ctx context.Context, t cdp.Session, req model.Request, hooks model.Hooks) *capture {
	return &capture{session: s, target: t, ctx: ctx, req: req, hooks: hooks, events: make(chan any, 1024),
		inFlight: make(map[network.RequestID]bool), denied: make(map[string]bool), docs: make(map[cdp.LoaderID]response)}
}

func (c *capture) setPhase(phase string) {
	c.phase = phase
	c.hooks.Phase(phase)
}

func (c *capture) observe(kind string, status int, raw string) {
	if c.hooks.Observe != nil {
		c.hooks.Observe(kind, status, raw)
	}
}

func (c *capture) send(method string, params, result any) error {
	return c.session.send(c.ctx, c.target, method, params, result)
}

func (c *capture) frameInfo() (*cdp.Frame, error) {
	var tree page.GetFrameTreeResult
	if err := c.send("Page.getFrameTree", nil, &tree); err != nil {
		return nil, err
	}
	if tree.FrameTree == nil || tree.FrameTree.Frame == nil {
		return nil, errors.New("missing main frame")
	}
	return tree.FrameTree.Frame, nil
}

type navigationResult struct {
	sequence  int
	errorText string
	download  bool
	err       error
}

// Page.navigate can wait for Fetch commands and download completion. Always
// keep handling paused requests while it is outstanding.
func (c *capture) navigate(raw string) {
	c.navigation++
	ctx, sequence := c.ctx, c.navigation
	c.tasks.Go(func() {
		var result page.NavigateResult
		err := c.session.send(ctx, c.target, "Page.navigate", page.NavigateParams{URL: raw}, &result)
		select {
		case c.events <- navigationResult{sequence, result.ErrorText, result.IsDownload, err}:
		case <-ctx.Done():
		}
	})
}

type redirectReady struct{ id fetch.RequestID }

// Keep processing other responses (including denials) while a redirect is
// paused. A delayed subresource must not extend the document's own budget.
func (c *capture) delayRedirect(id fetch.RequestID, delay time.Duration) {
	ctx := c.ctx
	c.tasks.Go(func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		select {
		case <-ctx.Done():
		case c.events <- redirectReady{id}:
		}
	})
}

func (c *capture) failure(err error) error {
	if isPolicyError(err) {
		return err
	}
	if c.pending != nil {
		return c.pending
	}
	// A browser disconnect during a download may arrive before the
	// cancellation event. Never accept or retry the partial response.
	if c.transfer != nil && c.transfer.guid != "" && !c.session.Connected() {
		return c.transfer.response.contentError("CONTENT_MISMATCH", "The response is incomplete")
	}
	if cause := context.Cause(c.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	failure := failed(c.phase, err)
	failure.UpstreamStatus = c.main.result.Status
	failure.UpstreamStatusText = c.main.result.StatusText
	failure.CFRay = c.main.result.CFRay
	failure.URL = c.main.result.FinalURL
	failure.RetryAfterMs = c.main.wait
	return failure
}

func (c *capture) run(cancel context.CancelCauseFunc) (out model.Result, err error) {
	ctx, stopTasks := context.WithCancel(c.ctx)
	c.ctx = ctx
	defer c.tasks.Wait()
	defer stopTasks()
	c.setPhase("configuration")
	defer func() {
		out.ReportEvents = c.reportEvents
		if err != nil {
			err = c.failure(err)
			if failure, ok := err.(*model.Error); ok && failure.Phase == "" {
				failure.Phase = c.phase
			}
		}
		if c.transfer != nil {
			c.endDownload()
		}
	}()
	frame, err := c.frameInfo()
	if err != nil {
		return out, err
	}
	c.frame = frame.ID
	listener := c.listener(cancel)
	for _, listen := range []func(context.Context, func(any)) error{chromedp.Listen, chromedp.ListenBrowser} {
		if err = listen(c.ctx, listener); err != nil {
			return out, err
		}
	}
	if err = c.send("Fetch.enable", fetch.EnableParams{Patterns: []*fetch.RequestPattern{{RequestStage: "Request"}, {RequestStage: "Response"}}}, nil); err != nil {
		return out, err
	}
	return c.load()
}

func (c *capture) listener(cancel context.CancelCauseFunc) func(any) {
	return func(e any) {
		switch e.(type) {
		case *network.EventRequestWillBeSent, *network.EventResponseReceived, *network.EventLoadingFinished, *network.EventLoadingFailed, *page.EventLifecycleEvent, *page.EventFrameNavigated, *fetch.EventRequestPaused, *cdb.EventDownloadWillBegin, *cdb.EventDownloadProgress, *runtime.EventExceptionThrown:
		default:
			return
		}
		select {
		case c.events <- e:
		default:
			cancel(errors.New("browser event buffer exhausted"))
		}
	}
}

func (c *capture) load() (out model.Result, err error) {
	c.setPhase("navigation")
	c.attempt = c.ctx
	nav, stop := context.WithTimeout(c.attempt, ms(c.req.TimeoutMs))
	defer stop()
	c.ctx, c.navigationCtx = nav, nav
	c.started = time.Now()
	c.lastActivity = c.started
	c.navigate(c.req.URL)
	for !c.ready && c.direct == nil {
		if err = c.next(nil); err != nil {
			return out, err
		}
	}
	if c.direct != nil {
		return *c.direct, nil
	}
	c.ctx = c.attempt
	if c.req.ResponseType == "json" {
		return out, c.main.contentError("CONTENT_MISMATCH", "Missing original JSON response")
	}
	return c.render()
}

func (c *capture) next(tick <-chan time.Time) error {
	select {
	case <-c.ctx.Done():
		return context.Cause(c.ctx)
	case <-tick:
		return nil
	case e := <-c.events:
		return c.event(e)
	}
}

// Network idle counts a request until its response headers or a terminal
// event, whichever comes first. A streaming body can remain open indefinitely.
func (c *capture) settled(id network.RequestID) {
	if c.inFlight[id] {
		delete(c.inFlight, id)
		c.lastActivity = time.Now()
	}
}

func (c *capture) event(event any) error {
	switch e := event.(type) {
	case redirectReady:
		return c.resume(e.id)
	case navigationResult:
		if e.sequence != c.navigation {
			return nil
		}
		if e.err != nil {
			return e.err
		}
		if e.download || e.errorText == "net::ERR_ABORTED" {
			if c.transfer != nil || c.direct != nil {
				return nil
			}
		}
		if e.errorText != "" {
			return errors.New(e.errorText)
		}
	case *network.EventRequestWillBeSent:
		c.lastActivity = time.Now()
		c.inFlight[e.RequestID] = true
		if e.Type == "Document" && e.FrameID == c.frame {
			// A replacement and its local replay share the original navigation
			// budget. The intervening download abort is not a document commit.
			c.loading, c.loadingRequest, c.ctx = e.LoaderID, e.RequestID, c.navigationCtx
			if e.RedirectResponse == nil && c.replay == nil {
				c.started = c.lastActivity
				c.pending = nil
				c.main = response{}
			}
		}
	case *network.EventLoadingFinished:
		c.settled(e.RequestID)
	case *network.EventLoadingFailed:
		c.observe("failed", 0, "")
		c.settled(e.RequestID)
		// Chromium aborts 204/205 navigations without committing a new
		// document. Only resolve the matching replacement, never the abort
		// of a download or a superseded request.
		status := c.docs[c.loading].result.Status
		if c.ready && c.loading != "" && c.loadingRequest == e.RequestID &&
			e.ErrorText == "net::ERR_ABORTED" && (status == 204 || status == 205) {
			c.loading, c.ctx = "", c.attempt
			c.main = c.docs[c.committed]
		}
	case *network.EventResponseReceived:
		c.settled(e.RequestID)
		if e.Type == "Document" && e.FrameID == c.frame && e.Response != nil {
			current := c.main
			if current.result.Status == 0 {
				h := map[string]string{}
				for k, v := range e.Response.Headers {
					if x, ok := v.(string); ok {
						h[strings.ToLower(k)] = x
					}
				}
				current = readResponse(e.Response.URL, int(e.Response.Status), e.Response.StatusText, h, c.started)
			}
			c.docs[e.LoaderID] = current
		}
	case *page.EventFrameNavigated:
		if e.Frame != nil && e.Frame.ID == c.frame {
			c.committed = e.Frame.LoaderID
			c.loaded = false
		}
	case *page.EventLifecycleEvent:
		if e.FrameID == c.frame && e.LoaderID == c.committed && c.committed != "" {
			if e.Name == "DOMContentLoaded" && e.LoaderID == c.loading {
				c.loading, c.ctx = "", c.attempt
				c.ready = true
			}
			if e.Name == "load" {
				c.loaded = true
			}
		}
	case *fetch.EventRequestPaused:
		if err := c.paused(e); err != nil {
			_ = c.abort(e.RequestID)
			return err
		}
	case *cdb.EventDownloadWillBegin:
		if d := c.transfer; d != nil && d.guid == "" && e.FrameID == c.frame && e.URL == d.response.result.FinalURL {
			d.guid = e.GUID
		}
	case *cdb.EventDownloadProgress:
		return c.progress(e)
	case *runtime.EventExceptionThrown:
		c.reportEvents.PageErrors++
		c.observe("pageErrors", 0, "")
	}
	return nil
}

func isPolicyError(err error) bool { var e *model.Error; return errors.As(err, &e) }

var networkError = regexp.MustCompile(`^net::ERR_[A-Z_]+$`)

func failed(phase string, err error) *model.Error {
	message := "Chromium operation failed"
	retry := phase == "browser-context" || phase == "page-creation"
	if errors.Is(err, context.DeadlineExceeded) {
		message = "Chromium timed out during " + phase
		retry = true
	} else if networkError.MatchString(err.Error()) {
		message = err.Error()
		switch message {
		case "net::ERR_CONNECTION_RESET", "net::ERR_CONNECTION_CLOSED", "net::ERR_TIMED_OUT", "net::ERR_NETWORK_CHANGED":
			retry = true
		}
	}
	return &model.Error{Code: "CRAWL_FAILED", Status: 502, Message: message, Phase: phase, Retryable: retry}
}
