#!/bin/sh
# Validate both Compose layouts without creating containers.
set -eu

chromler_project_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$chromler_project_dir"

docker compose --env-file .env.example -f compose.yaml --profile '*' config --quiet
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile '*' config --quiet

# An optional local test image checks the resolved services and development entry point offline.
[ "$#" -gt 0 ] || exit 0
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile '*' config --format json |
  docker run --rm -i --network none --read-only --entrypoint node "$1" \
    --input-type=module -e '
      import assert from "node:assert/strict"
      import { readFileSync } from "node:fs"
      import { execFileSync } from "node:child_process"
      const { services } = JSON.parse(readFileSync(0, "utf8"))
      const sources = name => services[name].volumes.map(v => v.source)
      const targets = name => services[name].volumes.filter(v => v.target.startsWith("/run/secrets/")).map(v => v.target).sort()
      assert.equal(services.worker.network_mode, "service:vpn")
      assert.equal(services["http-vpn-check"].network_mode, "service:http-vpn")
      assert.deepEqual(Object.keys(services.worker.depends_on), ["vpn"])
      assert.deepEqual(Object.keys(services.vpn.depends_on), ["browser-vpn-config"])
      assert.deepEqual(Object.keys(services["http-vpn"].depends_on), ["http-vpn-config"])
      for (const name of ["worker", "vpn", "http-vpn"]) assert.equal(services[name].restart, "unless-stopped")
      assert.ok(sources("vpn").every(source => !sources("http-vpn").includes(source)))
      for (const name of ["browser-vpn-config", "http-vpn-config", "vpn-config", "vpn-release"]) {
        assert.equal(services[name].network_mode, "none")
      }
      assert.deepEqual(targets("browser-vpn-config"), ["/run/secrets/browser.conf"])
      assert.deepEqual(targets("http-vpn-config"), ["/run/secrets/http.conf"])
      assert.deepEqual(targets("vpn-config"), ["/run/secrets/browser.conf", "/run/secrets/http.conf"])
      assert.ok(services["vpn-config"].profiles.includes("http"))
      assert.ok(services["http-vpn-config"].volumes.some(v => v.target === "/http-status" && !v.read_only))
      assert.deepEqual(targets("vpn-release"), [])
      const { entrypoint } = services.chromler
      execFileSync(entrypoint[0], [...entrypoint.slice(1), "--help"], { stdio: "ignore" })
    '
