// Package chromler supplies the version and configuration shared by the CLI and worker.
package chromler

import _ "embed"

const Version = "2.0.0" // x-release-please-version

//go:embed config.schema.json
var Schema []byte

//go:embed config.example.jsonc
var Example []byte

// BrowserPresets supplies the same catalog to the CLI and the worker.
//
//go:embed internal/browser/presets.json
var BrowserPresets []byte
