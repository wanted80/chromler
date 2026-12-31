package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/vpn"
	"golang.org/x/term"
)

type installOptions struct {
	image, build, bin                   string
	nonInteractive, httpOnly            bool
	provider, country, file             string
	httpProvider, httpCountry, httpFile string
}

func (o *installOptions) flags(f *pflag.FlagSet) {
	f.StringVar(&o.image, "image", "", "Image tag or digest, defaults to the latest public release")
	f.StringVar(&o.build, "build", "", "Build chromler:local from this checkout")
	f.StringVar(&o.bin, "bin-dir", "", "Directory for the launcher")
	f.BoolVar(&o.nonInteractive, "non-interactive", false, "Use options and defaults without prompting")
	f.BoolVar(&o.httpOnly, "http-only", false, "Install only the HTTP proxy")
	f.StringVar(&o.provider, "provider", "", "Browser VPN provider")
	f.StringVar(&o.country, "country", "", "Browser VPN country")
	f.StringVar(&o.file, "wireguard", "", "Browser WireGuard file")
	f.StringVar(&o.httpProvider, "http-provider", "", "HTTP VPN provider")
	f.StringVar(&o.httpCountry, "http-country", "", "HTTP VPN country")
	f.StringVar(&o.httpFile, "http-wireguard", "", "HTTP WireGuard file")
}

func (o *installOptions) credentials() error {
	interactive := !o.nonInteractive && term.IsTerminal(int(os.Stdin.Fd()))
	answers := bufio.NewScanner(os.Stdin)
	ask := func(label string, field *string, fallback string) error {
		if *field != "" {
			return nil
		}
		*field = fallback
		if !interactive {
			return nil
		}
		fmt.Fprintf(os.Stderr, "  %s [%s] ", label, fallback)
		if !answers.Scan() {
			return input("Setup input ended. Use --non-interactive to supply options in advance.")
		}
		if text := strings.TrimSpace(answers.Text()); text != "" {
			*field = text
		}
		return nil
	}
	if o.httpOnly {
		if err := ask("HTTP VPN provider", &o.httpProvider, "airvpn"); err != nil {
			return err
		}
		o.provider, o.country = o.httpProvider, "Netherlands"
	} else {
		if !interactive && o.file == "" {
			return input("Supply --wireguard FILE or run install in a terminal.")
		}
		if interactive && o.provider == "" {
			progress("Setup", "Supported providers: airvpn, fastestvpn, ivpn, mullvad, nordvpn, protonvpn, surfshark, windscribe")
		}
		if err := ask("Browser VPN provider", &o.provider, "airvpn"); err != nil {
			return err
		}
		if err := ask("Browser VPN country", &o.country, "Netherlands"); err != nil {
			return err
		}
		if err := ask("WireGuard file", &o.file, ""); err != nil {
			return err
		}
		if o.file == "" {
			return input("Supply --wireguard FILE.")
		}
		if err := ask("Separate HTTP VPN provider", &o.httpProvider, "disabled"); err != nil {
			return err
		}
	}
	if !config.ValidProvider(o.provider) {
		return input("Unsupported VPN provider.")
	}
	if o.httpProvider == "disabled" {
		if o.httpFile != "" || o.httpCountry != "" {
			return input("HTTP options require --http-provider.")
		}
		o.httpCountry = "Sweden"
		return nil
	}
	if !config.ValidProvider(o.httpProvider) {
		return input("Unsupported HTTP VPN provider.")
	}
	if err := ask("HTTP VPN country", &o.httpCountry, "Sweden"); err != nil {
		return err
	}
	prompt := "HTTP WireGuard file"
	if !o.httpOnly {
		prompt += " (empty shares the browser credential)"
	}
	if err := ask(prompt, &o.httpFile, ""); err != nil {
		return err
	}
	if o.httpOnly && o.httpFile == "" {
		return input("--http-only requires --http-wireguard FILE.")
	}
	return nil
}

func credential(name string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	if suffix, ok := strings.CutPrefix(name, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		name = filepath.Join(home, suffix)
	}
	file, _, err := openRegular(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readCredential(file)
}

func readCredential(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, (256<<10)+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 256<<10 {
		return nil, input("The WireGuard file must be nonempty and at most 256 KiB.")
	}
	return data, nil
}

func (o installOptions) separateHTTP() bool { return o.httpFile != "" && o.httpFile != o.file }

type credentials struct{ browser, http []byte }

func (o installOptions) readCredentials() (credentials, error) {
	var data credentials
	var err error
	if data.browser, err = credential(o.file); err != nil {
		return credentials{}, err
	}
	if o.separateHTTP() {
		data.http, err = credential(o.httpFile)
	}
	return data, err
}

func (o installOptions) initialConfiguration() object {
	httpEnabled := o.httpProvider != "disabled"
	if !httpEnabled {
		o.httpProvider = o.provider
	}
	first := object{"provider": o.provider, "countries": []string{o.country}}
	if o.httpOnly {
		first["enabled"] = false
	}
	return object{
		"version": 1, "chromler": object{"browserUpdates": object{"onFirstStart": true}},
		"vpns": object{
			"browser": first,
			"http":    object{"enabled": httpEnabled, "provider": o.httpProvider, "countries": []string{o.httpCountry}},
		},
	}
}

// Generate and validate the minimal configuration locally. Source files are
// never passed to Docker, embedded in a command, or printed in diagnostics.
func (stage deployment) writeConfiguration(data object, secrets credentials) error {
	source, err := json.Marshal(data)
	if err != nil {
		return err
	}
	cfg, err := config.Parse(source)
	if err != nil {
		return invalid("%s", err)
	}
	if err = vpn.ValidateCredentials(cfg, secrets.browser, secrets.http); err != nil {
		return invalid("WireGuard configuration failed validation. Check credentials and independent country pools.")
	}
	updates := cfg.Chromler.BrowserUpdates
	policy := object{
		"enabled": updates.Enabled, "automatic": updates.Automatic,
		"weekday": updates.Weekday, "time": updates.Time, "timezone": updates.Timezone,
		"windowMs": updates.WindowMs,
	}
	// Only newly generated settings can omit options unknown to a pinned
	// release. Existing files always go to the target parser unchanged.
	schema, err := stage.schema()
	if err != nil {
		return err
	}
	if _, err := field(schema, "chromler.browserUpdates.onFirstStart"); err == nil {
		policy["onFirstStart"] = updates.OnFirstStart
	}
	data["chromler"] = object{"browserUpdates": policy}
	if err = os.Mkdir(stage.path("secrets"), 0700); err != nil {
		return err
	}
	for name, secret := range map[string][]byte{"wireguard.conf": secrets.browser, "http-wireguard.conf": secrets.http} {
		if secret != nil {
			if err = writeFile(stage.path("secrets/"+name), secret, 0600); err != nil {
				return err
			}
		}
	}
	return writeJSON(stage.path("config.jsonc"), data, 0644)
}

func writeJSON(path string, data object, mode os.FileMode) error {
	source, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(source, '\n'), mode)
}
