package chromler

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestRelease(t *testing.T) {
	if tag := os.Getenv("RELEASE_TAG"); tag != "" && tag != "v"+Version {
		t.Fatalf("tag %s differs from v%s", tag, Version)
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var manifest map[string]string
	if json.Unmarshal(read(".release-please-manifest.json"), &manifest) != nil || manifest["."] != Version {
		t.Fatal("release manifest differs from Go binaries")
	}
	var settings map[string]any
	if json.Unmarshal(read("release-please-config.json"), &settings) != nil || settings["draft"] != true || settings["force-tag-creation"] != true {
		t.Fatal("release must be tagged and remain a draft until assets are ready")
	}
	for file, part := range map[string]string{
		"Dockerfile":   "org.opencontainers.image.version=\"" + Version + "\"",
		".env.example": "ghcr.io/wanted80/chromler:" + Version,
		"compose.yaml": "ghcr.io/wanted80/chromler:" + Version,
	} {
		if !strings.Contains(string(read(file)), part) {
			t.Errorf("%s is missing %q", file, part)
		}
	}
}
