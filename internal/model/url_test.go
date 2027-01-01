package model

import "testing"

func TestCanonicalOrigins(t *testing.T) {
	for raw, want := range map[string]string{
		"https://CATALOG.example:443/a#b": "https://catalog.example",
		"https://catalog.example:0443":    "https://catalog.example",
		"https://catalog.example:65536":   "",
		"https://bücher.example":          "https://xn--bcher-kva.example",
		"not-an-origin":                   "",
		"http://name@127.0.0.1/":          "",
		"http://%zz":                      "",
		"http://LOCALHOST:80/":            "http://localhost",
		"http://[::1]:8080/page":          "http://[::1]:8080",
		"https://[::ffff:192.0.2.1]/":     "https://[::ffff:c000:201]",
		"https://CDN_assets.example/img":  "https://cdn_assets.example",
		"https://cdn!assets.example":      "",
		"https://a.example:8080/":         "https://a.example:8080",
		"https://user@catalog.example":    "",
		"http://[::1%25zone]/":            "",
		"https://a\u200d.example/":        "",
		"https://catalog.example/a\\b":    "",
	} {
		if got := CanonicalOrigin(raw); got != want {
			t.Errorf("origin %q = %q, want %q", raw, got, want)
		}
	}
}

func TestWebURLPreservesPathEscapes(t *testing.T) {
	for path, want := range map[string]string{
		"/items/é/A%2FB":           "/items/%C3%A9/A%2FB",
		"/items/one two/A%2fB":     "/items/one%20two/A%2fB",
		"/é/%2B%3A%25%3F%23/a(b)!": "/%C3%A9/%2B%3A%25%3F%23/a(b)!",
		"/%C3%A9/A%2FB":            "/%C3%A9/A%2FB",
	} {
		u := WebURL("https://CATALOG.example:443" + path + "?q=%2F#top")
		if u == nil || u.String() != "https://catalog.example"+want+"?q=%2F#top" {
			t.Errorf("path %q became %v", path, u)
		}
	}
}
