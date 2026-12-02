#!/usr/bin/env bash
# retry_errors.sh BENCH ROUTING_MODEL_ID SHORT CONTEXT_TOKENS AGENTS: reruns, once, the trials of jobs/BENCH-SHORT
# that failed because the model was unreachable (ServiceUnavailableError, APIConnectionError, InternalServerError,
# APITimeoutError from the gateway), as the job BENCH-SHORT-r1. Model errors are never retried. Run in
# ACB_WORK_DIR with run_job.sh's environment (the run's TEMP, TOPP, EFFORT, USAGE_PROXY).
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}"
cd "$ACB_WORK_DIR" || exit 1
BENCH=$1; MODEL=$2; SHORT=$3; CTX=$4; AGENTS=$5
LIST="retry-$BENCH-$SHORT.txt"
python3 - "jobs/$BENCH-$SHORT" > "$LIST" <<'PY'
import glob, json, sys
for p in sorted(glob.glob(sys.argv[1] + "/*/result.json")):
    r = json.load(open(p))
    ex = r.get("exception_info") or {}
    if (ex.get("exception_type") or "") in ("ServiceUnavailableError", "APIConnectionError", "InternalServerError", "APITimeoutError"):
        print(r["task_name"])
PY
n=$(grep -c . "$LIST")
echo "$(date +%T) $BENCH-$SHORT: $n trials to retry"
[[ $n -eq 0 ]] && exit 0
TASKS_FILE="$ACB_WORK_DIR/$LIST" JOB_SUFFIX=-r1 N=$AGENTS "$HERE/run_job.sh" "$BENCH" "$MODEL" "$SHORT" "$CTX"
