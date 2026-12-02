#!/usr/bin/env bash
# ipmap.sh: every 10 s, appends the addresses of the running Harbor task containers to ACB_WORK_DIR/ipmap.jsonl
# ({"t": unix time, "ip": address, "trial": "<task>__<id>"}), so the usage proxy's requests that carry no session
# header (Aider's) can be matched to their trial by client address and time. The trial name is the container's
# compose project name, which Docker writes in lower case. Stops when ipmap.stop exists.
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}"
cd "$ACB_WORK_DIR" || exit 1
while [[ ! -f ipmap.stop ]]; do
  t=$(date +%s)
  docker ps --format '{{.ID}} {{.Label "com.docker.compose.project"}}' | grep -E ' [^ ]+__[a-zA-Z0-9]+__env$' | while read -r id proj; do
    for ip in $(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$id"); do
      echo "{\"t\":$t,\"ip\":\"$ip\",\"trial\":\"${proj%__env}\"}"
    done
  done >> ipmap.jsonl
  sleep 10
done
