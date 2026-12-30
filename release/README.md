# Release

The release tooling of the whole platform: one release carries both planes,
with one version.

| File | What it does |
|---|---|
| `release.sh` | Opens a release's pull request (`patch`, `minor`, `major`): the version commit, with the version everywhere it is written, on a branch of its own. Its `cut-release-candidate` command, which the workflow of the same name runs when that pull request is merged, creates and pushes the candidate tag the publish workflow builds |
| `release-notes.sh` | Renders a release's notes from git |
| `install.sh` | The one-line installer, published as `platform/install.sh`, for both planes |
| `scan-image.sh` | Scans one container image for known vulnerabilities with Trivy: the gate the publish workflow applies to every image before the release is assembled. CRITICAL findings with a fixed version fail it, and HIGH ones once their fixed version has been published for 7 days (a younger fix is named as waiting, the supply-chain policy takes none that young), apart from those `.trivyignore.yaml` accepts for one binary with a reason and an expiry date; a scan that did not run fails it too |
| `build-image.sh` | Builds one image for one architecture, checks that it starts as it will run, and optionally pushes it: a release image of `control-plane-images.txt`, or a built-once image from a folder of this repository. The publish workflow and the pull request image check both build with it |
| `built-once-images.txt`, `built-once-images.sh` | The images built once per change of their source, never once per release: catalog-git from a pinned upstream commit, the load generators from their folder. The script names each one's tag (the source's id, then the Dockerfile's hash) for every reader of the list |
| `install-trivy.sh`, `registry-login.sh` | The pinned trivy for the runner's architecture, and the publisher's one-hour registry login, for the image jobs |
| `update-paths.json`, `update-steps.json` | Frozen as published on the release server for control planes up to 5.7.0, which read them for their inference nodes; kept here only as the record of what is published. The release server's update API decides every update ([docs/architecture/updates.md](../docs/architecture/updates.md)) |
| `notes/` | The operator notes of each release that has some, `X.Y.Z.md`: what `release.sh --notes-file` adds to the version commit and the cut writes into the candidate tag's message |
| `test-install.sh`, `test-release-notes.sh`, `test-release.sh`, `test-frozen-update-files.sh`, `test-scan-image.sh` | Their gates (`dev/gates.sh release-notes` runs `test-frozen-update-files.sh`, which refuses a change to the frozen files, and `test-scan-image.sh` too; `dev/gates.sh release` runs `test-release.sh`, which opens a release and cuts its candidates in a scratch repository) |
| `e2e/run-machine-e2e.sh` | Tests a release candidate on a clean Ubuntu machine, the two ways a customer reaches its release ([docs/architecture/updates.md](../docs/architecture/updates.md), "Release candidates"). `fresh-install` (the default) tests the tree before it is published: it builds four releases from the tree, serves them from a scratch release server and registry on the machine, installs the first for both planes with the one-line installer piped into `sudo sh`, and updates between them through the control plane, once to a release whose root programs are byte-identical (they must not be reinstalled), once to one whose container admission control changed (root reinstalls it), and to a broken release that goes back with the database put back. `update-from-promoted-release` tests a candidate that is published and not yet promoted (`E2E_CANDIDATE`): it asks the release server for the newest promoted release, installs it as published (its own install script and programs from `get.onprem.ai`, its images from `platform.registry.onprem.ai` by the digests in its manifest, without credentials), asserts that the control plane is offered exactly the candidate by the real release server (`E2E_CHANNEL`, `rc` by default), takes the update through the control plane's API (or, with `E2E_UPDATE_STARTED_WITH=command` in the stable channel, with `sudo onprem-ai-ctl update`), and checks the machine, the inference node's update and the keeper afterwards; it builds nothing and redirects nothing. `E2E_STARTING_RELEASE` names another published release to start from, only to develop and check the test without a new candidate. `behind-an-outbound-proxy` tests the tree too, on two machines it makes itself as privileged containers, which reach the internet only through a proxy that inspects TLS and asks for a sign-in (`e2e/outbound-proxy/`): it needs no root and also runs on a development machine with Docker. The other two install into `/opt` and `/etc`: they run on a disposable GitHub Actions `ubuntu-24.04` runner (`.github/workflows/machine-e2e.yml`). The publish workflow runs the two tests of the tree for every candidate beside its upload and `update-from-promoted-release` after the upload; a push to `main` or to an `e2e/**` branch runs the two tests of the tree; a run by hand chooses. `fresh-install` pulls the third-party images (`third-party-images.txt`) that a release already published to `platform.registry.onprem.ai`, without credentials, and builds one itself only when no release has built that pin and Dockerfile yet |

Each plane keeps its own build and install files in its `deploy/` folder:
`planes/inference/deploy/` (the inference node's build and its pinned vmagent)
and `planes/control/deploy/` (the control plane's compose file and installer).
The design is
[docs/architecture/release-and-distribution.md](../docs/architecture/release-and-distribution.md).

## Build one inference node target

The Go build needs no packaging tool: `go build` produces the binary and
`planes/inference/deploy/build.sh` pairs it with the pinned vmagent, the
manifest fragment, a `.sha256` sidecar, and gzip.


```sh
./planes/inference/deploy/build.sh linux-amd64
./planes/inference/deploy/build.sh linux-arm64
./planes/inference/deploy/build.sh darwin-arm64
```

Artifacts land in `planes/inference/dist/go/` (Git-ignored): the
`onprem-ai-inference-node-<target>.tar.gz` tarball with its `.sha256`
sidecar, the `manifest-<target>.json` fragment the publish workflow merges
into the release manifest, and the verbatim `buildinfo-<target>.txt`. The
version is not an input — it is the declared release in `VERSION.toml`,
compiled into the binary through the `StableReleaseVersion` constant, and the build
refuses to package when the two disagree. The publish workflow also gives the
build the candidate it is (`RELEASE_CANDIDATE_VERSION`, from the candidate's
tag), compiled in as `ReleaseCandidateVersion`: each program knows the exact
build it is, and the promoted stable release, which is the same build,
keeps the candidate's.

Linux targets build with cgo for the NVML binding (a C compiler is required
on the builder; no NVIDIA userspace is). `linux-arm64` needs a native arm64
builder, or `CC=aarch64-linux-gnu-gcc` for the documented cross-cgo
fallback. `darwin-arm64` cross-compiles pure Go from anywhere.

## Release: open the pull request, merge it

```sh
./release/release.sh minor --plan                          # print the plan only
./release/release.sh minor --notes-file upgrade-notes.md   # open the pull request "chore: release vX.Y.Z"
```

Then merge the pull request. The merge is the release decision and the one trigger:
the workflow `cut-release-candidate` creates the tag `vX.Y.Z-rc.1` on the merged
commit and starts the publish workflow. `release.sh` itself pushes only the branch
`chore/release-vX.Y.Z`: nothing to `main`, and no tag.

For the next candidate of the same release (the publish run failed, or a correction
was merged to `main`):

```sh
gh workflow run cut-release-candidate.yml --ref main       # cut vX.Y.Z-rc.N+1 on main's newest commit
```

When the candidate's publish run has passed, promote it:

```sh
gh workflow run publish.yml --ref main -f rc_tag=vX.Y.Z-rc.N
```

A candidate is tested by an update from the newest promoted release and by a
fresh install, never by an update from an earlier candidate. A mistake in a
candidate, a database migration included, is corrected in place: no second
migration corrects the first. The rules and their reasons are in
[`docs/architecture/updates.md`](../docs/architecture/updates.md) (Release
candidates).

Pick the bump by what changed. `patch` is bug fixes only; `minor` adds
features and may only add to `contracts/proto/`; `major` is any breaking
change, including a breaking change to `contracts/proto/`. The major
version is the compatibility promise between the control plane and the
inference nodes: after a major release, inference nodes of the previous
major connect in the `update_required` state (their models keep serving)
until they are updated from the control plane. A major release's
operator notes say so: update the control plane first, then every
inference node. The rule and its reasons are in
[`docs/architecture/inference-mesh-connectivity.md`](../docs/architecture/inference-mesh-connectivity.md)
(Version compatibility).

The version commit moves the declared release (`VERSION.toml`), its compiled-in
copies (the `StableReleaseVersion` constants), and the control plane's package
version together. The candidate tag `vX.Y.Z-rc.N` is annotated and sits on the
commit the merge made on `main`. The publish workflow
(`.github/workflows/publish.yml`) runs for it: the quality gate, the target
matrix, and the upload of the candidate to the license server's download
service (the publisher API at `https://license.api.onprem.ai`; no stored
credentials, a single-use GitHub OIDC token per run). A failed or abandoned
candidate needs no cleanup: the next cut produces `rc.N+1`. Stable `vX.Y.Z`
tags are created only by the publish workflow's promote mode, never by hand.
Promotion only promotes: it runs no test, because the candidate's publish run
already tested the same commit, and it takes a few minutes. What each run of
`cut-release-candidate` does with the state it finds is in
[docs/architecture/release-and-distribution.md](../docs/architecture/release-and-distribution.md)
("Candidate, publish, promote").

## Software bills of materials

Each release publishes a software bill of materials (CycloneDX JSON) for
every program archive it ships and every image, made by the publish
workflow with syft (pinned by version and digest) from the very bytes of
the release:
`platform/components/sbom/v<release>/<component>-<target>.cdx.json` for the
archives (`inference-node`, `vmagent`, `control-plane-cli` per target) and
`image-<component>.cdx.json` for the control plane's images. They are files
of the release record (`manifest.json`, component `sbom`) with their
SHA-256, and the promotion carries them unchanged with the rest. A customer
checks one against known vulnerabilities with, for example,
`osv-scanner --sbom <file>` or `grype sbom:<file>`. Nothing installs them:
the inference node's updater skips the component.

## Release notes

The release notes are generated, never hand-maintained: there is no
changelog file to update. Each release publishes
`platform/releases/<release>/notes.md`, rendered by `release-notes.sh`
from git. It holds two sections:

- **Operator notes**: what breaks and what to do after upgrading, in
  operator words. This is the one part a person writes, once per release:

  ```sh
  ./release/release.sh minor --notes-file upgrade-notes.md
  ```

  The version commit adds the file as `release/notes/X.Y.Z.md`, so the
  notes are reviewed in the release's pull request. The cut writes it into
  the body of the candidate tag's annotated message, every later candidate
  of the release reads the file again, and promotion carries the section
  into the stable tag and the stable notes. To change the notes of an open
  release, change the file with a pull request and cut the next candidate.
  A release with nothing to say to an operator passes no file and has no
  operator section. The section may not contain an em dash (the
  operator-words rule), which `release.sh` checks before it opens the pull
  request and again before it cuts.
- **Commits**: every commit in the release's range, grouped by commit
  type (a merge commit or a subject that is not an index line is listed
  under "Other commits", never dropped). A candidate's range starts at the
  previous tag of any kind; the stable notes are regenerated at promotion
  over everything since the previous stable tag. The renderer refuses to
  write notes that miss or repeat a commit of the range, and the publish
  fails with it.

Preview a candidate's notes locally before opening the release:

```sh
./release/release-notes.sh render --heading preview \
  --identity "not published" --from "$(git describe --tags --abbrev=0)" \
  --to HEAD --operator-notes upgrade-notes.md --output /tmp/notes.md
```

The renderer's gate is `./release/test-release-notes.sh`; the gate of
`release.sh` is `./release/test-release.sh`.

## Install on a fresh host

```sh
curl -fsSL https://get.onprem.ai/platform | sh                       # both: control plane and inference node
curl -fsSL https://get.onprem.ai/control-plane | sh   # the control plane
```

The command for an inference node comes from the control plane (**Servers**, **Add
Inference Node**). It starts the script of the control plane's own release,
`https://get.onprem.ai/node/v<release>`, which has that release written in, and names
the control plane's addresses, its root certificate and a join token.

The bootstrap starts as the operator's user: the argument checks, the release
lookup, the downloads and the digest checks run unprivileged. Before the steps
that need root (`onprem-ai-ctl install`, `onprem-ai-ctl join-token`,
`onprem-ai-node install`, `onprem-ai-node uninstall`), it prints a notice that
says what it installs as root and why, and calls `sudo` once for all of them.
`sudo` reads the password from the terminal, so the prompt works with the
script piped. Run as root (`| sudo sh`, cloud-init, CI), it calls no `sudo`.
With no terminal and no root, it tries `sudo -n` and stops with a message to run
the command as root when that fails; with no `sudo` on the machine, it stops
with a message too. As root, it copies each verified program into a root-owned
temporary directory, checks its digest against the release manifest again, and
runs that copy, so no process of the operator's user can replace it after the
check. The settings and options, which can hold a proxy's password, take the same
way in a file: `sudo` writes the arguments of its command into the machine's log.

`install.sh` here is the thin bootstrap. Each stable release publishes it three times,
one per namespace `get.onprem.ai` serves: `platform/install.sh` as it is, and
`node/install.sh` and `control-plane/install.sh` with their mode word set (the one
`MODE=both` line, rewritten by `publish.yml`). Each namespace also holds the same frozen
`latest.json`, `update-paths.json` and `update-steps.json` for control planes up to
5.7.0 ([docs/architecture/updates.md](../docs/architecture/updates.md), "The frozen
files"): the publish workflow writes `latest.json` only for a 5.7.x release and no
update path record. The release's versioned files stay under `platform/`. Every download
after the script starts goes to `--software-release-url` (`https://get.onprem.ai` by
default), which serves the whole tree under `/v1/downloads/<key>`. A candidate replaces
none of the three scripts. Every release, candidates included, also publishes its own
three scripts, `platform/releases/v<release>/<platform|node|control-plane>/install.sh`,
each with its release written in: `curl -fsSL
https://get.onprem.ai/control-plane/v5.0.0-rc.3 | sh` installs that release with its own
bootstrap, and the publish run fetches each one that way after the upload.
`license.api.onprem.ai/v1/downloads/<key>` serves the same files for machines that still
store it; an install or update moves a stored `https://license.api.onprem.ai` to
`https://get.onprem.ai`, never a mirror. It resolves the release and verifies its
record: the release written into a release's own copy for an exact pin (a candidate
is an exact version pin; no option names a release); otherwise, for a control plane installed on this machine or its kept data, the release that wrote
the data (`state/installed-release/release.json`); for a fresh control plane, the
release the release server's update API names for a new machine; and for an inference
node, the release the frozen `platform/latest.json` names. The control plane's part
fetches the release's `onprem-ai-ctl` for this machine, verifies it, and hands over to
`onprem-ai-ctl install` with the digest of the release manifest it checked
(`--release-manifest-sha256`). `onprem-ai-ctl install` takes no release as an option. It
takes the addresses, the ports and the TLS files of the machine (`curl -fsSL
https://get.onprem.ai/control-plane | sh -s -- --admin-https-port 8443`), and a new
install writes them into `/etc/onprem-ai/control-plane/config.env`
([docs/architecture/installation.md](../docs/architecture/installation.md)). Installing
both planes then runs `onprem-ai-ctl join-token` for the inference node. The inference
node's part detects the operating system and architecture, fetches that release's
inference-node build, verifies every byte against the release manifest, and executes
`onprem-ai-node install` from the verified binary with the operator's flags:
`--software-release-url` for a mirror, `--control-plane-addresses HOST[:PORT]` for the
control plane this inference node connects to, and `--if-installed` for an installed
node. The outbound proxy has no option on either plane: the bootstrap's own downloads
and the programs take the shell's `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` and
`ALL_PROXY`, which a first install saves in the configuration file. A run over an
installed node installs nothing on its own: it says what is installed and which release
this installer offers, and asks the operator to restart, reinstall (keeping the
configuration and everything the node holds), or reset (`onprem-ai-node remove-data`,
keeping the node's identity, then the install again). It never updates an installed
node: the control plane does, from the Updates page. `--if-installed
restart|reinstall|reset` answers without asking, and `--yes` skips the reset's
confirmation. Piped from curl, the bootstrap's stdin is the script, so it hands the
binary the terminal (`/dev/tty`) to ask on; with no terminal and no `--if-installed`,
nothing changes and the binary names the flag
(`cmd/onprem-ai-node/cli_install_existing.go`, scenario tests beside it).

Everything after the bootstrap is the binary's: `onprem-ai-node install`
(`cmd/onprem-ai-node/cli_install.go`, `internal/installer`) creates the
unprivileged service account, hands the version root and data directory to
it, writes the configuration file and the service definition, starts the
service, and judges the result through the node's own health endpoint,
rolling back to a kept previous version when the new one never becomes
healthy. The release mechanics it uses (download by digest, side-by-side
install, the `current` symlink, rollback) are the same `updater.Executor`
that an update from the control plane drives, so they exist exactly once. Its tests (`go test ./internal/installer/
./cmd/onprem-ai-node/`) replay every catalogued failure mode against a fake
runner, the silent dscl attribute loss observed on macOS 26.4.1 included.

`test-install.sh` is the bootstrap's gate: syntax across the sh dialects,
shellcheck, the size ceiling (under 200 lines, so release mechanics cannot
grow back into sh), its helpers extracted verbatim, and the em dash gate
over every shell script of this folder and of both planes' deploy folders. It
runs unprivileged; run it after any bootstrap change, alongside the
compatibility contract in `planes/inference/install-compatibility.md`.

`planes/inference/deploy/vmagent/` installs the pinned metrics-forwarding
binary the inference node's build bundles.
