# Configuration reference

For installation, applying edits and upgrades, follow the [production operator guide](deployment.md).
The [annotated JSONC example](../config.example.jsonc) and [JSON Schema](../config.schema.json) are the
complete option reference, including defaults, ranges and interactions. Optional settings may be omitted;
`version`, both explicit VPN providers and country lists and the `chromler` object are required.

JSONC permits comments and trailing commas. Unknown/duplicate keys and invalid values fail with
file, line and column information. Services read JSONC at startup. Recreate the affected service to
apply edits. `.env` controls Docker image references, mounts, ports, health settings and project
identity. Both source development and the installer use the same [bootstrap template](../.env.example).

## Find and apply a setting

On an installed deployment, `chromler config example` prints the annotated reference with defaults
and allowed values. `chromler config show` prints the saved configuration, and `chromler config edit`
opens it. Add the keys you want to customize under their matching JSONC sections.

`chromler config list` explains each key. `chromler config describe KEY` returns its schema entry
with the type, default and limits where defined. `chromler config show --effective` validates the
saved file using the launcher's embedded schema and prints the resolved settings as JSON, including
defaults and enabled features. It works with the services stopped. Use `chromler status` to check
the running deployment.

On managed deployments, `config set` and `config unset` also check the proposed file
with the installed Go image's parser before saving. The check runs offline and requires
that image to be available locally. For an older TypeScript deployment, complete the
[first Go upgrade](deployment.md#first-upgrade-to-the-go-runtime) before using the Go
launcher to edit its configuration.

| What to customize                             | Configuration section                                    | Apply after validation    |
| --------------------------------------------- | -------------------------------------------------------- | ------------------------- |
| Browser VPN provider or country pool          | `vpns.browser`                                           | `chromler apply browser`  |
| Optional HTTP VPN and proxy                   | `vpns.http`                                              | `chromler apply http`     |
| Browser profile, rendering or request budgets | `chromler.browser` and request settings under `chromler` | `chromler apply chromler` |
| Browser updates and their schedule            | `chromler.browserUpdates`                                | `chromler apply chromler` |
| Local diagnostics dashboard                   | `debug`                                                  | `chromler apply debug`    |

Run `chromler validate` before applying changes. For changes across several groups, run `chromler apply`.

## VPN pools and isolation

`vpns.browser.enabled` defaults to true and `vpns.http.enabled` defaults to false. Enable either
or both in the same file. See [deployment modes and shared credentials](deployment.md#choose-which-vpns-run).

Provider WireGuard files are runtime mounts. Setup derives identity from the actual WireGuard key; renaming a
file does not create another identity. Shared identities within the same provider require disjoint explicit country pools,
including staged and currently applied pools. Distinct device identities can overlap within the
account's session limit. The browser and HTTP VPN use separate generated/status volumes.

Country, region, city, name and hostname filters intersect. Empty optional filters impose no further
restriction; a narrow or unavailable pool can prevent recovery. Expected/forbidden exit lists control
worker acceptance, not server selection. Native Gluetun recovery and catalog refresh remain enabled.
Keep both kill switches and VPN DNS; no application receives the Docker socket.

Offline setup serializes writes and publishes completed settings with a readiness marker. An interrupted
setup fails closed. The kernel releases the setup lock when the owning process exits.

The browser control server is loopback-only. The generated `browser-country` role permits cached
`GET /v1/publicip/ip`; the private `browser-recovery` role authenticates `GET` and `PUT /v1/vpn/status`
with a runtime-mounted API key. The HTTP VPN has only its country-read role. Neither control server
is published. Gluetun loads these roles at startup; changing permissions requires `apply browser`.
See the [upstream control API](https://github.com/qdm12/gluetun-wiki/blob/main/setup/advanced/control-server.md).

### Generated Gluetun settings

Setup permits only the following generated settings; arbitrary environment passthrough is unsupported.

| Output                                                                                    | Source or behavior                                  |
| ----------------------------------------------------------------------------------------- | --------------------------------------------------- |
| `VPN_SERVICE_PROVIDER`, `VPN_TYPE`                                                        | Configured provider and WireGuard                   |
| `FIREWALL`, `FIREWALL_INPUT_PORTS`                                                        | Kill switch on; fixed internal listener ports       |
| `SERVER_COUNTRIES`, `SERVER_REGIONS`, `SERVER_CITIES`, `SERVER_NAMES`, `SERVER_HOSTNAMES` | Intersecting pool filters                           |
| `HEALTH_RESTART_VPN`, `HEALTH_SERVER_ADDRESS`                                             | Native recovery on; internal health listener        |
| `UPDATER_PERIOD`, `UPDATER_MIN_RATIO`, `UPDATER_VPN_SERVICE_PROVIDERS`                    | Configured provider catalog refresh policy          |
| `PUBLICIP_FILE`                                                                           | `/run/vpn-status/ip` in each separate status volume |
| `HTTPPROXY`, `HTTPPROXY_LISTENING_ADDRESS`                                                | HTTP VPN proxy on port 8888; browser proxy off      |
| `HTTPPROXY_LOG`, `HTTPPROXY_STEALTH`                                                      | Logging off; identifying proxy headers off          |
| `HTTP_CONTROL_SERVER_ADDRESS`, `HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH`                 | Fixed local listeners and generated role file       |

WireGuard key/address/MTU/keepalive values come from the mounted source. Provider mode selects the
peer from its catalog. Source DNS settings and hooks are not executed; Gluetun owns tunnel DNS.

## Automatic worker browser profiles

`chromler.browser.os` selects `windows` (default), `macos` or `native`. The verified browser
VPN country selects the locale, languages, Accept-Language and timezone. Chromler applies the
profile through the Chrome DevTools Protocol. An embedded script keeps the selected platform
consistent in workers and preserves navigator values when a frame is removed.

When a page enables `WEBGL_debug_renderer_info`, the Windows and macOS profiles report the
vendor and renderer from `browserFingerprintProfile.webgl` for WebGL 1 and 2. Native mode
reports the runtime OS and Chromium's own WebGL values. The container's graphics driver
still renders the pixels. Selecting a profile cannot enable an unavailable WebGL context.
Use the [GPU preflight](docker.md#verify-the-gpu-offline) to check hardware acceleration.

| Country        | Code | Locale | Timezone         |
| -------------- | ---- | ------ | ---------------- |
| Austria        | at   | de-AT  | Europe/Vienna    |
| Belgium        | be   | nl-BE  | Europe/Brussels  |
| Bulgaria       | bg   | bg-BG  | Europe/Sofia     |
| Czech Republic | cz   | cs-CZ  | Europe/Prague    |
| Estonia        | ee   | et-EE  | Europe/Tallinn   |
| Germany        | de   | de-DE  | Europe/Berlin    |
| Ireland        | ie   | en-IE  | Europe/Dublin    |
| Latvia         | lv   | lv-LV  | Europe/Riga      |
| Netherlands    | nl   | nl-NL  | Europe/Amsterdam |
| Norway         | no   | nb-NO  | Europe/Oslo      |
| Romania        | ro   | ro-RO  | Europe/Bucharest |
| Serbia         | rs   | sr-RS  | Europe/Belgrade  |
| Spain          | es   | es-ES  | Europe/Madrid    |
| Sweden         | se   | sv-SE  | Europe/Stockholm |
| Switzerland    | ch   | de-CH  | Europe/Zurich    |
| United Kingdom | gb   | en-GB  | Europe/London    |

Country aliases normalize to catalog names; duplicate aliases or unmapped browser countries fail
validation. HTTP countries are independent. The profile remains fixed during a crawl; a changed country
replaces Chrome before the next job. Browser replacement clears in-memory contexts and cookies.

`headless: false` starts a private Xvfb display, whose startup is included in the browser launch budget.
The default leaves graphics selection to Chromium on containers without a render device.
See the [Linux GPU setup](docker.md#optional-linux-gpu-rendering) for Mesa.
You can [measure rendering costs](docker.md#measure-local-resource-usage) on your own host.
`softwareRendering: true` explicitly selects ANGLE/SwiftShader for GPU-less containers. It adds CPU
cost and weakens GPU-process isolation, so use it only for trusted permitted content. Native mode
reports that actual renderer. Browser profiles and diagnostic scores cannot establish that automation
is undetectable or that a target will permit it.

The worker verifies health, exit and cached country metadata before jobs. With rotation enabled, it
also reads authenticated tunnel status before accepting a cached exit. If the local Gluetun connection
drops, the worker retries the status GET after 100, 300 and 900 ms. All reads and waits share one
`chromler.vpnRotation.controlTimeoutMs` budget. The crawl keeps its original deadline and navigation
budget. These retries never repeat a start or stop PUT. HTTP errors and invalid status responses
fail this check immediately.

After the first socket warning, a single `Gluetun browser status read` log entry records the outcome,
tunnel status, first socket error code, retries started and total elapsed milliseconds including waits.
A successful read can report a stopped tunnel. The separate `VPN metadata browser` log confirms
the first independent exit verification after startup or loss of the previous verification.
Routine successful reads and cache renewals stay quiet.

An explicit `stopped` response invalidates readiness and requests bounded recovery even if health
still says healthy. Malformed or failed control lookups, independent IP lookup failures, metadata
failures and request cancellation alone do not authorize tunnel changes. `/status` and `/healthz` read
cached readiness and never start external checks themselves.

## Automatic VPN metadata recovery

The official Gluetun image remains responsible for both tunnels. One worker metadata coordinator
samples their local health and applied settings every 10 seconds. Consistent native IP/country data
is preferred. Healthy native data adds no external lookup beyond the existing browser exit guard
and explicit operator verification.

After 60 seconds of healthy connectivity with missing metadata, the coordinator verifies IPv4 with
`https://api.ipify.org` and obtains matching IP/country data from `https://ifconfig.co/json`. Browser
requests stay in its VPN namespace. HTTP requests use an explicit HTTPS proxy agent through
`http-vpn:8888`; destination DNS resolves at that proxy, and connection failures have no fallback.
Malformed, conflicting, disallowed or out-of-pool evidence fails verification.

Recovered exits are reverified every 30 seconds and expire after 60 seconds without success. Country
information is reused only for the same freshly verified exit and unchanged tunnel evidence. Applied
settings and provider-file contents, identity/version and absence are checked again before publication;
observed tunnel changes invalidate in-flight results. Recovery does not restart tunnels or write
Gluetun files. Native Gluetun metadata can remain empty while the worker reports a verified fallback.

`chromler.vpnMetadata` supplies defaulted timing settings. Each external request has a total timeout
of at most 15 seconds and a 16 KiB body limit. Failed recovery retries after 60, 120, 240, then 300
seconds. Shared provider pacing and longer `Retry-After` deadlines survive restarts and exit changes;
our ifconfig requests are limited to one per minute across both VPNs. Waiting for a provider slot does
not consume an additional failure attempt. Successful cached metadata is reverified after a worker
restart. HTTP follows the applied HTTP pool without restarting the browser worker.

An explicit exit check requires a successful independent verification, including when the cache
is disabled. If verification fails or the provider is cooling down, the command waits within its
budget or returns an error with the available retry delay. If the check expires during local health
sampling, it starts no provider lookup. Other callers can finish a shared check. Ordinary work may
still use valid cached evidence. Status/dashboard reads use cached evidence and never initiate
external lookups. The HTTP success
contract remains `healthy`, `exitIp`, `country`, `countryCode`; errors retain the existing envelope and
distinguish tunnel failure, pending metadata and failed verification. Browser `/status`, debug snapshots
and internal operator status include `vpnMetadata` diagnostics with source, verification time, failure
reason and next retry. Metadata transition logs do not repeat unchanged healthy state.

With the crawl worker stopped, `chromler check http` uses a one-shot verifier in the HTTP VPN
namespace. A shared lock gives the worker and the verifier exclusive access to the persisted metadata
lookup deadlines. The HTTP VPN's Docker health probe records when its healthy period began, so
short checks can use the same observation period across invocations. A failed probe or tunnel
container restart resets it. The HTTP verifier also clears the observation when it detects an outage
between Docker probes.

## Request budgets and browser VPN recovery

The [HTTP reference](service.md) defines request fields, successful responses and terminal errors.
`extraBlockStatuses` remains per request: omitted/empty lists supply no response-triggered recovery.
With `chromler.vpnRotation.enabled`, a matching allowed main-document response records a cooldown and
rejected exit, then joins shared recovery. Other denials and challenges end the crawl. Embedded-resource
failures retain usable main content and cannot trigger rotation.

A browser challenge ends the affected crawl. The worker saves a cooldown for later jobs on
the affected origin, including across worker restarts and VPN exit changes. Set
`chromler.challengeCooldownMs` to change the 60-second minimum. A longer `Retry-After`
or applicable HTTP 429 minimum takes precedence. Jobs resume automatically when eligible.

One accepted request has a fixed `crawlDeadlineMs` (default 420 seconds). Navigation attempts retry
the original URL and consume that same budget. Recovery, maintenance, pacing and origin cooldown waits
are excluded from ordinary `queueTimeoutMs`, but consume the total deadline. Eligible origins can
proceed while others cool down. Each attempt has its navigation timeout plus processing allowance,
clamped to the remaining total budget. Caller timeouts must cover that entire interval plus transfers.

Recovery persists its absolute cycle deadline and reselection count before changing the tunnel.
The default cycle limit is 330 seconds. Each reselection explicitly stops the browser tunnel through
Gluetun's authenticated API and confirms its stopped status before waiting `tunnelSettleMs` (default
240 seconds). This quiet interval is a conservative four-minute margin, not a guarantee
that a provider has released an account session. Keep provider account limits in mind;
the absolute settlement deadline persists across restarts and configuration changes.
The reserved interval and absolute start deadline survive worker restarts, failed cycles and shorter
configuration edits. An unexpected tunnel start during settlement requires another stop and a full
quiet interval, within the reselection limit. Unknown or failed shutdown confirmation never starts
a new tunnel. Readiness is checked for up to `reconnectTimeoutMs` (default 60 seconds) after starting.
Local IP files and cached country metadata can briefly lag behind tunnel startup. Recovery polls pending
provider evidence within that same reconnection timeout instead of entering the five-minute backoff.
Independent lookup errors, denials and supplied cooldowns still back off without another tunnel change;
malformed or disallowed evidence never permits crawling.
Successful recovery ends immediately after exit verification and browser startup. A cycle that cannot
fit another settlement and reconnection backs off before stopping the tunnel again. The reselection
count remains an upper bound; the default cycle generally fits one reselection.
It rejects the previous exit and retained rejected addresses for affected origins, independently verifies
the exit, and recreates Chrome. Connection-only recovery may retain the same independently verified IP;
an unchanged address alone does not justify another tunnel change. Lookup-only failures back off and
recheck the same tunnel. Failed cycles resume after timed backoff; request cancellation does not cancel
recovery shared by other jobs.
Neither worker nor VPN container is restarted by the coordinator, and the HTTP VPN stays independent.

`maxOriginRecoveryCycles` counts shared cycles across URLs, requests and restarts. Coalesced requests
count once; reselections within a cycle do not add cycles. Successful main-document content resets
the origin counter. After its limit, HTTP 503 `SITE_VPN_RECOVERY_EXHAUSTED` ends parked and new jobs
for that origin, with a timed stop (`originFailureCooldownMs`, default 24 hours). Other origins can
continue. Connection-only recovery and verification without tunnel changes do not consume origin budgets.
An active stop survives changed limits or disabled rotation and expires without manual resume.

The worker can retry HTTP 500, 502, 503, 504 and 522 within the original request's attempt limit
and deadline. The default `chromler.browser.maxRetryDelayMs` is now 120000. If your configuration
explicitly sets 30000, raise it to 120000 and run `chromler apply chromler` to allow a two-minute wait.

If the server's `Retry-After` exceeds this limit or leaves no time for another attempt, the worker
returns the upstream error and preserves the cooldown. Other jobs that reach their deadline while
waiting for the cooldown receive HTTP 504 `CRAWL_DEADLINE_EXCEEDED`. Client disconnect closes
the page. A worker restart preserves cooldowns but cannot preserve connections or queued requests.

All tunable durations are in the annotated reference. The schema rejects incompatible navigation,
listener, reconnect/cycle and maintenance budgets. The HTTP request timeout limits body reception;
`crawlDeadlineMs` limits accepted crawls. `chromler.http.controlTimeoutMs` bounds operator execution and
signals cancellation; browser rollback retains its reserved cleanup budget. Docker health/shutdown
settings live in `.env` because Docker evaluates them before the application starts. Keep the probe
request limit below Docker's health timeout and stop grace above the worker shutdown budget.

## Browser maintenance

Browser updates and their scheduler are enabled by default. Set `chromler.browserUpdates.automatic`
to `false` for manual updates, or set `chromler.browserUpdates.enabled` to `false` to turn both off.
The [operator commands](deployment.md#browser-updates-and-rollback) handle staging, activation
and rollback.

New CLI installations explicitly set `chromler.browserUpdates.onFirstStart` to `true`.
The default for an omitted field is `false`, preserving existing deployments. With both
update switches on and no manifest in `/app/browsers`, the scheduler can check Stable once
outside the weekly window. It waits for readiness and an empty queue, then records the
attempt before downloading. Restarting cannot repeat the attempt. A failed check leaves
the image available and the next automatic check uses the weekly schedule. If work arrives
during download the candidate stays staged. A regular window takes precedence when open.

The default window starts Thursday at 07:00 Europe/Rome and lasts 15 minutes. The interruption
budget is five minutes. A saved local date prevents duplicate scheduling across restart or timezone
changes. The scheduler skips busy or missed windows and weekends. Manual activation and rollback
outside the window require `--outside-window`.

New installations show the update switches and schedule in `config.jsonc`. Merge this fragment into
your existing config for a 15-minute window on Wednesdays at 02:00 UTC. `weekday` uses Monday = 1
through Friday = 5, and `time` uses 24-hour `HH:mm`.

```json
{
  "chromler": {
    "browserUpdates": {
      "weekday": 3,
      "time": "02:00",
      "timezone": "UTC",
      "windowMs": 900000
    }
  }
}
```

The worker reads Google's [Stable index](https://github.com/GoogleChromeLabs/chrome-for-testing#json-api-endpoints)
for the container architecture. It skips replacement if the running image or active installation
already has the advertised version or a newer one. Explicit rollback remains available.
Chrome for Testing downloads use verified browser transport and persist download-service cooldowns.
Unsupported architectures, archive failures and compatibility failures leave the current selection.
Activation waits for the active crawl to finish and holds queued requests. The worker checks
the new browser's version, headers, locale, timezone and rendering before switching.
It retains the previous installation for rollback.

With automatic graphics selection, a candidate can pass without WebGL when both the
unmodified and configured browser pages lack WebGL 1 and 2 and can draw and read back
a 2D canvas pixel. Inconsistent results or failed pixel checks block activation.
Explicit software rendering and GPU deployments with an accessible render device
still require WebGL.

Rollback has reserved cleanup time even when activation is cancelled. If relaunch fails, the prior
executable remains selected and readiness can recreate it once the VPN/browser is available.
Recovery interrupts maintenance and waits for cleanup before tunnel changes. Owner-only socket
commands use this same coordinator; a second worker cannot take an active socket.

## On-demand diagnostics

Run `chromler dashboard` to see live worker and VPN status in the terminal.
Enable `debug.enabled`, run `chromler apply debug`, then press **2** in the dashboard to observe crawls.
Leaving the Diagnostics view stops demand. After `debug.demandRetentionMs`, expired leases remove listeners
and discard observations. URLs are reduced to origins, and snapshots are capped at 64 KiB.
The dashboard reads cached VPN status without external lookups.

For each completed observation, `timingsMs` adds up all visits to each phase. For example, when
navigation resumes after an image body read, `navigation` includes the time before and after
`response-body`. The phase durations sum to `observedTotal` for that attempt. Attaching partway
through an attempt measures only the time from attachment.

The `initial-content` and `final-content` phases measure HTML reads separately from navigation
and page settlement. Each read is bounded by `chromler.browser.documentTimeoutMs` (10 seconds by
default) and the remaining attempt deadline. A blocked renderer fails the attempt instead of waiting
for the overall deadline; worker retries retain the original job deadline, attempt limits and cooldowns.
Failed attempts remain in `latest` while the next attempt runs, so a successful retry does not hide
the preceding stalled phase until it completes.

[Operator diagnostics](cli.md#operator-diagnostics) use the worker and require explicit
permission for each external origin. Missing pages and unresolved checks produce an
`INCOMPLETE` report.

## Persistent state and ownership

One worker owns its policy and browser coordinator. Preserve `chromler.statePath`, its `.vpn-lookup`
and `.vpn-metadata` and `.recovery` siblings, and the browser volume's `manifest.json`,
`last-update.json` and `download-policy.json`.
Writes use private temporary files, fsync and atomic rename. Unreadable state or failed policy writes
fail closed. Moving `statePath` requires moving all persisted siblings while stopped.

The `.sock` file is a private runtime socket, recreated only after ownership and stale-socket checks.
The state directory and control credential mount belong to the runtime UID. Only offline setup
receives filesystem capabilities for ownership assignment; worker capabilities remain dropped.

For applying configuration, see the [operator guide](deployment.md#everyday-configuration-changes).
See [persistent state](state.md) for restart requirements and [provider support](providers.md) for filters.
