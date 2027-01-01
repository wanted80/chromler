package config

import (
	"strings"

	"github.com/wanted80/chromler/internal/model"
)

var countries = []model.Country{
	{Code: "at", Name: "Austria", Locale: "de-AT", TimezoneID: "Europe/Vienna", LanguageFamily: "germanic"},
	{Code: "be", Name: "Belgium", Locale: "nl-BE", TimezoneID: "Europe/Brussels", LanguageFamily: "germanic"},
	{Code: "bg", Name: "Bulgaria", Locale: "bg-BG", TimezoneID: "Europe/Sofia", LanguageFamily: "slavic"},
	{Code: "cz", Name: "Czech Republic", Locale: "cs-CZ", TimezoneID: "Europe/Prague", LanguageFamily: "slavic"},
	{Code: "ee", Name: "Estonia", Locale: "et-EE", TimezoneID: "Europe/Tallinn", LanguageFamily: "uralic"},
	{Code: "de", Name: "Germany", Locale: "de-DE", TimezoneID: "Europe/Berlin", LanguageFamily: "germanic"},
	{Code: "ie", Name: "Ireland", Locale: "en-IE", TimezoneID: "Europe/Dublin", LanguageFamily: "english"},
	{Code: "lv", Name: "Latvia", Locale: "lv-LV", TimezoneID: "Europe/Riga", LanguageFamily: "baltic"},
	{Code: "nl", Name: "Netherlands", Locale: "nl-NL", TimezoneID: "Europe/Amsterdam", LanguageFamily: "germanic"},
	{Code: "no", Name: "Norway", Locale: "nb-NO", TimezoneID: "Europe/Oslo", LanguageFamily: "germanic"},
	{Code: "ro", Name: "Romania", Locale: "ro-RO", TimezoneID: "Europe/Bucharest", LanguageFamily: "romance"},
	{Code: "rs", Name: "Serbia", Locale: "sr-RS", TimezoneID: "Europe/Belgrade", LanguageFamily: "slavic"},
	{Code: "es", Name: "Spain", Locale: "es-ES", TimezoneID: "Europe/Madrid", LanguageFamily: "romance"},
	{Code: "se", Name: "Sweden", Locale: "sv-SE", TimezoneID: "Europe/Stockholm", LanguageFamily: "germanic"},
	{Code: "ch", Name: "Switzerland", Locale: "de-CH", TimezoneID: "Europe/Zurich", LanguageFamily: "germanic"},
	{Code: "gb", Name: "United Kingdom", Locale: "en-GB", TimezoneID: "Europe/London", LanguageFamily: "english"},
}

func BrowserCountry(value string) (model.Country, bool) {
	key := strings.ToLower(strings.Join(strings.Fields(value), " "))
	switch key {
	case "czechia":
		key = "cz"
	case "the netherlands":
		key = "nl"
	case "uk", "great britain", "united kingdom of great britain and northern ireland":
		key = "gb"
	}
	for _, c := range countries {
		if key == c.Code || strings.EqualFold(key, c.Name) {
			return c, true
		}
	}
	return model.Country{}, false
}
