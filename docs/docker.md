# Docker and WireGuard

All project development and tests run inside Docker. Node 26 LTS, TypeScript 7, pinned pnpm, Chromium
and production dependencies are installed in the relevant image stages. The runtime runs compiled
JavaScript as the unprivileged `node` user and invokes operator commands directly with Node.

The default stack has browser-vpn-config (one-shot JSONC/secret validation), vpn (Gluetun), and worker.
The optional http profile adds independent http-vpn-config and http-vpn. The offline vpn-config service
validates both inputs and supports updates from older launchers. The host Rust CLI provides
the terminal dashboard and deployment commands. The chromler container service supports one-shot CLI use.

For an installed application, use the [guided installer and management commands](deployment.md).
The commands below are for source development and container verification.

## Build and configure

Build and export the Linux CLI, then ask it to build and install the matching image from the checkout:

```bash
docker build --target cli-artifact --output type=local,dest=./dist .
./dist/chromler install --build "$PWD"
```

For direct development with the source Compose files, use the commands below.

The installer packages [`compose.yaml`](../compose.yaml) as the base for both source and release deployments.
The [development override](../compose.dev.yaml) adds the local build and compiled CLI service.

Copy .env.example to .env and config.example.jsonc to config.jsonc only when these files do not exist.
Configure the image, required JSONC mount and provider WireGuard secret source in .env; all service runtime settings
belong in JSONC. Keep credentials in ignored secrets/ or mount an original file read-only, preserving it.
Both VPN setup services run with network disabled and write separate generated volumes; Gluetun selects
provider peers from its catalog without resolving the original endpoint during setup.

Run direct Compose commands from the physical deployment directory. When running from another
directory, set `CHROMLER_DEPLOYMENT_DIR` to the physical path containing the deployment's
`compose.yaml`. Offline setup checks the directory against the owner recorded in the state volume.
For unclaimed legacy volumes, verify the original deployment and run `chromler validate` there once.

```bash
docker build --tag chromler:local .
# Set CHROMLER_IMAGE=chromler:local in .env.
docker compose run --rm --no-deps browser-vpn-config validate-browser
docker compose up -d --wait worker
```

These commands select the browser group. For HTTP alone, set `vpns.browser.enabled` to false
and `vpns.http.enabled` to true. Use `docker compose --profile http run --rm --no-deps http-vpn-config validate-http`
then `docker compose --profile http up -d --wait http-vpn`. Verify with `chromler check http`.
To run both, enable both in JSONC, validate with `docker compose --profile http run --rm --no-deps vpn-config validate`
and use `docker compose --profile http up -d --wait worker http-vpn`.
Direct Compose commands select services explicitly. Use the CLI to release a disabled pool or swap pools.

Use the worker coordinator to verify browser VPN health and its exit before making an authorized
external CLI request.

```bash
docker compose exec -T worker node /app/build/operator.js check-vpn --role=browser --wait-ms=120000
# After verification succeeds, substitute an approved URL for this example.
docker compose -f compose.yaml -f compose.dev.yaml run --rm chromler https://catalog.example/page
```

Suspend requests to the affected site after 403/429 or a browser challenge and respect
`Retry-After`. The worker coordinates configured `extraBlockStatuses` recovery and enforces saved
policy. The container CLI submits to the worker. HTTP proxy clients manage their own scheduling.

The [container CLI](cli.md) and diagnostic commands use the worker. Rebuild the development image after source edits.

```bash
docker compose -f compose.yaml -f compose.dev.yaml run --rm chromler --browser-version
```

Worker and CLI share the browser VPN namespace and use Gluetun DNS at 127.0.0.1.
The installer packages the same [resolver file](../resolv.conf) used by the source deployment.
IPv6 is disabled, kill switches remain enabled and no direct fallback exists.
The HTTP proxy resolves destinations inside its separate VPN. The terminal dashboard uses Docker
Compose to read cached status and optional diagnostic snapshots from the running worker.

Read [configuration application](configuration.md) before replacing a VPN container.
Browser VPN replacement requires stopping worker, establishing VPN health and recreating worker in the
new namespace. HTTP changes affect its own group only. Never delete state volumes during upgrades.

## Verify offline

```bash
docker build --target test --tag chromler-test .
docker run --rm --network none --read-only \
  --tmpfs /tmp:size=512m,mode=1777 --shm-size 256m \
  --cap-drop ALL --security-opt no-new-privileges:true \
  --pids-limit 256 --memory 1g chromler-test
docker run --rm --network none --read-only --tmpfs /tmp \
  chromler-test sh -c './node_modules/.bin/oxlint src/ scripts/ --report-unused-disable-directives-severity error && ./node_modules/.bin/oxfmt . --check && node scripts/config-reference.mjs --check && node build/runtime-config.js config.example.jsonc'
sh scripts/check-compose.sh
```

Check the Rust CLI with the pinned toolchain and locked dependencies:

```bash
docker build --target cli-check --tag chromler-cli-check .
docker run --rm --network none chromler-cli-check sh -ec '
  cargo fmt --check &&
  cargo test --locked --offline &&
  cargo check --locked &&
  cargo clippy --locked --all-targets --all-features -- -D warnings &&
  RUSTDOCFLAGS="-D warnings" cargo doc --locked --no-deps &&
  cargo build --locked --release
'
```

`sh scripts/check-compose.sh` validates the base and development override across all profiles
with `.env.example`. Pass the local test image tag to also run the resolved development CLI's
`--help` entry point inside a network-isolated container.

Builds use the packageManager-pinned pnpm and frozen lockfile. TypeScript 7 compiles the application;
Oxlint is the sole linter and Oxfmt handles formatting. Oxfmt preserves the prior style and
exclusions; automatic import and package-key sorting are disabled. Inside the development container, use
`pnpm lint`, `pnpm lint-fix` and `pnpm format`.
Keep optional dependencies enabled so the native compiler, linter and oxlint-tsgolint platform binaries
are installed. Oxlint checks src/ and scripts/; TypeScript files also get type-aware checks. The
correctness rules from the Oxc, Unicorn, Promise and Import plugins are enabled, with strict equality
allowing nullish comparisons. Background promises must handle rejection; void alone is insufficient.
Test registrations are explicitly awaited; unawaited subtests remain checked as well. Native browser
getters have narrow, explained receiver-preserving exceptions, and unused lint suppression comments
fail the check.

Oxfmt checks the maintained repository files, including scripts, JSON, Compose, workflows and docs.
Its exact version and LF line endings keep results consistent; two-space code, four-space JSON,
single quotes, no semicolons and 120-column wrapping retain the project's existing style.
The `ignorePatterns` in `.oxfmtrc.json` protect local settings, credentials, build outputs, generated references, release
artifacts and historical reports. Generated JSONC/schema files are checked by config:check instead.
The [acceptance coverage](acceptance.md) lists the fixture matrix. Run external diagnostics only
through the verified project VPN, with explicitly authorized origins and request limits.

Select a local build or a published release image and preserve mounts/volumes. Building locally
never publishes an image or release. See the [standalone deployment](deployment.md) and
[HTTP service contract](service.md).

## CI coverage

Pull requests and version tags run offline fixtures, source quality and Compose checks on
`ubuntu-26.04` (AMD64) and `ubuntu-26.04-arm` (ARM64). Both jobs also build the runtime image
and check that its browser starts. Main-branch pushes build the AMD64 test image and run the
fixture, quality and Compose checks.

Publishing a release to GHCR requires both architecture jobs and a matching version tag.
Images include an SBOM, provenance and a digest reported in the [workflow summary](releases.md).

## Dependency update policy

Dependabot checks the existing Docker, Compose, devcontainer and GitHub Actions dependencies every
Monday at 08:00 Europe/Rome. Routine minor/patch changes are grouped, with at most two open version-update
PRs per ecosystem. Other major upgrades remain individual reviews. The base Compose file pins Gluetun
by version and multi-platform SHA-256 digest.
These groups and PR limits do not apply to the separate security-update queue.

Node Docker major upgrades receive separate review. When upgrading Node, test the Dockerfile,
Container workflow and devcontainer together. The Dockerfile pins the build frontend and both Node
base stages by version tag and multi-platform SHA-256 digest. Update both Node base references
alongside the Node reference used for release validation in the Container workflow.

External GitHub Actions are pinned to full commit SHAs of reviewed publisher releases, with exact
version comments beside each pin. Dependabot's scheduled
version updates can maintain both the hashes and those comments. GitHub currently generates Dependabot vulnerability
alerts for Actions using semantic-version references only, so SHA pinning does not provide that alert
coverage; review the scheduled action update PRs. See
[GitHub's pinning guidance](https://docs.github.com/en/actions/reference/security/secure-use#using-third-party-actions)
and [Dependabot alert limitations](https://docs.github.com/en/code-security/concepts/supply-chain-security/dependabot-alerts#limitations).

Container workflows use the exact pnpm version from `packageManager` and
`pnpm install --frozen-lockfile`. Distribution uses GHCR images.
