#!/usr/bin/env bash
# Decide which component test suites a change needs: read the changed paths (one
# per line) on stdin and print one "<area>=true|false" line per suite, the form a
# GitHub Actions step writes to $GITHUB_OUTPUT. The component-tests workflow runs a
# pull request's suites from these lines (issue #465): a change to one plane waits
# for that plane's suites, not for every suite of the repository.
#
# Usage: git diff --name-only <base>...<head> | dev/ci-changed-areas.sh
#        dev/ci-changed-areas.sh --all     every suite (a push to main, a manual run)
#
# The map errs towards running a suite. A path it does not know runs every suite,
# and so does a change to anything every suite shares (contracts/, dev/, the
# workflow itself, VERSION.toml). The control plane backend's suite also checks
# files of the other planes (the frontend's live statistics, the inference node's
# telemetry and error codes, the deploy files, the docs, the release scripts), so
# it runs for almost every change; it is skipped only for a change confined to the
# Go programs it never reads. A path is added here when a suite starts reading it,
# never removed to make a pull request faster.
set -euo pipefail

areas=(backend api_gateway update_sidecar frontend inference_node transport cli admission dirprep integration)
declare -A run=()
for area in "${areas[@]}"; do run[$area]=false; done
all() { for area in "${areas[@]}"; do run[$area]=true; done; }
mark() { for area in "$@"; do run[$area]=true; done; }

if [[ "${1:-}" == --all ]]; then
  all
else
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    case "$path" in
      # Shared by every suite.
      contracts/* | dev/* | VERSION.toml | .github/workflows/component-tests.yml | .github/actions/*) all ;;
      # Read by no suite of this workflow: the other workflows, the repository's
      # own prose, and the machine e2e test (machine-e2e.yml runs it).
      .github/workflows/* | release/e2e/* | [A-Z]*.md | LICENSE* | .gitignore | .claude/*) ;;
      docs/*) mark backend ;;
      planes/control/backend/*) mark backend integration ;;
      planes/control/api-gateway/*) mark api_gateway backend ;;
      planes/control/update-sidecar/*) mark update_sidecar backend ;;
      planes/control/frontend/*) mark frontend backend ;;
      planes/control/ctl/*) mark cli backend ;;
      planes/control/inference-node-transport-endpoint/*) mark transport ;;
      planes/control/*) mark backend ;;
      planes/inference/lifecycle-manager/*) mark inference_node backend ;;
      planes/inference/container-admission-control/*) mark admission cli dirprep inference_node ;;
      planes/inference/directory-preparation/*) mark dirprep inference_node ;;
      planes/inference/*) mark inference_node backend ;;
      tests/integration/*) mark integration ;;
      # A person runs these, on a live platform.
      tests/agent-tasks/*) ;;
      release/*) mark backend ;;
      *) all ;;
    esac
  done
fi

for area in "${areas[@]}"; do printf '%s=%s\n' "$area" "${run[$area]}"; done
