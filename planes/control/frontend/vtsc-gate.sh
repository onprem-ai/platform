#!/usr/bin/env bash
# The vtsc gate: the control plane frontend's static type check, a ratchet
# against the stored baseline. The gate fails if the error count exceeds the
# baseline; a fix that lowers the count ratchets the baseline down; the
# baseline can never go up. When it reaches zero this becomes a hard gate.
#
# The baseline is not zero today because the typecheck ran on a broken
# toolchain for a long time (the locked vue-tsc could not run against the
# locked TypeScript at all), so the errors it would have reported accumulated
# unseen. Every one of them is real; fixing any of them ratchets the baseline
# down, and no change may add one back.
set -euo pipefail
cd "$(dirname "$0")"

if [[ ! -x node_modules/.bin/vue-tsc ]]; then
  echo "vtsc gate: node_modules/.bin/vue-tsc is missing."
  echo "Run 'npm ci' in planes/control/frontend/ first -- the gate runs the"
  echo "repository's own locked vue-tsc, never a registry copy."
  exit 1
fi

BASELINE_FILE="vtsc-baseline.txt"
[[ -f "$BASELINE_FILE" ]] || echo "0" > "$BASELINE_FILE"
BASELINE="$(cat "$BASELINE_FILE")"

# The repository's own locked vue-tsc, not npx: npx falls back to the registry
# when the local binary is missing, and a registry copy is exactly what the
# lockfile exists to prevent.
set +e
OUTPUT="$(node_modules/.bin/vue-tsc --noEmit -p tsconfig.json 2>&1)"
STATUS=$?
set -e
COUNT="$(grep -c 'error TS' <<<"$OUTPUT" || true)"

# A run that failed without reporting a diagnostic is a toolchain failure, not
# a clean sheet. Counting it as zero is how a broken gate ratchets its own
# baseline to nothing while reporting green, so the gate fails loudly instead,
# with whatever the tool actually said.
if [[ "$STATUS" -ne 0 && "$COUNT" -eq 0 ]]; then
  echo "vtsc gate: vue-tsc exited $STATUS and reported no diagnostics."
  echo "The typecheck did not run; fix the toolchain before trusting any count:"
  echo
  echo "$OUTPUT"
  exit 1
fi

if [[ "$COUNT" -gt "$BASELINE" ]]; then
  echo "vtsc gate: $COUNT errors, the baseline is $BASELINE."
  echo "New type errors were introduced; fix them and re-run."
  echo
  echo "$OUTPUT"
  exit 1
fi

if [[ "$COUNT" -lt "$BASELINE" ]]; then
  echo "$COUNT" > "$BASELINE_FILE"
  echo "vtsc gate: $COUNT errors (the baseline ratchets down from $BASELINE)"
else
  echo "vtsc gate: $COUNT errors (at the baseline)"
fi
