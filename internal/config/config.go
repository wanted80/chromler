package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/tailscale/hujson"
	"github.com/wanted80/chromler"
)

// Use the same schema the CLI displays. Missing objects inherit defaults field by field.
type rule struct {
	Type, Format                             string
	Pattern                                  *regexp.Regexp
	Properties                               map[string]rule
	Required                                 []string
	Items                                    *rule
	UniqueItems                              bool
	MinItems, MaxItems, MinLength, MaxLength int
	Minimum, Maximum                         *float64
	Enum                                     []any
	Default                                  any
}

func (r rule) check(v any, present bool, key string) (any, error) {
	invalid := func(msg string) (any, error) { return nil, fmt.Errorf("%s %s", key, msg) }
	if !present && r.Default != nil {
		return r.Default, nil
	}
	if r.Type == "object" {
		m, ok := v.(map[string]any)
		if present && !ok {
			return invalid("must be an object")
		}
		if !present {
			m = map[string]any{}
		}
		at := func(k string) string { return strings.TrimPrefix(key+"."+k, ".") }
		for k := range m {
			if _, ok := r.Properties[k]; !ok {
				return nil, fmt.Errorf("%s is unknown", at(k))
			}
		}
		for _, k := range r.Required {
			if _, ok := m[k]; !ok {
				return nil, fmt.Errorf("%s is required", at(k))
			}
		}
		for k, child := range r.Properties {
			value, ok := m[k]
			result, err := child.check(value, ok, at(k))
			if err != nil {
				return nil, err
			}
			if result != nil {
				m[k] = result
			}
		}
		return m, nil
	}
	if !present {
		return nil, nil
	}
	switch r.Type {
	case "array":
		a, ok := v.([]any)
		if !ok || len(a) < r.MinItems || r.MaxItems > 0 && len(a) > r.MaxItems {
			return invalid("has an invalid item count or type")
		}
		seen := map[string]bool{}
		for i, item := range a {
			if _, err := r.Items.check(item, true, fmt.Sprintf("%s.%d", key, i)); err != nil {
				return nil, err
			}
			s := fmt.Sprint(item)
			if r.UniqueItems && seen[s] {
				return invalid("must contain unique items")
			}
			seen[s] = true
		}
	case "integer":
		n, ok := v.(float64)
		if !ok || math.Trunc(n) != n || r.Minimum != nil && n < *r.Minimum || r.Maximum != nil && n > *r.Maximum {
			return invalid("must be an integer in the configured range")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return invalid("must be boolean")
		}
	case "string":
		s, ok := v.(string)
		if !ok || len(s) < r.MinLength || r.MaxLength > 0 && len(s) > r.MaxLength || r.Pattern != nil && !r.Pattern.MatchString(s) {
			return invalid("has an invalid string format or length")
		}
		if r.Format == "ipv4" {
			if ip, err := netip.ParseAddr(s); err != nil || !ip.Is4() {
				return invalid("must be a valid ipv4")
			}
		}
		if r.Format == "timezone" {
			name := timezoneName(s)
			if name == "Local" || name == "" {
				return invalid("must be a valid timezone")
			}
			// Fall back to an exact spelling from a newer system database.
			if _, err := time.LoadLocation(name); err == nil {
				v = name
			} else if _, err := time.LoadLocation(s); err != nil {
				return invalid("must be a valid timezone")
			}
		}
	default:
		return invalid("has an unsupported schema type")
	}
	if len(r.Enum) > 0 && !slices.Contains(r.Enum, v) {
		return invalid("has an unsupported value")
	}
	return v, nil
}

// Intl accepted case-insensitive IANA names. Go's embedded database requires
// exact spellings and has no public name index. Most words use title case.
var zoneWord = regexp.MustCompile(`[A-Za-z]+`)
var zoneSpellings = strings.Fields(`
	ACT BajaNorte BajaSur CDT CET CHAT CST ComodRivadavia DeNoronha DumontDUrville
	EDT EET EST EasterIsland GB GMT HST IN LHI MDT MET MST McMurdo NSW NZ PDT PRC
	PST ROC ROK SU UCT US UTC WET au es of`)

func timezoneName(name string) string {
	return zoneWord.ReplaceAllStringFunc(name, func(word string) string {
		for _, spelling := range zoneSpellings {
			if strings.EqualFold(word, spelling) {
				return spelling
			}
		}
		return strings.ToUpper(word[:1]) + strings.ToLower(word[1:])
	})
}

const MaxConfigBytes = 256 << 10

func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil {
		return Config{}, err
	}
	return Parse(b)
}

func Effective(data []byte) ([]byte, error) {
	c, err := Parse(data)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(c, "", "  ")
}

// The embedded schema and its compiled patterns never change within a process.
var schemaForProcess = sync.OnceValues(func() (*rule, error) { return readSchema(chromler.Schema) })

func readSchema(data []byte) (*rule, error) {
	var schema rule
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, err
	}
	return &schema, nil
}

func Parse(data []byte) (Config, error) {
	var c Config
	if len(data) > MaxConfigBytes {
		return c, fmt.Errorf("configuration exceeds 256 KiB")
	}
	tree, err := hujson.Parse(bytes.Clone(data))
	if err != nil {
		return c, fmt.Errorf("config.jsonc: %w", err)
	}
	// Inspect the syntax tree before decoding. encoding/json otherwise accepts duplicate keys.
	offsets := map[string]int{}
	atOffset := func(offset int, err error) error {
		prev := data[:offset]
		return fmt.Errorf("config.jsonc:%d:%d: %w", bytes.Count(prev, []byte{'\n'})+1, len(prev)-bytes.LastIndexByte(prev, '\n'), err)
	}
	var scan func(hujson.Value, string) error
	scan = func(node hujson.Value, path string) error {
		if obj, ok := node.Value.(*hujson.Object); ok {
			for _, member := range obj.Members {
				key := strings.TrimPrefix(path+"."+member.Name.Value.(hujson.Literal).String(), ".")
				if _, duplicate := offsets[key]; duplicate {
					return atOffset(member.Name.StartOffset, fmt.Errorf("%s is duplicated", key))
				}
				offsets[key] = member.Name.StartOffset
				if err := scan(member.Value, key); err != nil {
					return err
				}
			}
		}
		return nil
	}
	locate := func(err error) error {
		key, _, _ := strings.Cut(err.Error(), " ")
		for offsets[key] == 0 && strings.Contains(key, ".") {
			key = key[:strings.LastIndexByte(key, '.')]
		}
		return atOffset(offsets[key], err)
	}
	if err := scan(tree, ""); err != nil {
		return c, err
	}
	tree.Standardize()
	var root any
	if err = json.Unmarshal(tree.Pack(), &root); err != nil {
		return c, err
	}
	schema, err := schemaForProcess()
	if err != nil {
		return c, err
	}
	normalized, err := schema.check(root, true, "")
	if err != nil {
		return c, locate(err)
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if err = c.normalize(); err != nil {
		return Config{}, locate(err)
	}
	return c, nil
}

func (c *Config) normalize() error {
	for i, name := range c.VPNs.Browser.Countries {
		country, ok := BrowserCountry(name)
		if !ok {
			return fmt.Errorf("vpns.browser.countries has no browser profile mapping for %s", name)
		}
		c.VPNs.Browser.Countries[i] = country.Name
	}
	for role, v := range map[string]VPN{"browser": c.VPNs.Browser, "http": c.VPNs.HTTP} {
		if _, err := ProviderFilters(v); err != nil {
			return fmt.Errorf("vpns.%s %w", role, err)
		}
		for _, a := range [][]string{v.Countries, v.Regions, v.Cities, v.Names, v.Hostnames} {
			seen := map[string]bool{}
			for _, s := range a {
				k := strings.ToLower(s)
				if seen[k] {
					return fmt.Errorf("vpns.%s has duplicate filter entries", role)
				}
				seen[k] = true
			}
		}
	}
	w := &c.Chromler
	m, r, u := w.VPNMetadata, w.VPNRotation, &w.BrowserUpdates
	for _, ip := range w.ExitVerification.ExpectedIPs {
		if slices.Contains(w.ExitVerification.ForbiddenIPs, ip) {
			return fmt.Errorf("chromler.exitVerification.expectedIps overlaps forbiddenIps")
		}
	}
	if !u.Enabled {
		u.Automatic = false
	}
	start, _ := time.Parse("15:04", u.Time)
	switch {
	case m.RevalidateMs > m.MaxAgeMs || m.HealthIntervalMs > m.MaxAgeMs || m.RetryInitialMs > m.RetryMaxMs:
		return fmt.Errorf("chromler.vpnMetadata has incompatible timeouts")
	case c.Setup.LockPollIntervalMs > c.Setup.LockTimeoutMs:
		return fmt.Errorf("setup.lockPollIntervalMs exceeds lockTimeoutMs")
	case c.HTTPStatus.HeadersTimeoutMs > c.HTTPStatus.RequestTimeoutMs:
		return fmt.Errorf("httpStatus.headersTimeoutMs exceeds requestTimeoutMs")
	case w.NavigationTimeoutMs < 1000 || w.NavigationTimeoutMs > w.MaxRequestTimeoutMs:
		return fmt.Errorf("chromler.navigationTimeoutMs must be between 1000 and maxRequestTimeoutMs")
	case w.MaxRequestTimeoutMs+w.ProcessingAllowanceMs > w.CrawlDeadlineMs:
		return fmt.Errorf("chromler.crawlDeadlineMs must cover request and processing")
	case w.HTTP.HeadersTimeoutMs > w.HTTP.RequestTimeoutMs:
		return fmt.Errorf("chromler.http.headersTimeoutMs exceeds requestTimeoutMs")
	case r.PollIntervalMs > r.ReconnectTimeoutMs || r.TunnelSettleMs+r.ReconnectTimeoutMs+2*r.ControlTimeoutMs > r.CycleTimeoutMs:
		return fmt.Errorf("chromler.vpnRotation has incompatible timeouts")
	case Managed(w.Browser.ExecutablePath):
		return fmt.Errorf("chromler.browser.executablePath must be outside managed directories")
	case u.DrainTimeoutMs+u.CompatibilityTimeoutMs+u.RollbackTimeoutMs > u.InterruptionMs:
		return fmt.Errorf("chromler.browserUpdates.interruptionMs must cover drain, compatibility and rollback")
	case u.WindowMs > 86400000-(start.Hour()*60+start.Minute())*60000:
		return fmt.Errorf("chromler.browserUpdates.windowMs must end by midnight")
	case w.Browser.RetryDelayMs > w.Browser.MaxRetryDelayMs:
		return fmt.Errorf("chromler.browser.retryDelayMs exceeds maxRetryDelayMs")
	}
	return nil
}

func Managed(path string) bool {
	path = filepath.Clean(path) + "/"
	return strings.HasPrefix(path, "/app/browsers/installations/") || strings.HasPrefix(path, "/app/browsers/staging/")
}
