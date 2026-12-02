#!/usr/bin/env bash
# Run the Go plane's quality scanners: golangci-lint (static analysis) and
# govulncheck (dependency CVEs through actual call paths).
#
# Both tools are version-pinned and provisioned into .dev-runtime/toolchains
# on first use, exactly like the contract generator provisions protoc and
# the Go plugins. CI runs the same pinned versions.
#
# Usage:
#   dev/go-quality.sh            lint + vulnerability scan
#   dev/go-quality.sh --lint     only golangci-lint
#   dev/go-quality.sh --vuln     only govulncheck

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# An outdated or drifted Go toolchain is named first, never as its symptoms.
"$REPO_ROOT/dev/check-go-version.sh" >/dev/null
TOOLCHAIN_DIR="$REPO_ROOT/.dev-runtime/toolchains"
MODULE_DIR="$REPO_ROOT/planes/inference/lifecycle-manager"
# Every Go module the scanners cover: the lifecycle manager, the container
# admission control, the directory preparation, the load generator, the inference node transport and its endpoint (the generated contract bindings build
# and scan in CI).
MODULE_DIRS=(
  "$REPO_ROOT/planes/inference/lifecycle-manager"
  "$REPO_ROOT/planes/inference/container-admission-control"
  "$REPO_ROOT/planes/inference/directory-preparation"
  "$REPO_ROOT/planes/inference/load-generator"
  "$REPO_ROOT/contracts/transport/go"
  "$REPO_ROOT/planes/control/inference-node-transport-endpoint"
  "$REPO_ROOT/planes/control/ctl"
)

GOLANGCI_LINT_VERSION="v2.14.0"
# v1.8.0 is the first release whose x/tools understands the Go 1.27 AST;
# v1.1.4 panics with "unexpected expr: *ast.KeyValueExpr" on every package.
GOVULNCHECK_VERSION="v1.8.0"

GOVULNCHECK_CMD="$TOOLCHAIN_DIR/govulncheck/$GOVULNCHECK_VERSION/govulncheck"
GOLANGCI_LINT_CMD="$TOOLCHAIN_DIR/golangci-lint/$GOLANGCI_LINT_VERSION/golangci-lint"

fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
log() { printf '\n==> %s\n' "$*"; }

# Both scanners shell out to the Go command; make the pinned toolchain
# visible to them, with the workspace-local build caches (the sandbox and
# some runners deny the default ~/.cache paths). The toolchain is the one
# dev/setup.sh installs on PATH; a copy extracted into the workspace is
# the fallback.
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

ensure_golangci_lint() {
  if [[ -x "$GOLANGCI_LINT_CMD" ]]; then
    return 0
  fi
  command -v curl >/dev/null 2>&1 || fail "curl is required to provision golangci-lint $GOLANGCI_LINT_VERSION."
  command -v tar >/dev/null 2>&1 || fail "tar is required to provision golangci-lint $GOLANGCI_LINT_VERSION."
  local directory
  directory="$(dirname "$GOLANGCI_LINT_CMD")"
  mkdir -p "$directory"
  local scratch archive
  scratch="$(mktemp -d)"
  archive="$scratch/golangci-lint.tar.gz"
  # The tarball's own SHA-256, recorded so a replaced artifact fails the
  # gate instead of running over this repository's source. (The linux-amd64
  # build; this script runs where the toolchain is provisioned.)
  local expected_digest="ab90aeb7b066f92a33415b638a50fe5344bbb75a0d32ad30cc248d88f81032ab"
  log "Downloading pinned golangci-lint $GOLANGCI_LINT_VERSION"
  curl -sSL --fail --max-time 300 -o "$archive" \
    "https://github.com/golangci/golangci-lint/releases/download/$GOLANGCI_LINT_VERSION/golangci-lint-${GOLANGCI_LINT_VERSION#v}-linux-amd64.tar.gz" \
    || fail "Could not download golangci-lint $GOLANGCI_LINT_VERSION."
  tar -xzf "$archive" -C "$scratch"
  local actual_digest
  actual_digest="$(sha256sum "$archive" | cut -d' ' -f1)"
  if [[ "$actual_digest" != "$expected_digest" ]]; then
    rm -rf "$scratch"
    fail "golangci-lint tarball digest mismatch: want $expected_digest, got $actual_digest."
  fi
  cp "$scratch/golangci-lint-${GOLANGCI_LINT_VERSION#v}-linux-amd64/golangci-lint" "$GOLANGCI_LINT_CMD"
  chmod +x "$GOLANGCI_LINT_CMD"
  rm -rf "$scratch"
}

ensure_govulncheck() {
  if [[ -x "$GOVULNCHECK_CMD" ]]; then
    return 0
  fi
  local go
  go="$(find_go)"
  mkdir -p "$(dirname "$GOVULNCHECK_CMD")"
  log "Installing pinned govulncheck $GOVULNCHECK_VERSION with the pinned Go toolchain"
  GOBIN="$(dirname "$GOVULNCHECK_CMD")" GOCACHE="$TOOLCHAIN_DIR/gocache" GOPATH="$TOOLCHAIN_DIR/gopath" \
    "$go" install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION" \
    || fail "Could not install govulncheck $GOVULNCHECK_VERSION."
}

# golangci-lint needs a writable cache; the sandbox (and some CI runners)
# deny the default ~/.cache path.
export GOLANGCI_LINT_CACHE="${GOLANGCI_LINT_CACHE:-$TOOLCHAIN_DIR/golangci-lint-cache}"
mkdir -p "$GOLANGCI_LINT_CACHE"

run_lint() {
  ensure_golangci_lint
  run_em_dash_gate
  run_gofmt_gate
  for module_dir in "${MODULE_DIRS[@]}"; do
    log "golangci-lint $GOLANGCI_LINT_VERSION over $(basename "$module_dir")"
    (cd "$module_dir" && "$GOLANGCI_LINT_CMD" run ./...)
  done
}

# The gofmt gate, the same check CI runs: a file gofmt would reformat fails
# the gate locally instead of failing the build after the push. (Struct
# edits and one-character message rewrites shift map-literal alignment in
# ways review does not see; the formatter is the only reliable judge.)
run_gofmt_gate() {
  for module_dir in "${MODULE_DIRS[@]}"; do
    log "gofmt check over $(basename "$module_dir")"
    (cd "$module_dir" || fail "could not enter $module_dir"
     unformatted="$(gofmt -l .)"
     if [[ -n "$unformatted" ]]; then
       printf 'gofmt would reformat:\n%s\n' "$unformatted" >&2
       exit 1
     fi)
  done
}

# The em dash gate: operator-facing text never contains U+2014, the same
# rule the panel's ESLint rule and the backend's operator-words test carry.
# The scan covers string literals (comments are the house style's own
# territory), with two documented exceptions:
#   * internal/productionusage/exceptions.go: the audit register's
#     justification prose, internal documentation that never reaches an
#     operator;
#   * the exact literal " — ": the headline-boundary parsers in
#     internal/engines/detection.go and cmd/onprem-ai-node/cli_doctor.go, which
#     DETECT em dashes in text other tools wrote; they never render one.
run_em_dash_gate() {
  for module_dir in "${MODULE_DIRS[@]}"; do
  log "em dash gate over $(basename "$module_dir")'s string literals"
  (cd "$module_dir" && python3 - <<'GATE'
import glob
import re
import sys

exceptions = {"internal/productionusage/exceptions.go"}
findings = []
for path in sorted(glob.glob("**/*.go", recursive=True)):
    if path in exceptions:
        continue
    for number, line in enumerate(open(path, encoding="utf-8").read().split("\n"), 1):
        if "\u2014" not in line or line.strip().startswith("//"):
            continue
        for match in re.finditer(r'"((?:[^"\\]|\\.)*)"', line):
            literal = match.group(1)
            if "\u2014" in literal and literal != " \u2014 ":
                findings.append(f"{path}:{number}")
                break
if findings:
    sys.exit(
        "Em dash (U+2014) in string literals:\n  "
        + "\n  ".join(findings)
        + "\nOperator-facing text never contains em dashes; rewrite with a comma, "
        "a colon, parentheses, or a separate sentence."
    )
GATE
)
  done
}

run_vuln() {
  ensure_govulncheck
  for module_dir in "${MODULE_DIRS[@]}"; do
    log "govulncheck $GOVULNCHECK_VERSION over $(basename "$module_dir")"
    (cd "$module_dir" && "$GOVULNCHECK_CMD" ./...)
  done
}

case "${1:-all}" in
  --lint) run_lint ;;
  --vuln) run_vuln ;;
  all) run_lint; run_vuln ;;
  *) fail "Unknown option %q; use --lint, --vuln, or no argument for both." ;;
esac
