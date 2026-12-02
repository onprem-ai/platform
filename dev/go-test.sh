#!/usr/bin/env bash
# Run the Go test gate inside a hard memory cage.
#
# Every run executes in a transient systemd user scope with MemoryMax, so a
# runaway test is OOM-killed inside that scope alone and the machine keeps
# running. This is the response to the 2026-09-25 reclaim-thrash incident
# (docs/learnings/260925-host-test-memory-exhaustion-thrash-crash.md): an
# uncapped `go test` on a no-swap serving node grew to 36.5 GB in three
# minutes and strangled the whole box, and the kernel never OOM-killed it,
# because with no swap a big page cache turns exhaustion into a livelock
# instead of a kill. Prevention for that class is a cap, not an alert.
#
# Where no cage can exist (no systemd-run user scope: a dev laptop, some
# sandboxes) the wrapper says so loudly and runs uncapped. CI keeps plain
# `go test`: the runner containers are capped by the CI infrastructure.
#
# Usage:
#   dev/go-test.sh                 go test -race ./... over every Go module
#   dev/go-test.sh <flags>         the same gate with your flags appended
#                                  (override the default with -race=false)
#   dev/go-test.sh ./pkg/...       exactly your go test command, run in the
#   [more go test args]            module(s) whose directory contains the
#                                  ./-relative package pattern(s)
#
# The cage defaults to 8 GB: ~4.7x the measured peak of the full -race gate
# (~1.7 GB on a 24-core node, so an honest run never hits it) and a quarter
# of a serving node's 60 GB, so a runaway dies long before the node does;
# raise it for a legitimately huge test with GO_TEST_MEMORY_MAX
# (e.g. GO_TEST_MEMORY_MAX=32G dev/go-test.sh).

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# An outdated or drifted Go toolchain is named first, never as its symptoms.
"$REPO_ROOT/dev/check-go-version.sh" >/dev/null
TOOLCHAIN_DIR="$REPO_ROOT/.dev-runtime/toolchains"
# Every Go module the test gate covers (the inference plane's four, the
# inference node transport both planes build on, and the control plane's
# transport endpoint), the same set
# dev/go-quality.sh scans.
MODULE_DIRS=(
  "$REPO_ROOT/planes/inference/lifecycle-manager"
  "$REPO_ROOT/planes/inference/container-admission-control"
  "$REPO_ROOT/planes/inference/directory-preparation"
  "$REPO_ROOT/planes/inference/load-generator"
  "$REPO_ROOT/contracts/transport/go"
  "$REPO_ROOT/planes/control/inference-node-transport-endpoint"
  "$REPO_ROOT/planes/control/ctl"
)

MEMORY_MAX="${GO_TEST_MEMORY_MAX:-8G}"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }

# The toolchain visibility dev/go-quality.sh sets up: make the pinned Go
# visible to this shell with the workspace-local build caches (the sandbox
# and some runners deny the default ~/.cache paths).
if ! command -v go >/dev/null 2>&1; then
  export PATH="$TOOLCHAIN_DIR/go/bin:$PATH"
fi
export GOCACHE="${GOCACHE:-$TOOLCHAIN_DIR/gocache}"
export GOPATH="${GOPATH:-$TOOLCHAIN_DIR/gopath}"

find_go() {
  if command -v go >/dev/null 2>&1; then
    command -v go
    return 0
  fi
  local provisioned="$TOOLCHAIN_DIR/go/bin/go"
  if [[ -x "$provisioned" ]]; then
    printf '%s\n' "$provisioned"
    return 0
  fi
  fail "No Go toolchain found. Run 'sudo dev/setup.sh' once to set up this machine ('dev/setup.sh --check' shows what is missing)."
}

GO_BIN="$(find_go)"

# The cage probe: a scope running `true`, decided once, up front. A fallback
# chosen mid-run could never be safe; by the time a failure showed, the
# runaway would already be running uncapped.
CAGE_REASON=""
if command -v systemd-run >/dev/null 2>&1; then
  probe_output=""
  if systemd-run --user --scope -p "MemoryMax=$MEMORY_MAX" -- true >/dev/null 2>&1; then
    CAGE_REASON=""
  else
    # The probe fails by definition here; `|| true` keeps set -e from ending
    # the script silently inside the substitution, before the warning below
    # can name the reason.
    probe_output="$(systemd-run --user --scope -p "MemoryMax=$MEMORY_MAX" -- true 2>&1 >/dev/null || true)"
    CAGE_REASON="$probe_output"
  fi
else
  CAGE_REASON="systemd-run is not installed"
fi

if [[ -n "$CAGE_REASON" ]]; then
  printf '\n==> WARNING: no memory cage on this machine.\n' >&2
  printf '    Reason: %s\n' "$CAGE_REASON" >&2
  printf '    The tests run uncapped. That is fine inside a container or on a dev\n' >&2
  printf '    laptop; it is never fine on a machine that shares memory with serving\n' >&2
  printf '    workloads: a runaway test can hang the whole machine, and on a no-swap\n' >&2
  printf '    node the kernel will not OOM-kill it first.\n' >&2
  printf '    See docs/learnings/260925-host-test-memory-exhaustion-thrash-crash.md.\n' >&2
else
  log "memory cage on: transient systemd user scope, MemoryMax=$MEMORY_MAX (raise it with GO_TEST_MEMORY_MAX)"
fi

run_go_test() {
  # $@: the go test arguments, verbatim. --scope keeps the test run a child
  # of this shell, moved into the transient scope; the scope's MemoryMax is
  # a hard ceiling, and exceeding it OOM-kills the scope alone.
  if [[ -z "$CAGE_REASON" ]]; then
    systemd-run --user --scope -p "MemoryMax=$MEMORY_MAX" -- "$GO_BIN" test "$@"
  else
    "$GO_BIN" test "$@"
  fi
}

run_module() {
  # $1: the module directory; the rest: the go test arguments for that module.
  local module_dir="$1"; shift
  log "go test $* over $(basename "$module_dir")"
  (cd "$module_dir" && run_go_test "$@")
}

# An ./-relative package pattern (./internal/reconciliation/...) names the
# directory it is routed by (internal/reconciliation); ./... is the module
# root itself.
pattern_dir() {
  local rel="${1#./}"
  rel="${rel%/...}"
  rel="${rel%/}"
  if [[ -z "$rel" || "$rel" == "..." ]]; then
    rel="."
  fi
  printf '%s' "$rel"
}

if [[ $# -eq 0 ]]; then
  # The documented gate, verbatim: -race over every package of both modules.
  for module_dir in "${MODULE_DIRS[@]}"; do
    run_module "$module_dir" -race ./...
  done
  exit 0
fi

# Split the arguments: ./-relative package patterns route the run to the
# module(s) that contain them; everything else (flags, -run expressions, bare
# package names) passes to go test verbatim.
patterns=()
flags=()
for arg in "$@"; do
  if [[ "$arg" == ./* ]]; then
    patterns+=("$arg")
  else
    flags+=("$arg")
  fi
done

if [[ ${#patterns[@]} -eq 0 ]]; then
  # Flags only: the full gate with the flags appended (a flag given later
  # overrides an earlier one, so -race=false still works).
  for module_dir in "${MODULE_DIRS[@]}"; do
    run_module "$module_dir" -race ./... ${flags[@]+"${flags[@]}"}
  done
  exit 0
fi

# Package patterns: exactly the command the caller wrote, run in every module
# that contains at least one of the patterns. A pattern no module contains
# fails before anything runs.
for pattern in "${patterns[@]}"; do
  found_in_any_module=0
  for module_dir in "${MODULE_DIRS[@]}"; do
    if [[ -d "$module_dir/$(pattern_dir "$pattern")" ]]; then
      found_in_any_module=1
    fi
  done
  if [[ "$found_in_any_module" -eq 0 ]]; then
    fail "Package pattern $pattern matches no module directory. The Go modules are planes/inference/lifecycle-manager, planes/inference/container-admission-control, planes/inference/directory-preparation, planes/inference/load-generator, contracts/transport/go, planes/control/inference-node-transport-endpoint and planes/control/ctl; write package patterns relative to a module (e.g. ./internal/reconciliation/...)."
  fi
done

for module_dir in "${MODULE_DIRS[@]}"; do
  module_patterns=()
  for pattern in "${patterns[@]}"; do
    if [[ -d "$module_dir/$(pattern_dir "$pattern")" ]]; then
      module_patterns+=("$pattern")
    fi
  done
  if [[ ${#module_patterns[@]} -gt 0 ]]; then
    run_module "$module_dir" ${flags[@]+"${flags[@]}"} "${module_patterns[@]}"
  fi
done
