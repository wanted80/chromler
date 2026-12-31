# Chromler HTTP API and proxy

Send one local `POST /crawl` per URL. The worker retains the accepted HTTP request while it queues,
waits for a site cooldown, recovers the browser VPN or completes browser maintenance. The response is
successful content or a final structured failure. Callers do not need a polling or recovery protocol.

The browser and worker share the browser WireGuard/Gluetun namespace. The optional HTTP proxy has its own
VPN. Both retain their kill switches, independent country pools and VPN DNS. There are at most two VPN
connections, no direct-network fallback and no Docker socket inside an application container.

## API contract and safeguards

| Endpoint                                   | Behavior                                                                                    |
| ------------------------------------------ | ------------------------------------------------------------------------------------------- |
| `POST http://127.0.0.1:3000/crawl`         | Accept a crawl and keep the connection open until its final result                          |
| `GET http://127.0.0.1:3000/status`         | Cached readiness, recovery, maintenance, active version/profile, exit and queue information |
| `GET http://127.0.0.1:3000/healthz`        | HTTP 200 when ready; HTTP 503 during recovery, maintenance or unavailable browser/VPN state |
| `GET http://127.0.0.1:3000/debug/snapshot` | On-demand observations when `debug.enabled` is true                                         |

The API accepts local server-side clients. Use a loopback host and send a JSON body of up to
16 KiB with `Content-Type: application/json`. The client timeout should exceed
`chromler.crawlDeadlineMs` plus request-body and response-transfer time (for example, 450 seconds with
the default 420-second accepted-crawl deadline). Disable automatic client retries and inherited proxy
settings for this local connection.

The worker replaces its browser when the verified exit IP changes, including within the same
country. It also replaces a browser that fails to create a context or page, or whose page close
fails and leaves the page open. A replacement launch for a request counts toward its browser attempt
limit, including a launch that times out before a page opens. Site cooldowns also apply to retries.
Exit verification suspends ordinary queue accounting. The total crawl deadline
continues to run. When verification fails, `/healthz` reports the VPN error and
any retry delay until a successful check clears the failure.

### Timing a successful crawl

To investigate a slow HTTP 200, read `GET /status` before the next crawl succeeds.
`workerVersion` identifies the running Chromler version. `lastSuccessfulCrawl` is null until a successful
`POST /crawl`, then shows the latest success until the next one or a worker restart. The worker keeps
this summary in memory with no URL, Ray ID or response body.

| Field            | What it measures                                                                                                                                           |
| ---------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `finishedAt`     | Completion time in Unix milliseconds, for matching a client log                                                                                            |
| `elapsedMs`      | Total time from acceptance through the successful attempt                                                                                                  |
| `waitingMs`      | Time in the queue before and between attempts, including pacing, cooldowns and recovery                                                                    |
| `headersMs`      | When available, time from the final navigation request through its main response headers, including redirects and excluding body download and local replay |
| `upstreamStatus` | Final upstream HTTP status                                                                                                                                 |
| `failedAttempts` | Up to 16 preceding failures with phase, duration, and any upstream status and retry delay                                                                  |

### Crawl requests

| Request field        | Validation and purpose                                                                                                                                                                        |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `url`                | Required HTTPS URL within `allowedOrigins`, at most 8192 characters                                                                                                                           |
| `allowedOrigins`     | Required 1–100 unique exact public HTTPS origins, including target and permitted top-level redirects; no path, wildcard, IP literal, credentials or nondefault port                           |
| `extraBlockStatuses` | Optional 0–100 unique integer statuses 400–599, excluding built-in 403/429; main-document matches request rotation and retry when recovery is enabled, or end as `SITE_BLOCKED` when disabled |
| `expectedSelector`   | Optional nonempty CSS selector, at most 1024 characters. Images cannot satisfy it.                                                                                                            |
| `responseType`       | Optional. Set to `"json"` to capture the original JSON document. Combining it with `expectedSelector` returns HTTP 400 before navigation.                                                     |
| `timeoutMs`          | Optional navigation timeout in milliseconds. Defaults to `chromler.navigationTimeoutMs` (45000). Accepts integers from 1000 to `chromler.maxRequestTimeoutMs` (60000 by default).             |

The `url` and `expectedSelector` limits count UTF-16 code units, as in JavaScript.
The 16 KiB limit applies separately to the encoded request body. Hostname case
and an explicit HTTPS port 443 are normalized for origin checks, warm browser
contexts and the vendor response's `targetUrl`. Existing path escapes such as `%2F`
remain intact when the path also contains spaces or Unicode. Use canonical origins in
`allowedOrigins`.

For rendered pages, the network-idle interval starts when the worker begins
waiting for quiet. A newly committed replacement document gets its own interval
within the original deadline. If a replacement request returns 204 or 205 and
Chromium keeps the current page, the worker checks that page.

The worker checks `expectedSelector` against the final HTML. It supports `:is()`, `:where()`,
relative selectors such as `main:has(> article b)` and `article:has(+ p, ~ aside)`,
and a trailing `:first` on a selector branch. Text in `:contains("Item")` is literal
and case-sensitive. Other Cheerio extensions may differ. Invalid or unmatched
selectors return `CONTENT_MISMATCH`.

`extraBlockStatuses` defaults to `[]`. Omission or an empty list adds no blocked statuses and never
triggers rotation from a website response. Duplicate codes, null, nonintegers or invalid ranges return
HTTP 400 `INVALID_REQUEST` before any target access. Selection is scoped to the request and its
permitted main-document redirects. It does not authorize target access or trigger tunnel changes for
embedded resource errors.

```json
{
  "url": "https://catalog.example/page",
  "allowedOrigins": ["https://catalog.example", "https://www.catalog.example"],
  "extraBlockStatuses": [406],
  "expectedSelector": "main"
}
```

This example requests rotation on 406 when `chromler.vpnRotation.enabled` is true.
With recovery disabled it returns `SITE_BLOCKED`. The worker needs the authenticated control mount from the initial
deployment. Existing clients can keep sending this field and allow enough HTTP time for the total
crawl deadline. No hostname or HTTP status is hardcoded as a rotation trigger. Without this optional
list, ordinary HTTP errors retain their existing classification and retry rules; 406 returns
`UPSTREAM_HTTP_ERROR` without rotation. Built-in 403/429 handling and detected browser challenges end
the current crawl. A challenge never starts recovery. It sets a temporary site cooldown of
at least `chromler.challengeCooldownMs` (60 seconds by default). For HTTP 429 the rate-limit
minimum also applies. The longest applicable delay wins, including the server's `Retry-After`.
Other origins can keep working. If a denial body stalls,
the worker keeps the received status, including during a later navigation initiated by the page.
It never starts recovery from an incomplete response. For transfers without a comparable byte count,
Chromium verifies completion using a temporary file in the container's private `/tmp` volume.
Chromler removes the file after capture and supplies the verified bytes locally to the page.
A truncated transfer returns `CONTENT_MISMATCH` and preserves any server cooldown.

The browser launch timeout applies only to startup. Later navigations use the configured
navigation and protocol timeouts, including after a browser update or rollback. A CDP
`Page.navigate` timeout is eligible for an ordinary retry within the original attempt limit
and crawl deadline. It does not trigger VPN recovery. An observed HTTP denial takes precedence.

HTTP 500, 502, 503, 504 and 522 are eligible for ordinary retries, including when the complete
response has an empty body. Challenges and statuses in `extraBlockStatuses` follow the rules
above. A 522 by itself does not change the VPN.
The worker waits for the full server delay. If it exceeds `chromler.browser.maxRetryDelayMs`,
no attempts remain, or the delay cannot fit the remaining job budget, the worker returns the
upstream error and keeps the site cooldown for later requests.

A rejection stays associated with the exit verified for that attempt, even if a concurrent
check observes a different exit during cleanup. A later request
can authorize response-triggered recovery only through a matching response on that request.
Chromler saves a redirect's `Retry-After` before following it and retains the source cooldown
if the destination falls outside the request's allowed origins. A positive `Retry-After` on
a successful page, JSON document, image or embedded resource delays subsequent requests.
The current response remains usable.

Chromler rejects a redirect outside the navigation allowlist before contacting its destination.
The error includes the source response's status, reason phrase and valid Ray ID when available.
Embedded resources use the browser VPN and respect site cooldowns and saved rejections for the current exit.
A failed script, API request, iframe or image does not discard an otherwise successful main
document. The worker does not retry the failed resource or rotate the tunnel for it.
Rendered documents cannot open additional browser windows.

### Successful responses

If a page starts another navigation during settling, the replacement document
must finish within the original navigation budget. A background stream counts
as settled once its response headers arrive. An HTML challenge served with an
image content type still triggers the challenge cooldown, including when its
body starts with a UTF-8 byte order mark.

By default, a page returns rendered HTML with HTTP 200. A directly requested image
returns its original bytes and image MIME type with `Content-Disposition: attachment`. This includes
SVG and compressed images. A partial image (HTTP 206 or a `Content-Range` header)
returns HTTP 422 `CONTENT_MISMATCH`. Chromler captures SVG before executing its document. HTML, JSON and images
are limited to 5 MiB after decompression. Responses carry `Cache-Control: no-store` and
`X-Content-Type-Options: nosniff`. Raw responses also carry a sandbox CSP.

To save a JSON document, send a request like this to `POST /crawl`.

```json
{
  "url": "https://catalog.example/api/results",
  "allowedOrigins": ["https://catalog.example"],
  "responseType": "json"
}
```

Chromler captures the original main response before Chromium renders its JSON viewer. It validates
the UTF-8 body even if the server labels it as plain text. The raw response uses
`Content-Type: application/json` and preserves whitespace, escapes and number spelling. An empty body,
partial response (including HTTP 206), invalid JSON or an HTML page returns HTTP 422
`CONTENT_MISMATCH`. Challenges and HTTP failures retain their usual error codes. A JSON string
containing HTML does not trigger challenge detection. Omitting `responseType` preserves the browser's
usual rendering. For `application/json` the worker skips the optional network-idle wait after DOM
readiness unless a selector, page hook or HTTP refresh requires the usual page processing.

For each JSON crawl, Chromler loads a temporary, script-free Chromium extension that lets the
worker check the compressed main document before decoding it. This uses the original browser request.
Chromler supports gzip, deflate, Brotli and Zstandard. An incomplete or corrupt compressed stream
returns `CONTENT_MISMATCH`. The 5 MiB limit applies to both the encoded and decoded JSON body.
Chromler removes the extension and its temporary files after the crawl.

With `Accept: application/json`, pages and JSON documents return `{content, finalUrl, status, elapsedMs}`.
For JSON documents, `content` holds the original JSON text as a string and `finalUrl` retains
the URL fragment after redirects. Images add
`encoding: "base64"` and `contentType`. `status` is the upstream status; `elapsedMs` includes queue,
recovery and cooldown waits. Decode base64 image content to recover its bytes. Upstream cookies and
arbitrary response headers are not forwarded to the local client.

Use `Accept: application/vnd.chromler.crawl+json` to include `targetUrl`,
`browserRuntimeInfo` and `browserFingerprintProfile` in the JSON response.

### Final errors

Errors retain `{error: {code, message, retryAfterMs, upstreamStatus?}}` and add diagnostic fields when
available, including `upstreamStatusText`, `phase`, `cfRay` and `originalError`. `message` includes the original HTTP
status/reason phrase or browser/network exception message instead of a generic crawl failure.
`originalError` contains a bounded error name and message for browser failures. Messages are bounded to 1024 characters with URLs, credential assignments and authentication
headers redacted. Stack traces, response bodies and raw header lists are excluded.
When the main document supplies a valid Cloudflare Ray ID, `cfRay` identifies the request for
the site operator. The worker accepts 16 hexadecimal digits with an optional three-letter
data center suffix such as `-AMS`. Missing or malformed values are omitted.
Failures before navigation can report `vpn-check`, `browser-readiness`, `browser-context` or
`page-creation` as the phase. If a request expires waiting for browser startup, its 504 response
includes the `browser-readiness` phase and the most recent startup exception when available.

A failed request can include `error.failedAttempts`, with up to the 16 most recent failed runs in
chronological order. Each entry reports `phase`, `elapsedMs`, and, when available, the attempt's
own `upstreamStatus`, `retryAfterMs` and `cfRay`. Cached status omits Ray IDs.
Elapsed time starts at the attempt's VPN check and excludes queue and between-attempt waits. When
the total deadline interrupts an active attempt, the 504 includes its phase, elapsed time,
and any main-document status, reason phrase and valid Ray ID observed by that instant.
The delay reflects the longest remaining wait across the original and pending redirect origins.
Other failed attempts include browser cleanup time.
The phases distinguish navigation through `DOMContentLoaded`, streaming a
JSON or image response body, reading rendered HTML, DOM and network-idle waits, and final content validation.
During an active debug session, the snapshot identifies the browser used for the
attempt. A failed outcome retains its phase, duration and any validated Ray ID.

The API HTTP status describes the outcome of the request. `upstreamStatus` and `upstreamStatusText` describe
the main-document response actually received, including a successful HTTP 200 if later HTML extraction
fails. They are omitted when no upstream response was received; a timeout is not assigned a fictional
HTTP status. These error fields are available even when `debug.enabled` is false.
An upstream denial can return HTTP 502 with the following details.

```json
{
  "error": {
    "code": "SITE_BLOCKED",
    "message": "Failed to load page: 406 Not Acceptable",
    "upstreamStatus": 406,
    "upstreamStatusText": "Not Acceptable",
    "phase": "navigation",
    "retryAfterMs": null
  }
}
```

When `retryAfterMs` is non-null,
the response also includes `Retry-After`, rounded up to seconds. Longer upstream delays are never
shortened by configuration, a restart, another request's lists or a changed exit IP.

| Error                                                            | Meaning                                                                                         |
| ---------------------------------------------------------------- | ----------------------------------------------------------------------------------------------- |
| `CRAWL_DEADLINE_EXCEEDED` (504)                                  | The original accepted request used its total budget; retries never reset it                     |
| `QUEUE_TIMEOUT` (503)                                            | Ordinary eligible queue waiting used its separate budget                                        |
| `QUEUE_FULL` (503)                                               | Waiting capacity is exhausted; no crawl was accepted                                            |
| `SITE_BLOCKED`, `SITE_RATE_LIMITED`, `UPSTREAM_HTTP_ERROR` (502) | Final upstream HTTP failure, including its status                                               |
| `CRAWL_FAILED` (502)                                             | Browser/network failure with original error details and any observed upstream status            |
| `SITE_CHALLENGE`, `CONTENT_MISMATCH`, `CONTENT_TOO_LARGE` (422)  | A challenge, missing expected content or a response over the size limit                         |
| `VPN_UNAVAILABLE` (503)                                          | Tunnel/verification or country metadata is unavailable                                          |
| `VPN_EXIT_REJECTED` (503)                                        | The current exit is retained as rejected for this origin and this job cannot request rotation   |
| `SITE_VPN_RECOVERY_EXHAUSTED` (503)                              | Shared origin recovery limit reached; stop this origin's batch until the supplied delay expires |
| `STATE_UNAVAILABLE` (503)                                        | Persistent state cannot be read/written; repair it rather than discarding cooldowns             |
| `INVALID_REQUEST`, `TARGET_NOT_ALLOWED` (400)                    | Invalid fields or disallowed target/redirect                                                    |
| `INVALID_REQUEST` (413 or 415)                                   | Request body exceeds 16 KiB or uses a media type other than `application/json`                  |
| `LOCAL_CLIENT_REQUIRED` (403)                                    | The request came from a browser origin or used a host other than loopback                       |
| `NOT_FOUND` (404)                                                | The method and path do not match an enabled endpoint                                            |

Recovery-cycle exhaustion enters timed backoff. An accepted request remains parked until recovery
succeeds, its origin's shared recovery limit is exhausted, or its total deadline expires. Repeated navigation failures end after
`chromler.maxNavigationAttempts`. Jobs parked for recovery, maintenance and applicable site cooldowns
do not consume their ordinary queue budget. Eligible jobs can proceed while other origins cool down.
Disconnecting a client cancels its job; it does not cancel shared recovery. Restarting the worker
preserves recovery/cooldown state, but open HTTP connections and queued jobs are not durable.

`chromler.vpnRotation.maxOriginRecoveryCycles` defaults to 3. It counts cycles that change the tunnel
for the same exact origin across URLs and requests; reselections within one cycle count once. A new
verified exit does not reset the counter: a successful main-document crawl does. A failed final cycle,
or a further denial after the last allowed cycle, stops that origin. Queued and subsequent requests
then receive HTTP 503 `SITE_VPN_RECOVERY_EXHAUSTED` promptly without navigating or rotating again.
The stop defaults to 24 hours (`originFailureCooldownMs: 86400000`), survives restarts/configuration
changes, and expires automatically. Other origins can continue. Longer upstream `Retry-After` remains
mandatory, and is included in the returned delay. Connection-only recovery does not consume origin
budgets. Wait for the returned delay to expire before submitting another request for that origin.

## HTTP proxy

Enable `vpns.http.enabled` and the Compose `http` profile to expose the local HTTP/HTTPS CONNECT proxy
on port 8888. Configure selected clients explicitly with that proxy, clear their bypass lists and do
not add a direct fallback. Verify its health and exit through the project VPN before authorized live
requests. The proxy runs in the HTTP VPN container and serves client traffic independently of
the crawl worker. With HTTPS CONNECT, the upstream response headers travel inside the client's TLS
session. Clients enforce their request limits, redirect policy and cooldowns, including upstream
`Retry-After` before making further requests to that origin.

## HTTP VPN status

`GET http://127.0.0.1:3002/status` returns
`{healthy: true, exitIp, country, countryCode}` or the structured error envelope. It reads the metadata coordinator's cached validated HTTP state without initiating external lookups. The coordinator follows the applied
HTTP pool and can recover missing Gluetun metadata through the HTTP proxy. Its timeouts are in
`httpStatus`. This listener belongs to the existing worker; the HTTP VPN does not contain another
application or browser. A browser VPN verification failure alone does not prevent these local reads.
