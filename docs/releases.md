# Releases

Chromler releases publish the runtime image to `ghcr.io/wanted80/chromler`, plus standalone
Linux AMD64 and ARM64 binaries and `SHA256SUMS` on GitHub Releases. The private
`package.json` pins the build tools and dependencies used to compile TypeScript inside Docker.

Release Please keeps the build manifest, CLI version, image labels and deployment image references in sync.
Its workflow needs the maintainer-configured `RELEASE_PLEASE_TOKEN` with suitable repository access.
Never store that token in source or container configuration.

Release Please pushes the matching `v` version tag and creates a draft release. The tag starts
the Container workflow. After AMD64 and ARM64 validation, the workflow uploads both binaries and
`SHA256SUMS` to the draft, pushes the image with its SBOM and provenance, then publishes the release.
For a manually pushed tag without a release, the workflow creates a draft with generated notes.
If publication fails while the release is still a draft, rerun the failed job. Published releases
are immutable and require a new version to distribute missing or corrected assets.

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

## Get the v1.1.0 CLI

The v1.1.0 release was published before its CLI assets were attached. To extract the matching
Linux binary for your architecture from the published image, run these commands in an empty directory.

```sh
image=ghcr.io/wanted80/chromler@sha256:17b77d44321c2b816b813ef83aa723f5afb6e31a164dcb5aefe9db20614e63d3
container=$(docker create --network none "$image")
docker cp "$container:/app/installation/chromler" ./chromler
docker rm "$container"
```
