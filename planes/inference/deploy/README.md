# Inference node: deploy

The inference node's build, the counterpart of `planes/control/deploy/`:

- `build.sh <target>` builds the inference node for one target (`linux-amd64`,
  `linux-arm64`, `darwin-arm64`) with the pinned vmagent into
  `planes/inference/dist/go/`, as the publish workflow does for each release.
- `vmagent/install.sh` fetches and verifies the pinned vmagent binary the build
  bundles.

The installer for both planes (`install.sh`), the release script and the release
notes live in `release/` at the repository root: one release carries both planes.
