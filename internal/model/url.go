package model

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

// Embedded resource origins can contain underscores. Keep IDNA validation
// and restrict the ASCII output separately from the top-level allowlist.
var originIDNA = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.StrictDomainName(false))
var originHost = regexp.MustCompile(`^[a-z0-9._-]+$`)

// Keep valid path punctuation and existing escapes accepted by net/url.
var pathNeedsEscape = regexp.MustCompile(`[^a-zA-Z0-9._~!$&'()*+,;=:@%/\[\]-]+`)

// WebURL uses the same host and port for permission checks, browser contexts
// and saved origin state. Callers must still enforce their own origin policy.
func WebURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.ContainsAny(raw, "\\\r\n\t") {
		return nil
	}
	host, port := u.Hostname(), u.Port()
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return nil
		}
		port = strconv.FormatUint(n, 10)
	}
	if strings.Contains(host, ":") {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" {
			return nil
		}
		if ip.Is4In6() {
			// URL.origin stores mapped IPv4 addresses as two hexadecimal groups.
			v4 := ip.As4()
			host = fmt.Sprintf("[::ffff:%x:%x]", binary.BigEndian.Uint16(v4[:2]), binary.BigEndian.Uint16(v4[2:]))
		} else {
			host = "[" + ip.String() + "]"
		}
	} else {
		host, err = originIDNA.ToASCII(host)
		if err != nil || !originHost.MatchString(host) {
			return nil
		}
	}
	u.Host = host
	if port != "" && !(u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80") {
		u.Host += ":" + port
	}
	if u.Path == "" {
		u.Path = "/"
	} else if u.RawPath != "" {
		// If even one byte is unescaped, URL.String otherwise rebuilds the
		// entire path from decoded Path and turns an escaped slash into "/".
		u.RawPath = pathNeedsEscape.ReplaceAllStringFunc(u.RawPath, url.PathEscape)
	}
	return u
}

func CanonicalOrigin(raw string) string {
	u := WebURL(raw)
	if u == nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
