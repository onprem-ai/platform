#!/usr/bin/env bash
# The gate for release.sh: opening a release's pull request and cutting its
# release candidates, run against a scratch git repository with a local bare
# remote and a stub for the GitHub CLI, never against this repository or
# GitHub. The script under test is the shipped release.sh, copied into the
# scratch repository unchanged, with the five version files it writes.
# Everything runs unprivileged and writes only under one mktemp directory.
#
#   ./test-release.sh
#
# Exit status 0 means every check passed; the summary names any failure.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

pass_count=0
fail_count=0
record_failure() {
  fail_count=$((fail_count + 1))
  printf 'not ok: %s\n' "$*" >&2
}
check_equal() {
  if [[ "$2" == "$3" ]]; then
    pass_count=$((pass_count + 1))
  else
    record_failure "$1: expected [$2], got [$3]"
  fi
}
check_contains() {
  if grep -qF -- "$2" <<<"$3"; then
    pass_count=$((pass_count + 1))
  else
    record_failure "$1: [$2] not found in [$3]"
  fi
}
check_absent() {
  if grep -qF -- "$2" <<<"$3"; then
    record_failure "$1: [$2] unexpectedly present"
  else
    pass_count=$((pass_count + 1))
  fi
}

# The stub for the GitHub CLI: it records each call's arguments on one line
# and exits with the status the test wrote.
mkdir -p "$WORK/bin"
export GH_STUB_LOG="$WORK/gh.log" GH_STUB_EXIT="$WORK/gh-exit"
cat >"$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$GH_STUB_LOG"
exit "$(cat "$GH_STUB_EXIT")"
STUB
chmod +x "$WORK/bin/gh"
export PATH="$WORK/bin:$PATH"
gh_succeeds() { echo 0 >"$GH_STUB_EXIT"; }
gh_fails() { echo 1 >"$GH_STUB_EXIT"; }
gh_calls() { if [[ -f "$GH_STUB_LOG" ]]; then cat "$GH_STUB_LOG"; fi; }
forget_gh_calls() { rm -f "$GH_STUB_LOG"; }
gh_succeeds

export GIT_AUTHOR_NAME=___probe___ GIT_AUTHOR_EMAIL=probe@example.invalid
export GIT_COMMITTER_NAME=___probe___ GIT_COMMITTER_EMAIL=probe@example.invalid
# The image check builds the control plane's images with Docker; its own gate
# is control-plane-images.
export RELEASE_SKIP_IMAGE_CHECK=1

REMOTE="$WORK/origin.git"
REPO="$WORK/repo"
git init -q --bare "$REMOTE"
git init -q -b main "$REPO"
cd "$REPO"
git remote add origin "$REMOTE"

mkdir -p release planes/inference/lifecycle-manager/internal/version \
  planes/control/ctl/internal/version planes/control/backend
cp "$SCRIPT_DIR/release.sh" "$SCRIPT_DIR/release-notes.sh" release/
printf '# The declared release.\nversion = "1.0.0"\n' >VERSION.toml
printf 'package version\n\nconst (\n\tStableReleaseVersion = "1.0.0"\n)\n' \
  >planes/inference/lifecycle-manager/internal/version/version.go
printf 'package version\n\nconst StableReleaseVersion = "1.0.0"\n' \
  >planes/control/ctl/internal/version/version.go
printf '[project]\nname = "onprem-ai-control-plane"\nversion = "1.0.0"\n\n[tool.other]\nversion = "7.7.7"\n' \
  >planes/control/backend/pyproject.toml
printf '[[package]]\nname = "other"\nversion = "7.7.7"\n\n[[package]]\nname = "onprem-ai-control-plane"\nversion = "1.0.0"\n' \
  >planes/control/backend/uv.lock
git add -A
git commit -q -m "chore: start the history"
git push -q origin main
git tag -a v1.0.0 -m "lifecycle manager 1.0.0 (promoted from v1.0.0-rc.1)"
git push -q origin v1.0.0

RELEASE=(./release/release.sh)
NOTES=(./release/release-notes.sh)
# Runs release.sh expecting success, or expecting a refusal. Both leave
# everything it printed in $out. They run in this shell, never in a command
# substitution, so a wrong exit status counts as a failed check.
out=""
release_ok() {
  local status=0
  "${RELEASE[@]}" "$@" >"$WORK/output" 2>&1 || status=$?
  out="$(cat "$WORK/output")"
  if [[ "$status" -eq 0 ]]; then
    pass_count=$((pass_count + 1))
  else
    record_failure "expected success, got exit $status: release.sh $* -- $out"
  fi
}
release_refused() {
  local status=0
  "${RELEASE[@]}" "$@" >"$WORK/output" 2>&1 || status=$?
  out="$(cat "$WORK/output")"
  if [[ "$status" -ne 0 ]]; then
    pass_count=$((pass_count + 1))
  else
    record_failure "expected a refusal, got success: release.sh $* -- $out"
  fi
}
remote_ref() { git ls-remote origin "$1" | awk '{ print $1; exit }'; }
remote_tags() { git ls-remote --tags --refs origin | awk '{ sub(/refs\/tags\//, "", $2); print $2 }' | paste -sd' ' -; }
declared_at() { git show "$1:VERSION.toml" | awk -F'"' '/^version = /{ print $2 }'; }

printf '==> Opening a release: the version commit on its branch, and its pull request\n'

main_before="$(remote_ref refs/heads/main)"
printf -- '- After updating, set the endpoints once on the Configuration page.\n' >"$WORK/notes.md"

release_ok minor --notes-file "$WORK/notes.md" --plan
check_contains 'the plan names the next version' 'next version:     1.1.0' "$out"
check_contains 'the plan names the branch' 'chore/release-v1.1.0' "$out"
check_contains 'the plan says nothing reaches main' 'nothing to main, no tag' "$out"
check_contains 'the plan quotes the operator notes' '| - After updating, set the endpoints once' "$out"
check_equal 'a plan creates no branch' '' "$(git branch --list 'chore/*')"
check_equal 'a plan pushes no branch' '' "$(remote_ref refs/heads/chore/release-v1.1.0)"
check_equal 'a plan leaves the tree as it was' '' "$(git status --porcelain)"

release_ok minor --notes-file "$WORK/notes.md"
branch_commit="$(remote_ref refs/heads/chore/release-v1.1.0)"
check_equal 'the branch is pushed with the version commit' "$(git rev-parse chore/release-v1.1.0)" "$branch_commit"
check_equal 'the version commit sits on main'"'"'s commit' "$main_before" "$(git rev-parse chore/release-v1.1.0^)"
check_equal 'the version commit has the release subject' 'chore: release v1.1.0' "$(git log -1 --format=%s chore/release-v1.1.0)"
check_equal 'nothing is pushed to main' "$main_before" "$(remote_ref refs/heads/main)"
check_equal 'the local main is untouched' "$main_before" "$(git rev-parse main)"
check_equal 'no tag is created on origin' 'v1.0.0' "$(remote_tags)"
check_equal 'no tag is created locally' 'v1.0.0' "$(git tag -l | paste -sd' ' -)"
check_equal 'the checkout returns to main' 'main' "$(git branch --show-current)"
check_equal 'the tree is clean afterwards' '' "$(git status --porcelain)"
check_equal 'VERSION.toml declares the next version' '1.1.0' "$(declared_at chore/release-v1.1.0)"
check_contains 'the lifecycle manager copy moves' 'StableReleaseVersion = "1.1.0"' \
  "$(git show chore/release-v1.1.0:planes/inference/lifecycle-manager/internal/version/version.go)"
check_contains 'the onprem-ai-ctl copy moves' 'const StableReleaseVersion = "1.1.0"' \
  "$(git show chore/release-v1.1.0:planes/control/ctl/internal/version/version.go)"
check_equal 'the package version moves, and no other version line' \
  'version = "1.1.0"|version = "7.7.7"' \
  "$(git show chore/release-v1.1.0:planes/control/backend/pyproject.toml | grep '^version' | paste -sd'|' -)"
check_equal 'the lock moves the project entry only' \
  'version = "7.7.7"|version = "1.1.0"' \
  "$(git show chore/release-v1.1.0:planes/control/backend/uv.lock | grep '^version' | paste -sd'|' -)"
check_equal 'the operator notes travel as the release notes file' \
  "$(cat "$WORK/notes.md")" "$(git show chore/release-v1.1.0:release/notes/1.1.0.md)"
check_equal 'the version commit changes the five version files and the notes file' '6' \
  "$(git diff --name-only main chore/release-v1.1.0 | wc -l | tr -d ' ')"
check_contains 'the pull request is opened into main with the release title' \
  'pr create --base main --head chore/release-v1.1.0 --title chore: release v1.1.0' "$(gh_calls)"
check_equal 'exactly one call to the GitHub CLI' '1' "$(gh_calls | grep -c '^pr create' || true)"
check_contains 'the summary says nothing is released yet' 'Nothing is released yet' "$out"
check_contains 'the summary names the merge as the next step' 'Next: merge the pull request' "$out"

release_refused minor
check_contains 'a second opening is refused with the branch' 'the branch chore/release-v1.1.0 exists' "$out"
check_contains 'a second opening names how to look at the pull request' 'gh pr view chore/release-v1.1.0' "$out"

printf 'one\ntwo \342\200\224 three\n' >"$WORK/em-dash.md"
release_refused major --notes-file "$WORK/em-dash.md"
check_contains 'operator notes with an em dash are refused before anything is made' 'line(s) 2' "$out"
check_equal 'the refused notes made no branch' '' "$(git branch --list 'chore/release-v2*')"

printf '\n# a tracked change\n' >>VERSION.toml
release_refused major
check_contains 'a tree with tracked changes is refused' 'commit or stash your changes first' "$out"
git checkout -q -- VERSION.toml

git commit -q --allow-empty -m "docs: a commit that is not on origin"
release_refused major
check_contains 'a checkout that is not at origin/main is refused with the command' \
  'git switch main && git pull --ff-only origin main' "$out"
git reset -q --hard origin/main

release_refused
check_contains 'no argument prints the usage' 'Usage: release/release.sh patch|minor|major' "$out"
release_refused cut-release-candidate --notes-file "$WORK/notes.md"
check_contains 'the cut takes no notes file and says where the notes live' 'release/notes/X.Y.Z.md on main' "$out"

printf '==> Cutting: the first candidate on the merged commit\n'

forget_gh_calls
release_ok cut-release-candidate --first-only --start-publish-workflow
check_contains 'a push that declares no new release cuts nothing, and says why' \
  'Cut nothing: VERSION.toml declares 1.0.0, and that release is promoted' "$out"
check_equal 'nothing was tagged for it' 'v1.0.0' "$(remote_tags)"
check_equal 'no publish run was started for it' '' "$(gh_calls)"

# The pull request is merged with a merge commit: the tag sits on that commit,
# not on the version commit.
git merge -q --no-ff -m "Merge pull request #1 from chore/release-v1.1.0" chore/release-v1.1.0
git push -q origin main
merge_commit="$(git rev-parse HEAD)"

release_ok cut-release-candidate --first-only --plan
check_contains 'the cut'"'"'s plan names the candidate' 'candidate tag:    v1.1.0-rc.1' "$out"
check_equal 'the cut'"'"'s plan creates no tag' 'v1.0.0' "$(git tag -l | paste -sd' ' -)"

release_ok cut-release-candidate --first-only --start-publish-workflow
check_equal 'rc.1 is pushed' 'v1.0.0 v1.1.0-rc.1' "$(remote_tags)"
check_equal 'rc.1 is an annotated tag' 'tag' "$(git cat-file -t refs/tags/v1.1.0-rc.1)"
check_equal 'rc.1 sits on the merge commit' "$merge_commit" "$(git rev-parse 'v1.1.0-rc.1^{commit}')"
check_equal 'the pushed tag is the annotated tag object' \
  "$(git rev-parse refs/tags/v1.1.0-rc.1)" "$(remote_ref refs/tags/v1.1.0-rc.1)"
check_equal 'the tag subject is the identity line' 'lifecycle manager 1.1.0 release candidate 1' \
  "$(git for-each-ref --format='%(contents:subject)' refs/tags/v1.1.0-rc.1)"
check_equal 'the tag message carries the operator notes' \
  "$(cat "$WORK/notes.md")" "$("${NOTES[@]}" tag-body v1.1.0-rc.1)"
check_equal 'the publish workflow is started at the tag' 'workflow run publish.yml --ref v1.1.0-rc.1' "$(gh_calls)"
check_contains 'the summary names the cut' 'Cut v1.1.0-rc.1 for release 1.1.0' "$out"

forget_gh_calls
release_ok cut-release-candidate --first-only --start-publish-workflow
check_contains 'a second push for the same release cuts nothing, and names the next cut' \
  'gh workflow run cut-release-candidate.yml --ref main' "$out"
check_equal 'no second candidate from a push' 'v1.0.0 v1.1.0-rc.1' "$(remote_tags)"
check_equal 'no publish run from a push that cut nothing' '' "$(gh_calls)"

printf '==> Cutting again: rc.N+1 of the same release\n'

git commit -q --allow-empty -m "fix(lifecycle-manager): correct the candidate"
git push -q origin main
release_ok cut-release-candidate --start-publish-workflow
check_equal 'rc.2 is pushed' 'v1.0.0 v1.1.0-rc.1 v1.1.0-rc.2' "$(remote_tags)"
check_equal 'rc.2 sits on the newest commit of main' "$(git rev-parse HEAD)" "$(git rev-parse 'v1.1.0-rc.2^{commit}')"
check_equal 'rc.2 has its own subject' 'lifecycle manager 1.1.0 release candidate 2' \
  "$(git for-each-ref --format='%(contents:subject)' refs/tags/v1.1.0-rc.2)"
check_equal 'rc.2 carries the operator notes' "$(cat "$WORK/notes.md")" "$("${NOTES[@]}" tag-body v1.1.0-rc.2)"
check_equal 'the publish workflow is started at rc.2' 'workflow run publish.yml --ref v1.1.0-rc.2' "$(gh_calls)"

# Without the notes file in the tree, a candidate inherits the section of the
# candidate before it.
git rm -q release/notes/1.1.0.md
git commit -q -m "chore: drop the notes file"
git push -q origin main
release_ok cut-release-candidate
check_contains 'the cut says where the section came from' 'inherited from the previous v1.1.0 candidate' "$out"
check_equal 'rc.3 inherits the operator notes' "$(cat "$WORK/notes.md")" "$("${NOTES[@]}" tag-body v1.1.0-rc.3)"

release_refused patch
check_contains 'a bump below the release main declares is refused' 'main declares the release 1.1.0, which is ahead of 1.0.1' "$out"
check_equal 'the refused bump made no branch' '' "$(git branch --list 'chore/release-v1.0*')"
release_refused minor
check_contains 'opening a release that main already declares is refused' 'main already declares the release 1.1.0' "$out"
check_contains 'and it names the cut of the next candidate' \
  'To cut v1.1.0-rc.4 from the newest commit of main, run: gh workflow run cut-release-candidate.yml --ref main' "$out"

printf '==> Cutting: a promoted release, and a squash merge\n'

# What a promotion leaves: the stable tag, and no candidate tag of the version.
git tag -a v1.1.0 -m "lifecycle manager 1.1.0 (promoted from v1.1.0-rc.3)"
git push -q origin v1.1.0
for rc in v1.1.0-rc.1 v1.1.0-rc.2 v1.1.0-rc.3; do
  git push -q origin --delete "$rc"
  git tag -d "$rc" >/dev/null
done

release_refused cut-release-candidate
check_contains 'a cut by hand of a promoted release fails' 'that release is promoted (the tag v1.1.0 exists)' "$out"
check_contains 'and it names how to open the next release' 'release/release.sh patch|minor|major' "$out"
check_equal 'a promoted release gets no candidate' 'v1.0.0 v1.1.0' "$(remote_tags)"

# The pull request does not open (the stub fails): the branch is pushed, and
# the message names the command that opens it.
forget_gh_calls
gh_fails
release_refused patch
gh_succeeds
check_contains 'a pull request that did not open names the command' \
  'gh pr create --base main --head chore/release-v1.1.1 --title "chore: release v1.1.1" --fill' "$out"
check_equal 'its branch is pushed all the same' "$(git rev-parse chore/release-v1.1.1)" "$(remote_ref refs/heads/chore/release-v1.1.1)"
git switch -q main

# The pull request is squashed: main gets one new commit, not the version commit.
git merge -q --squash chore/release-v1.1.1
git commit -q -m "chore: release v1.1.1 (#2)"
git push -q origin main
squash_commit="$(git rev-parse HEAD)"
forget_gh_calls
release_ok cut-release-candidate --first-only --start-publish-workflow
check_equal 'a squash merge cuts rc.1 on the squash commit' "$squash_commit" "$(git rev-parse 'v1.1.1-rc.1^{commit}')"
check_equal 'a release without notes has a subject-only tag' '' "$("${NOTES[@]}" tag-body v1.1.1-rc.1)"
check_contains 'the cut says the release has no operator notes' 'operator notes: none' "$out"

printf '==> Cutting: an inconsistent state fails and names the fix\n'

forget_gh_calls
gh_fails
release_refused cut-release-candidate --start-publish-workflow
gh_succeeds
check_contains 'a publish workflow that did not start names the command' \
  'Start it: gh workflow run publish.yml --ref v1.1.1-rc.2' "$out"
check_equal 'its tag is pushed all the same' 'v1.0.0 v1.1.0 v1.1.1-rc.1 v1.1.1-rc.2' "$(remote_tags)"

git commit -q --allow-empty -m "docs: a commit that is not on origin"
release_refused cut-release-candidate
check_contains 'a commit that is not on main is refused' 'is not a commit of origin/main' "$out"
git reset -q --hard origin/main

git tag -a v9.0.0 -m "lifecycle manager 9.0.0 (promoted from v9.0.0-rc.1)"
release_refused cut-release-candidate --first-only
check_contains 'a declared release below the newest promoted one fails, also for a push' \
  'older than the newest promoted release v9.0.0' "$out"
check_contains 'and it names the fix' 'Open the next release with release/release.sh patch|minor|major' "$out"
git tag -d v9.0.0 >/dev/null

perl -pi -e 's/"1\.1\.1"/"1.1.0"/' planes/control/ctl/internal/version/version.go
git commit -q -am "chore: a copy edited outside a release"
git push -q origin main
release_refused cut-release-candidate --first-only
check_contains 'a copy that disagrees with VERSION.toml fails' "onprem-ai-ctl's copy of it" "$out"
check_contains 'and it names the fix' 'Open a pull request that sets the copy to the declaration in VERSION.toml' "$out"
git revert --no-edit HEAD >/dev/null
git push -q origin main

mkdir -p release/notes
printf 'one\ntwo \342\200\224 three\n' >release/notes/1.1.1.md
git add release/notes/1.1.1.md
git commit -q -m "docs: operator notes with an em dash"
git push -q origin main
release_refused cut-release-candidate
check_contains 'a refused notes file fails the cut' 'release/notes/1.1.1.md) are refused' "$out"
check_contains 'and it names the fix' 'Correct the file with a pull request' "$out"
check_equal 'no inconsistent state cut a candidate' 'v1.0.0 v1.1.0 v1.1.1-rc.1 v1.1.1-rc.2' "$(remote_tags)"

printf '%d checks, %d failures\n' "$pass_count" "$fail_count"
[[ "$fail_count" -eq 0 ]] ||
  { printf 'Error: %d of %d checks failed; the release script change is not ready.\n' "$fail_count" "$((pass_count + fail_count))" >&2; exit 1; }
printf 'All checks passed.\n'
