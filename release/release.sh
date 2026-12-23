#!/usr/bin/env bash
# Open a release's pull request, and cut its release candidates.
#
# Usage: release/release.sh patch|minor|major [--notes-file FILE] [--plan]
#        release/release.sh cut-release-candidate [--first-only]
#                           [--start-publish-workflow] [--plan]
#        release/release.sh --help
#
# A release has one trigger: merging its pull request. A person runs the first
# form and merges the pull request it opens; the workflow
# .github/workflows/cut-release-candidate.yml runs the second form on main.
# print_usage below says what each form writes and pushes.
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
#
# The flow (docs/architecture/release-and-distribution.md):
#   1. Open. `release.sh patch|minor|major` checks that the checkout is clean
#      and at origin/main and that every control plane release image builds
#      from the tree. It derives the next version from the latest stable
#      vX.Y.Z tag (the declared release in VERSION.toml when no stable tag
#      exists yet). On the branch chore/release-vX.Y.Z it makes the version
#      commit: the declared release, every compiled-in copy of it, and the
#      operator notes file release/notes/X.Y.Z.md when --notes-file gives one.
#      It pushes that branch and opens the pull request "chore: release
#      vX.Y.Z". It pushes nothing to main and creates no tag.
#   2. Merge. A person merges the pull request, with a merge commit or a
#      squash. This is the release decision.
#   3. Cut. The push to main changes VERSION.toml and starts the workflow
#      cut-release-candidate, which runs `release.sh cut-release-candidate
#      --first-only --start-publish-workflow` on the pushed commit: it derives
#      the candidate number from the existing vX.Y.Z-rc.* tags (git tags are
#      the single source of truth), creates the annotated tag vX.Y.Z-rc.1
#      with the operator section, pushes it, and starts the publish workflow
#      (.github/workflows/publish.yml) at the tag. The publish workflow
#      gates, builds, and publishes the candidate to the license server's
#      download service.
#   4. Cut again. A candidate whose publish failed, or that needs a fix from
#      main, gets a successor: run the workflow cut-release-candidate by hand
#      on main (gh workflow run cut-release-candidate.yml --ref main). It
#      runs `release.sh cut-release-candidate --start-publish-workflow` and cuts
#      rc.N+1 of the same version on main's newest commit. Nothing needs
#      cleanup first.
#
# Stable vX.Y.Z tags are created only by the publish workflow's promote mode,
# never by hand and never here.
#
# The release notes are generated, never hand-maintained
# (docs/architecture/release-and-distribution.md): the operator section is the
# one part a person writes, once per release, as release/notes/X.Y.Z.md.
#
# VERSION.toml at the repository root is the declared release -- the one
# declaration, owned by the repository. The StableReleaseVersion constants and
# the control plane's package version are copies of that number for artifact
# identity, not second declarations. This script is the only writer of all of
# them and moves them together in the version commit.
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
# The operator notes of one release: release/notes/X.Y.Z.md. The version
# commit carries the file through the pull request, and the cut writes it into
# the candidate tag's annotated message.
NOTES_DIR_RELATIVE="release/notes"
CUT_WORKFLOW="cut-release-candidate.yml"
PUBLISH_WORKFLOW="publish.yml"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }

RELEASE_NOTES="$SCRIPT_DIR/release-notes.sh"

print_usage() {
  cat <<'USAGE'
Usage: release/release.sh patch|minor|major [--notes-file FILE] [--plan]
       release/release.sh cut-release-candidate [--first-only]
                          [--start-publish-workflow] [--plan]

release/release.sh patch|minor|major
    Open the pull request of the next release. Makes the version commit on
    the new branch chore/release-vX.Y.Z, pushes that branch, and opens the
    pull request "chore: release vX.Y.Z". Pushes nothing to main, creates no
    tag, publishes nothing. Merging the pull request is the release decision:
    the merge cuts and publishes the candidate vX.Y.Z-rc.1.
      patch   3.1.0 -> 3.1.1 (bug fixes only)
      minor   3.1.0 -> 3.2.0 (new features)
      major   3.1.0 -> 4.0.0 (breaking changes)
  --notes-file FILE
    The operator section of the release notes: what breaks and what to do
    after updating, in operator words. The version commit adds it as
    release/notes/X.Y.Z.md.
  --plan
    Print what would happen. Change and push nothing.

release/release.sh cut-release-candidate
    Cut the next release candidate of the release that VERSION.toml declares,
    on the checked-out commit: creates the annotated tag vX.Y.Z-rc.N (N from
    the existing tags; its message carries release/notes/X.Y.Z.md) and pushes
    the tag. A pushed candidate tag is published: the publish workflow tests,
    builds and publishes it for exactly that candidate version (no customer
    is offered it before it is promoted). Refuses a commit that is not on
    origin/main. The workflow of the same name runs this; a person starts
    that workflow (gh workflow run cut-release-candidate.yml --ref main)
    instead of running this by hand.
  --first-only
    Cut only the first candidate (rc.1). When the declared release has a
    candidate, or is promoted, cut nothing and exit 0.
  --start-publish-workflow
    After the tag push, start the publish workflow at the tag. Only for a
    tag pushed with a workflow's own token, whose push starts no workflow.
    A tag pushed with a person's token starts the publish workflow by the
    push, with or without this option.
  --plan
    Print what would happen. Change and push nothing.
USAGE
}

COMMAND=""
BUMP_TYPE=""
case "${1:-}" in
  patch | minor | major)
    COMMAND="open-pull-request"
    BUMP_TYPE="$1"
    shift
    ;;
  cut-release-candidate)
    COMMAND="cut-release-candidate"
    shift
    ;;
  -h | --help)
    print_usage
    exit 0
    ;;
  *)
    print_usage >&2
    fail "the first argument must be patch, minor, major or cut-release-candidate (got: ${1:-no argument})."
    ;;
esac
PLAN_ONLY=false
NOTES_FILE=""
FIRST_ONLY=false
START_PUBLISH_WORKFLOW=false
while (($#)); do
  case "$COMMAND:$1" in
    *:--plan) PLAN_ONLY=true ;;
    open-pull-request:--notes-file)
      (($# >= 2)) || fail "--notes-file needs a file: the operator section of the release notes. See $0 --help."
      NOTES_FILE="$2"
      shift
      ;;
    cut-release-candidate:--first-only) FIRST_ONLY=true ;;
    cut-release-candidate:--start-publish-workflow) START_PUBLISH_WORKFLOW=true ;;
    cut-release-candidate:--notes-file)
      fail "cut-release-candidate takes no --notes-file: a candidate's operator section is the file $NOTES_DIR_RELATIVE/X.Y.Z.md on main. Change that file with a pull request, then cut the next candidate."
      ;;
    *) fail "unknown argument '$1' for $0 ${BUMP_TYPE:-$COMMAND}. See $0 --help." ;;
  esac
  shift
done
if [[ -n "$NOTES_FILE" ]]; then
  "$RELEASE_NOTES" check-operator-notes "$NOTES_FILE"
fi

git -C "$REPO_ROOT" rev-parse --git-dir >/dev/null 2>&1 ||
  fail "$REPO_ROOT is not a git repository; a release is opened and cut from a checkout."

read_version_constant() {
  sed -n 's/^[[:space:]]*StableReleaseVersion = "\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)"$/\1/p' "$VERSION_FILE" | head -n 1
}
read_declared_release() {
  awk -F'"' '/^version = /{ print $2; exit }' "$RELEASE_FILE"
}

# The declared release and every copy of it are one number. Sets
# DECLARED_VERSION; refuses a tree where they disagree.
read_and_check_declared_release() {
  local constant ctl_constant
  constant="$(read_version_constant)"
  [[ -n "$constant" ]] ||
    fail "could not read the StableReleaseVersion constant from internal/version/version.go: the release identity must be exactly one quoted X.Y.Z line (internal/version/version_test.go asserts the same format)."
  DECLARED_VERSION="$(read_declared_release)"
  [[ "$DECLARED_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
    fail "could not read the declared release from VERSION.toml at the repository root: expected exactly one version = \"X.Y.Z\" line (dev/build-version.sh parses the same entry)."
  [[ "$constant" == "$DECLARED_VERSION" ]] ||
    fail "the declared release (VERSION.toml: $DECLARED_VERSION) and the lifecycle manager's copy of it (internal/version/version.go: $constant) disagree, so one of them was edited outside a release. This script is the only writer of both and moves them together. Open a pull request that sets the copy to the declaration in VERSION.toml, merge it, and re-run."
  ctl_constant="$(sed -n 's/^const StableReleaseVersion = "\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)"$/\1/p' "$CTL_VERSION_FILE" | head -n 1)"
  [[ "$ctl_constant" == "$DECLARED_VERSION" ]] ||
    fail "the declared release (VERSION.toml: $DECLARED_VERSION) and onprem-ai-ctl's copy of it (planes/control/ctl/internal/version/version.go: ${ctl_constant:-not found}) disagree, so one of them was edited outside a release. Open a pull request that sets the copy to the declaration in VERSION.toml, merge it, and re-run."
  grep -q "^version = \"$DECLARED_VERSION\"\$" "$CONTROL_PLANE_PROJECT_FILE" ||
    fail "the declared release (VERSION.toml: $DECLARED_VERSION) and the control plane's package version (planes/control/backend/pyproject.toml) disagree, so one of them was edited outside a release. Open a pull request that sets the package version to the declaration in VERSION.toml (and run 'uv lock' in planes/control/backend), merge it, and re-run."
  grep -A1 '^name = "onprem-ai-control-plane"$' "$CONTROL_PLANE_LOCK_FILE" | grep -q "^version = \"$DECLARED_VERSION\"\$" ||
    fail "the declared release (VERSION.toml: $DECLARED_VERSION) and the control plane's own entry in planes/control/backend/uv.lock disagree. Open a pull request that runs 'uv lock' in planes/control/backend, merge it, and re-run."
}

latest_stable_tag() {
  # grep exits 1 on no match, which pipefail would turn into a silent death
  # before any check or plan line prints; no stable tag is a normal state.
  git -C "$REPO_ROOT" tag -l 'v[0-9]*.[0-9]*.[0-9]*' |
    { grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; } |
    sort -V | tail -n 1
}

# highest_rc_number X.Y.Z: the highest N of the vX.Y.Z-rc.N tags, 0 for none.
highest_rc_number() {
  local version="$1" highest
  highest="$(git -C "$REPO_ROOT" tag -l "v$version-rc.*" |
    sed -n "s/^v${version//./\\.}-rc\.\([0-9][0-9]*\)$/\1/p" |
    sort -n | tail -n 1)"
  echo "${highest:-0}"
}

# version_is_newer A B: A is a higher X.Y.Z than B.
version_is_newer() {
  [[ "$1" != "$2" && "$(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -n 1)" == "$1" ]]
}

fetch_main_and_tags() {
  git -C "$REPO_ROOT" fetch --tags origin main ||
    fail "could not fetch origin/main and the release tags (git's complete error is above); fix the network or the credentials and re-run -- nothing was changed yet."
}

# The operator section a candidate tag of VERSION carries: the release's notes
# file when the tree holds one; otherwise the previous candidate's section of
# the same version, so a later candidate never drops what an earlier one said;
# otherwise none. Sets OPERATOR_SECTION and OPERATOR_SECTION_SOURCE.
read_operator_section() {
  local version="$1" notes_path="$NOTES_DIR_RELATIVE/$1.md"
  if [[ -f "$REPO_ROOT/$notes_path" ]]; then
    "$RELEASE_NOTES" check-operator-notes "$REPO_ROOT/$notes_path" ||
      fail "the operator notes of the release $version ($notes_path) are refused (the reason is above), so no candidate tag can carry them. Correct the file with a pull request, then cut again: gh workflow run $CUT_WORKFLOW --ref main"
    OPERATOR_SECTION="$(cat "$REPO_ROOT/$notes_path")"
    OPERATOR_SECTION_SOURCE="from $notes_path"
    return
  fi
  OPERATOR_SECTION="$(cd "$REPO_ROOT" && "$RELEASE_NOTES" candidate-body "$version")"
  if [[ -n "${OPERATOR_SECTION//[[:space:]]/}" ]]; then
    OPERATOR_SECTION_SOURCE="inherited from the previous v$version candidate"
  else
    OPERATOR_SECTION=""
    OPERATOR_SECTION_SOURCE="none (the tree has no $notes_path, and no earlier v$version candidate carries a section)"
  fi
}

print_operator_section() {
  printf '  operator notes:   %s\n' "$OPERATOR_SECTION_SOURCE"
  if [[ -n "$OPERATOR_SECTION" ]]; then
    printf '%s\n' "$OPERATOR_SECTION" | sed 's/^/                    | /'
  fi
}

# ---------------------------------------------------------------------------
# cut-release-candidate: the annotated tag vX.Y.Z-rc.N on the checked-out commit.
# ---------------------------------------------------------------------------
cut_candidate() {
  local cut_again="gh workflow run $CUT_WORKFLOW --ref main"
  if [[ "$PLAN_ONLY" != true ]]; then
    fetch_main_and_tags
    git -C "$REPO_ROOT" merge-base --is-ancestor HEAD origin/main ||
      fail "the checked-out commit $(git -C "$REPO_ROOT" rev-parse --short=12 HEAD) is not a commit of origin/main, and a release candidate is cut only from main. Start the cut on main: $cut_again"
  fi
  read_and_check_declared_release
  local version="$DECLARED_VERSION" stable_tag stable_version highest rc_number rc_tag head
  head="$(git -C "$REPO_ROOT" rev-parse HEAD)"
  stable_tag="$(latest_stable_tag)"
  stable_version="${stable_tag#v}"

  # The declared release is promoted: there is no candidate left to cut.
  if git -C "$REPO_ROOT" rev-parse -q --verify "refs/tags/v$version" >/dev/null; then
    if [[ "$FIRST_ONLY" == true ]]; then
      printf 'Cut nothing: VERSION.toml declares %s, and that release is promoted (the tag v%s exists). This commit changes VERSION.toml without declaring a new release.\n' "$version" "$version"
      return 0
    fi
    fail "VERSION.toml declares $version, and that release is promoted (the tag v$version exists), so it has no further candidate. Open the next release: release/release.sh patch|minor|major"
  fi
  # Main declares a release below the newest promoted one: no cut can be right.
  if [[ -n "$stable_tag" ]] && ! version_is_newer "$version" "$stable_version"; then
    fail "VERSION.toml declares $version, which is older than the newest promoted release $stable_tag, and no tag v$version exists: main declares a release that can never be published. VERSION.toml was edited outside a release. Open the next release with release/release.sh patch|minor|major, which sets the declared release from $stable_tag, and merge its pull request."
  fi

  highest="$(highest_rc_number "$version")"
  if [[ "$FIRST_ONLY" == true && "$highest" != 0 ]]; then
    printf 'Cut nothing: the release %s has a candidate (the newest is v%s-rc.%s), so this commit does not start a release. To cut v%s-rc.%s from the newest commit of main, run: %s\n' \
      "$version" "$version" "$highest" "$version" "$((highest + 1))" "$cut_again"
    return 0
  fi
  rc_number="$((highest + 1))"
  rc_tag="v$version-rc.$rc_number"
  read_operator_section "$version"
  local tag_subject="lifecycle manager $version release candidate $rc_number"

  if [[ "$PLAN_ONLY" == true ]]; then
    printf 'Plan (from local refs; nothing is created or pushed):\n'
    printf '  declared release: %s (newest promoted release: %s)\n' "$version" "${stable_tag:-none}"
    printf '  candidate tag:    %s (annotated, on %s, pushed to origin)\n' "$rc_tag" "${head:0:12}"
    printf '  tag subject:      %s\n' "$tag_subject"
    print_operator_section
    if [[ "$START_PUBLISH_WORKFLOW" == true ]]; then
      printf '  publish:          this command starts the publish workflow at %s\n' "$rc_tag"
    else
      printf '  publish:          the tag push starts the publish workflow (a tag pushed with a workflow'"'"'s own token starts none: pass --start-publish-workflow there)\n'
    fi
    return 0
  fi

  if [[ "$START_PUBLISH_WORKFLOW" == true ]]; then
    command -v gh >/dev/null 2>&1 ||
      fail "--start-publish-workflow needs the GitHub CLI (gh) on PATH, and it is not there. Nothing was cut."
  fi
  log "Creating the annotated candidate tag $rc_tag on ${head:0:12} (operator notes: $OPERATOR_SECTION_SOURCE)"
  if [[ -n "$OPERATOR_SECTION" ]]; then
    git -C "$REPO_ROOT" tag -a --cleanup=whitespace "$rc_tag" -m "$tag_subject" -m "$OPERATOR_SECTION" "$head" ||
      fail "git could not create the tag $rc_tag (its complete error is above). An annotated tag needs a tagger: set GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL, or git config user.name and user.email, and re-run. Nothing was pushed."
  else
    git -C "$REPO_ROOT" tag -a --cleanup=whitespace "$rc_tag" -m "$tag_subject" "$head" ||
      fail "git could not create the tag $rc_tag (its complete error is above). An annotated tag needs a tagger: set GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL, or git config user.name and user.email, and re-run. Nothing was pushed."
  fi
  log "Pushing the candidate tag $rc_tag"
  if ! git -C "$REPO_ROOT" push origin "refs/tags/$rc_tag"; then
    git -C "$REPO_ROOT" tag -d "$rc_tag" >/dev/null
    fail "pushing the candidate tag $rc_tag failed (git's complete error is above), so nothing was cut; the local tag is removed again. Fix the cause and start the cut again: $cut_again"
  fi
  if [[ "$START_PUBLISH_WORKFLOW" == true ]]; then
    log "Starting the publish workflow at $rc_tag"
    gh workflow run "$PUBLISH_WORKFLOW" --ref "$rc_tag" ||
      fail "the candidate tag $rc_tag is pushed, but the publish workflow did not start (the complete error of gh is above), so nothing publishes the candidate yet. Start it: gh workflow run $PUBLISH_WORKFLOW --ref $rc_tag"
  fi

  printf 'Cut %s for release %s on %s.\n' "$rc_tag" "$version" "${head:0:12}"
  printf 'The publish workflow runs the quality gates, builds the target matrix, and publishes the candidate to the license server'"'"'s download service.\n'
  printf 'Next: when its publish run has passed, promote the candidate: run the publish workflow with the input rc_tag set to %s.\n' "$rc_tag"
}

# ---------------------------------------------------------------------------
# patch | minor | major: the version commit on its branch, and its pull request.
# ---------------------------------------------------------------------------
bump_version() {
  local IFS=.
  read -r major minor patch <<<"$1"
  case "$BUMP_TYPE" in
    patch) echo "$major.$minor.$((patch + 1))" ;;
    minor) echo "$major.$((minor + 1)).0" ;;
    major) echo "$((major + 1)).0.0" ;;
  esac
}

write_version() {
  local next="$1" read_back
  perl -pi -e "s/^(\\s*StableReleaseVersion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$next\"/" "$VERSION_FILE"
  read_back="$(read_version_constant)"
  [[ "$read_back" == "$next" ]] ||
    fail "the version bump did not apply cleanly to internal/version/version.go: it now parses as '${read_back:-nothing}', wanted $next; check the file has exactly one quoted StableReleaseVersion = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(const StableReleaseVersion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$next\"/" "$CTL_VERSION_FILE"
  grep -q "^const StableReleaseVersion = \"$next\"\$" "$CTL_VERSION_FILE" ||
    fail "the version bump did not apply to planes/control/ctl/internal/version/version.go; check it has exactly one const StableReleaseVersion = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(version = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$next\"/" "$RELEASE_FILE"
  read_back="$(read_declared_release)"
  [[ "$read_back" == "$next" ]] ||
    fail "the version bump did not apply cleanly to VERSION.toml: it now parses as '${read_back:-nothing}', wanted $next; check the file has exactly one version = \"X.Y.Z\" line and re-run."
  perl -pi -e "s/^(version = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$next\"/ if \$. <= 5" "$CONTROL_PLANE_PROJECT_FILE"
  perl -0pi -e "s/(name = \"onprem-ai-control-plane\"\nversion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"/\$1\"$next\"/" "$CONTROL_PLANE_LOCK_FILE"
  grep -q "^version = \"$next\"\$" "$CONTROL_PLANE_PROJECT_FILE" ||
    fail "the version bump did not apply to planes/control/backend/pyproject.toml; check its [project] table has one version = \"X.Y.Z\" line and re-run."
  grep -A1 '^name = "onprem-ai-control-plane"$' "$CONTROL_PLANE_LOCK_FILE" | grep -q "^version = \"$next\"\$" ||
    fail "the version bump did not apply to planes/control/backend/uv.lock's own project entry; re-run, or run 'uv lock' in planes/control/backend."
}

open_pull_request() {
  local cut_again="gh workflow run $CUT_WORKFLOW --ref main"
  if [[ "$PLAN_ONLY" != true ]]; then
    command -v gh >/dev/null 2>&1 ||
      fail "opening the release pull request needs the GitHub CLI (gh) on PATH, and it is not there. Install it, sign in (gh auth login), and re-run. Nothing was changed."
    # Untracked files do not participate: the version commit stages exactly
    # the version files and the notes file, so only tracked modifications can
    # leak into it.
    [[ -z "$(git -C "$REPO_ROOT" status --porcelain --untracked-files=no)" ]] ||
      fail "the working tree has tracked modifications; the release pull request starts from a clean checkout of main, so commit or stash your changes first."
    fetch_main_and_tags
    [[ "$(git -C "$REPO_ROOT" rev-parse HEAD)" == "$(git -C "$REPO_ROOT" rev-parse origin/main)" ]] ||
      fail "the checkout is at $(git -C "$REPO_ROOT" rev-parse --short=12 HEAD), and origin/main is at $(git -C "$REPO_ROOT" rev-parse --short=12 origin/main): the release pull request starts from the newest commit of main. Run: git switch main && git pull --ff-only origin main -- then re-run."
  fi
  read_and_check_declared_release
  local current="$DECLARED_VERSION" base_tag base_version next
  # The latest stable tag is the bump base once one exists; until then the
  # declared release is the base, unless it already has a candidate.
  base_tag="$(latest_stable_tag)"
  if [[ -n "$base_tag" ]]; then
    base_version="${base_tag#v}"
    next="$(bump_version "$base_version")"
  elif [[ "$(highest_rc_number "$current")" != 0 ]]; then
    base_version=""
    next="$current"
  else
    base_version="$current"
    next="$(bump_version "$base_version")"
  fi
  local branch="chore/release-v$next" notes_path="$NOTES_DIR_RELATIVE/$next.md"
  local title="chore: release v$next" highest
  highest="$(highest_rc_number "$next")"

  # Main already declares the next version: its pull request is merged, so
  # there is no version commit to make. What is left is a cut.
  if [[ "$current" == "$next" ]]; then
    local notes_hint=""
    if [[ -n "$NOTES_FILE" ]]; then
      notes_hint=" The operator notes of an open release are the file $notes_path on main: change it with a pull request before that cut."
    fi
    if [[ "$highest" == 0 ]]; then
      fail "main already declares the release $next, and it has no candidate yet: its pull request is merged, so there is nothing to open. If the workflow cut-release-candidate is still running, wait for it. If it failed, cut v$next-rc.1 with: $cut_again$notes_hint"
    fi
    fail "main already declares the release $next (newest candidate: v$next-rc.$highest), so there is nothing to open. To cut v$next-rc.$((highest + 1)) from the newest commit of main, run: $cut_again -- to open the release after $next, promote v$next first or choose another bump type.$notes_hint"
  fi

  # Main declares a release above the one this bump type gives: that release
  # is open, and a pull request would move the declared release backwards.
  if version_is_newer "$current" "$next"; then
    fail "main declares the release $current, which is ahead of $next, the $BUMP_TYPE release after ${base_tag:-$current}: the release $current is open and not promoted. To cut its next candidate, run: $cut_again -- to open a release above $current, choose the bump type that gives one."
  fi
  # Candidates of the next version exist, and main does not declare it: the
  # merge of a new pull request would cut nothing.
  if [[ "$highest" != 0 ]]; then
    fail "candidate tags of the release $next exist (the newest is v$next-rc.$highest), but main declares $current: a release of $next was started, and its version commit is not on main. A new pull request's merge would cut nothing, because the release has a candidate. Delete each stale candidate tag (git push origin --delete v$next-rc.N, and git tag -d v$next-rc.N here), then re-run."
  fi

  local notes_source
  if [[ -n "$NOTES_FILE" ]]; then
    notes_source="$NOTES_FILE, committed as $notes_path"
  elif [[ -f "$REPO_ROOT/$notes_path" ]]; then
    notes_source="$notes_path, which main already holds"
  else
    notes_source="none (no --notes-file, and main holds no $notes_path)"
  fi

  if [[ "$PLAN_ONLY" == true ]]; then
    printf 'Plan (from local refs; nothing is changed or pushed):\n'
    printf '  bump type:        %s\n' "$BUMP_TYPE"
    printf '  base version:     %s (%s)\n' "${base_version:-$current}" "${base_tag:-the declared release in VERSION.toml; no stable v tag exists yet}"
    printf '  next version:     %s\n' "$next"
    printf '  version commit:   %s -> %s in VERSION.toml and every copy of it, on the new branch %s\n' "$current" "$next" "$branch"
    printf '  operator notes:   %s\n' "$notes_source"
    if [[ -n "$NOTES_FILE" ]]; then
      sed 's/^/                    | /' "$NOTES_FILE"
    fi
    printf '  pushed:           the branch %s only; nothing to main, no tag\n' "$branch"
    printf '  pull request:     "%s", into main\n' "$title"
    printf '  after the merge:  the workflow cut-release-candidate creates the tag v%s-rc.1 on the merged commit and starts the publish workflow\n' "$next"
    return 0
  fi

  if git -C "$REPO_ROOT" rev-parse -q --verify "refs/heads/$branch" >/dev/null; then
    fail "the branch $branch exists in this checkout: a release pull request for v$next was started before. Look at it: gh pr view $branch -- and merge it, or start over: git branch -D $branch (and git push origin --delete $branch when it is pushed), then re-run."
  fi
  if git -C "$REPO_ROOT" ls-remote --exit-code --heads origin "$branch" >/dev/null 2>&1; then
    fail "the branch $branch exists on origin: the release pull request for v$next is open or was abandoned. Look at it: gh pr view $branch -- and merge it, or start over: git push origin --delete $branch, then re-run."
  fi

  # Every control plane release image builds from this tree before the pull
  # request opens: an image that does not build (a Python package its index no
  # longer serves, a Dockerfile error) stops here, with the build's own
  # reason, instead of failing the publish after the merge.
  # RELEASE_SKIP_IMAGE_CHECK=1 skips it on a machine without Docker; the
  # publish workflow builds the images either way.
  if [[ "${RELEASE_SKIP_IMAGE_CHECK:-}" != 1 ]]; then
    # The check builds images, so it needs a Docker daemon that answers. Without
    # one, every later step would fail for that reason alone and name another.
    docker info >/dev/null 2>&1 ||
      fail "the image check builds every control plane image, and Docker does not answer on this machine (docker info failed). Start Docker and re-run, or re-run with RELEASE_SKIP_IMAGE_CHECK=1: the publish workflow builds and scans the images either way, so a broken image then fails the publish run instead of this check. Nothing was changed."
    log "Building every control plane release image from this tree (dev/build-control-plane-images.sh)"
    "$REPO_ROOT/dev/build-control-plane-images.sh" ||
      fail "a control plane release image does not build from this tree (the lines above say why); fix it on main and re-run. Nothing was changed."
  fi

  # Where the checkout returns to when the pull request is open.
  local return_to
  return_to="$(git -C "$REPO_ROOT" branch --show-current)"

  log "Making the version commit $current -> $next on the new branch $branch"
  git -C "$REPO_ROOT" switch --quiet -c "$branch"
  write_version "$next"
  git -C "$REPO_ROOT" add "$RELEASE_FILE" "$VERSION_FILE" "$CTL_VERSION_FILE" "$CONTROL_PLANE_PROJECT_FILE" "$CONTROL_PLANE_LOCK_FILE"
  local notes_sentence="This release has no operator notes."
  if [[ -n "$NOTES_FILE" ]]; then
    mkdir -p "$REPO_ROOT/$NOTES_DIR_RELATIVE"
    cat "$NOTES_FILE" >"$REPO_ROOT/$notes_path.new"
    mv "$REPO_ROOT/$notes_path.new" "$REPO_ROOT/$notes_path"
    git -C "$REPO_ROOT" add "$REPO_ROOT/$notes_path"
  fi
  if [[ -f "$REPO_ROOT/$notes_path" ]]; then
    notes_sentence="Its operator notes are $notes_path: the candidate tag's message carries them into the published release notes."
  fi
  git -C "$REPO_ROOT" commit --quiet \
    -m "$title" \
    -m "The declared release (VERSION.toml), the lifecycle manager's and onprem-ai-ctl's compiled-in copies, and the control plane's package version move to $next together. $notes_sentence" \
    -m "Merging this commit's pull request into main is the release decision: the workflow cut-release-candidate then creates the candidate tag and starts the publish workflow."

  log "Pushing the branch $branch (nothing is pushed to main, and no tag is created)"
  git -C "$REPO_ROOT" push origin "refs/heads/$branch:refs/heads/$branch" ||
    fail "pushing the branch $branch failed (git's complete error is above). The version commit exists on the local branch $branch only. Fix the cause, then: git push origin $branch && gh pr create --base main --head $branch --title \"$title\" --fill"

  log "Opening the pull request \"$title\""
  # printf, not a here-document inside a command substitution: the bash 3.2
  # that macOS ships misparses those.
  local body
  body="$(printf '%s\n\n- %s\n- Operator notes: %s\n- %s\n- %s\n\n%s\n' \
    "Merging this pull request is the release decision for v$next." \
    "The merge starts the workflow \`cut-release-candidate\`. It creates the tag \`v$next-rc.1\` on the merged commit of \`main\` and starts the publish workflow, which runs the quality gates, builds, and publishes the candidate." \
    "$notes_sentence" \
    "A merge commit and a squash merge both work." \
    "When the candidate's publish run has passed, promote it: run the publish workflow with the input \`rc_tag\`." \
    "The procedure: \`docs/architecture/release-and-distribution.md\` (Candidate, publish, promote).")"
  gh pr create --base main --head "$branch" --title "$title" --body "$body" ||
    fail "the branch $branch is pushed, but the pull request did not open (the complete error of gh is above). Open it: gh pr create --base main --head $branch --title \"$title\" --fill"

  if [[ -n "$return_to" ]]; then
    git -C "$REPO_ROOT" switch --quiet "$return_to" ||
      printf 'Note: the checkout stays on %s (git could not switch back to %s; its reason is above).\n' "$branch" "$return_to" >&2
  else
    git -C "$REPO_ROOT" switch --quiet --detach origin/main ||
      printf 'Note: the checkout stays on %s (git could not switch back to origin/main; its reason is above).\n' "$branch" >&2
  fi

  printf '\nOpened the pull request "%s" from the branch %s.\n' "$title" "$branch"
  printf 'Nothing is released yet: main is unchanged, and no tag exists.\n'
  printf 'Next: merge the pull request. The merge cuts v%s-rc.1 and starts its publish run.\n' "$next"
}

case "$COMMAND" in
  open-pull-request) open_pull_request ;;
  cut-release-candidate) cut_candidate ;;
esac
