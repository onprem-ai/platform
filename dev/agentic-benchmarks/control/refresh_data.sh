#!/usr/bin/env bash
# refresh_data.sh: pulls what write_agentbench.py reads from every harness host into ACB_STATE_DIR. For each
# host alias in ACB_HOSTS (space separated): export-<host>.jsonl (host/trial_export.py over the benchmark
# jobs), ledger-<host>.jsonl (one line per job run_job.sh started), proxy-<host>.jsonl (every usage proxy
# log), ipmap-<host>.jsonl (task container addresses); jobtimes.jsonl holds every job's start and end.
# Files are written as .new first and replace the old ones only when every host answered.
set -euo pipefail
: "${ACB_STATE_DIR:?set ACB_STATE_DIR}" "${ACB_HOSTS:?set ACB_HOSTS}" "${ACB_REMOTE_DIR:?set ACB_REMOTE_DIR}" "${ACB_REMOTE_WORK:?set ACB_REMOTE_WORK}"
cd "$ACB_STATE_DIR"
sshh() { # shellcheck disable=SC2086 # ACB_SSH_OPTS is a list of options
  ssh -n -o BatchMode=yes ${ACB_SSH_OPTS:-} "$@"; }
JOBS='^(tb|swe|swep|aider)-[a-z0-9]+(-r[0-9a-z]+)?$'
new=()
: > jobtimes.jsonl.new; new+=(jobtimes.jsonl)
for h in $ACB_HOSTS; do
  sshh "$h" "cd '$ACB_REMOTE_WORK' && d=\$(ls jobs | grep -E '$JOBS' | sed 's|^|jobs/|' | tr '\n' ' ') && python3 '$ACB_REMOTE_DIR/host/trial_export.py' \$d" > "export-$h.jsonl.new"
  sshh "$h" "cd '$ACB_REMOTE_WORK' && for f in jobs/*/result.json; do j=\${f#jobs/}; j=\${j%/result.json}; echo \"\$j\" | grep -qE '$JOBS' || continue;
    python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(json.dumps({\"job\": sys.argv[2], \"started\": d.get(\"started_at\"), \"finished\": d.get(\"finished_at\")}))' \"\$f\" \"\$j\"; done" >> jobtimes.jsonl.new
  sshh "$h" "cd '$ACB_REMOTE_WORK' && cat ledger.jsonl 2>/dev/null || true" > "ledger-$h.jsonl.new"
  sshh "$h" "cd '$ACB_REMOTE_WORK' && cat usage-requests-*.jsonl 2>/dev/null || true" > "proxy-$h.jsonl.new"
  sshh "$h" "cd '$ACB_REMOTE_WORK' && cat ipmap.jsonl 2>/dev/null || true" > "ipmap-$h.jsonl.new"
  new+=("export-$h.jsonl" "ledger-$h.jsonl" "proxy-$h.jsonl" "ipmap-$h.jsonl")
done
for f in "${new[@]}"; do mv "$f.new" "$f"; done
wc -l "${new[@]}"
