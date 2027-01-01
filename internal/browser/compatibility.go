package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

type observation struct {
	UA, Locale, IntlLocale, Timezone, Platform string
	Languages                                  []string
	Display                                    []float64
	Rendered, WebGL, WebGL2                    bool
	CanvasOnly, WebGLFailed                    bool
	Headers                                    struct{ UA, Language, Hints, Platform string }
	Hints                                      struct {
		Architecture, Bitness, Platform, PlatformVersion string
		FullVersionList                                  []struct{ Brand, Version string }
	}
}

// Read the page's actual Chromium settings only on the private fixture.
const readSettings = graphicsProbe + "\n" + `async function describe() {
 const intl=Intl.DateTimeFormat().resolvedOptions()
 const hints=await navigator.userAgentData?.getHighEntropyValues(["architecture","bitness","platform","platformVersion","fullVersionList"])
 const display=typeof window==="undefined"?null:[outerWidth,outerHeight,innerWidth,innerHeight,screen.width,screen.height,screenX,screenY,devicePixelRatio]
 return {display,locale:navigator.language,intlLocale:intl.locale,timezone:intl.timeZone,languages:navigator.languages,platform:navigator.platform,ua:navigator.userAgent,hints,
  ...readGraphics()}
}`

const probeReady = `Boolean(document.getElementById("result")?.textContent)`

// A missing context (null) is different from a failed pixel check (false).
// Keep these reads confined to our own small fixture.
const graphicsProbe = `function canvasContext(api) {
 const canvas=typeof document==="undefined"?new OffscreenCanvas(2,2):document.createElement("canvas")
 canvas.width=canvas.height=2
 return canvas.getContext(api)
}
function checkCanvas() {
 const ctx=canvasContext("2d")
 if(!ctx)return false
 ctx.fillStyle="#ff0000"
 ctx.fillRect(0,0,1,1)
 const [r,g,b,a]=ctx.getImageData(0,0,1,1).data
 return r===255&&g===0&&b===0&&a===255
}
function drawPixel(api) {
 const gl=canvasContext(api)
 if(!gl)return null
 const pixel=new Uint8Array(4)
 for(const green of [0,1]){
  gl.clearColor(1-green,green,0,1)
  gl.clear(gl.COLOR_BUFFER_BIT)
  gl.readPixels(0,0,1,1,gl.RGBA,gl.UNSIGNED_BYTE,pixel)
  if(gl.isContextLost()||gl.getError()!==gl.NO_ERROR||
    pixel[0]!==255*(1-green)||pixel[1]!==255*green||pixel[2]!==0||pixel[3]!==255)return false
 }
 return true
}
function readGraphics() {
 const webgl=drawPixel("webgl"),webgl2=drawPixel("webgl2")
 return {webgl,webgl2,webglFailed:webgl===false||webgl2===false,
  canvasOnly:webgl===null&&webgl2===null&&checkCanvas()}
}`

func probe(w http.ResponseWriter, r *http.Request) {
	headers, _ := json.Marshal(map[string]string{"ua": r.Header.Get("User-Agent"), "language": r.Header.Get("Accept-Language"), "hints": r.Header.Get("Sec-CH-UA"), "platform": strings.Trim(r.Header.Get("Sec-CH-UA-Platform"), "\"")})
	w.Header().Set("Content-Type", "text/html")
	fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><main id="result"></main><script>
 %s
 (async()=>{
 const main=document.querySelector("main")
 main.textContent=JSON.stringify({
  ...await describe(),headers:%s,
  rendered:document.documentElement.clientWidth>0&&main.getBoundingClientRect().width>0
 })
 })()</script>`, readSettings, headers)
}

func (o observation) configured(p profile) bool {
	if o.Locale != p.country.Locale || o.IntlLocale != p.country.Locale || o.Timezone != p.country.TimezoneID ||
		!slices.Equal(o.Languages, p.languages()) || o.Platform != p.NavigatorPlatform ||
		o.Hints.Platform != p.UserAgent["platform"] || o.Hints.Architecture != p.UserAgent["architecture"] ||
		o.Hints.Bitness != p.UserAgent["bitness"] || o.Hints.PlatformVersion != p.UserAgent["platformVersion"] {
		return false
	}
	v := p.Viewport
	return slices.Equal(o.Display, []float64{float64(v.Width), float64(v.Height + 80), float64(v.Width), float64(v.Height),
		float64(p.Screen.Width), float64(p.Screen.Height), 0, 0, v.DeviceScaleFactor})
}

func (o observation) matches(version string) bool {
	major, _, _ := strings.Cut(version, ".")
	if !strings.Contains(o.UA, "Chrome/"+major+".") || o.UA != o.Headers.UA ||
		!strings.EqualFold(strings.Split(o.Headers.Language, ",")[0], o.Locale) ||
		o.Headers.Platform != o.Hints.Platform || !o.Rendered || !strings.Contains(o.Headers.Hints, `v="`+major+`"`) {
		return false
	}
	found := false
	for _, item := range o.Hints.FullVersionList {
		if item.Brand == "Chromium" || item.Brand == "Google Chrome" {
			if item.Version != version {
				return false
			}
			found = true
		}
	}
	return found
}

// Compatible runs the browser update gate against a private loopback document.
// The browser's blank root tab has no configured emulation. Compare it to a
// normal job before activating a new build.
func Compatible(ctx context.Context, cfg config.Browser, country model.Country) error {
	_, err := Probe(ctx, cfg, country)
	return err
}

type Compatibility struct {
	Version    string `json:"version"`
	WebGL      bool   `json:"webgl"`
	WebGL2     bool   `json:"webgl2"`
	CanvasOnly bool   `json:"canvasOnly"`
}

// Probe starts a separate browser on the same local fixture used for activation.
func Probe(ctx context.Context, cfg config.Browser, country model.Country) (Compatibility, error) {
	fixture := httptest.NewServer(http.HandlerFunc(probe))
	defer fixture.Close()
	session, err := New(ctx, cfg, country)
	if err != nil {
		return Compatibility{}, err
	}
	defer session.Close()
	seen, err := session.checkCompatibility(ctx, fixture.URL)
	return Compatibility{session.version, seen.WebGL, seen.WebGL2, seen.CanvasOnly}, err
}

func probePolicy(url string) model.Hooks {
	fail := func() error { return errors.New("browser compatibility fixture produced an unexpected request") }
	return model.Hooks{
		Navigation: func(raw string) error {
			if raw != url && raw != url+"/" {
				return fail()
			}
			return nil
		},
		Resource:        func(string) bool { return false },
		RetryAfter:      func(string, string, int64, bool) error { return fail() },
		OnError:         func(string, *model.Error) error { return fail() },
		ReadyExpression: probeReady,
	}
}

func (s *Session) checkCompatibility(ctx context.Context, url string) (observation, error) {
	check, cancel := context.WithTimeout(s.ctx, ms(s.cfg.DocumentTimeoutMs))
	stop := context.AfterFunc(ctx, cancel)
	defer func() { stop(); cancel() }()
	if err := chromedp.Do(check, chromedp.Navigate(url)); err != nil {
		return observation{}, err
	}
	var native observation
	err := waitForBrowser(check, func() (bool, error) {
		raw, err := chromedp.Run(check, chromedp.Evaluate[string](`document.getElementById("result").textContent`))
		if err != nil || raw == "" {
			return false, err
		}
		return true, json.Unmarshal([]byte(raw), &native)
	})
	if err != nil {
		return observation{}, err
	}
	result, err := s.Crawl(ctx, model.Request{URL: url, TimeoutMs: s.cfg.DocumentTimeoutMs, ExpectedSelector: "#result"}, probePolicy(url))
	if err != nil {
		return observation{}, err
	}
	return native, s.compareProbe(native, bytes.NewReader(result.Content))
}

func (s *Session) compareProbe(native observation, content io.Reader) error {
	doc, err := goquery.NewDocumentFromReader(content)
	if err != nil {
		return err
	}
	var actual observation
	if err = json.Unmarshal([]byte(doc.Find("#result").Text()), &actual); err != nil {
		return err
	}
	if !native.matches(s.version) || !actual.matches(s.version) || !actual.configured(s.profile) ||
		s.cfg.OS == "native" && native.Hints.Platform != actual.Hints.Platform {
		return &model.Error{Code: "BROWSER_INCOMPATIBLE", Message: "Browser runtime, headers, locale or layout failed the compatibility check", Status: 503}
	}
	return checkGraphics(s.graphicsRequest, native, actual)
}

// Automatic rendering can run without WebGL. Explicit graphics backends
// must still provide it, and a broken framebuffer always fails the check.
func checkGraphics(mode string, native, actual observation) error {
	if native.WebGLFailed || actual.WebGLFailed || native.WebGL != actual.WebGL || native.WebGL2 != actual.WebGL2 ||
		!native.WebGL && (mode != "auto" || native.WebGL2) {
		return &model.Error{Code: "BROWSER_WEBGL_FAILED", Message: "WebGL rendering failed the browser compatibility check", Status: 503}
	}
	if !native.WebGL && (!native.CanvasOnly || !actual.CanvasOnly) {
		return &model.Error{Code: "BROWSER_CANVAS_FAILED", Message: "2D canvas rendering failed the browser compatibility check", Status: 503}
	}
	return nil
}
