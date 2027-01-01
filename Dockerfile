# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS toolchain
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download all && go mod verify
ENV GOTOOLCHAIN=local GOPROXY=off GOFLAGS=-mod=readonly

FROM toolchain AS sources
# Check the repository manifests even when downloading transitives added checksums to the cache stage.
COPY go.mod go.sum assets.go config.example.jsonc config.schema.json ./
COPY internal/ ./internal/
COPY cmd/ ./cmd/

FROM sources AS build
ENV CGO_ENABLED=0
RUN --network=none --mount=type=tmpfs,target=/root/.cache/go-build go build -trimpath -ldflags="-s -w" -o /out/chromler ./cmd/chromler \
 && go build -trimpath -ldflags="-s -w" -o /out/runtime ./cmd/runtime

FROM scratch AS cli-artifact
COPY --from=build /out/chromler /chromler

FROM toolchain AS test
RUN apt-get update && apt-get install -y --no-install-recommends chromium fonts-liberation xvfb tini \
 && rm -rf /var/lib/apt/lists/*
ENV CHROMLER_NO_SANDBOX=1 XDG_CONFIG_HOME=/tmp/chromium-config XDG_CACHE_HOME=/tmp/chromium-cache
COPY --from=sources /app/ ./
COPY docs/deployment.md ./docs/
COPY scripts/*.go scripts/check-go.sh ./scripts/
COPY assets_test.go Dockerfile compose*.yaml release-please-config.json .release-please-manifest.json .env.example ./
RUN --network=none --mount=type=tmpfs,target=/root/.cache/go-build go build -o /usr/local/bin/check-compose ./scripts/check-compose.go \
 && go build -o /usr/local/bin/chromler ./cmd/runtime
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["go", "test", "-count=1", "-p=1", "./..."]

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS runtime-base
# x-release-please-start-version
LABEL org.opencontainers.image.source="https://github.com/wanted80/chromler" \
      org.opencontainers.image.title="Chromler" \
      org.opencontainers.image.version="2.0.0" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.authors="Carlo Gadducci"
# x-release-please-end
RUN apt-get update \
 && apt-get install -y --no-install-recommends chromium ca-certificates fonts-liberation tini xvfb util-linux tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 1000 chromler && useradd --uid 1000 --gid 1000 --create-home chromler \
 && install -d -o 1000 -g 1000 -m 0700 /app/state /app/browsers
ENV CHROMLER_NO_SANDBOX=1 XDG_CONFIG_HOME=/tmp/chromium-config XDG_CACHE_HOME=/tmp/chromium-cache
WORKDIR /app
COPY LICENSE NOTICE ./
COPY compose.yaml resolv.conf .env.example config.example.jsonc config.schema.json ./installation/
COPY --from=build /out/chromler ./installation/chromler
COPY --from=build /out/runtime /usr/local/bin/chromler
USER chromler
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/chromler"]
CMD ["--help"]

# Optional Linux DRM deployment. Keep Vulkan drivers out of the default image.
FROM runtime-base AS runtime-gpu
USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends mesa-vulkan-drivers \
 && rm -rf /var/lib/apt/lists/*
USER chromler

FROM runtime-base AS runtime
