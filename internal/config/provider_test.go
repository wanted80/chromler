package config

import (
	"maps"
	"slices"
	"testing"
)

func TestProvidersMatchSchema(t *testing.T) {
	schema, err := schemaForProcess()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"browser", "http"} {
		enum := schema.Properties["vpns"].Properties[role].Properties["provider"].Enum
		if !slices.EqualFunc(Providers(), enum, func(provider string, value any) bool { return provider == value }) {
			t.Errorf("%s providers %v differ from schema %v", role, Providers(), enum)
		}
	}
}

func TestHTTPCountryCatalog(t *testing.T) {
	for name, code := range map[string]string{
		"United   States of America": "us", "TURKEY": "tr", "Hong Kong": "hk", "Bosnia": "ba",
		"Bosnia and Herzegovina": "ba", " nZ ": "nz", "New Zealand": "nz", "Japan": "jp", "nl": "nl",
	} {
		c, ok := HTTPCountry(name)
		if !ok || c.Code != code || c.Name == "" {
			t.Errorf("%q resolved to %+v", name, c)
		}
		if browser, ok := BrowserCountry(name); ok && c != browser {
			t.Errorf("lost browser profile for %q", name)
		}
	}
	for _, invalid := range []string{"", "?", "ZZ", "not a country"} {
		if _, ok := HTTPCountry(invalid); ok {
			t.Errorf("resolved %q", invalid)
		}
	}
}

func TestProviderFilters(t *testing.T) {
	v := VPN{Provider: "airvpn", Countries: []string{"Italy", "France"}, Regions: []string{"Europe"}, Cities: []string{"Milan", "Rome"}, Names: []string{"Example"}, Hostnames: []string{"example.invalid"}}
	got, err := ProviderFilters(v)
	want := map[string]string{"SERVER_COUNTRIES": "Italy,France", "SERVER_REGIONS": "Europe", "SERVER_CITIES": "Milan,Rome", "SERVER_NAMES": "Example", "SERVER_HOSTNAMES": "example.invalid"}
	if err != nil || !maps.Equal(got, want) {
		t.Fatal(got, err)
	}
	for _, invalid := range []VPN{
		{Provider: "unsupported"},
		{Provider: "mullvad", Regions: v.Regions},
		{Provider: "protonvpn", Regions: v.Regions},
		{Provider: "fastestvpn", Regions: v.Regions},
		{Provider: "ivpn", Names: v.Names},
		{Provider: "windscribe", Countries: []string{"not a country"}},
		{Provider: "windscribe", Countries: []string{"Japan"}, Regions: []string{"Canada East"}},
	} {
		if env, err := ProviderFilters(invalid); err == nil || env != nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
}

func TestWindscribeRegions(t *testing.T) {
	v := VPN{Provider: "windscribe", Countries: []string{"ca", "us", "gb", "jp", "ba", "cz", "tr", "France"}}
	got, err := ProviderFilters(v)
	const eligible = "Canada East,Canada West,WINDFLIX CA,US Central,US East,US West,WINDFLIX US,United Kingdom,WINDFLIX UK,Japan,WINDFLIX JP,Bosnia,Czech Republic,Turkey,France"
	if err != nil || got["SERVER_COUNTRIES"] != "" || got["SERVER_REGIONS"] != eligible {
		t.Fatal(got, err)
	}
	v.Regions = []string{"US East", "france"}
	got, err = ProviderFilters(v)
	if err != nil || got["SERVER_REGIONS"] != "US East,france" {
		t.Fatal(got, err)
	}
}
