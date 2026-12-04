# Contributing to Chromler

Keep changes focused. Use TypeScript/ESM for the container application and Rust for the host CLI.
The repository includes Rust best practices and migration skills. [Rust skills](AGENTS.md#rust-skills) Preserve VPN isolation, authenticated recovery, bounded requests
and persistent cooldowns. [Project rules](AGENTS.md)

Use Docker for builds, package management, lint, formatting and tests, with the exact pnpm
version in `package.json` and the frozen lockfile. Follow [the development guide](docs/docker.md).
Run fixtures with `--network none`. External tests require approved origins, explicit request
limits and a healthy, verified project VPN.

Update schema-generated examples, documentation and relevant tests when behavior changes.
Exercise install, update and uninstall with local data. Keep credentials
and generated state out of Git and images.

Describe the problem, resulting behavior and validation in pull requests. Tagged releases publish
the Chromler image to GitHub Container Registry and attach the Linux CLI to GitHub Releases. [Release process](docs/releases.md)
