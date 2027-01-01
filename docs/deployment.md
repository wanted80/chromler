# Production operator guide

Run the Chromler image with Docker Compose. Follow this guide from top to bottom for a new
installation; use the later sections for configuration changes and upgrades.

## Prerequisites

The release CLI supports Linux AMD64 and ARM64. You need Docker with Compose, `/dev/net/tun`,
and a supported provider’s WireGuard file. Stable release checks use Docker Buildx to read
image metadata from GHCR.

The browser worker has a 2 GiB memory limit. Chrome can exceed 1 GiB while loading pages; a lower
limit can kill browser processes and leave an HTML read waiting until its timeout. Check container
memory usage and out-of-memory counters when diagnosing repeated timeouts, even if the host has free RAM.

Run the host CLI from a user account that has access to the Docker daemon.

## Install

[Download and verify the Linux launcher](releases.md) for your architecture.
On AMD64, run these commands from the download directory.

```sh
chmod +x chromler-linux-amd64
./chromler-linux-amd64 install
```

The CLI pulls the stable release by digest, extracts its deployment files, and asks for your
provider, country, and WireGuard file. HTTP starts disabled. Run `chromler start` after setup.
To build from source, export the CLI using the [Docker build instructions](docker.md#build-and-configure)
and run `chromler install --build /path/to/checkout`.

The defaults are `~/.local/share/chromler` for deployment files and `~/.local/bin/chromler` for
the command. `XDG_DATA_HOME` is respected. If your shell does not include `~/.local/bin` in `PATH`,
the installer prints the full command path, which works immediately. Add the directory to your
shell's `PATH` for the short command; the installer does not edit shell profiles or install host packages.

For unattended installation or custom locations:

```sh
chromler install --non-interactive --dir "$HOME/chromler" \
  --provider airvpn --country Spain --wireguard /path/to/provider.conf
```

Use `--image chromler:local` to reuse a local build or pass a published tag or digest to select a
specific release. `--http-provider`, `--http-country` and optional `--http-wireguard` configure
the second tunnel. Run `chromler install --help` for all options.

For a new standalone HTTP proxy, supply just the HTTP credential. For example, run

```sh
chromler install --non-interactive --http-only \
  --http-provider airvpn --http-country Spain --http-wireguard /path/to/provider.conf
chromler start
chromler check http
```

Re-running the installer refreshes managed files and selects the requested image while preserving
`config.jsonc`, all other `.env` settings, credentials and saved Docker volumes. For source installations, `chromler update` rebuilds from that checkout and applies the new image.
A conflicting launcher or unrelated nonempty directory is rejected. Run one installation or
management operation at a time.

The host CLI uses the Compose project name saved in the deployment’s `.env` for every lifecycle command. For older deployments started under a shell override, set `COMPOSE_PROJECT_NAME` in `.env` to that existing project before managing it.

Use a distinct project name for each deployment directory. The CLI records directory ownership
in the empty `chromler-owner-<project>` Docker volume and retains that record across `down`.
Offline setup also records the directory in the state volume for direct Compose use.
For legacy volumes whose containers were removed before ownership was recorded, confirm the
original project name and directory, then run `docker compose create vpn-release` in that directory.
It creates a stopped setup container so `chromler validate` can verify and record ownership.

`.env` selects the image, file mounts, localhost ports, Docker project name and container health
settings. `config.jsonc` controls chromler behavior and VPN pools. Use `chromler config` to locate it,
`chromler config show` to view it, or `chromler config edit` to open `$EDITOR` (default `vi`; set
`EDITOR` to an editor executable). `chromler config example` shows available settings and defaults.
Use `chromler config list` to browse keys, `chromler config describe KEY` for their types and limits,
and `chromler config get KEY` for one resolved value. `chromler config show --effective` prints all
resolved values from the saved file, including defaults and enabled features. `config set KEY VALUE` accepts JSON or a
plain string. `config unset KEY` removes the override when the key is optional. For example:

```sh
chromler config describe chromler.browserUpdates.timezone
chromler config set chromler.browserUpdates.timezone UTC
chromler apply chromler
```

## Daily commands

```sh
chromler start
chromler doctor
chromler status
chromler dashboard
chromler logs
chromler check
chromler stop
```

`status` displays a snapshot of VPN health, applied providers,
countries, exit IPs, worker readiness, browser version, queue counts, recovery and site cooldowns.
`doctor` [checks the deployment](cli.md#check-a-deployment) and suggests how to address failures.
`dashboard` opens the live terminal view. Press **1** for overview, **2** for diagnostics,
**3** for resources, **4** for browser updates, **5** for VPNs, **R** to refresh or **Q** to quit.
Set `NO_COLOR` to disable color.
Both views read the worker's cached status without initiating external checks. They report a stopped
worker explicitly. `logs vpn` and `logs http-vpn` show the respective logs.

For the HTTP VPN, **Healthy (Gluetun)** means Gluetun reports a healthy tunnel with consistent exit IP
and country data. Run `chromler check http` to verify the exit independently. With native Gluetun data,
**Verified** returns to **Healthy (Gluetun)** when the check expires (60 seconds by default).
Normal proxy traffic does not renew the check. **Verification failed** means the independent check
failed even though Gluetun still reports a healthy tunnel.

## Uninstall

`chromler uninstall` removes the deployment containers, network, launcher and installed bundle.
It preserves the image, configuration, WireGuard files, and Docker volumes, including site
cooldowns. Run the installer again for the same deployment directory to reuse that configuration
and state.

## Minimal configuration

The installer creates a minimal `config.jsonc` like this:

```json
{
  "version": 1,
  "vpns": {
    "browser": { "provider": "airvpn", "countries": ["Netherlands"] },
    "http": { "provider": "airvpn", "countries": ["Sweden"], "enabled": false }
  },
  "chromler": {
    "browserUpdates": {
      "enabled": true,
      "automatic": true,
      "onFirstStart": true,
      "weekday": 4,
      "time": "07:00",
      "timezone": "Europe/Rome",
      "windowMs": 900000
    }
  }
}
```

Both providers and country lists are required, even for a disabled role. Browser updates are
scheduled by default. The HTTP proxy, on-demand crawl observations and response-triggered VPN recovery each require
opting in. JSONC supports comments and trailing commas. Run `chromler config example` to see the
annotated defaults and add the settings you want to customize. See the [settings guide](configuration.md#find-and-apply-a-setting)
and [JSON Schema](../config.schema.json).

## Choose which VPNs run

Set both flags in the same `config.jsonc`. The CLI uses them on `start`, full `apply` and `update`.

| Mode                         | `vpns.browser.enabled` | `vpns.http.enabled` | Exit checks              |
| ---------------------------- | ---------------------- | ------------------- | ------------------------ |
| Browser and worker (default) | `true`                 | `false`             | `chromler check browser` |
| Standalone HTTP proxy        | `false`                | `true`              | `chromler check http`    |
| Both                         | `true`                 | `true`              | Run both checks          |

Use `chromler apply http` or `chromler apply browser` to change just that group. The browser
worker runs with the browser VPN and serves the API, dashboard data and cached HTTP status.
With only HTTP running, the proxy listens on localhost port 8888 by default and `chromler check http`
verifies its exit in the proxy's network namespace. The worker endpoints are unavailable.

For one WireGuard file, set `BROWSER_WIREGUARD_CONFIG` in `.env` and leave `HTTP_WIREGUARD_CONFIG`
empty. The installer does this when you specify `--http-provider` and omit `--http-wireguard`.
The installer rejects explicitly empty provider, country and WireGuard path options.
For example, `--http-wireguard=` fails so an empty shell variable cannot select a shared credential.
Use disjoint country pools for the same provider and key, for example Spain for the browser and
Sweden for HTTP. Renamed copies still have the same identity. To use separate credentials, set
`HTTP_WIREGUARD_CONFIG` to the HTTP device file. An HTTP-only install sets it automatically.
Independent providers or identities may use overlapping countries. See
[provider requirements](providers.md). Keep at most two
VPN sessions, including other consumers of the account. Browser countries must have a supported
[locale/timezone mapping](configuration.md#automatic-worker-browser-profiles).

## Start and verify

```sh
chromler pull # For published images; skip when using your local build.
chromler validate
chromler start
chromler check browser
chromler status
```

`pull` downloads images. `validate` checks JSONC and VPN identities offline. `start` generates settings,
starts the configured services, waits for VPN health and verifies each active exit.
`check browser` and `check http` verify VPN health and exit. When the worker is stopped,
`check http` runs a one-shot verifier inside the existing HTTP VPN namespace. Both paths use the
same persisted metadata lookup cooldowns and service wait limit. Use `chromler status --json`
to inspect service health, worker readiness and recovery details.
A failed command stops the sequence; resolve its reported error before continuing.

Send approved crawl requests to `http://127.0.0.1:3000/crawl`, with `Content-Type: application/json`:

```json
{
  "url": "https://catalog.example/page",
  "allowedOrigins": ["https://catalog.example"]
}
```

The reserved `.example` origin illustrates the request; replace it only with a permitted target.
The default response is HTML or image bytes. Use `"responseType": "json"` for the original JSON text.
The separate `Accept: application/json` header requests a JSON envelope with metadata.
See the [HTTP contract](service.md) for redirects, images and errors.

Allow the caller to wait longer than `chromler.crawlDeadlineMs` plus transfer time: for example,
450 seconds with the default 420-second crawl deadline. The worker keeps one accepted request open
through its internal retries and waits. Disable automatic client retries and proxy inheritance for
this localhost API. Worker restarts end open connections; queued jobs are held in memory.

To submit the same request from the CLI, specify the authorized target origin explicitly:

```sh
chromler crawl https://catalog.example/page --allow-origin https://catalog.example > page.html
```

Repeat `--allow-origin` for permitted top-level redirects. Use `--response-type json` to save a JSON
document. Add `--json` for the worker's structured result.

## Everyday configuration changes

After editing `config.jsonc`, check what changed and preview the affected group.
For example, after changing a browser timeout, run

```sh
chromler config diff
chromler apply chromler --dry-run
chromler validate
chromler apply chromler
chromler check browser
```

`config diff` shows running values on the left and saved values with defaults on the right.
It checks worker settings, debug settings, HTTP status settings and each running VPN's
provider, applied country pool, server filters and update settings. Filters use Gluetun's
format. If Chromler cannot verify a VPN's applied country pool, it marks it as unavailable.
It flags stopped services that are enabled in the file and hides exit verification addresses.
It skips setup-only settings, `.env` and credentials.

`apply --dry-run` previews the full deployment. Add a group to limit the preview.
It checks the configuration and deployment ownership without changing containers or
reserving volumes. Use `validate` to check credentials before applying. An apply
recreates the selected services even if their settings already match.

| Change                                                                | Apply command             |
| --------------------------------------------------------------------- | ------------------------- |
| Chromler timing, browser profile, rotation or browser-update settings | `chromler apply chromler` |
| Browser VPN pool, API/status ports or `vpns.browser.enabled`          | `chromler apply browser`  |
| HTTP VPN pool, proxy port or `vpns.http.enabled`                      | `chromler apply http`     |
| Worker observation settings or `debug.enabled`                        | `chromler apply debug`    |
| Several groups or deployment structure                                | `chromler apply`          |

To release the HTTP VPN's country pool, set `vpns.http.enabled` to `false` and run
`chromler apply http`. This stops the HTTP tunnel and releases its staged and applied settings.
A subsequent browser apply can use those countries. Applying all settings performs these steps in order.
Disabling the browser group works the same way. It stops the worker and browser VPN together.
To pause a group while retaining its pool, use `chromler stop browser` or `chromler stop http`.
The VPNs and worker use [Docker’s `unless-stopped` policy](https://docs.docker.com/engine/containers/start-containers-automatically/).
After Docker restarts, a group you stopped stays stopped. Running `chromler start` applies both enable flags again.

`start` and `apply` perform the same complete application. Targeted commands reduce interruptions.
The helper follows JSONC enable flags and selects Compose profiles itself. Run one helper at a time.
It validates before stopping services, preserves volumes, and reattaches the worker after browser
VPN replacement. Open requests end when the worker is recreated.

To enable the HTTP proxy, add `"enabled": true` inside `vpns.http`, apply HTTP, then run
`chromler check http`. It uses an independent tunnel and exposes `http://127.0.0.1:8888`;
the running worker serves cached status at `http://127.0.0.1:3002/status`. The dashboard overview opens with the default settings.
To collect crawl observations in the Diagnostics view, run `chromler config set debug.enabled true`
and `chromler apply debug`.

Native Gluetun IP/country fields may remain empty while the worker's verified fallback
is active; do not restart working downloads just to populate those fields. The internal command
`/usr/local/bin/chromler operator check-vpn --role=browser` (or `--role=http`) uses the same coordinator.
`--wait-ms=120000` bounds waiting without bypassing provider cooldowns. See
[metadata recovery](configuration.md#automatic-vpn-metadata-recovery) for timing and diagnostics.

For optional chromler-controlled recovery, add `"vpnRotation": { "enabled": true }` inside `chromler`
and apply chromler. A request can then select an additional blocked status with
`"extraBlockStatuses": [406]`. Only matching permitted main-document responses trigger recovery;
omission or `[]` adds none. With recovery disabled, a match returns `SITE_BLOCKED`. Built-in 403/429
responses and browser challenges end the crawl. Saved cooldowns and `Retry-After` remain in force.

HTTP 503 `SITE_VPN_RECOVERY_EXHAUSTED` means that an origin's shared recovery budget is exhausted.
Stop that origin's batch until the returned delay expires; other origins can continue. The default
stop is 24 hours and expires automatically. Restarting or changing settings does not erase it.
See [recovery and deadlines](configuration.md#request-budgets-and-browser-vpn-recovery).

Useful operator commands:

```sh
chromler help
chromler logs worker
chromler restart browser
chromler restart http
chromler stop
```

`restart` reconnects an existing VPN with its applied settings; it does not apply edits or guarantee
a different exit. Browser restart also stops and recreates the worker. Chromler-owned recovery uses
the authenticated control API and preserves the running containers and accepted requests.
For a shared-identity country swap, edit both pools and use `chromler swap-pools`. The helper
validates both WireGuard inputs, the proposed country pools and any retained browser control
credential before stopping either VPN or the worker. It repeats these checks under the setup
lock before staging the replacements. A first installation creates its credential during staging.

`stop` retains containers and volumes. `down` removes project containers/networks and retains volumes.
Use `chromler --dir /path/to/deployment status` to select a deployment. The installed command remembers
its deployment directory. `chromler help` also describes explicit orphan/image
cleanup; image pruning affects the whole Docker daemon, including other projects.

## Image upgrades

### First upgrade to the Go runtime

For a managed installation with the earlier Rust launcher, download the **Go launcher** for
your architecture from the matching [release](https://github.com/wanted80/chromler/releases).
Wait for active crawls to finish, then run that download once against your existing deployment.
Leave the installed launcher and receipt in place. The Go launcher upgrades the
existing deployment using the new runtime's configuration parser and health checks.
The [JavaScript client export](cli.md#breaking-change-for-javascript-clients)
has been removed. Migrate any callers before upgrading. For a stable
release on AMD64 with the default deployment directory, run

```sh
chmod +x chromler-linux-amd64
./chromler-linux-amd64 --dir "$HOME/.local/share/chromler" update
```

For a specific image, append its reference after `update`. Keep the existing project name,
configuration, credentials and [state volumes](state.md), including both copies of each
cooldown file. After the upgrade, use the installed `chromler` command as usual.

### Routine upgrades

Check the installed version against the latest stable release without downloading image layers,
changing files or restarting services.

```sh
chromler outdated
```

The check reads the running worker’s version label. For a stopped worker or an HTTP-only
deployment it reads the configured local image. For managed official releases it also checks
the version in the `.env.example` installed with the CLI and Compose files. Pulling a newer
image alone leaves those files unchanged. A successful check exits with status zero
whether or not a newer release exists.

Run `chromler update` when no crawls are active. For official Chromler images, including previously
selected tags and digests, it checks the latest stable release and prompts before pulling it.

```text
Update Chromler from 1.1.1 to 1.1.3 and restart services? [y/N]
```

Press Enter to cancel. Answer `y` or `yes` to install the exact digest shown by the registry
for that version. Use `chromler update --yes` in unattended jobs. If the runtime and deployment
files are current, both forms exit without restarting services. A newer version of either
component prevents an automatic downgrade. If the worker is stopped and the image has been
pruned, `update` can restore the image even when the deployment files are already current.

An explicit `chromler update IMAGE` applies that image directly, including for rollbacks.
The next plain update of an official image checks the latest stable release again.
Source installs rebuild their recorded checkout and custom images keep their configured
reference. Managed installations use the deployment’s `CHROMLER_IMAGE` even if the shell exports
another value. Unmanaged Compose projects retain shell overrides and can use `chromler outdated`
to check versions. Update those projects through their own Compose workflow.

The Go launcher accepts only Go deployment bundles for installation, upgrade and
rollback. It checks the resolved service entry points before running the target
image, then checks the proposed JSONC with the image's own configuration parser
before publishing the launcher or deployment files. The check runs offline
with the JSONC on standard input and no mounted credentials. If the image rejects
the configuration, the existing files, receipts and running services stay in place.
After validation the update applies the enabled services with VPN health and exit
checks. Application failures are reported without deleting saved state.

Keep the previous image reference and back up configuration before an upgrade. To roll back, run
`update` with a previous Go release and compatible configuration. Targets from
before the Go migration, including version 1.4.1, are rejected even if the
configuration would be compatible. Preserve credentials,
the Docker project name and all named volumes; never use `down --volumes` or restore older cooldown
state over newer state. See [state preservation](state.md). Image rollback and browser rollback
are separate operations.

## Browser updates and rollback

Browser updates and the scheduler are enabled by default. Set `automatic: false` under
`chromler.browserUpdates` for manual updates, or set `enabled: false` to turn both off. Run
`chromler apply chromler` after editing and validating the configuration. The following commands
use the running worker's coordinator.

```sh
chromler browser status
chromler browser download
chromler browser check --staged
chromler browser update --outside-window
chromler browser rollback --outside-window
```

The container initially runs Debian's `/usr/bin/chromium`. New CLI installations set
`onFirstStart` to `true`. With automatic updates enabled and no existing browser manifest,
the worker checks [Chrome for Testing Stable](https://googlechromelabs.github.io/chrome-for-testing/)
on its first ready, idle poll. The first check can happen outside the weekly window.
Existing configurations that omit the setting keep the weekly schedule. The worker stores
the selection and rollback copy on the `browser-installations` volume across container restarts.

Use `chromler browser status` to check the running `browserVersion`. The image's
`--browser-version` reports the packaged browser. A `staged` version has been downloaded
and may still be awaiting activation. `lastWindow` records the date the scheduler claimed,
even if the worker was busy or activation failed.

`nextWindow` shows the next unclaimed weekly window. `startsAt` and `endsAt` include
the UTC offset for the configured timezone. `remaining` and `inMs` show the time until
it starts, or zero during an open window. With automatic updates off, `nextWindow` is
`null`. If a clock change skips the scheduled local start time, Chromler skips that
week's window. A pending first-start check can still run before the weekly window.

Use `chromler browser check --staged` after a download to test the candidate at any time.
The worker must be ready and idle. The check starts a separate browser on a local page,
verifies its version, profile and rendering, and reports WebGL and 2D canvas support.
New requests wait during the check. The active browser stays open and the check leaves
the schedule, browser selection and previous update result unchanged. Activation runs
the checks again.

`lastUpdate` shows the last completed operation, its `finishedAt` time in Unix milliseconds
and the target `version` when known. A failure includes an `errorCode` and a short `reason`.
The result and `lastError` survive worker restarts. A successful operation clears `lastError`.
Older installations show `lastUpdate: null` until the worker records its first result.

On a worker without a GPU, you can leave `chromler.browser.softwareRendering` set to
`false`. If Chrome provides no WebGL contexts, the updater checks 2D canvas rendering
instead. Pages that require WebGL still need a working graphics backend.

- `BROWSER_CANVAS_FAILED` means the candidate also failed the 2D drawing check.
  Keep the working browser and retry with a newer release.
- For `BROWSER_WEBGL_FAILED`, check the worker's
  [graphics setup](docker.md#optional-linux-gpu-rendering) and
  [rendering settings](configuration.md#automatic-worker-browser-profiles).
- For `BROWSER_DOWNLOAD_TIMEOUT` on a slow connection, increase
  `chromler.browserUpdates.downloadTimeoutMs` in `config.jsonc` and recreate the worker.
  Allow enough time in the maintenance window for activation. For manual downloads,
  keep `chromler.http.controlTimeoutMs` longer than the download deadline.

Download-only stages Chrome for Testing Stable through the verified browser VPN. Activation drains
the active crawl, parks queued requests and runs local compatibility checks before persisting the
selection. The previous installation is retained for rollback. Unsupported platforms or failed checks
keep the working selection. Downloads do not install host software or start another VPN.

The default schedule selects Thursday at 07:00 in
`Europe/Rome`, with a 15-minute window and a five-minute interruption budget. Busy/missed windows are
skipped; weekends are excluded. Without `--outside-window`, manual activation and rollback also
require the configured window. Recovery has priority over maintenance. Browser replacement clears
in-memory cookies; persistent site policy remains. See [maintenance details](configuration.md#browser-maintenance).

## Troubleshooting

| Symptom                                | Next step                                                                                                                               |
| -------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| Registry denies the image pull         | Check the selected tag and registry access for the Docker operator; authenticate the same client used for commands.                     |
| Validation/setup fails                 | Read the file/line error; check required countries, readable secret mounts, identity overlap and applied pools.                         |
| Preflight reports missing VPN settings | Use matching deployment files and `chromler apply browser` to install the authenticated status/control role.                            |
| VPN is unhealthy                       | Inspect `chromler logs vpn`, eligible server filters and provider availability; requests remain blocked until verification succeeds.    |
| Worker is unready                      | Read `/status` recovery/maintenance details and worker logs; check exit restrictions, browser startup and persistent-state permissions. |
| Independent exit lookup is denied      | Honor its reported delay; lookup failure alone does not rotate the tunnel.                                                              |
| Worker fails after a VPN replacement   | Run `chromler apply chromler` after VPN health passes to reattach its namespace.                                                        |
| Site returns a block or cooldown       | Follow the [structured error](service.md#final-errors); preserve `Retry-After` and origin stops.                                        |
| Browser rollback is pending            | The prior executable remains selected; repair VPN/browser availability and check `chromler browser status`.                             |
| Diagnostics/proxy is unavailable       | Check its JSONC flag and apply its group.                                                                                               |

For source builds and offline checks, use the [Docker guide](docker.md). For all settings,
use the [configuration reference](configuration.md).
