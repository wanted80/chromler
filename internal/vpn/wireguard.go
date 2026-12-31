// Package vpn prepares the two Gluetun services and coordinates verification and recovery.
package vpn

import (
	"crypto"
	"crypto/ecdh"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/wanted80/chromler/internal/config"
)

type applied struct {
	Version   int      `json:"version"`
	Provider  string   `json:"provider"`
	Identity  string   `json:"identity"`
	Countries []string `json:"countries"`
}

var validHash = regexp.MustCompile("^[0-9a-f]{64}$")

// AppliedPool exposes the provider and countries of a validated record without its identity.
func AppliedPool(data []byte) (string, []string, error) {
	a, err := parseApplied(data)
	return a.Provider, a.Countries, err
}

func parseApplied(data []byte) (applied, error) {
	var a applied
	err := errors.New("invalid applied VPN state; refusing an unsafe change")
	if json.Unmarshal(data, &a) != nil || a.Version != 2 || !config.ValidProvider(a.Provider) || !validHash.MatchString(a.Identity) || len(a.Countries) == 0 || len(a.Countries) > 100 {
		return applied{}, err
	}
	for _, country := range a.Countries {
		if strings.TrimSpace(country) == "" {
			return applied{}, err
		}
	}
	return a, nil
}

// CountrySet matches aliases and country codes across configured and applied pools.
func CountrySet(countries []string) map[string]bool {
	set := make(map[string]bool, len(countries))
	for _, country := range countries {
		if c, ok := config.HTTPCountry(country); ok {
			set[c.Code] = true
		} else {
			set[strings.ToLower(strings.TrimSpace(country))] = true
		}
	}
	return set
}

func independent(a, b applied) error {
	if a.Provider != b.Provider || a.Identity != b.Identity {
		return nil
	}
	err := errors.New("shared WireGuard identity requires explicit non-overlapping countries; stop both VPNs before swapping pools")
	if len(a.Countries) == 0 || len(b.Countries) == 0 {
		return err
	}
	first := CountrySet(a.Countries)
	for country := range CountrySet(b.Countries) {
		if first[country] {
			return err
		}
	}
	return nil
}

func parseWireguard(data []byte) (map[string]string, error) {
	fields := map[string]string{}
	section := ""
	seen := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		if n := strings.IndexAny(line, "#;"); n >= 0 {
			line = line[:n]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if (line != "[Interface]" && line != "[Peer]") || seen[line] {
				return nil, errors.New("unsupported or duplicate WireGuard section")
			}
			seen[line] = true
			section = line[1:len(line)-1] + "."
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section == "" || strings.TrimSpace(key) == "" {
			return nil, errors.New("invalid WireGuard configuration")
		}
		key = section + strings.TrimSpace(key)
		if _, ok := fields[key]; ok {
			return nil, errors.New("duplicate WireGuard field")
		}
		fields[key] = strings.TrimSpace(value)
	}
	return fields, nil
}

type prepared struct {
	applied
	wireguard string
}

// Fingerprint the encoded public key, preserving the SPKI representation used
// to recognize existing devices when a deployment upgrades.
func deviceIdentity(key crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// Construct only Gluetun's native credentials. Source endpoints, DNS, shell hooks and peers
// must never be copied into an executable setup script.
func prepare(v config.VPN, data []byte) (prepared, error) {
	if !v.Enabled || !config.ValidProvider(v.Provider) {
		return prepared{}, errors.New("VPN provider unavailable or disabled")
	}
	f, err := parseWireguard(data)
	if err != nil {
		return prepared{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(f["Interface.PrivateKey"])
	if err != nil || len(f["Interface.PrivateKey"]) != 44 {
		return prepared{}, errors.New("invalid or missing Interface.PrivateKey")
	}
	// X25519 validates key length and handles WireGuard's clamping rules.
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return prepared{}, errors.New("invalid WireGuard identity")
	}
	for _, name := range []string{"Peer.PublicKey", "Peer.PresharedKey"} {
		key := f[name]
		if key == "" && !(v.Provider == "airvpn" && name == "Peer.PresharedKey") {
			continue
		}
		raw, e := base64.StdEncoding.DecodeString(key)
		if e != nil || len(key) != 44 || len(raw) != 32 {
			return prepared{}, fmt.Errorf("invalid or missing %s", name)
		}
	}
	var ips []string
	addresses, provided := f["Interface.Address"]
	if !provided {
		addresses = map[string]string{"nordvpn": "10.5.0.2/32", "protonvpn": "10.2.0.2/32"}[v.Provider]
	}
	for item := range strings.SplitSeq(addresses, ",") {
		address := strings.TrimSpace(item)
		ip, prefix, _ := strings.Cut(address, "/")
		bits, err := strconv.ParseUint(prefix, 10, 8)
		if err == nil && bits <= 32 && ipv4(ip) {
			ips = append(ips, address)
		}
	}
	if len(ips) == 0 {
		return prepared{}, errors.New("IPv4 WireGuard interface address required")
	}
	if routes, ok := f["Peer.AllowedIPs"]; ok {
		full := false
		for route := range strings.SplitSeq(routes, ",") {
			if strings.TrimSpace(route) == "0.0.0.0/0" {
				full = true
			}
		}
		if !full {
			return prepared{}, errors.New("WireGuard peer must route all IPv4 traffic")
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "[Interface]\nPrivateKey = %s\nAddress = %s\n", f["Interface.PrivateKey"], strings.Join(ips, ", "))
	number := func(section, key string, low, high uint64) error {
		raw := f[section+"."+key]
		if raw == "" {
			return nil
		}
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n < low || n > high {
			return fmt.Errorf("invalid WireGuard %s", key)
		}
		fmt.Fprintf(&out, "%s = %s\n", key, raw)
		return nil
	}
	if err := number("Interface", "MTU", 576, 9000); err != nil {
		return prepared{}, err
	}
	out.WriteString("\n[Peer]\n")
	if psk := f["Peer.PresharedKey"]; psk != "" {
		fmt.Fprintf(&out, "PresharedKey = %s\n", psk)
	}
	out.WriteString("AllowedIPs = 0.0.0.0/0\n")
	if err := number("Peer", "PersistentKeepalive", 0, 65535); err != nil {
		return prepared{}, err
	}
	identity, err := deviceIdentity(priv.PublicKey())
	return prepared{applied{2, v.Provider, identity, v.Countries}, out.String()}, err
}

// ValidateCredentials is shared with the host installer. A missing HTTP credential
// selects the browser credential, subject to the same pool restrictions as setup.
func ValidateCredentials(cfg config.Config, browser, http []byte) error {
	var first prepared
	var err error
	if cfg.VPNs.Browser.Enabled {
		first, err = prepare(cfg.VPNs.Browser, browser)
		if err != nil {
			return err
		}
	} else if !cfg.VPNs.HTTP.Enabled {
		return errors.New("choose a VPN to install")
	}
	if cfg.VPNs.HTTP.Enabled {
		if http == nil {
			http = browser
		}
		second, err := prepare(cfg.VPNs.HTTP, http)
		if err != nil {
			return err
		}
		if cfg.VPNs.Browser.Enabled {
			return independent(first.applied, second.applied)
		}
	}
	return nil
}
