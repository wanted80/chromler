package config

import (
	"encoding/json"
	"testing"

	"github.com/wanted80/chromler"
)

func TestBrowserPresetCatalog(t *testing.T) {
	presets, err := ParseBrowserPresets(chromler.BrowserPresets)
	if err != nil || len(presets) != 22 {
		t.Fatalf("catalog: %v, %d entries", err, len(presets))
	}
	for _, raw := range []string{"[]", "[", `[{"id":"native"}]`, `[{"id":"random"}]`, `[{"id":"windows11-nl-1920"}]`} {
		if _, err := ParseBrowserPresets([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	duplicate, err := json.Marshal([]BrowserPreset{presets[0], presets[0]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseBrowserPresets(duplicate); err == nil {
		t.Fatal("duplicate profile IDs accepted")
	}
	p := presets[0]
	p.Screen = nil
	if err := p.validate(); err != nil || p.Screen.Height != p.Viewport.Height+120 {
		t.Fatal("missing screen fallback", err)
	}
}

func TestBrowserPresetInconsistencies(t *testing.T) {
	for name, mutate := range map[string]func(*BrowserPreset){
		"category": func(p *BrowserPreset) { p.Category.Region = "invalid" },
		"locale":   func(p *BrowserPreset) { p.Locale = "not_a_locale" },
		"timezone": func(p *BrowserPreset) { p.TimezoneID = "bad/timezone" },
		"language": func(p *BrowserPreset) { p.Category.LanguageFamily = "slavic" },
		"viewport": func(p *BrowserPreset) { p.Viewport.DeviceScaleFactor = 0 },
		"window":   func(p *BrowserPreset) { p.Screen.Height = p.Viewport.Height },
		"hints":    func(p *BrowserPreset) { delete(p.UserAgent, "mobile") },
		"vendor":   func(p *BrowserPreset) { p.WebGL["renderer"] = "unknown" },
		"windows":  func(p *BrowserPreset) { p.NavigatorPlatform = "MacIntel" },
		"macos":    func(p *BrowserPreset) { p.UserAgent["architecture"] = "x86" },
		"system":   func(p *BrowserPreset) { p.Category.OSFamily = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			presets, err := ParseBrowserPresets(chromler.BrowserPresets)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range presets {
				if p.ID == "windows11-nl-1920" && name != "macos" || p.ID == "macos-nl-1440" && name == "macos" {
					mutate(&p)
					if err := p.validate(); err == nil {
						t.Error("accepted inconsistent template")
					}
					return
				}
			}
			t.Fatal("automatic template missing")
		})
	}
}
