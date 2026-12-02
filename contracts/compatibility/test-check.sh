#!/usr/bin/env bash
# The contract compatibility check, against fixture proto trees: the gate passes an
# additive change, fails a breaking change unless the declared major is above the
# release compared with, accepts a field deleted with its number and name reserved,
# and fails ANY change to the part that never breaks, additions included. Then the
# check itself, on this repository.
#
#   contracts/compatibility/test-check.sh
#
# The fixtures are copies of contracts/proto edited by one change each, so the tests
# follow the real contract instead of a toy one.

set -Eeuo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
CHECK="$REPO_ROOT/contracts/compatibility/check.sh"
PROTO="onprem_ai/platform/v1/inference_management.proto"

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
failures=0
passed=0

fixture() {
  # fixture NAME PYTHON_EDIT: a copy of contracts/proto with one edit applied to the
  # management proto by a Python expression over its text `s`.
  local name=$1 edit=$2 directory="$scratch/$1"
  mkdir -p "$directory"
  cp -R "$REPO_ROOT/contracts/proto/." "$directory/"
  python3 - "$directory/$PROTO" "$edit" <<'EOF'
import sys
path, edit = sys.argv[1], sys.argv[2]
s = open(path, encoding="utf-8").read()
changed = eval(edit)
if changed == s:
    raise SystemExit(f"the fixture edit changed nothing: {edit}")
open(path, "w", encoding="utf-8").write(changed)
EOF
  printf '%s\n' "$directory"
}

expect() {
  # expect NAME pass|fail DECLARED_MAJOR PROTO_DIR [TEXT the output must contain]
  # [RENAMES FILE]
  local name=$1 outcome=$2 declared=$3 proto=$4 text=${5:-} renames=${6:-}
  local output status=0
  local -a rename_arguments=()
  [[ -n "$renames" ]] && rename_arguments=(--message-renames "$renames")
  output="$("$CHECK" --proto "$proto" --against "$REPO_ROOT/contracts/proto" \
    --against-major 4 --declared-major "$declared" "${rename_arguments[@]}" 2>&1)" || status=$?
  if [[ "$outcome" == pass && "$status" -ne 0 ]] || [[ "$outcome" == fail && "$status" -eq 0 ]]; then
    printf 'FAIL %s: wanted %s, exit %d\n%s\n' "$name" "$outcome" "$status" "$output" >&2
    failures=$((failures + 1))
    return
  fi
  if [[ -n "$text" && "$output" != *"$text"* ]]; then
    printf 'FAIL %s: the output does not say %q\n%s\n' "$name" "$text" "$output" >&2
    failures=$((failures + 1))
    return
  fi
  passed=$((passed + 1))
}

unchanged="$scratch/unchanged"
mkdir -p "$unchanged" && cp -R "$REPO_ROOT/contracts/proto/." "$unchanged/"
expect "an unchanged tree passes" pass 4 "$unchanged"

additive="$(fixture additive 's.replace("message ProbeEvidence {\n", "message ProbeEvidence {\n  string fixture_added_field = 99;\n", 1)')"
expect "an additive change passes" pass 4 "$additive"

removed="$(fixture removed 's.replace("  string probe = 1;\n", "", 1)')"
expect "a field removed without reservation fails" fail 4 "$removed" "docs/architecture/inference-mesh-connectivity.md"
expect "a field removed without reservation passes in a major release" pass 5 "$removed"

retyped="$(fixture retyped 's.replace("  string output = 2;", "  bytes output = 2;", 1)')"
expect "a changed field type fails" fail 4 "$retyped" "changed type"

# A message renamed with an approved line changes no byte and no JSON: it passes; the
# same rename without the line fails as a changed field type.
renamed_message="$(fixture renamed-message "s.replace('message FileSelection {', 'message FileChoice {').replace('FileSelection selection', 'FileChoice selection')")"
printf 'FileSelection FileChoice\n' >"$scratch/renames.txt"
expect "an approved message rename passes" pass 4 "$renamed_message" "" "$scratch/renames.txt"
expect "an unapproved message rename fails" fail 4 "$renamed_message" "changed type"
printf 'NoSuchMessage FileChoice\n' >"$scratch/unknown-renames.txt"
expect "a rename of a message the release lacks fails" fail 4 "$renamed_message" "does not declare" "$scratch/unknown-renames.txt"

reserved="$(fixture reserved 's.replace("  string probe = 1;\n", "  reserved 1;\n  reserved \"probe\";\n", 1)')"
expect "a field deleted with its number and name reserved passes" pass 4 "$reserved"

number_only="$(fixture number_only 's.replace("  string probe = 1;\n", "  reserved 1;\n", 1)')"
expect "a field deleted with only its number reserved fails" fail 4 "$number_only" "without reserving the name"

hello_added="$(fixture hello_added 's.replace("  NodeCapabilities capabilities = 7;\n", "  NodeCapabilities capabilities = 7;\n  string fixture_added_field = 99;\n", 1)')"
expect "an addition to NodeHello fails" fail 4 "$hello_added" "never changes"
expect "an addition to NodeHello fails in a major release too" fail 5 "$hello_added" "never changes"

notice_changed="$(fixture notice_changed 's.replace("  uint64 event_sequence = 3;\n}", "  uint64 event_sequence = 3;\n  string fixture_added_field = 4;\n}", 1)')"
expect "an addition to the software update notice fails" fail 4 "$notice_changed" "never changes"

pin_changed="$(fixture pin_changed 's.replace("  bool lifecycle_manager_release_only = 17;", "  bool lifecycle_manager_release_only = 999;", 1)')"
expect "a renumbered pin-only field fails in a major release" fail 5 "$pin_changed" "never changes"

phase_added="$(fixture phase_added 's.replace("  CONNECTION_PHASE_FAILED = 4;\n", "  CONNECTION_PHASE_FAILED = 4;\n  CONNECTION_PHASE_FIXTURE = 5;\n", 1)')"
expect "an added connection phase fails" fail 4 "$phase_added" "never changes"

# The check on this repository, against its last stable release tag.
if "$CHECK" >"$scratch/repository.log" 2>&1; then
  passed=$((passed + 1))
else
  printf 'FAIL this repository'"'"'s contract:\n' >&2
  cat "$scratch/repository.log" >&2
  failures=$((failures + 1))
fi

printf '%d passed, %d failed\n' "$passed" "$failures"
((failures == 0))
