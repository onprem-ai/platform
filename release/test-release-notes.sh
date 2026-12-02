#!/usr/bin/env bash
# The gate for release-notes.sh, the release notes renderer the publish
# workflow and release.sh share: every command run against a scratch git
# repository built here, never against this repository's own history.
# Everything runs unprivileged and writes only under one mktemp directory.
#
#   ./test-release-notes.sh
#
# Exit status 0 means every check passed; the summary names any failure.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
NOTES="$SCRIPT_DIR/release-notes.sh"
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
# Runs a command expected to fail; echoes its stderr for content checks.
failure_output() {
  if "$@" 2>"$WORK/stderr" >/dev/null; then
    record_failure "expected failure, got success: $*"
  else
    pass_count=$((pass_count + 1))
  fi
  cat "$WORK/stderr"
}

REPO="$WORK/repo"
git init -q -b main "$REPO"
cd "$REPO"
export GIT_AUTHOR_NAME=___probe___ GIT_AUTHOR_EMAIL=probe@example.invalid
export GIT_COMMITTER_NAME=___probe___ GIT_COMMITTER_EMAIL=probe@example.invalid
commit() { git commit -q --allow-empty -m "$1"; }

commit "chore: start the history"
git tag -a v1.0.0 -m "lifecycle manager 1.0.0 (promoted from v1.0.0-rc.1)"
commit "feat(frontend): show the blocked pill"
commit "fix(lifecycle-manager): keep the weights a replica uses"
commit "docs: describe the release notes"
git checkout -q -b topic
commit "test(catalog): pin the profile command"
git checkout -q main
commit "ci: run the shell gate"
git merge -q --no-ff -m "Merge branch 'topic'" topic
commit "A subject older than the convention"
commit "chore: release v1.1.0"
printf '%s\n\n%s\n' "lifecycle manager 1.1.0 release candidate 1" \
  "- After upgrading, set the endpoints once on the Configuration page." >"$WORK/rc1-message"
git tag -a --cleanup=whitespace v1.1.0-rc.1 -F "$WORK/rc1-message"
git tag v1.1.0-lightweight
commit "perf(api-gateway): cache the key lookup"
git tag -a v1.1.0-rc.2 -m "lifecycle manager 1.1.0 release candidate 2"

# render: the candidate notes, the operator section, the grouping.
printf '# Kept heading\n\n- After upgrading, set the endpoints once on the Configuration page.\n' >"$WORK/operator.md"
"$NOTES" render --heading v1.1.0-rc.1 --identity "lifecycle manager 1.1.0 release candidate 1" \
  --from v1.0.0 --to v1.1.0-rc.1 --operator-notes "$WORK/operator.md" --output "$WORK/rc1.md"
rc1="$(cat "$WORK/rc1.md")"
check_equal 'the notes open with the heading' '# v1.1.0-rc.1' "$(sed -n 1p "$WORK/rc1.md")"
check_contains 'the operator section is quoted whole' '## Operator notes' "$rc1"
check_contains 'the operator section keeps its markdown headings' '# Kept heading' "$rc1"
check_contains 'the range is named with its count' '8 commits since v1.0.0.' "$rc1"
check_contains 'a scoped feat lands under Features with its scope' \
  "- frontend: show the blocked pill (\`$(git rev-parse --short=12 HEAD~7)\`)" "$rc1"
check_contains 'an unscoped docs subject lands without a scope' '- describe the release notes (`' "$rc1"
check_contains 'a commit from the merged branch is listed' '- catalog: pin the profile command (`' "$rc1"
check_contains 'the release bump is a chore' '### Chores' "$rc1"
check_contains 'a merge commit is listed, not dropped' "- Merge branch 'topic' (\`" "$rc1"
check_contains 'a non-index subject is listed under Other commits' '### Other commits' "$rc1"
check_contains 'the non-index subject keeps its words' '- A subject older than the convention (`' "$rc1"
check_absent 'the commit before the range is not listed' 'start the history' "$rc1"
check_equal 'the types appear in the fixed order' \
  'Features|Fixes|Documentation|Tests|Continuous integration|Chores|Other commits' \
  "$(grep '^### ' "$WORK/rc1.md" | sed 's/^### //' | paste -sd'|' -)"
check_equal 'every commit line carries a 12-character hash' '8' \
  "$(grep -cE '\(`[0-9a-f]{12}`\)$' "$WORK/rc1.md")"

printf '  \n\n' >"$WORK/blank.md"
"$NOTES" render --heading h --identity i --from v1.0.0 --to v1.1.0-rc.1 \
  --operator-notes "$WORK/blank.md" --output "$WORK/blank-notes.md"
check_absent 'a blank operator section renders no section' '## Operator notes' "$(cat "$WORK/blank-notes.md")"

"$NOTES" render --heading h --identity i --to v1.0.0 --output "$WORK/whole.md"
check_contains 'no range start means the whole history' '1 commit: the whole history up to this release.' \
  "$(cat "$WORK/whole.md")"

"$NOTES" render --heading h --identity i --from v1.1.0-rc.1 --to v1.1.0-rc.1 --output "$WORK/empty.md"
check_contains 'an empty range renders and says so' '0 commits since v1.1.0-rc.1.' "$(cat "$WORK/empty.md")"

# verify: the totality check.
"$NOTES" verify "$WORK/rc1.md" v1.1.0-rc.1 v1.0.0
pass_count=$((pass_count + 1))
dropped_hash="$(git rev-parse --short=12 HEAD~2)"
grep -v "$dropped_hash" "$WORK/rc1.md" >"$WORK/dropped.md"
out="$(failure_output "$NOTES" verify "$WORK/dropped.md" v1.1.0-rc.1 v1.0.0)"
check_contains 'a dropped commit is named with its subject' "$dropped_hash A subject older than the convention" "$out"
{ cat "$WORK/rc1.md"; grep "$dropped_hash" "$WORK/rc1.md"; } >"$WORK/doubled.md"
out="$(failure_output "$NOTES" verify "$WORK/doubled.md" v1.1.0-rc.1 v1.0.0)"
check_contains 'a commit listed twice is refused' 'listed more than once' "$out"
out="$(failure_output "$NOTES" verify "$WORK/rc1.md" v1.1.0-rc.1 v1.1.0-rc.1)"
check_contains 'a commit outside the range is refused' 'unexpected (in the notes, outside the range)' "$out"

printf 'previous\n' >"$WORK/kept.md"
out="$(failure_output "$NOTES" render --heading h --identity i --to v9.9.9 --output "$WORK/kept.md")"
check_contains 'an unknown range end names the fix' 'fetch-depth 0' "$out"
check_equal 'a refused render leaves the output untouched' 'previous' "$(cat "$WORK/kept.md")"
out="$(failure_output "$NOTES" render --heading h --identity i --to HEAD --output "$WORK/x.md" \
  --operator-notes "$WORK/absent.md")"
check_contains 'a missing operator notes file is named' 'absent.md does not exist' "$out"

# tag-body and candidate-body: the operator section a tag carries.
check_equal 'tag-body answers the annotated message body' \
  '- After upgrading, set the endpoints once on the Configuration page.' "$("$NOTES" tag-body v1.1.0-rc.1)"
check_equal 'tag-body of a subject-only tag is empty' '' "$("$NOTES" tag-body v1.1.0-rc.2)"
out="$(failure_output "$NOTES" tag-body v1.1.0-lightweight)"
check_contains 'a lightweight tag is refused, never read as annotated' 'lightweight tag' "$out"
out="$(failure_output "$NOTES" tag-body v7.0.0)"
check_contains 'an absent tag names the fetch' 'git fetch origin refs/tags/v7.0.0' "$out"
check_equal 'candidate-body reads the highest candidate' '' "$("$NOTES" candidate-body 1.1.0)"
git tag -d v1.1.0-rc.2 >/dev/null
check_equal 'candidate-body inherits the previous candidate section' \
  '- After upgrading, set the endpoints once on the Configuration page.' "$("$NOTES" candidate-body 1.1.0)"
check_equal 'candidate-body with no candidate is empty' '' "$("$NOTES" candidate-body 2.0.0)"

# previous-stable: where the stable notes' range starts.
git tag -a v1.10.0 -m "lifecycle manager 1.10.0" HEAD~1
check_equal 'the previous stable skips candidates' 'v1.0.0' "$("$NOTES" previous-stable v1.1.0)"
check_equal 'the previous stable sorts by version, not text' 'v1.1.0' "$(git tag -a v1.1.0 -m s HEAD~2 && "$NOTES" previous-stable v1.10.0)"
check_equal 'the first stable release has no previous stable' '' "$("$NOTES" previous-stable v1.0.0)"
check_equal 'a stable tag not yet created still finds its predecessor' 'v1.10.0' "$("$NOTES" previous-stable v2.0.0)"
out="$(failure_output "$NOTES" previous-stable v1.1.0-rc.1)"
check_contains 'previous-stable refuses a candidate tag' 'needs a stable vX.Y.Z tag' "$out"

# check-operator-notes: operator-readable text carries no em dash.
"$NOTES" check-operator-notes "$WORK/operator.md"
pass_count=$((pass_count + 1))
printf 'one\ntwo \342\200\224 three\n' >"$WORK/em-dash.md"
out="$(failure_output "$NOTES" check-operator-notes "$WORK/em-dash.md")"
check_contains 'an em dash is refused with its line' 'line(s) 2' "$out"

# The frozen update files stay as published: their gate runs here, so the
# release-notes gate covers them.
if "$SCRIPT_DIR/test-frozen-update-files.sh"; then
  pass_count=$((pass_count + 1))
else
  record_failure 'the frozen update files changed (test-frozen-update-files.sh); its output above names each file'
fi

# The image scan the publish workflow fails a release on, and the findings it
# accepts (.trivyignore.yaml): its gate runs here too, offline.
if "$SCRIPT_DIR/test-scan-image.sh"; then
  pass_count=$((pass_count + 1))
else
  record_failure 'the image scan gate (test-scan-image.sh) failed; its output above names each check'
fi

printf '%d checks, %d failures\n' "$pass_count" "$fail_count"
[[ "$fail_count" -eq 0 ]] ||
  { printf 'Error: %d of %d checks failed; the release notes change is not ready.\n' "$fail_count" "$((pass_count + fail_count))" >&2; exit 1; }
printf 'All checks passed.\n'
