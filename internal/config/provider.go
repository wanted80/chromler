package config

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/wanted80/chromler/internal/model"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

func Providers() []string {
	return []string{"airvpn", "fastestvpn", "ivpn", "mullvad", "nordvpn", "protonvpn", "surfshark", "windscribe"}
}

func ValidProvider(provider string) bool { return slices.Contains(Providers(), provider) }

func countryKey(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

// HTTP supports the full region catalog. Browser aliases and names take precedence.
var countryNames = sync.OnceValue(func() map[string]model.Country {
	countries := make(map[string]model.Country)
	for a := 'A'; a <= 'Z'; a++ {
		for b := 'A'; b <= 'Z'; b++ {
			code := string([]rune{a, b})
			region, err := language.ParseRegion(code)
			if err != nil || code == "ZZ" || region.String() != code {
				continue
			}
			name := display.English.Regions().Name(region)
			if name == "" || name == code {
				continue
			}
			country := model.Country{Name: name, Code: strings.ToLower(code)}
			countries[country.Code], countries[countryKey(name)] = country, country
		}
	}
	for alias, code := range map[string]string{"united states of america": "us", "hong kong": "hk", "bosnia and herzegovina": "ba", "bosnia": "ba", "turkey": "tr"} {
		countries[alias] = countries[code]
	}
	return countries
})

func HTTPCountry(value string) (model.Country, bool) {
	if country, ok := BrowserCountry(value); ok {
		return country, true
	}
	country, ok := countryNames()[countryKey(value)]
	return country, ok && country.Code != ""
}

func ProviderFilters(v VPN) (map[string]string, error) {
	if !ValidProvider(v.Provider) {
		return nil, fmt.Errorf("unsupported WireGuard provider")
	}
	if len(v.Regions) > 0 && slices.Contains([]string{"fastestvpn", "mullvad", "protonvpn"}, v.Provider) {
		return nil, fmt.Errorf("regions filter is unsupported by %s", v.Provider)
	}
	if len(v.Names) > 0 && v.Provider != "airvpn" && v.Provider != "protonvpn" {
		return nil, fmt.Errorf("names filter is unsupported by %s", v.Provider)
	}
	countries, regions := v.Countries, v.Regions
	if v.Provider == "windscribe" {
		// Gluetun stores Windscribe country groups in Region, not Country.
		special := map[string][]string{
			"ca": {"Canada East", "Canada West", "WINDFLIX CA"},
			"us": {"US Central", "US East", "US West", "WINDFLIX US"},
			"gb": {"United Kingdom", "WINDFLIX UK"},
			"jp": {"Japan", "WINDFLIX JP"},
			"ba": {"Bosnia"}, "cz": {"Czech Republic"}, "tr": {"Turkey"},
		}
		var eligible []string
		for _, name := range countries {
			c, ok := HTTPCountry(name)
			if !ok {
				return nil, fmt.Errorf("Windscribe countries must be recognized country names or codes")
			}
			if names, ok := special[c.Code]; ok {
				eligible = append(eligible, names...)
			} else {
				eligible = append(eligible, c.Name)
			}
		}
		for _, region := range regions {
			if !slices.ContainsFunc(eligible, func(other string) bool { return strings.EqualFold(region, other) }) {
				return nil, fmt.Errorf("Windscribe regions must belong to the selected countries")
			}
		}
		if len(regions) == 0 {
			regions = eligible
		}
		countries = nil
	}
	return map[string]string{
		"SERVER_COUNTRIES": strings.Join(countries, ","),
		"SERVER_REGIONS":   strings.Join(regions, ","),
		"SERVER_CITIES":    strings.Join(v.Cities, ","),
		"SERVER_NAMES":     strings.Join(v.Names, ","),
		"SERVER_HOSTNAMES": strings.Join(v.Hostnames, ","),
	}, nil
}
