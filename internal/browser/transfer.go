package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	cdb "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/fetch"
	cdio "github.com/chromedp/cdproto/io"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/model"
)

func (c *capture) stream(id fetch.RequestID, expected int) ([]byte, error) {
	var open fetch.TakeResponseBodyAsStreamResult
	if err := c.send("Fetch.takeResponseBodyAsStream", fetch.TakeResponseBodyAsStreamParams{RequestID: id}, &open); err != nil {
		return nil, err
	}
	defer c.send("IO.close", cdio.CloseParams{Handle: open.Stream}, nil)
	body := make([]byte, 0, expected)
	for {
		var chunk cdio.ReadResult
		if err := c.send("IO.read", cdio.ReadParams{Handle: open.Stream, Size: 64 << 10}, &chunk); err != nil {
			return nil, err
		}
		if len(body)+len(chunk.Data) > model.MaxDocumentBytes {
			return nil, tooLarge
		}
		body = append(body, chunk.Data...)
		if chunk.EOF {
			if len(body) != expected {
				return nil, errors.New("response size mismatch")
			}
			return body, nil
		}
	}
}

type download struct {
	event                     *fetch.EventRequestPaused
	response                  response
	directory, encoding, guid string
}

// EOF alone does not distinguish an interrupted transfer from a complete
// chunked body. Capture the original response as an inert attachment. Only
// Chrome's explicit completed event authorizes a local replay or a download.
func (c *capture) beginDownload(e *fetch.EventRequestPaused, r response, encoding string) error {
	if c.transfer != nil {
		return errors.New("overlapping main document downloads")
	}
	dir, err := os.MkdirTemp("", "chromler-transfer-")
	if err != nil {
		return err
	}
	id := chromedp.FromContext(c.ctx).BrowserContextID
	if id == "" {
		os.RemoveAll(dir)
		return errors.New("missing isolated download context")
	}
	c.transfer = &download{event: e, response: r, directory: dir, encoding: encoding}
	if err = c.session.send(c.ctx, c.session.browser, "Browser.setDownloadBehavior", cdb.SetDownloadBehaviorParams{
		BrowserContextID: id, Behavior: "allowAndName", DownloadPath: dir, EventsEnabled: new(true),
	}, nil); err != nil {
		return err
	}
	return c.send("Fetch.continueResponse", fetch.ContinueResponseParams{RequestID: e.RequestID, ResponseCode: 200, ResponsePhrase: "OK", ResponseHeaders: []*fetch.HeaderEntry{{Name: "Content-Disposition", Value: "attachment"}}}, nil)
}

func (c *capture) endDownload() {
	d := c.transfer
	c.transfer = nil
	defer os.RemoveAll(d.directory)
	ctx, cancel := context.WithTimeout(c.session.ctx, ms(c.session.cfg.CloseTimeoutMs))
	defer cancel()
	id := chromedp.FromContext(c.ctx).BrowserContextID
	if d.guid != "" {
		_ = c.session.send(ctx, c.session.browser, "Browser.cancelDownload", cdb.CancelDownloadParams{GUID: d.guid, BrowserContextID: id}, nil)
	}
	if err := c.session.send(ctx, c.session.browser, "Browser.setDownloadBehavior", cdb.SetDownloadBehaviorParams{BrowserContextID: id, Behavior: "deny"}, nil); err != nil {
		_ = c.session.Close()
	}
}

var safeGUID = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)

func (c *capture) progress(e *cdb.EventDownloadProgress) error {
	d := c.transfer
	if d == nil || d.guid == "" || d.guid != e.GUID {
		return nil
	}
	if e.ReceivedBytes > model.MaxDocumentBytes {
		return d.response.contentError("CONTENT_TOO_LARGE", tooLarge.Error())
	}
	if e.State == "canceled" {
		return d.response.contentError("CONTENT_MISMATCH", "The response is incomplete")
	}
	if e.State != "completed" {
		return nil
	}
	if !safeGUID.MatchString(d.guid) {
		return errors.New("invalid transfer identifier")
	}
	f, err := os.Open(filepath.Join(d.directory, d.guid))
	if err != nil {
		return err
	}
	data, err := limitedRead(f, int(e.ReceivedBytes))
	f.Close()
	if errors.Is(err, tooLarge) {
		return d.response.contentError("CONTENT_TOO_LARGE", tooLarge.Error())
	}
	if err != nil {
		return err
	}
	d.guid = ""
	c.endDownload()
	return c.deliver(d.event, d.response, d.encoding, data, true)
}
