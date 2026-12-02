#!/usr/bin/env bash
# Build and package one release target of the Go lifecycle manager.
#
# Usage: planes/inference/deploy/build.sh {linux-amd64|linux-arm64|darwin-arm64}
#
# Per docs/architecture/release-and-distribution.md: the Go build
# needs no packaging tool -- go build produces the binary, and this script's
# packaging work is pairing it with the pinned vmagent, the manifest fragment,
# and gzip. One invocation builds ONE target (CI runs one matrix leg per target
# on a native builder) and writes into planes/inference/dist/go/, which Git
# ignores.
#
# This script builds and packages only. It does not run the quality gate (the
# full test suite under the race detector plus dev/go-quality.sh run in CI
# before packaging) and it never uploads: the candidate workflow owns the
# upload to the distribution bucket. Cut candidates with release.sh.
#
# The version is not an input: the release identity is the
# StableReleaseVersion constant in internal/version/version.go, compiled into
# the binary. Nothing derives a version from git history at build time.
#
# RELEASE_CANDIDATE_VERSION names the release candidate this build is, for
# example 5.9.0-rc.2: the publish workflow sets it from the candidate's tag.
# It is compiled into onprem-ai-node and onprem-ai-ctl beside the stable
# release version (ReleaseCandidateVersion), so each program knows the exact
# build it is. It must be a candidate of the declared release. Without it the
# programs carry no candidate version: a build that is not a release candidate.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/../../.." && pwd)"
MODULE_DIR="$REPO_ROOT/planes/inference/lifecycle-manager"
VERSION_FILE="$MODULE_DIR/internal/version/version.go"
VMAGENT_DIR="$SCRIPT_DIR/vmagent"
OUTPUT_DIR="$REPO_ROOT/planes/inference/dist/go"
TOOLCHAIN_DIR="$REPO_ROOT/.dev-runtime/toolchains"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }

case "${1:-}" in
  linux-amd64) GOOS=linux GOARCH=amd64 CGO_ENABLED=1 ;;
  linux-arm64) GOOS=linux GOARCH=arm64 CGO_ENABLED=1 ;;
  darwin-arm64) GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ;;
  *)
    fail "usage: $0 {linux-amd64|linux-arm64|darwin-arm64} (got: ${1:-no target argument}); windows-amd64 is deferred per native-packaging.md"
    ;;
esac
TARGET="$1"

# Linux targets use cgo for the NVML binding, so they need a C compiler at
# build time (NVML symbols stay unresolved at link time, so no NVIDIA
# userspace is needed). linux-arm64 additionally needs a native arm64 host;
# the documented fallback is a cross C toolchain selected through CC.
if [[ "$CGO_ENABLED" == 1 ]]; then
  command -v cc >/dev/null 2>&1 || command -v gcc >/dev/null 2>&1 ||
    fail "the $TARGET build uses cgo for the NVML binding and found no C compiler (cc or gcc); install one and retry."
  if [[ "$GOARCH" == arm64 && "$(uname -m)" != aarch64 && -z "${CC:-}" ]]; then
    fail "linux-arm64 needs cgo for the NVML binding: build it on a native arm64 runner (the lean path, which also runs the arm64 tests natively), or set CC=aarch64-linux-gnu-gcc for the documented cross-cgo fallback."
  fi
fi

# The pinned toolchain and the workspace-local caches, exactly as
# dev/go-quality.sh and dev/run-dev.sh pin them: CI runners and this script
# must build with the same toolchain the module pins.
if ! command -v go >/dev/null 2>&1; then
  export PATH="$TOOLCHAIN_DIR/go/bin:$PATH"
fi
command -v go >/dev/null 2>&1 ||
  fail "No Go toolchain found. Install it into PATH, or extract it to $TOOLCHAIN_DIR/go (the pinned toolchain; see planes/inference/lifecycle-manager/go.mod)."
export GOCACHE="${GOCACHE:-$TOOLCHAIN_DIR/gocache}"
export GOPATH="${GOPATH:-$TOOLCHAIN_DIR/gopath}"
export TMPDIR="$TOOLCHAIN_DIR/tmp"
mkdir -p "$GOCACHE" "$GOPATH" "$TMPDIR" "$OUTPUT_DIR"
if [[ -n "${CC:-}" ]]; then export CC; fi

# The pinned vmagent the node supervises: fetched and digest-verified by its
# installer beside this script (vmagent/install.sh). CI's fresh runner always takes the fetch
# path; a local re-run reuses the already-verified binary instead of
# re-downloading it.
if [[ ! -x "$VMAGENT_DIR/bin/$TARGET/vmagent" ]]; then
  log "Fetching the pinned vmagent for $TARGET (digest-verified by the installer)"
  "$VMAGENT_DIR/install.sh" "$TARGET"
fi

VERSION="$(sed -n 's/^[[:space:]]*StableReleaseVersion = "\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)"$/\1/p' "$VERSION_FILE" | head -n 1)"
[[ -n "$VERSION" ]] ||
  fail "could not read the StableReleaseVersion constant from internal/version/version.go: the release identity must be exactly one quoted X.Y.Z line (internal/version/version_test.go asserts the same format)."
# The StableReleaseVersion constant is the artifact's compiled-in copy of the declared
# release in VERSION.toml; a packaged artifact must not carry a number that
# disagrees with the repository's one declaration.
DECLARED_VERSION="$(awk -F'"' '/^version = /{ print $2; exit }' "$REPO_ROOT/VERSION.toml")"
[[ -n "$DECLARED_VERSION" ]] ||
  fail "could not read the declared release from VERSION.toml at the repository root: expected exactly one version = \"X.Y.Z\" line (dev/build-version.sh parses the same entry)."
[[ "$VERSION" == "$DECLARED_VERSION" ]] ||
  fail "the declared release (VERSION.toml: $DECLARED_VERSION) and the lifecycle manager's copy of it (internal/version/version.go: $VERSION) disagree, so one of them was edited outside a release; release/release.sh is the only writer of both. Reconcile them before packaging -- an artifact must not ship a number the repository does not declare."
VMAGENT_VERSION="$(sed -n 's/^VMAGENT_VERSION="\([^\"]*\)"$/\1/p' "$VMAGENT_DIR/install.sh" | head -n 1)"
[[ -n "$VMAGENT_VERSION" ]] ||
  fail "could not read the pinned vmagent version from planes/inference/deploy/vmagent/install.sh (expected one VMAGENT_VERSION=\"...\" line)."

RELEASE_CANDIDATE_VERSION="${RELEASE_CANDIDATE_VERSION:-}"
CANDIDATE_OF_NODE=() CANDIDATE_OF_CTL=()
if [[ -n "$RELEASE_CANDIDATE_VERSION" ]]; then
  [[ "$RELEASE_CANDIDATE_VERSION" =~ ^${VERSION//./\\.}-rc\.[1-9][0-9]*$ ]] ||
    fail "RELEASE_CANDIDATE_VERSION is '$RELEASE_CANDIDATE_VERSION', which is not a release candidate of the declared release $VERSION (want $VERSION-rc.N). A program must not carry a candidate version of another release; nothing was built."
  CANDIDATE_OF_NODE=(-X "github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version.ReleaseCandidateVersion=$RELEASE_CANDIDATE_VERSION")
  CANDIDATE_OF_CTL=(-X "github.com/onprem-ai/platform/planes/control/ctl/internal/version.ReleaseCandidateVersion=$RELEASE_CANDIDATE_VERSION")
fi

log "Building the lifecycle manager $VERSION${RELEASE_CANDIDATE_VERSION:+ (release candidate $RELEASE_CANDIDATE_VERSION)} for $TARGET (CGO_ENABLED=$CGO_ENABLED)"
STAGE="$OUTPUT_DIR/.stage-$TARGET"
rm -rf "$STAGE"
mkdir -p "$STAGE"
(cd "$MODULE_DIR" &&
  GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED="$CGO_ENABLED" \
    go build -trimpath -ldflags "-s -w ${CANDIDATE_OF_NODE[*]-}" -o "$STAGE/onprem-ai-node" ./cmd/onprem-ai-node) ||
  fail "go build failed for $TARGET; the complete compiler output is above."

# The programs that run as root build without the commit stamp
# (-buildvcs=false) and without the build id (-buildid=): an update asks root to
# reinstall a root program only when its bytes differ from the installed one
# (docs/architecture/inference-node-root-program-updates.md, "Where it sits in
# an update"). The stamp names the commit, and the build id hashes every package
# the build read, the release number's included, so either alone made every
# release differ, and every update reinstalled them and restarted the Docker
# access of every model. Without both, their bytes change only when their code
# does. Nothing reads either.
#
# The container-admission-control builds beside the node: its own module, the
# same toolchain and flags, a separate binary in the same component so an
# update moves it with the node it serves.
(cd "$REPO_ROOT/planes/inference/container-admission-control" &&
  GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED=0 \
    go build -buildvcs=false -trimpath -ldflags "-s -w -buildid=" -o "$STAGE/container-admission-control" .) ||
  fail "go build failed for the container-admission-control; the complete compiler output is above."
# directory-preparation builds beside it on Linux: its own module (standard
# library only, plus the system trees list it shares with the container
# admission control), a separate binary in the same component, so an update
# moves it with the node it prepares directories for. Linux only: it is a
# Linux root program (SELinux, systemd units), and macOS installs no program
# that runs as root, so its root set names none.
ROOT_PROGRAM_FILES=(container-admission-control)
if [[ "$GOOS" == "linux" ]]; then
  (cd "$REPO_ROOT/planes/inference/directory-preparation" &&
    GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED=0 \
      go build -buildvcs=false -trimpath -ldflags "-s -w -buildid=" -o "$STAGE/directory-preparation" ./cmd/directory-preparation) ||
    fail "go build failed for directory-preparation; the complete compiler output is above."
  ROOT_PROGRAM_FILES+=(directory-preparation)
fi
# Release 5.0 only: the same program also under its earlier file name, because
# a 4.x root updater installs only the names compiled into it. The 5.0 version
# that writes the units moves the machine to the new name and removes the
# earlier one (internal/rootprograms, WriteUnits). Release 5.1 drops this copy.
cp "$STAGE/container-admission-control" "$STAGE/docker-admission-control"

# The root updater builds from this same module beside the node: a separate
# binary, because a program that runs as root must never be a mode of the
# onprem-ai-node binary the service account owns (file-layout L1). It ships in the
# node's tarball so a release that changes it reaches a node the way every
# other root-run program does (see
# docs/architecture/inference-node-root-program-updates.md).
(cd "$MODULE_DIR" &&
  GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED="$CGO_ENABLED" \
    go build -buildvcs=false -trimpath -ldflags "-s -w -buildid=" -o "$STAGE/update-root-programs" ./cmd/update-root-programs) ||
  fail "go build failed for the root updater; the complete compiler output is above."

cp "$VMAGENT_DIR/bin/$TARGET/vmagent" "$STAGE/vmagent"

# The control plane's command line, onprem-ai-ctl, builds from its own module
# for the same target and ships as its own component: the release carries both
# planes' programs, and an inference node's updater skips this one.
(cd "$REPO_ROOT/planes/control/ctl" &&
  GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w ${CANDIDATE_OF_CTL[*]-}" -o "$STAGE/onprem-ai-ctl" ./cmd/onprem-ai-ctl) ||
  fail "go build failed for onprem-ai-ctl on $TARGET; the complete compiler output is above."

# The distribution tree ships three components per target: the inference node
# (the onprem-ai-node binary and the programs that run as root), vmagent as its
# own artifact, installed at the shared install-root path and atomically
# replaced when its digest changes -- so an update whose vmagent pin is
# unchanged moves only the node tarball -- and the control plane's command line.
ARTIFACT="$OUTPUT_DIR/onprem-ai-inference-node-$TARGET.tar.gz"
VMAGENT_ARTIFACT="$OUTPUT_DIR/vmagent-$TARGET.tar.gz"
CTL_ARTIFACT="$OUTPUT_DIR/onprem-ai-ctl-$TARGET.tar.gz"
log "Packaging $ARTIFACT, $VMAGENT_ARTIFACT and $CTL_ARTIFACT"
# The programs and units the release runs as root, read by the root updater to
# install, rename and remove root programs (installer.RootSet). It is rendered by
# this release's own code, so the set has one definition.
(cd "$MODULE_DIR" && go run ./cmd/update-root-programs -print-root-set "$GOOS" >"$STAGE/root-programs.json") ||
  fail "could not write the release's set of programs that run as root; the complete output is above."
tar -czf "$ARTIFACT" -C "$STAGE" onprem-ai-node "${ROOT_PROGRAM_FILES[@]}" docker-admission-control update-root-programs root-programs.json
tar -czf "$VMAGENT_ARTIFACT" -C "$STAGE" vmagent
tar -czf "$CTL_ARTIFACT" -C "$STAGE" onprem-ai-ctl

# The digest helper accepts either shasum (the vmagent installer's precedent,
# present on macOS and most Linux images) or sha256sum (GNU coreutils).
sha256_of() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  else
    sha256sum "$1" | cut -d' ' -f1
  fi
}
ARTIFACT_SHA256="$(sha256_of "$ARTIFACT")"
VMAGENT_SHA256="$(sha256_of "$VMAGENT_ARTIFACT")"
CTL_SHA256="$(sha256_of "$CTL_ARTIFACT")"

# The .sha256 sidecar the publisher contract requires beside every file
# (shasum -c format, the vmagent installer's precedent): the publish
# workflow uploads it next to each tarball, and operators can verify a
# standalone download with `shasum -a 256 -c <file>.sha256`.
printf '%s  %s\n' "$ARTIFACT_SHA256" "$(basename "$ARTIFACT")" >"$ARTIFACT.sha256"
printf '%s  %s\n' "$VMAGENT_SHA256" "$(basename "$VMAGENT_ARTIFACT")" >"$VMAGENT_ARTIFACT.sha256"
printf '%s  %s\n' "$CTL_SHA256" "$(basename "$CTL_ARTIFACT")" >"$CTL_ARTIFACT.sha256"

# The verbatim Go buildinfo (module list with hashes, the source revision):
# the candidate workflow embeds this file's content in the release manifest.
go version -m "$STAGE/onprem-ai-node" >"$OUTPUT_DIR/buildinfo-$TARGET.txt"

REVISION="$(git -C "$REPO_ROOT" rev-parse HEAD)" ||
  fail "could not read the source revision: release builds run from a git checkout so the manifest can name the exact commit."
if [[ -n "$(git -C "$REPO_ROOT" status --porcelain)" ]]; then
  VCS_MODIFIED=true
else
  VCS_MODIFIED=false
fi
GO_VERSION="$(go version | awk '{print $3}')"
BUILT_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# The per-target manifest fragment: the publish workflow merges every leg's
# fragment into the release's binding record at
# releases/v<version>/manifest.json, whose digests install.sh and the node's
# updater verify. The files list carries the component discriminator so the
# tree resolves components/<component>/v<version>/<file>.
printf '{\n  "target": "%s",\n  "version": "%s",\n  "revision": "%s",\n  "vcs_modified": %s,\n  "built_at": "%s",\n  "go_version": "%s",\n  "vmagent_version": "%s",\n  "files": [\n    {"component": "inference-node", "file": "%s", "sha256": "%s"},\n    {"component": "vmagent", "file": "%s", "sha256": "%s"},\n    {"component": "control-plane-cli", "file": "%s", "sha256": "%s"}\n  ]\n}\n' \
  "$TARGET" "$VERSION" "$REVISION" "$VCS_MODIFIED" "$BUILT_AT" "$GO_VERSION" "$VMAGENT_VERSION" \
  "$(basename "$ARTIFACT")" "$ARTIFACT_SHA256" \
  "$(basename "$VMAGENT_ARTIFACT")" "$VMAGENT_SHA256" \
  "$(basename "$CTL_ARTIFACT")" "$CTL_SHA256" \
  >"$OUTPUT_DIR/manifest-$TARGET.json"

rm -rf "$STAGE"

printf 'Built lifecycle manager %s for %s\n' "$VERSION" "$TARGET"
printf '  inference node: %s (%s)\n' "$ARTIFACT" "$(du -h "$ARTIFACT" | cut -f1)"
printf '    sha256:       %s\n' "$ARTIFACT_SHA256"
printf '  vmagent:        %s (%s)\n' "$VMAGENT_ARTIFACT" "$(du -h "$VMAGENT_ARTIFACT" | cut -f1)"
printf '    sha256:       %s\n' "$VMAGENT_SHA256"
printf '  onprem-ai-ctl:  %s (%s)\n' "$CTL_ARTIFACT" "$(du -h "$CTL_ARTIFACT" | cut -f1)"
printf '    sha256:       %s\n' "$CTL_SHA256"
printf '  fragment:       %s\n' "$OUTPUT_DIR/manifest-$TARGET.json"
printf '  buildinfo:      %s\n' "$OUTPUT_DIR/buildinfo-$TARGET.txt"
