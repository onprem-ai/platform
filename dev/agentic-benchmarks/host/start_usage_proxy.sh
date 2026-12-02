#!/usr/bin/env bash
# start_usage_proxy.sh PORT: (re)starts one usage_proxy.py on 127.0.0.1:PORT and on the docker0 address (for
# task containers), logging every request to ACB_WORK_DIR/usage-requests-PORT.jsonl. A proxy on another port
# keeps running. Needs ACB_WORK_DIR and UPSTREAM (the API gateway's base URL, without /v1).
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); P=$1
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}" "${UPSTREAM:?set UPSTREAM}"
cd "$ACB_WORK_DIR"
for pid in $(pgrep -f "[u]sage_proxy.py 127.0.0.1:$P " || true); do kill "$pid"; done
sleep 1
D=$(ip -4 addr show docker0 | grep -o "inet [0-9.]*" | cut -d" " -f2)
USAGE_LOG="$ACB_WORK_DIR/usage-requests-$P.jsonl" setsid nohup python3 "$HERE/usage_proxy.py" "127.0.0.1:$P" "$D:$P" \
  > "usage-proxy-$P.log" 2>&1 < /dev/null &
sleep 2
pgrep -f "[u]sage_proxy.py 127.0.0.1:$P " > /dev/null && echo "usage proxy up on 127.0.0.1:$P and $D:$P"
