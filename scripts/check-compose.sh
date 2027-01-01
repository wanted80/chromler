#!/bin/sh
# Validate both Compose layouts without creating containers.
set -eu

chromler_project_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$chromler_project_dir"

docker compose --env-file .env.example -f compose.yaml --profile '*' config --quiet
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile '*' config --quiet
CHROMLER_RENDER_GID=109 docker compose --env-file .env.example -f compose.yaml -f compose.gpu.yaml --profile '*' config --quiet

# An optional local test image checks the resolved services and development entry point offline.
[ "$#" -gt 0 ] || exit 0
docker compose --env-file .env.example -f compose.yaml -f compose.dev.yaml --profile '*' config --format json |
  docker run --rm -i --network none --read-only --entrypoint /usr/local/bin/check-compose "$1"
