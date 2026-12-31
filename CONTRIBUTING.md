# Contributing to Chromler

Use Go for the host CLI and container services. Read the [Go skill](.agents/skills/golang/SKILL.md) and [project rules](AGENTS.md).
Preserve VPN isolation, authenticated recovery, bounded requests and persistent cooldowns.

Run all Go commands inside Docker with the pinned toolchain and verified module checksums. Follow [the development guide](docs/docker.md).
Run fixtures with `--network none`. External tests require approved origins, explicit request
limits and a healthy, verified project VPN.

Update the schema, configuration example, documentation and relevant tests when behavior changes.
Exercise install, update and uninstall with local data. Keep credentials
and generated state out of Git and images.

Describe the problem, resulting behavior and validation in pull requests.

## Release checks

Run the [offline checks](docs/docker.md#verify-offline) with a fresh test image.
Replace `vVERSION` with the intended tag to check the release metadata.

```sh
docker run --rm --network none -e RELEASE_TAG=vVERSION chromler-test go test -count=1 -run '^TestRelease$' .
```

Release Please uses the repository secret `RELEASE_PLEASE_TOKEN` to create a tag and
draft release. The Container workflow validates AMD64 and ARM64, uploads both launchers
and checksums, publishes the image with its SBOM and provenance, and publishes the draft.
Rerun a failed job while the release is a draft. Published assets are immutable and
require a new version for corrections.
