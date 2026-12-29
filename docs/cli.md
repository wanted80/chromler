# Container CLI

The host-installed `chromler crawl` command and the container CLI submit their requests to the running worker.
The worker verifies the browser VPN and enforces the request deadline, origin limits, retries and saved cooldowns.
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

The JavaScript `crawl(url, options)` client returns content and runtime metadata for the completed job.
It accepts `allowedOrigins`, `extraBlockStatuses`, `expectedSelector`, `responseType`, `pageLoadTimeoutMs`, and an abort `signal`.
With `responseType: 'json'`, the result's `content` is the original JSON string.
It connects to loopback port 3000 by default. From the host, set `CHROMLER_API_PORT` to the published API port.
Set browser profile, navigation attempt limits and transport in the worker configuration.

## Internal operator diagnostics

CreepJS and Sannysoft run through the production worker coordinator with VPN verification, policy
state and the active browser. Run these commands after confirming permission for the diagnostic origin.

```bash
docker compose exec worker node /app/build/operator.js sannysoft --authorized-origin=https://bot.sannysoft.com
docker compose exec worker node /app/build/operator.js creepjs --authorized-origin=https://abrahamjuliot.github.io
```

Commands record the actual browser version, profile and observed checks. Missing, pending, unparsed or
partial results are `INCOMPLETE`, never `PASS`; the command exits nonzero. Configurable diagnostic
budgets live under `debug`. Completeness requires all seven CreepJS targets with their expected
fields and the recorded 31 Sannysoft checks; a changed diagnostic layout requires a reviewed parser
update. Diagnostics do not enable rotation. They stop on a denial or challenge and
preserve its cooldown. A complete pass is evidence for that diagnostic version, not a guarantee of
acceptance by other sites. The local dashboard makes no external diagnostic requests.
