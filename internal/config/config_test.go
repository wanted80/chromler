package config

import (
	"archive/zip"
	"bytes"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler"
)

func TestDuplicateReportsSecondLocation(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{strings.Replace(minimal, `"version":1,`, "\"version\":1,\n  \"version\":1,", 1), "config.jsonc:3:3: version is duplicated"},
		{strings.Replace(minimal, `"nl"]`, "\"nl\"],\n      \"countries\":[\"gb\"]", 1), "config.jsonc:5:7: vpns.browser.countries is duplicated"},
		{"{\"old field\":1,\n \"old field\":2}", "config.jsonc:2:2: old field is duplicated"},
	} {
		if _, err := Parse([]byte(tc.raw)); err == nil || err.Error() != tc.want {
			t.Fatalf("want %q, got %v", tc.want, err)
		}
	}
}

func TestScheduleTimezones(t *testing.T) {
	// Older JSONC deployments used Intl's case-insensitive zone names.
	for _, tc := range []struct{ input, name, winter, summer string }{
		{"europe/rome", "Europe/Rome", "07:00", "08:00"},
		{"utc", "UTC", "06:00", "06:00"},
		{"Us/eASTern", "US/Eastern", "01:00", "02:00"},
	} {
		raw := strings.Replace(minimal, "{}", `{"browserUpdates":{"timezone":"`+tc.input+`"}}`, 1)
		c, err := Parse([]byte(raw))
		u := c.Chromler.BrowserUpdates
		if err != nil || u.Timezone != tc.name || u.OnFirstStart || u.Time != "07:00" {
			t.Fatalf("legacy schedule %q: %+v, %v", tc.input, u, err)
		}
		zone, err := time.LoadLocation(u.Timezone)
		if err != nil {
			t.Fatal(err)
		}
		for month, want := range map[time.Month]string{time.January: tc.winter, time.July: tc.summer} {
			got := time.Date(2026, month, 1, 6, 0, 0, 0, time.UTC).In(zone).Format("15:04")
			if got != want {
				t.Fatalf("%s in %s: got %s, want %s", tc.input, month, got, want)
			}
		}
	}
}

func TestScheduleRecognizesEmbeddedTimezoneNamesAndAliases(t *testing.T) {
	db, err := zip.OpenReader(filepath.Join(runtime.GOROOT(), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := rule{Type: "string", Format: "timezone"}
	for _, entry := range db.File {
		if got, err := r.check(strings.ToLower(entry.Name), true, "timezone"); got != entry.Name || err != nil {
			t.Errorf("%s resolved to %v: %v", entry.Name, got, err)
		}
	}
	for _, invalid := range []string{"", "local", "LOCAL", "Europe/Missing"} {
		if _, err := r.check(invalid, true, "timezone"); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestSchemaAndConfigMustAgree(t *testing.T) {
	// Isolate each malformed schema from the cached product schema.
	original := schemaForProcess
	t.Cleanup(func() { schemaForProcess = original })
	for _, tc := range []struct {
		name string
		load func() (*rule, error)
		want string
	}{
		{"unreadable schema", func() (*rule, error) { return readSchema([]byte("{")) }, "unexpected end"},
		{"invalid default", func() (*rule, error) {
			return &rule{Type: "object", Properties: map[string]rule{"version": {Type: "integer", Default: math.Inf(1)}}}, nil
		}, "unsupported value"},
		{"default incompatible with field type", func() (*rule, error) {
			return readSchema([]byte(`{"type":"object","properties":{"version":{"type":"string","default":"invalid"}}}`))
		}, "cannot unmarshal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schemaForProcess = tc.load
			if _, err := Parse([]byte("{}")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal("accepted inconsistent schema", err)
			}
		})
	}
}

const minimal = `{
 "version":1,
 "vpns":{
    "browser":{"provider":"airvpn","countries":["nl"]},
    "http":{"provider":"airvpn","countries":["Sweden"]},
 },
 "chromler":{}, // inherit all optional fields
}`

func TestDefaultsAndReference(t *testing.T) {
	raw := []byte(minimal)
	c, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, []byte(minimal)) {
		t.Fatal("validation changed JSONC comments")
	}
	ref, err := Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c, ref) {
		t.Fatalf("schema defaults differ from example: %+v", c)
	}
	if u := c.Chromler.BrowserUpdates; u.OnFirstStart || !u.Enabled || !u.Automatic || u.Weekday != 4 || u.Time != "07:00" || u.Timezone != "Europe/Rome" {
		t.Fatal("existing deployments must keep their weekly maintenance schedule")
	}
	if c.Chromler.CrawlDeadlineMs != 420000 || c.Chromler.Browser.MaxRetryDelayMs != 120000 || c.Chromler.VPNRotation.Enabled || !c.VPNs.Browser.Enabled || c.VPNs.HTTP.Enabled {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if len(countries) != 16 {
		t.Fatal("country catalog changed")
	}
	for _, p := range countries {
		if c, ok := BrowserCountry(p.Name); !ok || c != p {
			t.Error(p)
		}
	}
	off, err := Parse([]byte(strings.Replace(minimal, "{}", `{"browserUpdates":{"enabled":false,"automatic":true}}`, 1)))
	if err != nil || off.Chromler.BrowserUpdates.Automatic {
		t.Fatal("disabled browser updates must suppress automatic updates")
	}
}
func TestInvalidConfig(t *testing.T) {
	for _, entry := range [][2]string{
		{`"version":1`, `"version":1,"version":1`},
		{`"version":1`, `"Version":1`},
		{`"version":1`, `"version":null`},
		{`"nl"`, `"nl","Netherlands"`}, {`"nl"`, `"unknown"`},
		{`"airvpn"`, `"custom"`},
		{"{}", `{"browser":{"executablePath":"/app/browsers/tmp/../staging/chrome"}}`},
		{"{}", `{"browserUpdates":{"time":"23:59"}}`},
		{"{}", `{"browserUpdates":{"timezone":"Invalid/Zone"}}`},
		{"{}", `{"exitVerification":{"expectedIps":["1.1.1.1"],"forbiddenIps":["1.1.1.1"]}}`},
		{"{}", `{"vpnRotation":{"cycleTimeoutMs":309999}}`},
		{"{}", `{"maxRequestTimeoutMs":500000}`},
		{"{}", `{"navigationTimeoutMs":1.5}`},
		{"{}", `{"browser":{"os":"unknown"}}`},
	} {
		if _, err := Parse([]byte(strings.Replace(minimal, entry[0], entry[1], 1))); err == nil || !strings.Contains(err.Error(), "config.jsonc:") {
			t.Errorf("accepted or missing location for %s: %v", entry[1], err)
		}
	}
}

func TestGuideAndFileRoundTrip(t *testing.T) {
	guide, err := os.ReadFile("../../docs/deployment.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(guide), "```json\n")
	block, _, closed := strings.Cut(rest, "\n```")
	if !ok || !closed {
		t.Fatal("missing deployment example")
	}
	file := t.TempDir() + "/config.jsonc"
	if _, err = Load(file); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err = Load(t.TempDir()); err == nil {
		t.Fatal("accepted directory")
	}
	if err = os.WriteFile(file, []byte(block), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.VPNs.Browser.Countries[0] != "Netherlands" || c.VPNs.HTTP.Countries[0] != "Sweden" || c.VPNs.HTTP.Enabled || c.Debug.Enabled || c.Chromler.VPNRotation.Enabled || !c.Chromler.BrowserUpdates.Automatic || !c.Chromler.BrowserUpdates.OnFirstStart || c.Chromler.VPNRotation.OriginFailureCooldownMs != 86400000 {
		t.Fatal("deployment guide defaults changed")
	}
	effective, err := Effective([]byte(block))
	if err != nil {
		t.Fatal(err)
	}
	again, err := Parse(effective)
	if err != nil || !reflect.DeepEqual(c, again) {
		t.Fatal("effective settings do not round-trip", err)
	}
	for _, value := range []string{"{", "null", "{}", strings.Repeat(" ", MaxConfigBytes+1), strings.Replace(minimal, "nl", "", 1), strings.Replace(minimal, `"nl"`, `"nl","nl"`, 1), strings.Replace(minimal, `["nl"]`, "null", 1), strings.Replace(minimal, "{}", `{"exitVerification":{"expectedIps":["300.300.300.300"]}}`, 1), strings.Replace(minimal, "{}", `{"browser":{"headless":42}}`, 1)} {
		if _, err := Effective([]byte(value)); err == nil {
			t.Error("accepted invalid input")
		}
	}
	for k, v := range map[string]string{"Czechia": "cz", "the Netherlands": "nl", " United Kingdom of Great Britain and Northern Ireland ": "gb", "UK": "gb"} {
		if p, ok := BrowserCountry(k); !ok || p.Code != v {
			t.Error(k, p)
		}
	}
}

func TestInconsistentBudgets(t *testing.T) {
	for _, tc := range []struct {
		key  string
		edit func(c *Config)
	}{
		{"chromler.vpnMetadata", func(c *Config) { c.Chromler.VPNMetadata.MaxAgeMs = 1 }},
		{"setup.lock", func(c *Config) { c.Setup.LockTimeoutMs = 1 }},
		{"httpStatus.headers", func(c *Config) { c.HTTPStatus.RequestTimeoutMs = 1 }},
		{"chromler.navigation", func(c *Config) { c.Chromler.NavigationTimeoutMs = c.Chromler.MaxRequestTimeoutMs + 1 }},
		{"chromler.http.headers", func(c *Config) { c.Chromler.HTTP.RequestTimeoutMs = 1 }},
		{"chromler.browserUpdates.interruption", func(c *Config) { c.Chromler.BrowserUpdates.InterruptionMs = 1 }},
		{"chromler.browser.retry", func(c *Config) { c.Chromler.Browser.MaxRetryDelayMs = 0 }},
		{"vpns.http", func(c *Config) { c.VPNs.HTTP.Provider = "unsupported" }},
	} {
		c, err := Parse([]byte(minimal))
		if err != nil {
			t.Fatal(err)
		}
		tc.edit(&c)
		if err = c.normalize(); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Error(tc.key, err)
		}
	}
}

func TestSchemaErrorsAndOverflow(t *testing.T) {
	if _, err := Parse([]byte(`{"version":1e9999}`)); err == nil {
		t.Fatal("accepted out-of-range JSON number")
	}
	if _, err := (rule{Type: "invalid"}).check(true, true, "field"); err == nil {
		t.Fatal("unsupported schema type")
	}
	if v, err := (rule{Type: "string"}).check(nil, false, "optional"); v != nil || err != nil {
		t.Fatal("optional value changed")
	}
	for _, schema := range []string{"{", `{"type":"string","pattern":"["}`} {
		if _, err := readSchema([]byte(schema)); err == nil {
			t.Fatal("schema corruption ignored")
		}
	}
}

func TestIndependentDefaultsUnderConcurrency(t *testing.T) {
	for range 8 {
		t.Run("load", func(t *testing.T) {
			t.Parallel()
			c, err := Parse([]byte(minimal))
			if err != nil || c.VPNs.Browser.Countries[0] != "Netherlands" {
				t.Fatal("shared defaults changed", err)
			}
			c.VPNs.Browser.Countries[0] = "changed"
		})
	}
}
