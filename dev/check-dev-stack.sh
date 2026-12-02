#!/usr/bin/env bash
# Restart check: the running development stack, restarted, must come back with the
# same certificates and without new error reports. Driven through the control plane's
# own API, the way an operator or an agent inside the app would check it.
#
# Run AFTER ./dev/run-dev.sh has the stack up:
#   ./dev/check-dev-stack.sh
#
# CONTROL_PLANE_API_KEY: a control plane API key, sent as a bearer token; never
# written anywhere by this script. Unset, the key dev/run-dev.sh made on the
# machine is read from .dev-runtime/tmp/control-plane-api-key.
# CONTROL_PLANE_URL: the control plane port to call, https://127.0.0.1:3443 by default.
# BACKEND_RESTARTS: how many times the backend is restarted, 2 by default.
#
# It restarts the backend container BACKEND_RESTARTS times (docker compose restart,
# with the compose project, env file and compose file dev/run-dev.sh uses), waits for
# the API after each, and then checks through the API:
#   - the certificates the stack presents did not grow: the same rows per endpoint
#     and per inference node as before, and at most one per inference node and per
#     set of names;
#   - no error report occurred during the restarts: none whose first occurrence is
#     after the first restart (the list's occurred_after filter), and no report from
#     the list taken before whose last occurrence moved past it (a coalesced repeat
#     keeps its occurred_at, so occurred_after alone does not find it);
#   - no certificate the control plane renews itself is shown "expiring".
# Exits 1 naming each finding; 0 when there is none.
set -Eeuo pipefail

PROJECT_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# The compose invocation of dev/run-dev.sh (control_compose there): the same project
# name, env file and compose file, so the restart reaches the running stack.
PROJECT_ID="$(printf '%s' "$PROJECT_ROOT" | cksum | awk '{print $1}')"
COMPOSE_PROJECT_NAME="platform-dev-$PROJECT_ID"
CONTROL_ENV_FILE="$PROJECT_ROOT/planes/control/.env"
CONTROL_COMPOSE_FILE="$PROJECT_ROOT/planes/control/compose.yaml"

API="${CONTROL_PLANE_URL:-https://127.0.0.1:3443}"
RESTARTS="${BACKEND_RESTARTS:-2}"
HEALTH_DEADLINE_SECONDS=180

step() { printf '\n==> %s\n' "$*"; }
die() { printf 'Error: %s\n' "$*" >&2; exit 2; }

CONTROL_PLANE_API_KEY_FILE="$PROJECT_ROOT/.dev-runtime/tmp/control-plane-api-key"
if [[ -z "${CONTROL_PLANE_API_KEY:-}" && -s "$CONTROL_PLANE_API_KEY_FILE" ]]; then
  CONTROL_PLANE_API_KEY="$(<"$CONTROL_PLANE_API_KEY_FILE")"
fi
[[ -n "${CONTROL_PLANE_API_KEY:-}" ]] ||
  die "CONTROL_PLANE_API_KEY is not set and $CONTROL_PLANE_API_KEY_FILE does not exist: complete first setup in the browser and start ./dev/run-dev.sh again (it writes the key there), or run CONTROL_PLANE_API_KEY=<key> $0"
command -v docker >/dev/null 2>&1 || die "docker was not found; run 'dev/setup.sh --check'"
command -v python3 >/dev/null 2>&1 || die "python3 was not found; run 'dev/setup.sh --check'"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

control_compose() {
  docker compose --project-name "$COMPOSE_PROJECT_NAME" --env-file "$CONTROL_ENV_FILE" \
    -f "$CONTROL_COMPOSE_FILE" "$@"
}

# api METHOD PATH [JSON] OUTPUT_FILE: one authenticated call; fails with the status and
# the answer's body, so a refusal is never hidden.
api() {
  local method="$1" path="$2" body="$3" output="$4" status
  local arguments=(-sS --insecure -X "$method" "$API$path" -o "$output" -w '%{http_code}'
    -H "Authorization: Bearer $CONTROL_PLANE_API_KEY")
  if [[ -n "$body" ]]; then
    arguments+=(-H 'Content-Type: application/json' --data "$body")
  fi
  status="$(curl "${arguments[@]}")" || die "$method $path could not be sent to $API"
  [[ "$status" == 200 ]] || die "$method $path answered HTTP $status: $(head -c 2000 "$output")"
}

wait_for_api() {
  local deadline=$((SECONDS + HEALTH_DEADLINE_SECONDS)) status
  while ((SECONDS < deadline)); do
    status="$(curl -sS --insecure -o /dev/null -w '%{http_code}' \
      -H "Authorization: Bearer $CONTROL_PLANE_API_KEY" "$API/api/certificates/list" || true)"
    [[ "$status" == 200 ]] && return 0
    # The one sanctioned poll: the backend is a separate process in a container.
    sleep 2
  done
  die "the control plane did not answer GET /api/certificates/list within ${HEALTH_DEADLINE_SECONDS}s after the restart; 'docker compose logs backend' says why"
}

snapshot() { # snapshot NAME: the certificates and the newest error reports
  api GET /api/certificates/list "" "$WORK/$1-certificates.json"
  api POST /api/v1/error-reports/list '{"page_size": 200}' "$WORK/$1-error-reports.json"
}

step "Before: the certificates and the error reports"
wait_for_api
snapshot before
started_at="$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)"

for restart in $(seq 1 "$RESTARTS"); do
  step "Restart $restart of $RESTARTS: docker compose restart backend"
  control_compose restart backend >/dev/null
  wait_for_api
  printf '    the control plane answers again\n'
done
step "After: the certificates and the error reports"
snapshot after
api POST /api/v1/error-reports/list \
  "{\"occurred_after\": \"$started_at\", \"page_size\": 200}" "$WORK/new-error-reports.json"

step "Findings"
python3 - "$WORK" "$started_at" <<'PYTHON'
import json
import sys
from collections import Counter
from pathlib import Path

work = Path(sys.argv[1])
started_at = sys.argv[2]


def load(name):
    return json.loads((work / name).read_text())


def party(row):
    if row["certificate_kind"] == "inference-node":
        return f"inference node {row['inference_node_id']}"
    names = ", ".join(sorted(name for name in row["subject_alternative_names"] if not name.startswith("urn:")))
    return f"{row['endpoint']} ({names})"


before = load("before-certificates.json")["issued_certificates"]
after = load("after-certificates.json")["issued_certificates"]
findings = []


def per_endpoint(rows):
    return Counter(row["endpoint"] or f"inference node {row['inference_node_id']}" for row in rows)


counted_before, counted_after = per_endpoint(before), per_endpoint(after)
print("Certificates by endpoint, before -> after:")
for endpoint in sorted(set(counted_before) | set(counted_after)):
    print(f"    {endpoint}: {counted_before[endpoint]} -> {counted_after[endpoint]}")
    if counted_after[endpoint] > counted_before[endpoint]:
        findings.append(
            f"{endpoint} has {counted_after[endpoint]} valid certificates after the restarts, "
            f"{counted_before[endpoint]} before: a restart issued new ones"
        )
for name, count in Counter(party(row) for row in after).items():
    if count > 1:
        findings.append(f"{name} has {count} valid certificates; at most one may")
for row in after:
    if row["source"] == "issued" and row["state"] == "expiring":
        findings.append(
            f"{party(row)} is shown expiring ({row.get('state_detail', row['state'])}), "
            "but the control plane renews it itself"
        )

for report in load("new-error-reports.json")["error_reports"]:
    findings.append(
        f"error report {report['error_report_id']} ({report['error']['code']}, "
        f"{report.get('operation') or 'no operation'}) occurred during the restarts: "
        f"{report['error']['message'][:300]}"
    )
known_last = {
    report["error_report_id"]: report["last_occurred_at"]
    for report in load("before-error-reports.json")["error_reports"]
}
for report in load("after-error-reports.json")["error_reports"]:
    if (
        report["error_report_id"] in known_last
        and report["last_occurred_at"] != known_last[report["error_report_id"]]
        and report["last_occurred_at"] >= started_at
    ):
        findings.append(
            f"error report {report['error_report_id']} ({report['error']['code']}, "
            f"{report.get('operation') or 'no operation'}) occurred again during the "
            f"restarts: {report['error']['message'][:300]}"
        )

if findings:
    for finding in findings:
        print(f"  FINDING {finding}")
    sys.exit(1)
print("  none: the restarts issued no certificate, wrote no error report, and no certificate the control plane renews itself is expiring")
PYTHON
