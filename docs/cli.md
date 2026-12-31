# Chromler CLI

The host-installed `chromler crawl` command and the container CLI submit their requests to the running worker.
The worker verifies the browser VPN and enforces the request deadline, origin limits, retries and saved cooldowns.

## Host commands

Run `chromler --help` for commands or `chromler COMMAND --help` for options.
Use `docker context show` to check the selected Docker context. Use
`chromler --dir DIRECTORY status` to select the deployment on that daemon.
Supply `--dir` once, before or after the command.

The host CLI reads `--timeout-ms` and `prune-images --older-than` as decimal integers.
For example, `--older-than=010` means ten hours. Image pruning applies across all
projects on the selected Docker daemon.

For a permitted target, supply its origin and repeat `--allow-origin` for any permitted redirects.

```sh
chromler crawl https://catalog.example/page --allow-origin https://catalog.example \
  --expected-selector main --timeout-ms 30000
```

Add `--json` to include content and metadata in a JSON envelope. Use `--response-type json`
when the upstream document itself is JSON. A JSON document cannot have an expected CSS selector.

### Check a deployment

Start with `chromler doctor`. It checks deployment ownership, configuration, service health,
worker readiness, writable mounts and the worker's connection to the browser VPN.
It also reports a failed browser update while the previous version is still running.

These commands use Docker and cached worker data. They leave the deployment unchanged
and make no external checks. Use `chromler validate` to validate credentials offline
or `chromler check browser` to verify the current browser VPN exit.

| Command | What it shows |
| --- | --- |
| `chromler doctor --json` | Checks, recommendations and an overall `result` of `ok`, `warning` or `error` |
| `chromler status --json` | Service state and cached worker status, including browser maintenance and VPN recovery |
| `chromler config diff` | Differences between running services and the [saved configuration](deployment.md#everyday-configuration-changes) |
| `chromler apply --dry-run` | Which services would be stopped or recreated |
| `chromler browser status` | Active and staged versions, last update and next automatic window |
| `chromler vpn status` | Applied VPN providers, exit details, verification times and pending retries |
| `chromler stats` | A CPU, memory, process and network snapshot for running services |
| `chromler events --since 30m` | Recent Docker lifecycle, health and out-of-memory events, followed by new events |
| `chromler logs worker --since 30m` | Recent worker logs followed by new lines |

`doctor` exits with 0 for a healthy deployment or warnings and 1 for a detected problem.
Command failures keep the usual exit codes of 2 for input, 3 for configuration, 4 for I/O
and 5 for Docker. When monitoring for update failures, inspect `result` as well as the exit code.

`stats` and `vpn status` also accept `--json`. A stopped worker appears as `worker: null`
in status output. A standalone HTTP proxy can still report Docker health while independent
verification requires `chromler check http`. Status and doctor JSON can include VPN exit IPs.

Docker statistics use bytes in JSON and MiB in the terminal. `chromler stats` and the first
dashboard reading measure CPU over two samples about a second apart. Subsequent dashboard
readings show average CPU since the previous refresh. CPU can exceed 100% on multiple cores.
The worker shares the browser VPN's network, so avoid adding their network counters together.
Docker events are limited to the daemon's retained history. Omit `--since` to follow new
events only. Press Ctrl+C to stop following.

To [test a downloaded browser](deployment.md#browser-updates-and-rollback) before activation,
run `chromler browser check --staged` on an idle worker. This launches a temporary browser
and checks it against a local page. The current browser stays open.

### Dashboard

`chromler dashboard` refreshes the selected view. Press `1` for the overview,
`2` for diagnostics, `3` for live Docker resources, `4` for browser updates or `5` for
VPN details. Use `Tab` or `Shift+Tab` to switch, `R` to refresh and `Q` to quit.
Arrow keys scroll smaller terminals. Set `NO_COLOR=1` for plain text or use
`chromler status` for a single snapshot suitable for a pipe.

In this example, Chromler has independently verified the browser VPN exit.
Gluetun reports a healthy HTTP VPN. Run `chromler check http` to verify its exit.

```text
   CHROMLER   v1.4.1
  › 1 Overview  2 Diagnostics  3 Resources  4 Browser  5 VPN

  WORKER  ────────────────────────────────────────────────────────────────────
  ● Ready                             Chromium 152.0.7999.0   ·   Worker 1.4.1
  windows-nl   ·   nl-NL   ·   Europe/Amsterdam

  CONNECTIONS  ───────────────────────────────────────────────────────────────
  Browser VPN  ● Verified                 airvpn  ·  Netherlands  ·  192.0.2.1
  HTTP VPN     ● Healthy (Gluetun)            mullvad  ·  Sweden  ·  192.0.2.2

  ACTIVITY  ──────────────────────────────────────────────────────────────────
  Queued             Completed          Failed             Cooldowns
  3                  142                2                  1

  Waiting   ·   Maintenance idle
  Last success    HTTP 200    600 ms        50 ms waiting    140 ms to headers


  Q Quit • R Refresh • Tab Switch view
```

The diagnostics tab requests local observations only while it is open and `debug.enabled` is true.
The worker expires observations after the configured retention interval.

## Container commands

For source development, build the matching runtime image and use the development Compose override.

```sh
docker compose -f compose.yaml -f compose.dev.yaml run --rm -T chromler https://catalog.example/page
```

Use a URL you have permission to crawl. Its origin is included in the request. Repeat
`--allow-origin=https://…` for each permitted top-level redirect origin. `--expect-selector=<css>`,
`--timeout=<ms>` and repeatable `--extra-block-status=<integer>` use the [worker API](service.md) limits.
Successful pages go to stdout as HTML and images as their original bytes. Add `--response-type=json`
to write the original validated JSON text. Omit `--expect-selector` for JSON. Errors go to stderr.
Use `--help` for usage, `--version` for the CLI version, and `--browser-version` for the image browser version.
In version mode, `--fingerprint-profile` validates a [preset ID](../internal/browser/presets.json),
`native` or `random`. It takes precedence over `CHROMLER_FINGERPRINT_PROFILE`.
The version output stays the same for every valid choice. Crawl requests use the
[automatic worker profile](configuration.md#automatic-worker-browser-profiles).

## Breaking change for JavaScript clients

The Go release removes the `crawl(url, options)` export from Chromler 1.4.1.
Applications that imported it must migrate to the [local HTTP API](service.md#crawl-requests).
Send one `POST /crawl` per job, include the target origin in `allowedOrigins`
and map `pageLoadTimeoutMs` to `timeoutMs`. The worker handles retries and cooldowns.
Existing HTTP clients can continue using the same API.

## Operator diagnostics

The dashboard uses local data. The optional commands below contact external services
through the browser VPN. Run them from the deployment directory only with permission
for the diagnostic pages, their assets and the required requests. Verify the exit
first and stop if verification fails.

```bash
docker compose exec worker chromler operator check-vpn --role=browser --wait-ms=120000
docker compose exec worker chromler operator sannysoft \
  --authorized-origin=https://bot.sannysoft.com \
  --authorized-origin=https://cdnjs.cloudflare.com \
  --authorized-origin=https://cdn.jsdelivr.net
docker compose exec worker chromler operator creepjs --authorized-origin=https://abrahamjuliot.github.io
```

Each command allows one top-level GET per diagnostic page. Assets must use GET
or HEAD and come from an explicitly authorized origin. Include only origins you
have permission to contact. Without its two library origins, Sannysoft may report
missing scanner checks. A denial or challenge stops the command and preserves the
cooldown. Diagnostics never request a tunnel change.

| Result | Meaning | What to check |
| --- | --- | --- |
| `PASS` | All required checks passed. The command exits with zero. | The result applies to this diagnostic version. |
| `FAIL` | The report is complete and some checks failed. | Read `failedChecks`. |
| `INCOMPLETE` | A page, check or required value is missing or unresolved. | Read `missingChecks`, `incompleteChecks` and any `partial` results. |

For timeouts, check the page and phase in the output. For missing content, inspect
the counts of blocked scripts, HTTP errors and page exceptions. `blockedScriptSites`
lists up to eight public domains without full URLs. A listed domain still requires
explicit authorization before it can be included.
