package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/language"
)

// BrowserPreset describes one desktop template shared by the version command
// and worker. Each decode returns independent maps for native browser discovery.
type BrowserPreset struct {
	ID, Label, Locale, TimezoneID, NavigatorPlatform string
	Category                                         struct{ OSFamily, Region, LanguageFamily string }
	Viewport                                         struct {
		Width, Height     int
		DeviceScaleFactor float64
	}
	Screen    *struct{ Width, Height int }
	UserAgent map[string]any
	WebGL     map[string]string
}

var (
	presetID        = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	platformVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

func ParseBrowserPresets(data []byte) ([]BrowserPreset, error) {
	var presets []BrowserPreset
	if err := json.Unmarshal(data, &presets); err != nil || len(presets) == 0 {
		return nil, errors.New("invalid or empty browser profile catalog")
	}
	seen := map[string]bool{}
	for i := range presets {
		p := &presets[i]
		if seen[p.ID] || !presetID.MatchString(p.ID) || p.ID == "native" || p.ID == "random" {
			return nil, fmt.Errorf("invalid or duplicate browser profile ID at index %d", i)
		}
		seen[p.ID] = true
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("browser profile %s: %w", p.ID, err)
		}
	}
	return presets, nil
}

func (p *BrowserPreset) validate() error {
	c := p.Category
	if strings.TrimSpace(p.Label) == "" || !slices.Contains([]string{"europe", "north-america", "asia-pacific"}, c.Region) ||
		!slices.Contains([]string{"english", "germanic", "japanese", "romance", "slavic", "baltic", "uralic"}, c.LanguageFamily) {
		return errors.New("invalid label or category")
	}
	if _, err := language.Parse(p.Locale); err != nil || strings.Contains(p.Locale, "_") {
		return errors.New("invalid locale")
	}
	if _, err := time.LoadLocation(p.TimezoneID); err != nil || p.TimezoneID == "" || p.TimezoneID == "Local" {
		return errors.New("invalid timezone")
	}
	base, _, _ := strings.Cut(p.Locale, "-")
	families := map[string]string{
		"bg": "slavic", "cs": "slavic", "de": "germanic", "en": "english", "es": "romance", "et": "uralic", "fr": "romance", "it": "romance",
		"ja": "japanese", "lv": "baltic", "nb": "germanic", "nl": "germanic", "ro": "romance", "sr": "slavic", "sv": "germanic",
	}
	if family := families[base]; family != "" && family != c.LanguageFamily {
		return errors.New("locale and language family disagree")
	}
	v := p.Viewport
	if v.Width <= 0 || v.Height <= 0 || v.DeviceScaleFactor <= 0 {
		return errors.New("invalid viewport")
	}
	if p.Screen == nil {
		p.Screen = &struct{ Width, Height int }{v.Width, v.Height + 120}
	}
	if p.Screen.Width < v.Width || p.Screen.Height < 80 || p.Screen.Height-80 < v.Height {
		return errors.New("window does not fit the screen")
	}

	ua := p.UserAgent
	version, _ := ua["platformVersion"].(string)
	wow, hasWow := ua["wow64"]
	if ua["model"] != "" || ua["mobile"] != false || hasWow && wow != false || ua["bitness"] != "64" ||
		ua["architecture"] != "x86" && ua["architecture"] != "arm" || !platformVersion.MatchString(version) {
		return errors.New("invalid desktop client hints")
	}
	vendor, renderer := p.WebGL["vendor"], p.WebGL["renderer"]
	brands := []string{"Intel", "AMD", "NVIDIA", "Apple"}
	brand := slices.IndexFunc(brands, func(name string) bool { return strings.Contains(vendor, name) })
	if brand < 0 || !strings.Contains(renderer, brands[brand]) {
		return errors.New("WebGL vendor and renderer disagree")
	}
	switch c.OSFamily {
	case "windows":
		if p.NavigatorPlatform != "Win32" || ua["platform"] != "Windows" || ua["platformToken"] != "Windows NT 10.0; Win64; x64" || !strings.Contains(strings.ToLower(renderer), "direct3d") {
			return errors.New("inconsistent Windows template")
		}
	case "macos":
		if p.NavigatorPlatform != "MacIntel" || ua["platform"] != "macOS" || ua["platformToken"] != "Macintosh; Intel Mac OS X 10_15_7" ||
			ua["architecture"] != "arm" || !strings.Contains(vendor, "Apple") || !strings.Contains(strings.ToLower(renderer), "metal renderer") {
			return errors.New("inconsistent macOS template")
		}
	default:
		return errors.New("unknown desktop system")
	}
	return nil
}
