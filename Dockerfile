# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
FROM rust:1.100.1-alpine3.25@sha256:1906bb6dd3d6de828a5b0707f06fb35c1f1de4e79c3bceb0193df54e7caa6d32 AS cli-dependencies
ENV RUSTUP_TOOLCHAIN=1.101.0
RUN rustup toolchain install "$RUSTUP_TOOLCHAIN" --profile minimal
WORKDIR /workspace/cli
COPY cli/Cargo.toml cli/Cargo.lock cli/rust-toolchain.toml ./
RUN cargo fetch --locked
COPY README.md config.example.jsonc config.schema.json ../
COPY cli/src/ ./src/

FROM cli-dependencies AS cli-check
COPY cli/tests/ ./tests/
RUN rustup component add rustfmt clippy

FROM cli-dependencies AS cli-build
RUN --network=none cargo build --locked --offline --release

FROM scratch AS cli-artifact
COPY --from=cli-build /workspace/cli/target/release/chromler /chromler

FROM node:26.15.0-trixie-slim@sha256:d1bc497dd8ceb2b022365a924f667bca16d1cfe64079911ede70f426a8346818 AS dependencies

ENV PUPPETEER_SKIP_DOWNLOAD=true
WORKDIR /app
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN npm install --global "$(node -p 'require("./package.json").packageManager')" \
    && pnpm install --frozen-lockfile

FROM dependencies AS build
COPY tsconfig.json ./
COPY scripts/ ./scripts/
COPY src/ ./src/
RUN pnpm build

FROM build AS production-dependencies
RUN pnpm prune --prod --ignore-scripts

FROM node:26.15.0-trixie-slim@sha256:d1bc497dd8ceb2b022365a924f667bca16d1cfe64079911ede70f426a8346818 AS browser
RUN apt-get update \
    && apt-get install -y --no-install-recommends chromium ca-certificates fonts-liberation tini unzip xvfb \
    && rm -rf /var/lib/apt/lists/*
ENV NODE_ENV=production \
    PUPPETEER_SKIP_DOWNLOAD=true \
    PUPPETEER_EXECUTABLE_PATH=/usr/bin/chromium \
    CHROMLER_NO_SANDBOX=1 \
    XDG_CONFIG_HOME=/tmp/chromium-config \
    XDG_CACHE_HOME=/tmp/chromium-cache
WORKDIR /app
RUN mkdir /app/state /app/browsers && chown node:node /app/state /app/browsers
USER node

FROM browser AS test
COPY --from=build /app/node_modules ./node_modules
COPY --from=build /app/build ./build
COPY --from=build /app/src ./src
COPY package.json tsconfig.json .oxlintrc.json .oxfmtrc.json .gitignore config.example.jsonc config.schema.json ./
COPY cli/Cargo.toml cli/Cargo.lock ./cli/
COPY pnpm-lock.yaml pnpm-workspace.yaml README.md LICENSE NOTICE CONTRIBUTING.md SECURITY.md release-please-config.json compose*.yaml ./
COPY .release-please-manifest.json Dockerfile ./
COPY scripts/ ./scripts/
COPY docs/ ./docs/
COPY .github/ ./.github/
COPY .devcontainer/devcontainer.json ./.devcontainer/devcontainer.json
COPY .env.example resolv.conf ./
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["node", "--test", "--test-concurrency=1", "build/tests/*.test.js", "scripts/*.test.mjs"]

FROM browser AS runtime
# x-release-please-start-version
LABEL org.opencontainers.image.source="https://github.com/wanted80/chromler" \
      org.opencontainers.image.title="Chromler" \
      org.opencontainers.image.version="1.2.0" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.authors="Carlo Gadducci"
# x-release-please-end
COPY --from=production-dependencies /app/node_modules ./node_modules
COPY --from=build /app/build/*.js ./build/
COPY --from=build /app/build/browser-profiles/ ./build/browser-profiles/
COPY --from=build /app/build/internal/ ./build/internal/
COPY package.json LICENSE NOTICE ./
COPY compose.yaml resolv.conf .env.example config.example.jsonc config.schema.json ./installation/
COPY --from=cli-artifact /chromler ./installation/chromler
USER root
RUN chmod +x /app/build/chromler.js && ln -s /app/build/chromler.js /usr/local/bin/chromler
USER node
ENTRYPOINT ["/usr/bin/tini", "--", "node", "/app/build/chromler.js"]
CMD ["--help"]
