package browser

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

//go:embed profile.js
var profileScript string

type profile struct {
	config.BrowserPreset
	country model.Country
	system  string
}

func selectProfile(system string, c model.Country) (profile, error) {
	templates, err := config.ParseBrowserPresets(chromler.BrowserPresets)
	if err != nil {
		return profile{}, err
	}
	template := map[string]string{"windows": "windows11-nl-1920", "macos": "macos-nl-1440", "native": "macos-nl-1440"}[system]
	if c.Code == "" || c.TimezoneID == "" || c.Locale == "" {
		return profile{}, errors.New("missing verified browser country")
	}
	for _, p := range templates {
		if p.ID != template {
			continue
		}
		p.ID = system + "-" + c.Code
		p.Label = map[string]string{"windows": "Windows 11", "macos": "macOS", "native": "Native Chrome"}[system] + " • " + c.Name
		if system == "native" {
			p.Viewport.DeviceScaleFactor = 1
		}
		return profile{p, c, system}, nil
	}
	return profile{}, errors.New("unknown automatic browser profile")
}

// Chromium reports architecture and bitness as separate client hints.
func nativeArchitecture(goarch string) string {
	if goarch == "arm64" {
		return "arm"
	}
	return "x86"
}

// Native mode reports the local Chromium build's actual graphics driver and OS.
func (p *profile) native(ctx context.Context) error {
	actual, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]string](`(()=>{
 const gl=document.createElement("canvas").getContext("webgl"), ext=gl?.getExtension("WEBGL_debug_renderer_info");
 return {platform:navigator.platform, ua:navigator.userAgent,
 vendor:ext?gl.getParameter(ext.UNMASKED_VENDOR_WEBGL):"unavailable",
 renderer:ext?gl.getParameter(ext.UNMASKED_RENDERER_WEBGL):"unavailable"};
 })()`))
	if err != nil {
		return err
	}
	arch := nativeArchitecture(runtime.GOARCH)
	p.NavigatorPlatform = actual["platform"]
	_, token, _ := strings.Cut(actual["ua"], "(")
	token, _, _ = strings.Cut(token, ")")
	p.UserAgent = map[string]any{"architecture": arch, "bitness": "64", "mobile": false, "model": "", "platform": "Linux", "platformVersion": "", "platformToken": token, "wow64": false}
	p.WebGL = map[string]string{"vendor": actual["vendor"], "renderer": actual["renderer"]}
	return nil
}

func (p profile) languages() []string {
	if base, _, ok := strings.Cut(p.country.Locale, "-"); ok {
		return []string{p.country.Locale, base}
	}
	return []string{p.country.Locale}
}

func (s *Session) Profile() map[string]any {
	p := s.profile
	system := p.system
	if system == "native" {
		system = "linux"
	}
	v := p.Viewport
	return map[string]any{
		"id": p.ID, "label": p.Label, "native": p.system == "native",
		"locale": p.country.Locale, "timezoneId": p.country.TimezoneID,
		"category":  map[string]string{"region": "europe", "osFamily": system, "languageFamily": p.country.LanguageFamily},
		"navigator": map[string]any{"language": p.country.Locale, "languages": p.languages(), "platform": p.NavigatorPlatform, "vendor": "Google Inc."},
		"viewport":  map[string]any{"width": v.Width, "height": v.Height, "deviceScaleFactor": v.DeviceScaleFactor, "hasTouch": false, "isMobile": false, "isLandscape": v.Width >= v.Height},
		"window":    map[string]int{"outerWidth": v.Width, "outerHeight": v.Height + 80, "screenX": 0, "screenY": 0},
		"screen":    map[string]int{"width": p.Screen.Width, "height": p.Screen.Height, "availWidth": p.Screen.Width, "availHeight": p.Screen.Height, "availTop": 0, "availLeft": 0, "colorDepth": 24, "pixelDepth": 24},
		"webgl":     p.WebGL, "userAgent": p.UserAgent,
	}
}

func (s *Session) applyProfile(ctx context.Context, t cdp.Session, kind string) error {
	p := s.profile
	metadata := map[string]any{"fullVersion": s.version}
	for key, value := range p.UserAgent {
		if key != "platformToken" {
			metadata[key] = value
		}
	}
	major, _, _ := strings.Cut(s.version, ".")
	userAgent := fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Safari/537.36", p.UserAgent["platformToken"], major)
	err := s.send(ctx, t, "Emulation.setUserAgentOverride", map[string]any{
		"userAgent": userAgent, "userAgentMetadata": metadata,
		"platform": p.NavigatorPlatform, "acceptLanguage": strings.Join(p.languages(), ","),
	}, nil)
	if err != nil {
		return err
	}

	// chromedp pauses child targets until this callback returns. A paused frame
	// has no document to evaluate in yet, while a worker has no Page domain.
	var graphics map[string]string
	if p.system != "native" {
		graphics = p.WebGL
	}
	values, _ := json.Marshal(map[string]any{
		"platform": p.NavigatorPlatform, "webgl": graphics,
		"outerWidth": p.Viewport.Width, "outerHeight": p.Viewport.Height + 80,
	})
	script := "(" + profileScript + ")(" + string(values) + ")"
	switch kind {
	case "page", "iframe":
		return s.send(ctx, t, page.CommandAddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: script}, nil)
	case "worker", "shared_worker", "service_worker":
		var result cdpruntime.EvaluateResult
		if err := s.send(ctx, t, cdpruntime.CommandEvaluate, cdpruntime.EvaluateParams{Expression: script}, &result); err != nil {
			return err
		}
		if result.ExceptionDetails != nil {
			return errors.New("worker profile setup failed")
		}
	}
	return nil
}

func (s *Session) configure(ctx context.Context, t cdp.Session) error {
	p := s.profile
	v := p.Viewport
	var window struct {
		ID int `json:"windowId"`
	}
	if err := s.send(ctx, t, "Browser.getWindowForTarget", nil, &window); err != nil {
		return err
	}
	if err := s.applyProfile(ctx, t, "page"); err != nil {
		return err
	}
	commands := []struct {
		method string
		params map[string]any
	}{
		{"Browser.setWindowBounds", map[string]any{"windowId": window.ID, "bounds": map[string]int{"left": 0, "top": 0, "width": v.Width, "height": v.Height + 80}}},
		{"Page.bringToFront", nil},
		{"Emulation.setTimezoneOverride", map[string]any{"timezoneId": p.country.TimezoneID}},
		{"Emulation.setLocaleOverride", map[string]any{"locale": p.country.Locale}},
		{"Emulation.setDeviceMetricsOverride", map[string]any{
			"deviceScaleFactor": v.DeviceScaleFactor, "width": v.Width, "height": v.Height, "mobile": false,
			"screenWidth": p.Screen.Width, "screenHeight": p.Screen.Height, "positionX": 0, "positionY": 0,
			"screenOrientation": map[string]any{"angle": 0, "type": "landscapePrimary"},
		}},
		{"Network.setBypassServiceWorker", map[string]any{"bypass": true}},
		{"Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}},
	}
	for _, cmd := range commands {
		if err := s.send(ctx, t, cmd.method, cmd.params, nil); err != nil {
			return err
		}
	}
	wait, cancel := context.WithTimeout(ctx, ms(s.cfg.WindowTimeoutMs))
	defer cancel()
	return waitForBrowser(wait, func() (bool, error) {
		return chromedp.Run(wait, chromedp.Evaluate[bool]("window.outerWidth > 0 && window.outerHeight > 0"))
	})
}

func waitForBrowser(ctx context.Context, check func() (bool, error)) error {
	for {
		ready, err := check()
		if ready || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
