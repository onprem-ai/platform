#!/usr/bin/env bash
# guard.sh: host-memory guard for an inference node that runs benchmark models. Every 5 s it reads the
# node's used and total memory from the control plane's time series; when used memory exceeds
# total - ACB_GUARD_RESERVE_GIB (default 6), it undeploys every model in models.json (control_plane.py undeploy all)
# and exits 2. A reading of 0 or no reading (the control plane did not answer) is logged and skipped.
# Stops when guard.stop exists in ACB_STATE_DIR. Needs control_plane.py's variables; logs to ACB_STATE_DIR/guard.log.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
: "${ACB_STATE_DIR:?set ACB_STATE_DIR}" "${ACB_CP_URL:?set ACB_CP_URL}" "${ACB_CP_KEY_FILE:?set ACB_CP_KEY_FILE}"
cd "$ACB_STATE_DIR" || exit 1
RESERVE=$(( ${ACB_GUARD_RESERVE_GIB:-6} * 1073741824 ))
query() {
  curl -s -m 10 -G -H "Authorization: Bearer $(cat "$ACB_CP_KEY_FILE")" "$ACB_CP_URL/api/v1/time-series/query" --data-urlencode "query=$1" \
    | python3 -I -c 'import json,sys; s=json.load(sys.stdin).get("series", []); print(int(s[0]["points"][-1]["value"]) if s else "")'
}
while [[ ! -f guard.stop ]]; do
  used=$(query onprem_ai_inference_node_memory_used_bytes); total=$(query onprem_ai_inference_node_memory_total_bytes)
  echo "$(date +%T) host_used=$(( ${used:-0} / 1048576 ))MiB total=$(( ${total:-0} / 1048576 ))MiB" >> guard.log
  if [[ -n $used && -n $total && $total -gt 0 && $used -gt 0 && $used -gt $((total - RESERVE)) ]]; then
    echo "$(date +%T) host memory above total minus the reserve: undeploying every benchmark model" | tee -a guard.log
    python3 -I "$HERE/control_plane.py" undeploy all | tee -a guard.log
    exit 2
  fi
  sleep 5
done
