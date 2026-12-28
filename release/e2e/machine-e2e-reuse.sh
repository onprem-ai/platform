#!/usr/bin/env bash
# When a machine e2e run of one commit also tests another.
#
# The machine e2e tests of the tree (run-machine-e2e.sh fresh-install,
# behind-an-outbound-proxy and on-rocky-linux-with-podman) never install the
# tree's own version: they copy the tree, write their test releases' versions
# (9.9.0-rc.1 to rc.4) into exactly the lines a release bump writes, and build
# those. Two commits whose trees differ only in those version lines, in docs/, in
# the operator notes files (release/notes/), or in the repository's top-level
# Markdown files therefore give the test byte for byte the same releases. The
# commit a release's pull request makes on main (a merge commit or a squash) is
# such a commit: it changes the version lines and at most the release's notes
# file. A passed run on the commit before it on main has tested the candidate,
# and the publish workflow reuses that run instead of spending 20 minutes on
# the same test again.
#
# Usage:
#   machine-e2e-reuse.sh same-test <commit> <commit>
#       exit 0 when a run of one commit tests the other, 1 when it does not; it
#       prints the first difference that matters.
#   machine-e2e-reuse.sh find <commit> <minutes>
#       for the publish workflow: find the machine-e2e run of main that tested
#       <commit>, among <commit> and the commits before it on main that the
#       test cannot tell apart from it; wait up to <minutes> for one still
#       running. It prints "reused=true" or "reused=false" (for $GITHUB_OUTPUT)
#       on its last line, and exits 1 when that run's test failed: the
#       candidate's tree did not pass the test.
#       Needs gh with GH_TOKEN and GH_REPO, and the commits fetched.
set -euo pipefail

# The lines a release bump writes (release/release.sh) and the test writes
# again (run-machine-e2e.sh, build_release): file, then the pattern every
# changed line of that file must match.
version_lines=(
  "VERSION.toml|^version = \"[0-9]+\\.[0-9]+\\.[0-9]+\"$"
  "planes/control/backend/pyproject.toml|^version = \"[0-9]+\\.[0-9]+\\.[0-9]+\"$"
  "planes/control/backend/uv.lock|^version = \"[0-9]+\\.[0-9]+\\.[0-9]+\"$"
  "planes/control/ctl/internal/version/version.go|^const StableReleaseVersion = \"[0-9]+\\.[0-9]+\\.[0-9]+\"$"
  "planes/inference/lifecycle-manager/internal/version/version.go|^[[:space:]]*StableReleaseVersion = \"[0-9]+\\.[0-9]+\\.[0-9]+\"$"
)

# same_test <a> <b>: the test builds the same releases from both trees.
same_test() {
  local a="$1" b="$2" path entry pattern line known
  while IFS= read -r path; do
    case "$path" in
      docs/*) continue ;;
      # A release's operator notes: text for the candidate tag's message,
      # which the test neither builds nor reads.
      release/notes/*.md) continue ;;
      */*) ;;
      *.md) continue ;;
    esac
    known=""
    for entry in "${version_lines[@]}"; do
      if [[ "$path" == "${entry%%|*}" ]]; then known="${entry#*|}"; fi
    done
    if [[ -z "$known" ]]; then
      echo "$path differs between ${a:0:12} and ${b:0:12}, and the test builds it"
      return 1
    fi
    pattern="$known"
    while IFS= read -r line; do
      if ! grep -qE "$pattern" <<<"$line"; then
        echo "$path differs between ${a:0:12} and ${b:0:12} in a line that is not its version: $line"
        return 1
      fi
    done < <(git diff -U0 "$a" "$b" -- "$path" | grep -E '^[-+]' | grep -vE '^(\+\+\+|---) ' | cut -c2-)
  done < <(git diff --name-only "$a" "$b")
  return 0
}

# The machine-e2e push runs of main for one commit, newest first, as
# "<run id> <status> <conclusion>".
runs_of() {
  gh api "repos/$GH_REPO/actions/workflows/machine-e2e.yml/runs?head_sha=$1&event=push&branch=main&per_page=20" \
    --jq '.workflow_runs | sort_by(.created_at) | reverse | .[] | "\(.id) \(.status) \(.conclusion // "none")"'
}

# The conclusion of one run's tests of the tree, as one word: "success" when
# all passed, "failure" when one failed, otherwise the conclusion that says why
# the tree was not tested ("skipped" for a commit the run's plan found to change
# nothing the tests build, "none" for a run without one of the jobs).
tree_tests_of() {
  gh api "repos/$GH_REPO/actions/runs/$1/jobs?per_page=50" \
    --jq '[.jobs as $jobs | ("fresh-install", "behind-an-outbound-proxy", "on-rocky-linux-with-podman") as $name
           | [$jobs[] | select(.name == $name)][0].conclusion // "none"]
          | if all(.[]; . == "success") then "success"
            elif any(.[]; . == "failure" or . == "timed_out") then "failure"
            else map(select(. != "success"))[0] end'
}

find_run() {
  local target="$1" minutes="$2" commit run status conclusion job deadline candidates=()
  if ! git cat-file -e "$target^{commit}" 2>/dev/null; then
    echo "::error::$target is not a commit of this checkout; fetch it (and the commits before it) first."
    exit 2
  fi
  # The target, then the commits before it on main's first-parent line for as
  # long as the test cannot tell them from the target: at most ten back.
  commit="$target"
  for _ in $(seq 0 10); do
    if ! git cat-file -e "$commit^{commit}" 2>/dev/null; then break; fi
    if ! reason="$(same_test "$commit" "$target")"; then
      echo "Stopped looking at ${commit:0:12}: $reason"
      break
    fi
    candidates+=("$commit")
    commit="$(git rev-parse "$commit^1" 2>/dev/null)" || break
  done
  deadline=$((SECONDS + minutes * 60))
  for commit in "${candidates[@]}"; do
    while read -r run status conclusion; do
      [[ -n "$run" ]] || continue
      while [[ "$status" != completed ]]; do
        if ((SECONDS >= deadline)); then
          echo "::error::The machine e2e run $run of ${commit:0:12}, which tests this candidate, was still $status after $minutes minutes: https://github.com/$GH_REPO/actions/runs/$run. Re-run this job when it has finished."
          exit 1
        fi
        echo "The machine e2e run $run of ${commit:0:12} tests this candidate and is $status; waiting for it: https://github.com/$GH_REPO/actions/runs/$run"
        sleep 30
        read -r status conclusion < <(gh api "repos/$GH_REPO/actions/runs/$run" --jq '"\(.status) \(.conclusion // "none")"')
      done
      job="$(tree_tests_of "$run")"
      case "$job" in
        success)
          echo "The machine e2e run $run of ${commit:0:12} passed, and it tested this candidate's tree: https://github.com/$GH_REPO/actions/runs/$run"
          echo "reused=true"
          return 0
          ;;
        failure)
          echo "::error::The machine e2e run $run of ${commit:0:12} tested this candidate's tree and failed: https://github.com/$GH_REPO/actions/runs/$run. Its log names the cause; fix it on main and cut the next candidate."
          exit 1
          ;;
        *)
          # Cancelled, or skipped by the run's plan: it tested nothing.
          echo "The machine e2e run $run of ${commit:0:12} did not test it completely ($job); looking further."
          ;;
      esac
    done < <(runs_of "$commit")
  done
  echo "No machine e2e run of main tested this candidate's tree; this run tests it itself."
  echo "reused=false"
}

case "${1:-}" in
  same-test)
    (($# == 3)) || { echo "Usage: $0 same-test <commit> <commit>" >&2; exit 2; }
    if reason="$(same_test "$2" "$3")"; then
      echo "A machine e2e run of either commit tests the other."
    else
      echo "$reason"
      exit 1
    fi
    ;;
  find)
    (($# == 3)) || { echo "Usage: $0 find <commit> <minutes>" >&2; exit 2; }
    find_run "$2" "$3"
    ;;
  *)
    echo "Usage: $0 same-test <commit> <commit> | find <commit> <minutes>" >&2
    exit 2
    ;;
esac
