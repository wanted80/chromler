# Chromler

Chromler renders HTML, retrieves original JSON documents and downloads images through a
local HTTP API. It runs Chromium in Docker, reuses browser sessions and handles retries,
deadlines and site cooldowns. An optional HTTP proxy uses a separate WireGuard tunnel.

Run [`chromler doctor`](docs/cli.md#check-a-deployment) to diagnose a deployment. The
[terminal dashboard](docs/cli.md#dashboard) shows VPN exits, browser updates, queue activity
and container resource usage.

Upgrading an existing installation? Follow the [Go upgrade guide](docs/deployment.md#first-upgrade-to-the-go-runtime).
Applications that imported `crawl()` need to [switch to the HTTP API](docs/cli.md#breaking-change-for-javascript-clients).

## Quick start

You need Linux (AMD64 or ARM64), Docker with Compose, and a WireGuard file from a
[supported provider](docs/providers.md). Download the Linux binary for your architecture
from [GitHub Releases](https://github.com/wanted80/chromler/releases/latest) and
[verify the checksum](docs/releases.md#verify-the-download).
For AMD64, run the guided installer from the download directory.

```sh
chmod +x chromler-linux-amd64
./chromler-linux-amd64 install
"$HOME/.local/bin/chromler" start
"$HOME/.local/bin/chromler" dashboard
```

The installer pins the Docker image digest, copies your WireGuard file with restricted permissions,
and installs the command in `~/.local/bin`. The dashboard runs in the terminal. Press **2** for
diagnostics and **Q** to exit.

Run the browser worker, the HTTP proxy, or both. The [VPN settings](docs/deployment.md#choose-which-vpns-run)
let you share a WireGuard file with separate country pools or supply a second device file.
Use `chromler install --http-only` for a new standalone proxy.

Use `chromler outdated` to check for a new release. For official images, `chromler update`
shows both versions and asks before installing the latest stable release. These checks use Docker Buildx.

See the [deployment guide](docs/deployment.md) for your first crawl and updates. To remove the
deployment while preserving configuration, credentials and saved cooldowns, use
[`chromler uninstall`](docs/deployment.md#uninstall).

Use `chromler config list` to discover settings and `chromler config describe KEY` to read their
defaults and limits. Use `chromler config show --effective` to see the resolved values and enabled
features for the saved configuration. The
[settings guide](docs/configuration.md#find-and-apply-a-setting) shows which command applies each change.

## Usage examples

After starting Chromler, run `chromler check browser` and continue once it verifies the VPN exit.
Replace the `.example` URLs and allowed origins with targets you have permission to crawl.

### Save a rendered page

```sh
chromler crawl 'https://site.example/page' \
  --allow-origin 'https://site.example' > page.html
```

Chromler writes the rendered HTML to stdout. Add `--json` to get the content, final URL and upstream
status in a JSON response. If the page redirects to another approved origin, add it with another
`--allow-origin` flag.

### Save a JSON document

```sh
chromler crawl 'https://site.example/api/results' \
  --allow-origin 'https://site.example' --response-type json > results.json
```

Chromler validates the original UTF-8 JSON and writes it to stdout before Chromium adds its HTML
viewer. The [HTTP API](docs/service.md#successful-responses) accepts `"responseType": "json"` for
the same result. Add `--json` only if you also want the worker's metadata envelope.

### Download an SVG directly

```sh
chromler crawl 'https://assets.site.example/images/logo.svg' \
  --allow-origin 'https://assets.site.example' > logo.svg
```

The default response preserves the SVG bytes, so the file can be used without decoding base64.

### Call the local HTTP API

Send one request per job and disable automatic client retries. The 450-second timeout below
allows for the default 420-second crawl deadline and response transfer.

```sh
curl --noproxy '*' --max-time 450 --fail-with-body \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://site.example/page","allowedOrigins":["https://site.example"]}' \
  http://127.0.0.1:3000/crawl
```

A successful request returns the page, image or JSON document. On failure, read the
[structured error](docs/service.md#final-errors) and respect `retryAfterMs` before sending another
request to the affected origin.

### Fetch a URL through the HTTP VPN proxy

Enable the HTTP VPN and run `chromler check http` before using the proxy. The proxy fetches the
upstream HTTP response through the independent HTTP VPN. Your client handles request limits,
redirects and `Retry-After`. [HTTP VPN setup](docs/deployment.md#everyday-configuration-changes)

The empty bypass list keeps this request on the configured proxy.

```sh
curl --proxy 'http://127.0.0.1:8888' --noproxy '' --fail \
  --output page.html 'https://site.example/page'
```

## Local endpoints

| Endpoint                        | Purpose                                                    |
| ------------------------------- | ---------------------------------------------------------- |
| `http://127.0.0.1:3000/crawl`   | `POST` a URL and its permitted `allowedOrigins`            |
| `http://127.0.0.1:3000/status`  | Cached readiness, exit, browser, recovery and queue status |
| `http://127.0.0.1:3000/healthz` | Worker readiness probe                                     |
| `http://127.0.0.1:8888`         | Optional independent HTTP/HTTPS proxy                      |
| `http://127.0.0.1:3002/status`  | Independent HTTP VPN status                                |

## Documentation

- [Installation, upgrades and troubleshooting](docs/deployment.md)
- [Command-line reference and dashboard](docs/cli.md)
- [Configuration](docs/configuration.md), [annotated example](config.example.jsonc) and [schema](config.schema.json)
- [WireGuard providers](docs/providers.md)
- [HTTP API, errors and proxy clients](docs/service.md)
- [State preservation and recovery](docs/state.md)
- [Release downloads](docs/releases.md) and [building from source](docs/docker.md)
- [Contributing](CONTRIBUTING.md) and [MIT license](LICENSE)
