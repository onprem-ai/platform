#!/usr/bin/env bash
# Run the repository's local quality gates in one command, from any shell.
#
# The gates run from a non-interactive shell as readily as from a terminal:
# the script puts the tools dev/setup.sh installs on PATH itself, for its own
# process only -- uv from ~/.local/bin, and the Node .nvmrc pins, resolved
# through fnm without fnm's shell hook (which writes a link under
# /run/user/..., a directory sandboxes deny). The caller's shell, ~/.bashrc,
# and the machine are never changed.
#
# A missing tool is a gate that DID NOT RUN, never a pass: the preflight
# names what is missing and the summary marks every gate that needed it.
#
# Usage:
#   dev/gates.sh                 every gate, in order
#   dev/gates.sh <gate>...       only the named gates
#   dev/gates.sh --list          the gate names and what each runs
#
# Each gate's full output is kept in .dev-runtime/gates/<gate>.log; the
# tail of a failing gate's log is printed under the summary.
#
# CI-only (network or secrets, not run here): pip-audit, npm audit, the
# coverage badges.

set -Euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
LOG_DIR="$REPO_ROOT/.dev-runtime/gates"
FNM="$HOME/.local/share/fnm/fnm"

BACKEND="$REPO_ROOT/planes/control/backend"
GATEWAY="$REPO_ROOT/planes/control/api-gateway"
FRONTEND="$REPO_ROOT/planes/control/frontend"

# name | directory | tools it needs | command | description
GATES=(
  "go-version|$REPO_ROOT|go git|./dev/check-go-version.sh|the Go version in every place that names it, and on this machine"
  "go-test|$REPO_ROOT|go|./dev/go-test.sh|go test -race over every Go module"
  "go-quality|$REPO_ROOT|go|./dev/go-quality.sh|golangci-lint, gofmt, em dash, govulncheck"
  "python-dependencies|$BACKEND|uv git|uv run --frozen --no-sync python -m unittest discover -s ../../../dev -p test_python_dependencies.py && uv run --frozen --no-sync python ../../../dev/check_python_dependencies.py|direct Python dependencies have a use in their project"
  "backend-pyright|$BACKEND|uv jq|bash pyright-gate.sh|pyright against its baseline"
  "backend-invented-values|$BACKEND|uv|uv run --frozen --no-sync python dev/no_invented_values.py|the no-invented-values AST check"
  "backend-typed-query-results|$BACKEND|uv|uv run --frozen --no-sync python dev/typed_query_results.py|SQL results read through typed accessors, never as bare Rows"
  "backend-banned-api|$BACKEND|uv|uv run --frozen --no-sync ruff check --select TID251,PLW1509 control_plane tests|the banned outbound HTTP client APIs (ruff TID251) and preexec_fn (ruff PLW1509)"
  "backend-pytest|$BACKEND|uv|uv run --frozen --no-sync pytest -q -p no:cacheprovider tests/control_plane|control plane backend tests"
  "gateway-ruff|$GATEWAY|uv|uv run --frozen --no-sync ruff check api_gateway tests|API gateway lint"
  "gateway-pytest|$GATEWAY|uv|uv run --frozen --no-sync pytest -q -p no:cacheprovider|API gateway tests"
  "frontend-lint|$FRONTEND|node npm|npm run lint|ESLint"
  "frontend-vtsc|$FRONTEND|node|bash vtsc-gate.sh|vue-tsc against its baseline"
  "frontend-vitest|$FRONTEND|node npm|npm run test|vitest"
  "contracts-compatibility|$REPO_ROOT|git curl jq python3|./contracts/compatibility/test-check.sh|contracts/proto against the last stable release (buf breaking) and the part that never breaks"
  "release-notes|$REPO_ROOT|git|./release/test-release-notes.sh|the release notes renderer"
  "release|$REPO_ROOT|git perl|./release/test-release.sh|the release script: a release's pull request and its candidate tags, against a scratch repository"
  "install|$REPO_ROOT|sh|./release/test-install.sh|the install bootstrap"
  "control-plane-compose|$REPO_ROOT|jq|./planes/control/deploy/test-render-compose.sh|the deployed control plane's compose renderer"
  "control-plane-edge|$REPO_ROOT|docker openssl python3|./planes/control/frontend/edge/test-edge.sh|the edge proxy's routing, TLS and image"
  "control-plane-images|$REPO_ROOT|docker openssl|./dev/build-control-plane-images.sh|every control plane release image builds, as the release builds it, and the backend image trusts the shared bundle"
  "update-sidecar|$REPO_ROOT/planes/control/update-sidecar|python3|python3 -m unittest -q test_update_sidecar|the control plane's update-sidecar"
)

field() { local IFS='|'; read -r -a parts <<<"$1"; printf '%s' "${parts[$2]}"; }

list_gates() {
  local gate
  for gate in "${GATES[@]}"; do
    printf '  %-24s %s\n' "$(field "$gate" 0)" "$(field "$gate" 4)"
  done
}

# --- The session-only environment -----------------------------------------

# Go where dev/setup.sh links it (/usr/local/bin, on every login shell's
# PATH but not always on a stripped one), and uv where it installs it.
case ":$PATH:" in *":/usr/local/bin:"*) ;; *) PATH="$PATH:/usr/local/bin" ;; esac
if [[ -d "$HOME/.local/bin" ]]; then
  PATH="$HOME/.local/bin:$PATH"
fi

# Node: the version .nvmrc pins, resolved by fnm itself. `fnm exec` prints
# the directory without the per-shell link `fnm env` creates.
NODE_PROBLEM=""
if [[ -x "$FNM" ]]; then
  node_version="$(tr -d '[:space:]' <"$REPO_ROOT/.nvmrc")"
  if node_bin="$("$FNM" exec --using="$node_version" -- sh -c 'dirname "$(command -v node)"' 2>&1)"; then
    PATH="$node_bin:$PATH"
  else
    NODE_PROBLEM="fnm could not resolve Node $node_version (.nvmrc): $node_bin"
  fi
elif ! command -v node >/dev/null 2>&1; then
  NODE_PROBLEM="fnm is not installed at ~/.local/share/fnm and no node is on PATH"
fi
export PATH

# Build caches in the workspace where the default ~/.cache is not writable
# (a sandbox); the Go scripts already do the same for GOCACHE. The probe is
# a real write, not `test -w`: a sandbox denies writes the permission bits
# allow.
cache_writable() {
  local probe
  mkdir -p "$1" 2>/dev/null || return 1
  probe="$(mktemp "$1/.gates-probe.XXXXXX" 2>/dev/null)" || return 1
  rm -f "$probe"
}
if [[ -z "${UV_CACHE_DIR:-}" ]] && ! cache_writable "$HOME/.cache/uv"; then
  export UV_CACHE_DIR="$REPO_ROOT/.dev-runtime/uv-cache"
fi
export GOCACHE="${GOCACHE:-$REPO_ROOT/.dev-runtime/toolchains/gocache}"

# --- Selection ---------------------------------------------------------------

case "${1:-}" in
  -h|--help) sed -n '2,23p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
  --list) list_gates; exit 0 ;;
esac

SELECTED=()
if [[ $# -eq 0 ]]; then
  SELECTED=("${GATES[@]}")
else
  for wanted in "$@"; do
    match=""
    for gate in "${GATES[@]}"; do
      [[ "$(field "$gate" 0)" == "$wanted" ]] && match="$gate"
    done
    if [[ -z "$match" ]]; then
      printf 'Unknown gate %q. The gates are:\n' "$wanted" >&2
      list_gates >&2
      exit 2
    fi
    SELECTED+=("$match")
  done
fi

# --- Preflight ---------------------------------------------------------------

# Why a tool is unavailable, or nothing when it is available.
tool_problem() {
  case "$1" in
    node|npm)
      if [[ -n "$NODE_PROBLEM" ]]; then printf '%s' "$NODE_PROBLEM"; return; fi
      command -v "$1" >/dev/null 2>&1 || { printf '%s is not on PATH' "$1"; return; }
      [[ -d "$FRONTEND/node_modules" ]] || printf 'the frontend dependencies are not installed (node_modules, npm ci)'
      ;;
    uv)
      command -v uv >/dev/null 2>&1 || { printf 'uv is not at ~/.local/bin/uv or on PATH'; return; }
      [[ -x "$BACKEND/.venv/bin/python" && -x "$GATEWAY/.venv/bin/python" ]] ||
        printf 'a Python project has no .venv (uv sync --frozen)'
      ;;
    *) command -v "$1" >/dev/null 2>&1 || printf '%s is not on PATH' "$1" ;;
  esac
}

declare -A BLOCKED_REASON=()
PREFLIGHT_FAILED=0
printf '==> Preflight\n'
declare -A CHECKED=()
for gate in "${SELECTED[@]}"; do
  for tool in $(field "$gate" 2); do
    [[ -n "${CHECKED[$tool]:-}" ]] && continue
    CHECKED[$tool]=1
    problem="$(tool_problem "$tool")"
    if [[ -n "$problem" ]]; then
      printf '  MISSING  %s: %s\n' "$tool" "$problem"
      PREFLIGHT_FAILED=1
    else
      printf '  ok       %s (%s)\n' "$tool" "$(command -v "$tool")"
    fi
  done
done
for gate in "${SELECTED[@]}"; do
  for tool in $(field "$gate" 2); do
    problem="$(tool_problem "$tool")"
    if [[ -n "$problem" ]]; then
      BLOCKED_REASON[$(field "$gate" 0)]="$tool: $problem"
      break
    fi
  done
done
if [[ "$PREFLIGHT_FAILED" -eq 1 ]]; then
  printf '\n  Some tools are missing; the gates that need them will not run.\n'
  printf '  Run "dev/setup.sh --check" to see what this machine lacks (the fix is "sudo dev/setup.sh", a human step).\n'
fi

# --- Run ---------------------------------------------------------------------

mkdir -p "$LOG_DIR"
declare -A RESULT=() SECONDS_TAKEN=()

# The Python gates run with `uv run --frozen --no-sync`, which never touches the
# environment. The environment is brought to the lockfile first, once per project:
# `uv sync --frozen` installs exactly the locked dependency versions (it never resolves
# or upgrades, and the lockfile only changes by a deliberate commit, SECURITY.md) and
# reinstalls the project itself when its declared version changed. Without it, the
# version bump of every release left the installed project at the previous version,
# and the gates that read it (test_build_version) failed until someone synced by hand.
# A sync that changes nothing takes a fraction of a second. A failed sync blocks the
# gates of that project with its reason.
declare -A SYNC_PROBLEM=()
for gate in "${SELECTED[@]}"; do
  name="$(field "$gate" 0)"
  [[ -n "${BLOCKED_REASON[$name]:-}" ]] && continue
  [[ " $(field "$gate" 2) " == *" uv "* ]] || continue
  project="$(field "$gate" 1)"
  [[ -n "${SYNC_PROBLEM[$project]+set}" ]] && continue
  if sync_output="$(cd "$project" && uv sync --frozen 2>&1)"; then
    SYNC_PROBLEM[$project]=""
  else
    SYNC_PROBLEM[$project]="uv sync --frozen failed in ${project#"$REPO_ROOT"/}: $(printf '%s' "$sync_output" | tail -n 3)"
    printf '
  %s
' "${SYNC_PROBLEM[$project]}"
  fi
done
for gate in "${SELECTED[@]}"; do
  name="$(field "$gate" 0)"
  [[ " $(field "$gate" 2) " == *" uv "* ]] || continue
  problem="${SYNC_PROBLEM[$(field "$gate" 1)]:-}"
  [[ -n "$problem" && -z "${BLOCKED_REASON[$name]:-}" ]] && BLOCKED_REASON[$name]="uv: $problem"
done

for gate in "${SELECTED[@]}"; do
  name="$(field "$gate" 0)"
  if [[ -n "${BLOCKED_REASON[$name]:-}" ]]; then
    RESULT[$name]="DID NOT RUN"
    SECONDS_TAKEN[$name]="-"
    continue
  fi
  printf '\n==> %s: %s\n' "$name" "$(field "$gate" 4)"
  started=$SECONDS
  (cd "$(field "$gate" 1)" && bash -c "$(field "$gate" 3)") >"$LOG_DIR/$name.log" 2>&1
  status=$?
  SECONDS_TAKEN[$name]="$((SECONDS - started))s"
  if [[ "$status" -eq 0 ]]; then
    RESULT[$name]="pass"
  else
    RESULT[$name]="FAIL (exit $status)"
  fi
  printf '    %s in %s (log: %s)\n' "${RESULT[$name]}" "${SECONDS_TAKEN[$name]}" "${LOG_DIR#"$REPO_ROOT"/}/$name.log"
done

# --- Summary -----------------------------------------------------------------

printf '\n==> Summary\n'
overall=0
for gate in "${SELECTED[@]}"; do
  name="$(field "$gate" 0)"
  printf '  %-24s %-16s %s\n' "$name" "${RESULT[$name]}" "${SECONDS_TAKEN[$name]}"
  [[ "${RESULT[$name]}" == "pass" ]] || overall=1
done

for gate in "${SELECTED[@]}"; do
  name="$(field "$gate" 0)"
  case "${RESULT[$name]}" in
    pass) ;;
    "DID NOT RUN") printf '\n--- %s did not run: %s\n' "$name" "${BLOCKED_REASON[$name]}" ;;
    *) printf '\n--- %s failed; the last 40 lines of %s:\n' "$name" "${LOG_DIR#"$REPO_ROOT"/}/$name.log"
       tail -n 40 "$LOG_DIR/$name.log" ;;
  esac
done

if [[ "$overall" -eq 0 ]]; then
  printf '\nAll %d gates passed.\n' "${#SELECTED[@]}"
else
  printf '\nNot every gate passed; a gate that did not run is not a pass.\n'
fi
exit "$overall"
