# Docker and WireGuard

Use Docker for builds, formatting and verification. The toolchain stage downloads and
verifies the Go modules. Subsequent Go builds run offline. The runtime runs the worker and
container commands as UID 1000 with Chromium and Xvfb. It includes a separate host launcher
for the installer. Only the host launcher invokes Docker Compose.

The default stack has browser-vpn-config (one-shot JSONC/secret validation), vpn (Gluetun), and worker.
The optional http profile adds independent http-vpn-config and http-vpn. The offline vpn-config service
validates both inputs and supports updates from older launchers. The host Go CLI provides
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
docker compose exec -T worker chromler operator check-vpn --role=browser --wait-ms=120000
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
The HTTP proxy resolves destinations inside its separate VPN.

Keep the Docker socket on the host. The host CLI uses the selected Docker context to
check deployment ownership, service health, statistics and events. Compose manages the
services and runs commands inside the worker. See [deployment checks](cli.md#check-a-deployment).

Read [configuration application](configuration.md) before replacing a VPN container.
Browser VPN replacement requires stopping worker, establishing VPN health and recreating worker in the
new namespace. HTTP changes affect its own group only. Never delete state volumes during upgrades.

## Optional Linux GPU rendering

The standard deployment needs no GPU. For a Linux Docker host with a Mesa-supported
Vulkan GPU, the optional `runtime-gpu` image adds Mesa Vulkan drivers. The
[Compose override](../compose.gpu.yaml) maps only the worker's
[`/dev/dri/renderD128` render node](https://docs.kernel.org/gpu/drm-uapi.html#render-nodes)
with read/write access. The worker keeps UID 1000, its dropped capabilities,
read-only filesystem and Gluetun network namespace. The VPN services receive
no graphics device. Only use the override on hosts where the render node is
available to the Docker engine. It does not expose a macOS GPU to a Linux VM.

### Verify the GPU offline

On the Linux deployment host, set `CHROMLER_RENDER_GID` to the numeric group ID
of the render node on that host. Run the preflight with the matching images
before choosing the GPU deployment. The check never contacts a website or VPN.

```sh
export CHROMLER_RENDER_GID="$(stat -c '%g' /dev/dri/renderD128)"
docker build --target runtime-gpu -t chromler:local-gpu .
docker build --target test -t chromler-test .
mkdir -p dist
docker run --rm --network none -v "$PWD/dist:/out" -e CGO_ENABLED=0 chromler-test \
  go test -c -o /out/browser.test ./internal/browser
docker run --rm --network none --read-only --shm-size 256m --ulimit core=0 \
  --tmpfs /tmp:rw,exec,nosuid,mode=1777,size=512m --cap-drop ALL \
  --security-opt no-new-privileges:true --device /dev/dri/renderD128:/dev/dri/renderD128:rw \
  --group-add "$CHROMLER_RENDER_GID" -e CHROMLER_TEST_REQUIRE_GPU=1 \
  -v "$PWD/dist/browser.test:/browser.test:ro" --entrypoint /usr/bin/tini \
  chromler:local-gpu -- /browser.test -test.run '^TestGraphicsBackend$' -test.v
```

The strict test requires successful WebGL 1 and 2 pixel readback, an enabled
WebGL feature and a Vulkan renderer without a recognized software backend.
Vulkan alone can also run on the CPU. If the check fails, keep the standard
deployment. The strict setting affects only the test binary.

### Configure a source deployment

After a successful preflight, use `CHROMLER_IMAGE=chromler:local-gpu` and the
render group ID in the deployment's `.env`. Leave `softwareRendering` false.
Include the override consistently in source Compose commands, for example
`docker compose -f compose.yaml -f compose.gpu.yaml config --quiet`. Follow
the normal deployment procedure with those files. The packaged installer
continues to use the standard image and base Compose file.

The worker requests [Chromium's Vulkan backend](https://chromium.googlesource.com/chromium/src/+/main/docs/gpu/using-gpu-hardware-in-headless-chrome.md)
when the render device is accessible. Explicit software rendering takes priority.
The `graphicsRequest` runtime field records `auto`, `vulkan` or `swiftshader`.
Actual acceleration depends on the driver and browser build. Repeat the
preflight after driver or browser changes.

## Verify offline

```bash
docker build --target test --tag chromler-test .
sh scripts/check-compose.sh chromler-test
docker run --rm --network none --shm-size 256m \
  --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --security-opt no-new-privileges:true \
  chromler-test sh scripts/check-go.sh
```

The check verifies formatting, dependencies, compilation, vet, test coverage and
the race detector. Compose validation uses `.env.example` and starts no services.

Use the production image to check startup under the release limits.
`--browser-version` prints the installed version. `check-browser` opens and
closes a Chromium session using the packaged example, without navigating to a site.

```bash
docker build --target runtime --tag chromler-runtime .
for command in --browser-version check-browser; do
  docker run --rm --network none --read-only \
    --tmpfs /tmp:size=512m,mode=1777 --shm-size 256m \
    --cap-drop ALL --security-opt no-new-privileges:true \
    --pids-limit 256 --memory 1g chromler-runtime "$command" || exit 1
done
```

## Measure local resource usage

Use the test image above to compare browser rendering time and resource use on
your host. The benchmark warms Chromium once and serves pages over loopback.
It requires no credentials or external network access.

```sh
docker run --rm --network none --ulimit core=0 --shm-size 256m chromler-test \
  go test -run '^$' -bench '^(BenchmarkChromium|BenchmarkWebGL)$' \
  -benchtime=20x -benchmem ./internal/worker
```

Compare runs with the same CPU and memory limits. The timings exclude browser
startup, VPN traffic and remote page latency. On cgroup v2, CPU time includes
the browser and all other processes in the container.
