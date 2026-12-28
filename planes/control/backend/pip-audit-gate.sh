#!/usr/bin/env bash
# The control plane backend's vulnerability scan: pip-audit over the locked
# environment, the one command the Component Tests and the publish workflow run
# (uv run --frozen --no-sync bash pip-audit-gate.sh), so both accept the same
# findings.
#
# Accepted findings: an advisory no version of the package fixes yet, each with
# its reason and the last day it is accepted. After that day the scan reports
# the finding and fails again, so an accepted finding comes back to a person on
# its own; an entry is renewed only with a new reason, never by moving the date
# alone, and it is removed in the change that takes the fixed version
# (SECURITY.md, supply-chain policy; the same rules as .trivyignore.yaml).
#
# orjson 3.13.0, accepted until 2027-01-11:
#   PYSEC-2026-4403 (CVE-2026-111182) hash collisions in orjson.loads() substitute
#                   one object key for another
#   PYSEC-2026-4404 (CVE-2026-111186) heap buffer overflow in orjson.dumps(),
#                   strings followed by numbers
#   PYSEC-2026-4405 (CVE-2026-111189) use after free in orjson.loads() on a
#                   released memoryview
#   PYSEC-2026-4406 (CVE-2026-120506) heap buffer overflow in orjson.dumps(),
#                   closing nested arrays
#   Published 2026-12-08 and 2026-12-10. No orjson release fixes them: 3.13.0 is
#   the newest, and PYSEC-2026-4403 names every version from 2.0.10, so no older
#   version can be taken either. orjson is in the environment because langsmith
#   and langgraph-sdk require it (through langgraph and langchain-openai, the
#   DevOps agent's libraries). No control plane code calls it: the control plane
#   never imports orjson and answers with no ORJSONResponse; langgraph-sdk is the
#   client of a remote LangGraph server, which the DevOps agent does not use (it
#   runs its graph in process, with no checkpointer); langsmith calls orjson only
#   to send traces, which happens only when an operator sets LANGSMITH_TRACING
#   or LANGCHAIN_TRACING_V2, and the deployment sets neither. Accepted by a
#   maintainer on 2026-12-28 for two more weeks: there is still no fixed version,
#   the libraries that require orjson are the same versions as on 2026-12-13, and
#   nothing in the deployment switches the tracing on
#   (https://github.com/onprem-ai/platform/issues/72).
set -euo pipefail
cd "$(dirname "$0")"

ACCEPTED_UNTIL="2027-01-11"
ACCEPTED_FINDINGS=(PYSEC-2026-4403 PYSEC-2026-4404 PYSEC-2026-4405 PYSEC-2026-4406)

arguments=()
today="$(date -u +%F)"
if [[ "$today" > "$ACCEPTED_UNTIL" ]]; then
  echo "pip-audit gate: the accepted findings (${ACCEPTED_FINDINGS[*]}) were accepted until $ACCEPTED_UNTIL, and today is $today."
  echo "They are reported again below. Take the fixed version and remove them from pip-audit-gate.sh, or renew them with a new reason."
else
  for finding in "${ACCEPTED_FINDINGS[@]}"; do
    arguments+=(--ignore-vuln "$finding")
  done
  echo "pip-audit gate: accepting ${ACCEPTED_FINDINGS[*]} until $ACCEPTED_UNTIL (the reasons are in pip-audit-gate.sh)."
fi

exec pip-audit "${arguments[@]}"
