#!/usr/bin/env bash
# memwatch.sh: protects the harness host's own services. When MemAvailable drops below MIN_MB (default 3000),
# it kills the newest Harbor task container (compose project "<task>__<id>__env") and logs it, one per check.
# Nothing else is touched. Logs to ACB_WORK_DIR/memwatch.log; stops when memwatch.stop exists there.
set -u
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}"
cd "$ACB_WORK_DIR" || exit 1
MIN_MB=${MIN_MB:-3000}
while [[ ! -f memwatch.stop ]]; do
  avail=$(awk '/MemAvailable/{print int($2/1024)}' /proc/meminfo)
  echo "$(date +%T) avail=${avail}MiB containers=$(docker ps --filter label=com.docker.compose.project --format '{{.Label "com.docker.compose.project"}}' | grep -c -E '__[a-z0-9]+__env$')" >> memwatch.log
  if (( avail < MIN_MB )); then
    victim=$(docker ps --format '{{.CreatedAt}}|{{.Names}}|{{.Label "com.docker.compose.project"}}' \
             | grep -E '\|[^|]+__[a-z0-9]+__env$' | sort -r | head -1 | cut -d'|' -f2)
    if [[ -n "$victim" ]]; then
      echo "$(date +%T) MemAvailable ${avail}MiB < ${MIN_MB}MiB: killing Harbor task container $victim" >> memwatch.log
      docker kill "$victim" >> memwatch.log 2>&1
    fi
  fi
  sleep 10
done
