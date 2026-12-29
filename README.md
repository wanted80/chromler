# Chromler

Chromler runs Chromium in Docker with a local HTTP API, reusable browser sessions and isolated
WireGuard transport. It renders HTML and downloads directly requested images. The worker manages
bounded retries, optional browser VPN recovery and persistent site cooldowns.

## How Chromler started

I originally used OpenVPN with AirVPN, a paid VPN service. To download individual HTML pages or
images, I bound curl to `tun0` with `--interface` or used other tools built on curl. I then processed
the downloaded files in PHP to extract the data I needed.

Over time, I started running into problems with some sites. As a workaround, I rewrote the tool in
Node.js with Puppeteer to make it behave as closely as possible to a person browsing in a real
browser. I made a lot of changes along the way and eventually moved it into Docker to keep my Linux
server clean. I switched to WireGuard and set up two services, one for the HTTP VPN proxy and one
for browser-based requests that needed more than curl could provide.

I originally called it Crawler. Since it uses Chrome, I renamed it Chromler.

AirVPN is the only provider I've tested. I've been running Chromler continuously on a Linux server
for several months without issues.

When I decided to make the project public, I wanted to simplify what had been a tedious
installation. I also replaced the original Bash management script with a Rust CLI.

## CLI preview

![Chromler CLI showing a version check, update confirmation, help menus and dashboard](docs/media/chromler-cli.gif)

The recording shows how to check for a release with `chromler outdated`, confirm an upgrade
with `chromler update`, and check the version again. It uses a simulated upgrade and shows
the help menus and both dashboard tabs with the worker offline.

## Quick start

You need Linux (AMD64 or ARM64), Docker with Compose, and a WireGuard file from a
[supported provider](docs/providers.md). Download the `chromler-linux-amd64` or
`chromler-linux-arm64` binary from [GitHub Releases](https://github.com/wanted80/chromler/releases/latest).
From the download directory, make it executable and run the guided installer. For AMD64:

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

### Call Chromler from Symfony

Send a `POST /crawl` request from a PHP process on the same host using Chromler's default loopback
port. Configure the Symfony scoped client with `retry_failed: false` so Chromler owns retries and
cooldowns. The 450-second client budget covers the default 420-second crawl deadline and allows
time for the response to transfer.

```php
$response = $chromlerClient->request('POST', 'http://127.0.0.1:3000/crawl', [
    'headers' => ['Accept' => 'text/html, image/*'],
    'no_proxy' => '*',
    'max_redirects' => 0,
    'timeout' => 450,
    'max_duration' => 450,
    'json' => [
        'url' => 'https://site.example/page',
        'allowedOrigins' => ['https://site.example'],
    ],
]);

if (200 !== $response->getStatusCode()) {
    throw new \RuntimeException($response->getContent(false));
}

$html = $response->getContent();
```

The exception carries Chromler's structured error, including `retryAfterMs` when supplied. Apply
that delay before submitting any further request to the affected origin. [HTTP service contract](docs/service.md)

### Fetch a URL through the HTTP VPN proxy

Enable the HTTP VPN and run `chromler check http` before using the proxy. The proxy fetches the
upstream HTTP response through the independent HTTP VPN. Your client handles request limits,
redirects and `Retry-After`. [HTTP VPN setup](docs/deployment.md#everyday-configuration-changes)

With Symfony HttpClient, send a GET to the target URL and set the proxy on that request.

```php
$response = $httpClient->request('GET', 'https://site.example/page', [
    'proxy' => 'http://127.0.0.1:8888',
    'no_proxy' => '',
    'max_redirects' => 0,
]);

$body = $response->getContent();
```

The equivalent `curl` command saves the response to a file. The empty bypass list keeps the
request on the configured proxy.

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

The [source build instructions](docs/docker.md#build-and-configure) also work before the first release.
See the [MIT license](LICENSE).

## References

- [Production operator guide](docs/deployment.md)
- [Configuration behavior](docs/configuration.md), [complete annotated example](config.example.jsonc) and [schema](config.schema.json)
- [HTTP API, errors and proxy clients](docs/service.md)
- [Container CLI](docs/cli.md)
- [Source builds and Docker development](docs/docker.md)
- [Persistent state](docs/state.md) and [release maintenance](docs/releases.md)
- [Behavior coverage](docs/acceptance.md)

External requests require approved targets and the verified project VPN. Local fixture tests run
inside Docker with networking disabled. Follow [the project rules](AGENTS.md).
