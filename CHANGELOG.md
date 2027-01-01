# Changelog

## [2.0.0](https://github.com/wanted80/chromler/compare/v1.4.1...v2.0.0) (2027-01-01)


### ⚠ BREAKING CHANGES

* The JavaScript crawl(url, options) export is removed. Use POST /crawl and map pageLoadTimeoutMs to timeoutMs. Run the new Go launcher for the first upgrade of an existing deployment. The launcher accepts only Go deployment bundles, including for rollbacks.

### Features

* migrate the Chromler worker and CLI to Go ([#24](https://github.com/wanted80/chromler/issues/24)) ([4dc0215](https://github.com/wanted80/chromler/commit/4dc0215855dc5991c46e16a0e4639243033a9ba4))

## [1.4.1](https://github.com/wanted80/chromler/compare/v1.4.0...v1.4.1) (2026-12-31)


### Bug Fixes

* **worker:** preserve navigation timeouts and retry the original URL ([#22](https://github.com/wanted80/chromler/issues/22)) ([8469d86](https://github.com/wanted80/chromler/commit/8469d86f59f7acdd822f5c86ed33c30cb25817f1))

## [1.4.0](https://github.com/wanted80/chromler/compare/v1.3.0...v1.4.0) (2026-12-29)


### Features

* **worker:** skip idle waits for rendered JSON and explain slow HTTP responses ([#20](https://github.com/wanted80/chromler/issues/20)) ([cad9b37](https://github.com/wanted80/chromler/commit/cad9b379cc6b7d032eadc2f2e1242aa448246408))

## [1.3.0](https://github.com/wanted80/chromler/compare/v1.2.1...v1.3.0) (2026-12-29)


### Features

* **crawl:** capture original JSON documents in the worker and CLI ([#17](https://github.com/wanted80/chromler/issues/17)) ([726e783](https://github.com/wanted80/chromler/commit/726e783af01601bc97071715de24193158b48241))


### Bug Fixes

* **worker:** retry HTTP 522 within the original crawl budget ([#16](https://github.com/wanted80/chromler/issues/16)) ([7f6bafd](https://github.com/wanted80/chromler/commit/7f6bafdaa9ab03f17a182947d3643caf21b77e34))

## [1.2.1](https://github.com/wanted80/chromler/compare/v1.2.0...v1.2.1) (2026-12-29)


### Bug Fixes

* **vpn:** retry dropped Gluetun status reads and log verification outcomes ([#14](https://github.com/wanted80/chromler/issues/14)) ([8d050c0](https://github.com/wanted80/chromler/commit/8d050c0d663e65cbdd42b0108fe8630de722a9ae))

## [1.2.0](https://github.com/wanted80/chromler/compare/v1.1.3...v1.2.0) (2026-12-16)


### Features

* **cli:** add outdated and default updates to the latest stable release ([#10](https://github.com/wanted80/chromler/issues/10)) ([8900a89](https://github.com/wanted80/chromler/commit/8900a89bdb5b6e9907ca9faa28324c3cca2d460e))

## [1.1.3](https://github.com/wanted80/chromler/compare/v1.1.2...v1.1.3) (2026-12-16)


### Bug Fixes

* **browser:** handle empty HTTP reason phrases in Chromium ([#8](https://github.com/wanted80/chromler/issues/8)) ([b200197](https://github.com/wanted80/chromler/commit/b200197253620a9898c138eda504566c3eaeb05e))

## [1.1.2](https://github.com/wanted80/chromler/compare/v1.1.1...v1.1.2) (2026-12-16)


### Bug Fixes

* **cli:** distinguish HTTP VPN health from exit verification ([#6](https://github.com/wanted80/chromler/issues/6)) ([250c0a5](https://github.com/wanted80/chromler/commit/250c0a52e7299247bf7feb1993a111ecde2a810e))

## [1.1.1](https://github.com/wanted80/chromler/compare/v1.1.0...v1.1.1) (2026-12-12)


### Bug Fixes

* **release:** upload CLI assets before publishing immutable releases ([#4](https://github.com/wanted80/chromler/issues/4)) ([48b9569](https://github.com/wanted80/chromler/commit/48b9569aa36e9b260b2a6260e18266128ccdf8f5))

## [1.1.0](https://github.com/wanted80/chromler/compare/v1.0.0...v1.1.0) (2026-12-12)


### Features

* run browser and HTTP VPNs independently and harden crawl recovery ([#2](https://github.com/wanted80/chromler/issues/2)) ([280fb12](https://github.com/wanted80/chromler/commit/280fb1266dd89433636c788dd134cc5b8282714e))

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
