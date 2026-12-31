# Release downloads

Get the Linux launcher and `SHA256SUMS` from the same
[GitHub release](https://github.com/wanted80/chromler/releases). Run `uname -m` on
the target host to choose a file.

| Host architecture | Download |
| --- | --- |
| `x86_64` | `chromler-linux-amd64` |
| `aarch64` | `chromler-linux-arm64` |

## Verify the download

Run this command in the directory containing the launcher and `SHA256SUMS`.

```sh
sha256sum --check --ignore-missing SHA256SUMS
```

Check that the file you downloaded is listed with `OK`. If the file is missing or
verification fails, download both files again before running the installer.

For a new deployment, follow the [installation guide](deployment.md#install).
For an existing deployment, see [image upgrades](deployment.md#image-upgrades),
including the first upgrade from the older launcher.

## Pin an image

Chromler publishes the runtime image at `ghcr.io/wanted80/chromler`. To deploy
an exact build, copy the full `ghcr.io/wanted80/chromler@sha256:…` reference
from the release's [Container workflow summary](https://github.com/wanted80/chromler/actions/workflows/container.yml).

- For a new installation, pass the reference to `chromler install --image`.
- For a managed deployment, pass it to `chromler update`.
- For direct Compose use, set `CHROMLER_IMAGE` in the deployment's `.env` file.

Keep the previous image reference and [back up the configuration and state](state.md)
before changing versions.
