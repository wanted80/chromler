package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A readable bind mount can leave too little room for the staging suffix.
// In that case the write must fail without truncating the source.
func TestPathLimitDuringAtomicWrite(t *testing.T) {
	f := newFixture(t)
	f.install()
	dir := t.TempDir()
	const maxDir = unix.PathMax - 18
	for len(dir) < maxDir {
		size := min(180, maxDir-len(dir)-1)
		if size == 0 {
			break
		}
		dir = filepath.Join(dir, strings.Repeat("x", size))
	}
	check(t, os.MkdirAll(dir, 0700))
	name := filepath.Join(dir, "config.jsonc")
	original := f.read("deployment/config.jsonc")
	check(t, os.WriteFile(name, []byte(original), 0644))
	f.write("docker", strings.Replace(fakeDocker, `"source":"config.jsonc"`, `"source":"`+name+`"`, 1))
	if err := f.command("config", "set", "debug.enabled", "true"); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Fatalf("expected a staging error for the long path, got %v", err)
	}
	data, err := os.ReadFile(name)
	check(t, err)
	if string(data) != original {
		t.Fatal("failed atomic edit changed the original file")
	}
	// Leave room for /config.schema.json but not /secrets/wireguard.conf.
	stage := deployment{dir[:unix.PathMax-len("/secrets/wireguard.conf")]}
	check(t, os.MkdirAll(stage.dir, 0700))
	options := installOptions{provider: "airvpn", country: "Netherlands", httpProvider: "disabled", httpCountry: "Sweden"}
	err = stage.writeConfiguration(options.initialConfiguration(), credentials{browser: []byte(f.read("provider.conf"))})
	if !errors.Is(err, unix.ENAMETOOLONG) {
		t.Fatalf("expected a failed credential copy, got %v", err)
	}
}
