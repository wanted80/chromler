# Changelog

## [1.1.0](https://github.com/wanted80/chromler/compare/v1.0.0...v1.1.0) (2026-12-04)


### Features

* add initial Chromler implementation ([d75b28f](https://github.com/wanted80/chromler/commit/d75b28ff0e89d62eca2b78048ae15b43fa4db7d1))

## 1.0.0

Initial Chromler release.

- Downloadable Rust CLI for Linux AMD64 and ARM64 that pins the release image and installs its matching deployment files.
- Management commands for startup, live terminal status, updates, browser maintenance and uninstall.
  Uninstall preserves configuration, credentials and saved cooldowns.
- Scheduled browser updates enabled by default and an annotated settings reference via `chromler config example`.
- Docker image distribution with a persistent browser API for HTML and images and an optional independent HTTP VPN proxy.
- Eight native Gluetun WireGuard providers, explicit per-tunnel selection and offline credential validation.
- Provider-aware pool metadata, authenticated recovery and persistent timed cooldowns.
- Versioned configuration and persistent state.
- Bounded browser replacement retries, timeout-phase errors and an optional live diagnostics dashboard.
- Ubuntu 26.04 workflows for AMD64 and ARM64, with release checks, SBOM, provenance and published image digests.
