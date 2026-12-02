#!/usr/bin/env bash
# Cut a lifecycle-manager release candidate.
#
# Usage: release/release.sh [patch|minor|major]
#          [--notes-file FILE] [--plan]
#
#   patch     3.1.0 -> 3.1.1 (bug fixes only)
#   minor     3.1.0 -> 3.2.0 (new features; contracts/proto/ only grows)
#   major     3.1.0 -> 4.0.0 (breaking changes, including any breaking
#             change to contracts/proto/)
#
#             The major version is the compatibility promise between the
#             control plane and the inference nodes: inference nodes of an
#             older major connect in the update_required state until they
#             are updated from the control plane, and a node of a newer
#             major does not connect until the control plane is updated.
#             A major release's --notes-file says so: update the control
#             plane first, then every inference node. The rule:
#             docs/architecture/inference-mesh-connectivity.md (Version
#             compatibility).
#   --notes-file FILE
#             the operator section of the release notes: what breaks and
#             what to do after upgrading, in operator words, written into
#             the candidate tag's annotated message. The publish workflow
#             quotes it in the candidate's notes.md, and promotion carries
#             it into the stable tag and the stable notes. Without it, a
#             retry of an in-flight version inherits the previous
#             candidate's section, and a first cut carries none.
#   --plan    print what would happen, mutate and push nothing
#
# The release notes are generated, never hand-maintained
# (docs/architecture/release-and-distribution.md): the operator
# section above is the one part a person writes, once per release.
#
# The flow (docs/architecture/release-and-distribution.md):
#   1. Pre-checks: clean working tree, on main, in sync with origin, and
#      every control plane release image builds from the tree.
#   2. Derive the next version from the latest stable vX.Y.Z tag (the
#      declared release in VERSION.toml when no stable tag exists yet), bump
#      the declared release AND the lifecycle manager's compiled-in copy of
#      it (the StableReleaseVersion constant in internal/version/version.go) in one
#      commit on main -- unless a previous attempt of the same version
#      already did (retry needs no cleanup).
#   3. Derive the rc number from existing vX.Y.Z-rc.* tags: git tags are
#      the single source of truth.
#   4. Push main, then push the annotated tag vX.Y.Z-rc.N; the tag push
#      triggers the publish workflow (.github/workflows/publish.yml), which
#      gates, builds, and publishes the candidate to the license server's
#      download service.
#
# A failed or abandoned attempt needs no cleanup: run this script again for
# the same version and it produces rc.N+1. Stable vX.Y.Z tags are created
# only by the publish workflow's promote mode, never by hand and never here.
#
# VERSION.toml at the repository root is the declared release -- the one
# declaration, owned by the repository. The StableReleaseVersion constant is the lifecycle
# manager artifact's copy of that number, compiled into the binary for
# artifact identity; a copy, not a second declaration. This script is the
# only writer of both and moves them together in the same commit.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd)"
MODULE_DIR="$REPO_ROOT/planes/inference/lifecycle-manager"
VERSION_FILE="$MODULE_DIR/internal/version/version.go"
# onprem-ai-ctl's compiled-in copy of the release, bumped with the others; its
# test refuses a copy that disagrees with VERSION.toml.
CTL_VERSION_FILE="$REPO_ROOT/planes/control/ctl/internal/version/version.go"
RELEASE_FILE="$REPO_ROOT/VERSION.toml"
# The control plane's copy of the release: its package metadata, which the
# running control plane reports as its own version (control_plane/build_version.py)
# and which its update compares against the offered release. The lock records
# the project's own version too, so both move together.
CONTROL_PLANE_PROJECT_FILE="$REPO_ROOT/planes/control/backend/pyproject.toml"
CONTROL_PLANE_LOCK_FILE="$REPO_ROOT/planes/control/backend/uv.lock"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }

RELEASE_NOTES="$SCRIPT_DIR/release-notes.sh"
USAGE="usage: $0 [patch|minor|major] [--notes-file FILE] [--plan]"

BUMP_TYPE="${1:-}"
case "$BUMP_TYPE" in
  patch | minor | major) shift ;;
  *)
    fail "$USAGE (got: ${BUMP_TYPE:-no bump-type argument})"
    ;;
esac
PLAN_ONLY=false
NOTES_FILE=""
while (($#)); do
  case "$1" in
    --plan) PLAN_ONLY=true ;;
    --notes-file)
      (($# >= 2)) || fail "--notes-file needs a file: the operator section of the release notes. $USAGE"
      NOTES_FILE="$2"
      shift
      ;;
    *) fail "unknown argument '$1'. $USAGE" ;;
  esac
  shift
done
if [[ -n "$NOTES_FILE" ]]; then
  "$RELEASE_NOTES" check-operator-notes "$NOTES_FILE"
fi

read_version_constant() {
  sed -n 's/^[[:space:]]*StableReleaseVersion = "\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)"$/\1/p' "$VERSION_FILE" | head -n 1
}

CURRENT_VERSION="$(read_version_constant)"
[[ -n "$CURRENT_VERSION" ]] ||
  fail "could not read the StableReleaseVersion constant from internal/version/version.go: the release identity must be exactly one quoted X.Y.Z line (internal/version/version_test.go asserts the same format)."

read_declared_release() {
  awk -F'"' '/^version = /{ print $2; exit }' "$RELEASE_FILE"
}
DECLARED_VERSION="$(read_declared_release)"
[[ -n "$DECLARED_VERSION" ]] ||
  fail "could not read the declared release from VERSION.toml at the repository root: expected exactly one version = \"X.Y.Z\" line (dev/build-version.sh parses the same entry)."
[[ "$CURRENT_VERSION" == "$DECLARED_VERSION" ]] ||
  fail "the declared release (VERSION.toml: $DECLARED_VERSION) and the lifecycle manager's copy of it (internal/version/version.go: $CURRENT_VERSION) disagree, so one of them was edited outside a release. This script is the only writer of both and moves them together; reconcile them -- the declaration in VERSION.toml wins unless the copy was bumped by a release attempt whose VERSION.toml edit was lost -- and re-run."

git -C "$REPO_ROOT" rev-parse --git-dir >/dev/null 2>&1 ||
  fail "$REPO_ROOT is not a git repository; release candidates are cut from a checkout."

# The latest stable tag is the bump base once one exists; until then the
# declared release is the base (it carries the release identity the
# lifecycle manager's earlier releases established).
latest_stable_tag() {
  # grep exits 1 on no match, which pipefail would turn into a silent death
  # before any check or plan line prints; an empty base is a normal state
  # (no stable v tag exists yet) and falls back to the declared release.
  git -C "$REPO_ROOT" tag -l 'v[0-9]*.[0-9]*.[0-9]*' |
    { grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; } |
    sort -V | tail -n 1
}
BASE_TAG="$(latest_stable_tag)"
if [[ -n "$BASE_TAG" ]]; then
  BASE_VERSION="${BASE_TAG#v}"
elif [[ -n "$(git -C "$REPO_ROOT" tag -l "v$DECLARED_VERSION-rc.*")" ]]; then
  # The declared release is already in flight: its candidate was cut and the
  # bump commit landed, so a retry cuts the next rc of the SAME version --
  # never a second bump on top of an unpublished one. Without this, the first
  # release's failed candidate could never be retried (the declared release
  # has moved to the in-flight number, and deriving from it again would skip
  # ahead a whole version).
  BASE_VERSION=""
else
  BASE_VERSION="$DECLARED_VERSION"
fi

bump_version() {
  local IFS=.
  read -r major minor patch <<<"$1"
  case "$BUMP_TYPE" in
    patch) echo "$major.$minor.$((patch + 1))" ;;
    minor) echo "$major.$((minor + 1)).0" ;;
    major) echo "$((major + 1)).0.0" ;;
  esac
}
if [[ -n "$BASE_VERSION" ]]; then
  NEXT_VERSION="$(bump_version "$BASE_VERSION")"
else
  NEXT_VERSION="$DECLARED_VERSION"
fi

next_rc_number() {
  local highest
  highest="$(git -C "$REPO_ROOT" tag -l "v$NEXT_VERSION-rc.*" |
    sed -n "s/^v${NEXT_VERSION//./\\.}-rc\.\([0-9][0-9]*\)$/\1/p" |
    sort -n | tail -n 1)"
  if [[ -n "$highest" ]]; then
    echo "$((highest + 1))"
  else
    echo 1
  fi
}
RC_NUMBER="$(next_rc_number)"
RC_TAG="v$NEXT_VERSION-rc.$RC_NUMBER"

# The operator section this candidate's tag carries: the notes file when one
# is given; otherwise the previous candidate's section of the same version,
# so a retry never drops what the first cut said; otherwise none.
if [[ -n "$NOTES_FILE" ]]; then
  OPERATOR_SECTION="$(cat "$NOTES_FILE")"
  OPERATOR_SECTION_SOURCE="from $NOTES_FILE"
else
  OPERATOR_SECTION="$("$RELEASE_NOTES" candidate-body "$NEXT_VERSION")"
  if [[ -n "${OPERATOR_SECTION//[[:space:]]/}" ]]; then
    OPERATOR_SECTION_SOURCE="inherited from the previous v$NEXT_VERSION candidate"
  else
    OPERATOR_SECTION=""
    OPERATOR_SECTION_SOURCE="none (no --notes-file, and no earlier v$NEXT_VERSION candidate carries one)"
  fi
fi
TAG_SUBJECT="lifecycle manager $NEXT_VERSION release candidate $RC_NUMBER"

# A previous attempt of the same version already committed its bump when the
# constant equals the next version and rc tags exist; the retry then tags the
# existing bump commit instead of committing a second no-op bump.
if [[ "$CURRENT_VERSION" == "$NEXT_VERSION" ]] && ! git -C "$REPO_ROOT" rev-parse -q --verify "refs/tags/$RC_TAG" >/dev/null; then
  EXISTING_RCS="$(git -C "$REPO_ROOT" tag -l "v$NEXT_VERSION-rc.*" | wc -l | tr -d ' ')"
  if [[ "$EXISTING_RCS" == 0 ]]; then
    fail "the declared release is already $NEXT_VERSION but no v$NEXT_VERSION-rc.* tag exists: either a previous attempt died between its bump commit and its tag (then create $RC_TAG on that bump commit by hand -- the rc tag is the one tag pushing by hand is fine for), or the constant was edited outside a release; resolve this before cutting."
  fi
fi

if [[ "$PLAN_ONLY" == true ]]; then
  printf 'Plan (from local refs; nothing is mutated or pushed):\n'
  printf '  bump type:        %s\n' "$BUMP_TYPE"
  printf '  base version:     %s (%s)\n' "${BASE_VERSION:-$DECLARED_VERSION, in flight}" "${BASE_TAG:-the declared release in VERSION.toml; no stable v tag exists yet}"
  printf '  next version:     %s\n' "$NEXT_VERSION"
  if [[ "$CURRENT_VERSION" == "$NEXT_VERSION" ]]; then
    printf '  declared release: already %s in VERSION.toml and the StableReleaseVersion constant (a previous attempt committed this bump; no new bump commit)\n' "$CURRENT_VERSION"
  else
    printf '  declared release: %s -> %s in VERSION.toml and the StableReleaseVersion constant (one bump commit on main)\n' "$CURRENT_VERSION" "$NEXT_VERSION"
  fi
  printf '  candidate tag:    %s (annotated, pushed; the tag push triggers the publish workflow)\n' "$RC_TAG"
  printf '  operator notes:   %s\n' "$OPERATOR_SECTION_SOURCE"
  if [[ -n "$OPERATOR_SECTION" ]]; then
    printf '%s\n' "$OPERATOR_SECTION" | sed 's/^/                    | /'
  fi
  printf '  after publishing: test the update process on a test inference node, then run the publish workflow'"'"'s promote mode with the exact tag %s\n' "$RC_TAG"
  exit 0
fi

# Pre-checks: clean tree, on main, in sync with origin.
[[ "$(git -C "$REPO_ROOT" branch --show-current)" == "main" ]] ||
  fail "release candidates are cut from main (current branch: $(git -C "$REPO_ROOT" branch --show-current 2>/dev/null || echo 'detached HEAD')); switch to main and re-run."
# Untracked files do not participate: the bump commit stages exactly the two
# version files below, so only tracked modifications can leak into it. A
# crashed process's core dump in the tree (root-owned, undeletable by the
# releasing user) must not block a release.
[[ -z "$(git -C "$REPO_ROOT" status --porcelain --untracked-files=no)" ]] ||
  fail "the working tree has tracked modifications; a release candidate commits the version bump, so commit or stash your changes first."
if ! git -C "$REPO_ROOT" fetch origin main; then
  fail "could not fetch origin/main (git's complete error is above); fix network or credentials and re-run -- nothing was cut yet."
fi
if [[ "$(git -C "$REPO_ROOT" rev-parse main)" != "$(git -C "$REPO_ROOT" rev-parse origin/main)" ]]; then
  if git -C "$REPO_ROOT" merge-base --is-ancestor origin/main main; then
    fail "main is ahead of origin/main -- a previous attempt committed its version bump but did not push. Run: git push origin main, then re-run this script; it cuts the next rc on the existing bump commit."
  else
    fail "main is out of sync with origin/main (behind or diverged); reconcile with origin and re-run."
  fi
fi
# Every control plane release image builds from this tree before the tag: a
# pinned Alpine or Python package its index no longer serves stops the cut here,
# with the package manager's reason, instead of failing the publish after the tag
# (v4.6.0-rc.1 and rc.2). RELEASE_SKIP_IMAGE_CHECK=1 skips it on a machine
# without Docker; the publish workflow builds the images either way.
if [[ "${RELEASE_SKIP_IMAGE_CHECK:-}" != 1 ]]; then
  # The check builds images, so it needs a Docker daemon that answers. Without
  # one, every later step would fail for that reason alone and name another.
  docker info >/dev/null 2>&1 ||
    fail "the image check before the cut builds every control plane image, and Docker does not answer on this machine (docker info failed). Start Docker and re-run, or re-run with RELEASE_SKIP_IMAGE_CHECK=1: the publish workflow builds and scans the images either way, so a broken image then fails the publish run instead of this cut. Nothing was cut."
  log "Comparing every pinned Alpine package with Alpine's index (dev/alpine-pins.sh)"
  "$REPO_ROOT/dev/alpine-pins.sh" ||
    fail "Alpine no longer serves the pinned packages above, so the images would not build. Read each advisory, run dev/alpine-pins.sh --update, record the approval, commit, and re-run. Nothing was cut."
  log "Building every control plane release image from this tree (dev/build-control-plane-images.sh)"
  "$REPO_ROOT/dev/build-control-plane-images.sh" ||
    fail "a control plane release image does not build from this tree (the lines above say why); fix it on main and re-run. Nothing was cut."
fi

if [[ "$CURRENT_VERSION" != "$NEXT_VERSION" ]]; then
  log "Bumping the declared release and its compiled-in copy $CURRENT_VERSION -> $NEXT_VERSION"
  perl -pi -e "s/^(\\s*StableReleaseVersion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$NEXT_VERSION\"/" "$VERSION_FILE"
  READ_BACK_CONSTANT="$(read_version_constant)"
  [[ "$READ_BACK_CONSTANT" == "$NEXT_VERSION" ]] ||
    fail "the version bump did not apply cleanly to internal/version/version.go: it now parses as '${READ_BACK_CONSTANT:-nothing}', wanted $NEXT_VERSION; check the file has exactly one quoted Version = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(const StableReleaseVersion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$NEXT_VERSION\"/" "$CTL_VERSION_FILE"
  grep -q "^const StableReleaseVersion = \"$NEXT_VERSION\"\$" "$CTL_VERSION_FILE" ||
    fail "the version bump did not apply to planes/control/ctl/internal/version/version.go; check it has exactly one const StableReleaseVersion = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(version = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$NEXT_VERSION\"/" "$RELEASE_FILE"
  READ_BACK_DECLARED="$(read_declared_release)"
  [[ "$READ_BACK_DECLARED" == "$NEXT_VERSION" ]] ||
    fail "the version bump did not apply cleanly to VERSION.toml: it now parses as '${READ_BACK_DECLARED:-nothing}', wanted $NEXT_VERSION; check the file has exactly one version = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(version = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$NEXT_VERSION\"/ if \$. <= 5" "$CONTROL_PLANE_PROJECT_FILE"
  perl -0pi -e "s/(name = \"onprem-ai-control-plane\"\nversion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"/\$1\"$NEXT_VERSION\"/" "$CONTROL_PLANE_LOCK_FILE"
  grep -q "^version = \"$NEXT_VERSION\"\$" "$CONTROL_PLANE_PROJECT_FILE" ||
    fail "the version bump did not apply to planes/control/backend/pyproject.toml; check its [project] table has one version = \"X.Y.Z\" line and re-run."
  grep -A1 '^name = "onprem-ai-control-plane"$' "$CONTROL_PLANE_LOCK_FILE" | grep -q "^version = \"$NEXT_VERSION\"\$" ||
    fail "the version bump did not apply to planes/control/backend/uv.lock's own project entry; re-run, or run 'uv lock' in planes/control/backend."
  git -C "$REPO_ROOT" add "$RELEASE_FILE" "$VERSION_FILE" "$CTL_VERSION_FILE" "$CONTROL_PLANE_PROJECT_FILE" "$CONTROL_PLANE_LOCK_FILE"
  git -C "$REPO_ROOT" commit \
    -m "chore: release v$NEXT_VERSION" \
    -m "The declared release (VERSION.toml), the lifecycle manager's compiled-in copy, and the control plane's package version move to $NEXT_VERSION together, for release candidate $RC_TAG."
else
  log "The declared release is already $NEXT_VERSION (a previous attempt committed this bump); tagging the next rc on it"
fi

log "Creating the annotated candidate tag $RC_TAG (operator notes: $OPERATOR_SECTION_SOURCE)"
if [[ -n "$OPERATOR_SECTION" ]]; then
  git -C "$REPO_ROOT" tag -a --cleanup=whitespace "$RC_TAG" -m "$TAG_SUBJECT" -m "$OPERATOR_SECTION"
else
  git -C "$REPO_ROOT" tag -a --cleanup=whitespace "$RC_TAG" -m "$TAG_SUBJECT"
fi

log "Pushing main, then the candidate tag (the tag push is the publish trigger)"
if ! git -C "$REPO_ROOT" push origin main; then
  fail "pushing main failed (git's complete error is above); the candidate tag $RC_TAG exists locally but is NOT pushed. Fix the push, then: git push origin main -- and re-run this script for the next rc of $NEXT_VERSION."
fi
if ! git -C "$REPO_ROOT" push origin "$RC_TAG"; then
  fail "pushing the candidate tag $RC_TAG failed (git's complete error is above); the tag exists locally. Push it by hand -- pushing an RC tag is intended and is the publish trigger, for example with a user token: git push https://\$(gh auth token)@github.com/onprem-ai/platform.git $RC_TAG -- but never push a stable vX.Y.Z tag by hand: the publish workflow's promote mode creates those."
fi

printf 'Cut %s for lifecycle manager %s\n' "$RC_TAG" "$NEXT_VERSION"
printf 'The publish workflow now runs the quality gate, builds the target matrix, and publishes the candidate to the license server'"'"'s download service.\n'
printf 'Next: test the update process on a test inference node against this candidate, then run the publish workflow'"'"'s promote mode with the exact tag %s.\n' "$RC_TAG"
