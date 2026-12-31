package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestNativeArchitecture(t *testing.T) {
	for goarch, want := range map[string]string{"amd64": "x86", "arm64": "arm"} {
		if got := nativeArchitecture(goarch); got != want {
			t.Errorf("nativeArchitecture(%q) = %q, want %q", goarch, got, want)
		}
	}
}

func TestInitialWindowDimensions(t *testing.T) {
	s := fixtureSession(t)
	// Execute the embedded script in a private blank tab with a synthetic
	// zero-sized window, without relying on Chromium's first-paint timing.
	ok, err := chromedp.Run(s.ctx, chromedp.Evaluate[bool](`(()=>{
	 const install = window => (`+profileScript+`)({
	   platform:navigator.platform, outerWidth:1440, outerHeight:900
	 })
	 const window = {}
	 window.top = window
	 const actual = {outerWidth:0,outerHeight:0}
	 for(const field of Object.keys(actual)) {
	   Object.defineProperty(window,field,{configurable:true,get(){
	     if(this !== window)throw new TypeError()
	     return actual[field]
	   }})
	 }
	 const old = Object.getOwnPropertyDescriptors(window)
	 install(window)
	 if(window.outerWidth!==1440 || window.outerHeight!==900)return false
	 const pending = Object.getOwnPropertyDescriptor(window,"outerWidth").get
	 const height = Object.getOwnPropertyDescriptor(window,"outerHeight").get
	 try{pending.call({});return false}catch(e){if(!(e instanceof TypeError))return false}
	 Object.defineProperty(window,"outerHeight",{value:777})
	 actual.outerWidth=1200
	 actual.outerHeight=880
	 if(window.outerWidth!==1200 || height.call(window)!==880 || window.outerHeight!==777)return false
	 if(Object.getOwnPropertyDescriptor(window,"outerWidth").get!==old.outerWidth.get)return false
	 install(window)
	 if(Object.getOwnPropertyDescriptor(window,"outerWidth").get!==old.outerWidth.get)return false
	 const fixed = Object.defineProperty({}, "outerWidth", {get(){return 0}})
	 fixed.top=fixed
	 install(fixed)
	 return fixed.outerWidth===0 && !Object.hasOwn(fixed,"outerHeight")
	})()`))
	if err != nil || !ok {
		t.Fatalf("document-start window fallback: %t %v", ok, err)
	}
}

// Sample both contexts synchronously, before the first script yields. A late
// change to the worker's settings must not make this test pass.
const profileProbe = readSettings + `
function inspectGL(api) {
 const canvas=typeof document==="undefined"?new OffscreenCanvas(2,2):document.createElement("canvas")
 const gl=canvas.getContext(api)
 if(!gl)return null
 const hidden=gl.getParameter(37445)===null && gl.getParameter(37446)===null
 let rejects=false
 try{gl.getParameter.call({},37445)}catch(e){rejects=e instanceof TypeError}
 const ext=gl.getExtension("WEBGL_debug_renderer_info")
 return {hidden,rejects,vendor:ext&&gl.getParameter(ext.UNMASKED_VENDOR_WEBGL),
   renderer:ext&&gl.getParameter(ext.UNMASKED_RENDERER_WEBGL)}
}
async function observe() {
 const graphics=[inspectGL("webgl"),inspectGL("webgl2")]
 const initialPlatform=navigator.platform
 return {graphics,initialPlatform,...await describe()}
}`

type profileObservation struct {
	observation
	InitialPlatform string
	Graphics        [2]*struct {
		Hidden, Rejects  bool
		Vendor, Renderer string
	}
}

func (o profileObservation) checkProfile(t *testing.T, name string, p profile) {
	t.Helper()
	if o.InitialPlatform != p.NavigatorPlatform || o.Platform != p.NavigatorPlatform {
		t.Errorf("%s platform differs from %s", name, p.ID)
	}
	for i, available := range []bool{o.WebGL, o.WebGL2} {
		gl := o.Graphics[i]
		if (gl != nil) != available {
			t.Errorf("%s WebGL %d availability differs from pixel readback", name, i+1)
		}
		if gl == nil {
			continue
		}
		if !gl.Hidden || !gl.Rejects {
			t.Errorf("%s WebGL %d changed extension or receiver checks", name, i+1)
		}
		if gl.Vendor != p.WebGL["vendor"] || gl.Renderer != p.WebGL["renderer"] {
			t.Errorf("%s WebGL %d differs from %s", name, i+1, p.ID)
		}
	}
}

// Real navigation, same-origin frame and a dedicated worker (a separate CDP
// target) must receive the same browser profile in both display modes.
func TestObservedProfiles(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/worker.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, profileProbe, `;observe().then(worker=>postMessage({worker}))`)
		case "/frame":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><script>`, profileProbe, `;observe().then(frame=>parent.postMessage({frame},"*"))</script>`)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><link rel="icon" href="data:,"><main></main><script>%s
   const records = {languageHeader:%q,initialWindow:[outerWidth,outerHeight]}
   const report = data => {
    Object.assign(records,data)
    document.querySelector("main").textContent=JSON.stringify(records)
   }
   window.onmessage = event => report(event.data)
   observe().then(page=>report({page,webdriver:navigator.webdriver}))
   const worker = new Worker("/worker.js")
   worker.onmessage = event => report(event.data)
   const frame = document.body.appendChild(document.createElement("iframe"))
   const child = frame.contentWindow
   function matches(nav) {
     return ["appVersion","language","languages","platform","userAgent","vendor"].every(key =>
       !Object.hasOwn(nav,key) && JSON.stringify(nav[key])===JSON.stringify(navigator[key]))
   }
   const immediate = matches(child.navigator)
   const nested = child.document.body.appendChild(child.document.createElement("iframe"))
   const saved = nested.contentWindow.navigator
   const attached = matches(saved)
   nested.remove()
   report({immediate,attached,detached:matches(saved),parent:matches(navigator)})
   frame.src="/frame"
   </script>`, profileProbe, r.Header.Get("Accept-Language"))
		}
	}))
	defer site.Close()
	type profileCase struct {
		os, code           string
		headless, software bool
	}
	cases := []profileCase{
		{"windows", "be", false, false}, {"windows", "de", false, false},
		{"windows", "be", false, true}, {"windows", "be", true, true},
		{"macos", "es", false, true},
		{"native", "gb", false, false}, {"native", "gb", true, false},
	}
	// Exercise both automatic desktop profiles for every supported country.
	for _, code := range []string{"at", "be", "bg", "cz", "ee", "de", "ie", "lv", "nl", "no", "ro", "rs", "es", "se", "ch", "gb"} {
		for _, system := range []string{"windows", "macos"} {
			cases = append(cases, profileCase{system, code, true, false})
		}
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/headless=%t/software=%t", tc.os, tc.code, tc.headless, tc.software), func(t *testing.T) {
			cfg, _ := fixtureConfig(t)
			cfg.OS = tc.os
			cfg.Headless = tc.headless
			cfg.SoftwareRendering = tc.software
			country, _ := config.BrowserCountry(tc.code)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			s, err := New(ctx, cfg, country)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			p := s.Profile()
			r := s.Runtime()
			if p["id"] != tc.os+"-"+tc.code || p["native"] != (tc.os == "native") ||
				p["locale"] != country.Locale || p["timezoneId"] != country.TimezoneID || r["version"] != s.version || r["versionString"] != s.product {
				t.Fatal("profile metadata does not match the selected configuration")
			}
			hooks := localHooks(site.URL)
			hooks.ReadyExpression = `!!(records.worker&&records.frame&&records.page)`
			result, err := s.Crawl(ctx, model.Request{URL: site.URL + "/", TimeoutMs: 5000}, hooks)
			if err != nil {
				t.Fatalf("%#v", err)
			}
			doc, err := goquery.NewDocumentFromReader(bytes.NewReader(result.Content))
			if err != nil {
				t.Fatal(err)
			}
			var seen struct {
				Page, Frame, Worker                   profileObservation
				Parent, Immediate, Attached, Detached bool
				WebDriver                             *bool
				LanguageHeader                        string
				InitialWindow                         [2]int
			}
			if err = json.Unmarshal([]byte(doc.Find("main").Text()), &seen); err != nil {
				t.Fatal(err)
			}
			page := seen.Page
			if seen.InitialWindow != [2]int{s.profile.Viewport.Width, s.profile.Viewport.Height + 80} {
				t.Errorf("incorrect initial window dimensions: %v", seen.InitialWindow)
			}
			languages := s.profile.languages()
			if seen.LanguageHeader != languages[0]+","+languages[1]+";q=0.9" {
				t.Errorf("unexpected Accept-Language %q", seen.LanguageHeader)
			}
			if seen.WebDriver == nil || *seen.WebDriver {
				t.Fatal("expected navigator.webdriver to be false")
			}
			if !seen.Parent || !seen.Immediate || !seen.Attached || !seen.Detached {
				t.Errorf("navigator mismatch: parent=%t immediate=%t attached=%t detached=%t", seen.Parent, seen.Immediate, seen.Attached, seen.Detached)
			}
			t.Logf("version=%s request=%s WebGL=%t WebGL2=%t webdriver=%t", s.version, r["graphicsRequest"], page.WebGL, page.WebGL2, *seen.WebDriver)
			canvasOnly := s.graphicsRequest == "auto" && page.CanvasOnly
			if (tc.headless || tc.software) && !canvasOnly && (!page.WebGL || !page.WebGL2) {
				t.Error("graphics pixel readback failed")
			}
			if !page.configured(s.profile) {
				t.Fatal("unexpected page settings")
			}
			page.checkProfile(t, "page", s.profile)
			for name, o := range map[string]profileObservation{"worker": seen.Worker, "frame": seen.Frame} {
				o.checkProfile(t, name, s.profile)
				if o.WebGL != page.WebGL || o.WebGL2 != page.WebGL2 || o.CanvasOnly != page.CanvasOnly {
					t.Errorf("%s pixel readback differs from page: WebGL=%t WebGL2=%t 2D-only=%t", name, o.WebGL, o.WebGL2, o.CanvasOnly)
				}
				if o.UA != page.UA || o.Locale != page.Locale || o.IntlLocale != page.IntlLocale || o.Timezone != page.Timezone ||
					!slices.Equal(o.Languages, page.Languages) || o.Hints.Platform != page.Hints.Platform || o.Hints.PlatformVersion != page.Hints.PlatformVersion ||
					o.Hints.Architecture != page.Hints.Architecture || o.Hints.Bitness != page.Hints.Bitness {
					t.Errorf("%s settings differ from page", name)
				}
			}
		})
	}
}
