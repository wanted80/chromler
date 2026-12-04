#!/bin/sh
# Validate both Compose layouts without creating containers.
set -eu

chromler_project_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$chromler_project_dir"

docker compose --env-file .env.example -f compose.yaml --profile '*' config --quiet
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile '*' config --quiet

# An optional local test image exercises the resolved development entry point offline.
[ "$#" -gt 0 ] || exit 0
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile cli config --format json |
  docker run --rm -i --network none --read-only --entrypoint node "$1" \
    --input-type=module -e '
      import { readFileSync } from "node:fs"
      import { execFileSync } from "node:child_process"
      const { entrypoint } = JSON.parse(readFileSync(0, "utf8")).services.chromler
      execFileSync(entrypoint[0], [...entrypoint.slice(1), "--help"], { stdio: "ignore" })
    '
