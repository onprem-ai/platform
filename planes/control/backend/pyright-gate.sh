#!/usr/bin/env bash
# The pyright gate: the control plane backend's static type check, a
# ratchet against the stored baseline. The gate fails if the error count
# exceeds the baseline; a fix that lowers the count ratchets the baseline
# down; the baseline can never go up. When it reaches zero this becomes a
# hard gate.
set -euo pipefail
cd "$(dirname "$0")"

if ! command -v uv >/dev/null 2>&1; then
  echo "pyright gate: uv is not on PATH, so the typecheck did not run."
  echo "Run the gates through dev/gates.sh (it finds uv at ~/.local/bin), or"
  echo "run 'dev/setup.sh --check' to see what this machine is missing."
  exit 1
fi

BASELINE_FILE="pyright-baseline.txt"
[[ -f "$BASELINE_FILE" ]] || echo "0" > "$BASELINE_FILE"
BASELINE="$(cat "$BASELINE_FILE")"

# pyright exits non-zero when it finds errors (expected), so its exit status
# alone cannot tell a finding from a run that never happened; the JSON
# summary can. stderr is kept apart and shown only when that summary is
# missing.
STDERR_FILE="$(mktemp)"
trap 'rm -f "$STDERR_FILE"' EXIT
set +e
OUTPUT="$(uv run --frozen --no-sync pyright control_plane --outputjson 2>"$STDERR_FILE")"
STATUS=$?
set -e
COUNT="$(jq -e '.summary.errorCount | numbers' <<<"$OUTPUT" 2>/dev/null || true)"

# A run without a summary is a toolchain failure, not a clean sheet. Counting
# it as zero is how a broken gate reports green while checking nothing, so
# the gate fails loudly instead, with whatever the tool actually said (the
# same rule vtsc-gate.sh applies to vue-tsc).
if [[ -z "$COUNT" ]]; then
  echo "pyright gate: pyright exited $STATUS without an error count."
  echo "The typecheck did not run; fix the toolchain before trusting any count:"
  echo
  cat "$STDERR_FILE"
  echo "$OUTPUT"
  exit 1
fi

if [[ "$COUNT" -gt "$BASELINE" ]]; then
  echo "pyright gate: $COUNT errors, the baseline is $BASELINE."
  echo "New type errors were introduced; fix them and re-run."
  echo
  jq -r '.generalDiagnostics[] | select(.severity == "error")
    | "\(.file):\(.range.start.line + 1):\(.range.start.character + 1) - \(.message)"' <<<"$OUTPUT"
  exit 1
fi

if [[ "$COUNT" -lt "$BASELINE" ]]; then
  echo "$COUNT" > "$BASELINE_FILE"
  echo "pyright gate: $COUNT errors (the baseline ratchets down from $BASELINE)"
else
  echo "pyright gate: $COUNT errors (at the baseline)"
fi
