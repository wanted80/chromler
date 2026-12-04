# Releases

Chromler releases publish the runtime image to `ghcr.io/wanted80/chromler`, plus standalone
Linux AMD64 and ARM64 binaries and `SHA256SUMS` on GitHub Releases. The private
`package.json` pins the build tools and dependencies used to compile TypeScript inside Docker.

Release Please keeps the build manifest, CLI version, image labels and deployment image references in sync.
Its workflow needs the maintainer-configured `RELEASE_PLEASE_TOKEN` with suitable repository access.
Never store that token in source or container configuration. Container publication requires a matching
`v` version tag and successful AMD64/ARM64 validation; images include SBOM and provenance.
The first release builds from Git tag `v1.0.0`.
After publishing it, set the GHCR package visibility to **Public** so the quick-start installer
can pull the image anonymously. GitHub initially makes a new container package private.
See [GitHub's package visibility settings](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility#configuring-visibility-of-packages-for-your-personal-account).

The Container workflow summary reports the published `ghcr.io/wanted80/chromler@sha256:…`
reference. Use it as `CHROMLER_IMAGE` in the source Compose `.env` file, with
`chromler install --image`, or with `chromler update` to upgrade an installed deployment.

Before a release, follow [the acceptance checks](acceptance.md) and run
`node scripts/release-check.mjs vVERSION` inside Docker. Keep the toolchain pins and frozen lockfile
aligned with the Dockerfile and devcontainer.
