#!/usr/bin/env bash
# orchestrate.sh SCHEDULE_FILE: runs a benchmark schedule (see schedules/ and README.md, "Run a schedule").
#
# Schedule lines ('#' starts a comment):
#   LANE run SHORT GPUS BENCH:AGENTS[@HOST][,BENCH:AGENTS[@HOST]...] [deployment=new|existing] [after=undeploy|keep]
#            [test_window=MINUTES] [aider_sampling=card|aider-default]
#   LANE wait-job HOST JOB
#   LANE undeploy SHORT
#   join
# Lines with the same LANE run one after another; different lanes run at the same time until the next
# "join". A run deploys SHORT (models.json) on GPUS (deployment=existing: uses the replica that runs already),
# starts one job per BENCH:AGENTS (AGENTS: agents at once) on the harness host (HOST, default ACB_HOST), waits
# for them, holds the deployment for another workstream's test when test_window= is set, and undeploys the
# replica (also an existing one) unless after=keep. aider_sampling=aider-default lets Aider send its own
# default sampling instead of the card's (only to repeat a run that did). A job that already
# started on its host (jobs/JOB exists) is not started again: the run waits for it, so a stopped schedule
# can be started again. Before every deploy the run waits until no OVERBOOK_WINDOW_*.request in
# ACB_STATE_DIR is without its .done, and until control_plane.py check-placement reports the GPUs free and the host RAM enough.
#
# Environment: ACB_STATE_DIR (logs, state, compose files), ACB_HOST (SSH alias of the harness host),
# ACB_REMOTE_DIR (this directory's copy on the harness host), ACB_REMOTE_WORK (the harness host's work
# directory: jobs/, datasets/, the gateway key), ACB_GATEWAY_URL, ACB_PROXY_PORT (optional: route through
# the usage proxy on that port), ACB_SSH_OPTS (optional extra ssh options), and control_plane.py's variables.
# Run it detached (control/detach.py) on a machine that stays up, ideally the harness host itself.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
SCHEDULE=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
: "${ACB_STATE_DIR:?set ACB_STATE_DIR}" "${ACB_HOST:?set ACB_HOST}" "${ACB_REMOTE_DIR:?set ACB_REMOTE_DIR}"
: "${ACB_REMOTE_WORK:?set ACB_REMOTE_WORK}" "${ACB_GATEWAY_URL:?set ACB_GATEWAY_URL}"
cd "$ACB_STATE_DIR" || exit 1
CP=(python3 -I "$HERE/control_plane.py")

sshh() { # shellcheck disable=SC2086 # ACB_SSH_OPTS is a list of options
  ssh -n -o BatchMode=yes -o ConnectTimeout=30 ${ACB_SSH_OPTS:-} "$@"; }
log() { echo "$(date -u +%FT%TZ) [run] $*" | tee -a orchestrate.log; }
field() { python3 -I -c 'import json,sys; v=json.load(open(sys.argv[1]))[sys.argv[2]][sys.argv[3]]; print("none" if v is None else v)' \
  "$HERE/../models.json" "$1" "$2"; }
job_running() { sshh "$1" "pgrep -f '[h]arbor run.*--job-name $2\$' >/dev/null"; }
job_started() { sshh "$1" "test -d '$ACB_REMOTE_WORK/jobs/$2'"; }
job_finished() {
  sshh "$1" "python3 -c 'import json,sys; sys.exit(0 if json.load(open(sys.argv[1])).get(\"finished_at\") else 1)' '$ACB_REMOTE_WORK/jobs/$2/result.json'" 2>/dev/null \
    && ! job_running "$1" "$2"; }
wait_job() { until job_finished "$1" "$2"; do sleep 60; done; log "$2 on $1 finished"; }

wait_holds() {
  local r first=1
  while true; do
    local open=()
    for r in OVERBOOK_WINDOW_*.request; do [[ -f $r && ! -f ${r%.request}.done ]] && open+=("$r"); done
    [[ ${#open[@]} -eq 0 ]] && return 0
    [[ $first == 1 ]] && log "waiting for test windows of another workstream: ${open[*]}"; first=0
    sleep 60
  done
}

test_window() { # SHORT GPUS MINUTES
  local card f now deadline
  card=$(basename "$(field "$1" card)"); f="OVERBOOK_TEST_$card"
  now=$(date -u +%s); deadline=$((now + $3 * 60))
  { echo "card: $card"; "${CP[@]}" card-info "$1" | python3 -I -c 'import json,sys; d=json.load(sys.stdin); print("catalog_revision: %s\ncompose_sha256: %s" % (d["catalog_revision"], d["compose_sha256"]))'
    echo "inference_service_id: $(cat "svc-$1.txt" 2>/dev/null)"; echo "routing_model_id: $(field "$1" routing)"; echo "gpus: $2"
    python3 -I -c 'import sys,time; print("ready_at: %s\ndeadline: %s" % tuple(time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(int(t))) for t in sys.argv[1:]))' "$now" "$deadline"
  } > "$f.ready"
  log "$1: test window open for $3 minutes ($f.ready)"
  while [[ ! -f $f.done && $(date -u +%s) -lt $deadline ]]; do sleep 30; done
  if [[ -f $f.done ]]; then log "$1: test window closed by $f.done"; else log "$1: test window closed at its deadline"; fi
}

run_model() { # SHORT GPUS SPECS [key=value...]
  local short=$1 gpus=$2 specs=$3 deploy=1 undeploy=1 window=0 aider=1 kv
  shift 3
  for kv in "$@"; do case $kv in
    deployment=new) deploy=1 ;; deployment=existing) deploy=0 ;; after=undeploy) undeploy=1 ;; after=keep) undeploy=0 ;;
    test_window=*) window=${kv#*=} ;; aider_sampling=card) aider=1 ;; aider_sampling=aider-default) aider=0 ;;
    *) log "$short: unknown option $kv"; return 1 ;; esac; done
  local info sha
  if [[ $deploy == 1 ]]; then
    wait_holds
    until "${CP[@]}" check-placement "$short" "$gpus" >> orchestrate.log 2>&1; do sleep 120; wait_holds; done
  fi
  info=$("${CP[@]}" card-info "$short") || { log "$short: the card could not be read: $info"; return 1; }
  sha=$(python3 -I -c 'import json,sys; print(json.loads(sys.argv[1])["compose_sha256"])' "$info")
  "${CP[@]}" save-compose "$short" "compose-$short-${sha:0:12}.yaml"
  log "$short: card now $info (compose saved as compose-$short-${sha:0:12}.yaml)"
  if [[ $deploy == 1 ]]; then
    "${CP[@]}" deploy "$short" "$gpus" >> orchestrate.log 2>&1 || { log "$short: deploy refused, see orchestrate.log"; return 1; }
    "${CP[@]}" wait "$short" 7200 >> orchestrate.log 2>&1 || { log "$short: the replica did not reach READY; the lane goes on without it"; return 1; }
  fi
  local routing ctx temp topp effort up=0 spec bench n host job started=()
  routing=$(field "$short" routing); ctx=$(field "$short" context_tokens)
  temp=$(field "$short" temperature); topp=$(field "$short" top_p); effort=$(field "$short" reasoning_effort)
  if [[ -n ${ACB_PROXY_PORT:-} ]]; then
    if sshh "$ACB_HOST" "cd '$ACB_REMOTE_WORK' && '$ACB_REMOTE_DIR/host/proxy_probe.sh' '$routing' '$ACB_PROXY_PORT'" >> orchestrate.log 2>&1; then up=1; fi
    log "$short: usage proxy probe on port $ACB_PROXY_PORT ok=$up"
  fi
  IFS=, read -r -a parts <<< "$specs"
  for spec in "${parts[@]}"; do
    host=$ACB_HOST; [[ $spec == *@* ]] && host=${spec#*@}; spec=${spec%@*}
    bench=${spec%%:*}; n=${spec#*:}; job="$bench-$short"
    if job_started "$host" "$job"; then
      log "$short: $job already started on $host, waiting for it"
    else
      sshh "$host" "cd '$ACB_REMOTE_WORK' && mkdir -p logs && (ACB_WORK_DIR='$ACB_REMOTE_WORK' GATEWAY_URL='$ACB_GATEWAY_URL' USAGE_PROXY=$up PROXY_PORT='${ACB_PROXY_PORT:-}' \
        TEMP=$temp TOPP=$topp EFFORT=$effort N=$n AIDER_SETTINGS=$aider setsid nohup '$ACB_REMOTE_DIR/host/run_job.sh' $bench '$routing' $short $ctx \
        > logs/$job.log 2>&1 < /dev/null &)"
      log "$short: started $job on $host with $n agents (temperature $temp, top_p $topp, reasoning_effort $effort)"
    fi
    started+=("$host $job")
  done
  sleep 120
  local hj
  for hj in "${started[@]}"; do read -r host job <<< "$hj"; wait_job "$host" "$job"; done
  [[ $window != 0 ]] && test_window "$short" "$gpus" "$window"
  if [[ $undeploy == 1 ]]; then "${CP[@]}" undeploy "$short" >> orchestrate.log 2>&1; log "$short: undeployed"; sleep 90; fi
  log "$short: run done"
}

run_lane() { # FILE with one command per line
  local cmd
  while read -r -a cmd <&3; do
    case ${cmd[0]} in
      run) run_model "${cmd[@]:1}" ;;
      wait-job) wait_job "${cmd[1]}" "${cmd[2]}" ;;
      undeploy) "${CP[@]}" undeploy "${cmd[1]}" >> orchestrate.log 2>&1; log "${cmd[1]}: undeployed" ;;
      *) log "unknown schedule command: ${cmd[*]}" ;;
    esac
  done 3< "$1"
}

run_stage() { # lane files of one stage
  local f pids=()
  for f in "$@"; do run_lane "$f" < /dev/null & pids+=($!); done
  wait "${pids[@]}"
}

log "schedule $SCHEDULE started"
stage=0; lanes=(); tmp=$(mktemp -d)
while read -r lane rest || [[ -n ${lane:-} ]]; do
  [[ -z ${lane:-} || $lane == \#* ]] && continue
  if [[ $lane == join ]]; then
    [[ ${#lanes[@]} -gt 0 ]] && run_stage "${lanes[@]}"
    stage=$((stage + 1)); lanes=(); continue
  fi
  f="$tmp/$stage-$lane"; [[ -f $f ]] || lanes+=("$f"); echo "$rest" >> "$f"
done < "$SCHEDULE"
[[ ${#lanes[@]} -gt 0 ]] && run_stage "${lanes[@]}"
rm -r "$tmp"
log "schedule $SCHEDULE done"
