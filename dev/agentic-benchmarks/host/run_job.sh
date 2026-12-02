#!/usr/bin/env bash
# run_job.sh BENCH ROUTING_MODEL_ID SHORT CONTEXT_TOKENS: one Harbor job against a model behind the API gateway.
#   BENCH: tb    Terminal-Bench 2.0, the 40 tasks of tasks/terminal-bench-subset40.txt, agent terminus-2
#          swep  swe-bench-polyglot60, tasks/swe-bench-polyglot60-ids.txt, mini-swe-agent 2.4.6
#          aider Aider Polyglot, all 225 tasks, aider-chat 0.86.2
# The job is jobs/BENCH-SHORT[JOB_SUFFIX] in ACB_WORK_DIR; one line per job is appended to ledger.jsonl there
# (agents, retry, usage proxy), which write_agentbench.py reads.
# Environment:
#   ACB_WORK_DIR   work directory: jobs/, datasets/, logs, the gateway key (required)
#   GATEWAY_URL    API gateway base URL, without /v1 (required)
#   GATEWAY_KEY_FILE  file holding the API gateway key (default ACB_WORK_DIR/gw-key; read, never printed)
#   TEMP, TOPP, EFFORT  sampling sent to the model (EFFORT=none sends no reasoning_effort)
#   N              agents at once (Harbor -n)
#   USAGE_PROXY=1, PROXY_PORT  route through host/usage_proxy.py on that port (per-request token log)
#   AIDER_SETTINGS  1 (default): aider_settings_agent.py sends the run's sampling; 0: Harbor's plain Aider agent,
#                  which lets Aider send its own default for an unknown model (temperature 0, nothing else)
#   TASKS_FILE     limit the job to the listed tasks; JOB_SUFFIX names a retry job (BENCH-SHORT-r1)
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); TASKS="$HERE/../tasks"
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}" "${GATEWAY_URL:?set GATEWAY_URL}"
cd "$ACB_WORK_DIR"
BENCH=$1; MODEL=$2; SHORT=$3; CTX=$4
GW="$GATEWAY_URL/v1"
# Through the usage proxy: the harness host reaches it on 127.0.0.1, task containers on the docker0 address;
# terminus-2 and mini-swe-agent tag their requests with the trial's session id in X-Session-Id.
GWC="$GW"; SID=()
if [[ "${USAGE_PROXY:-0}" == 1 ]]; then
  : "${PROXY_PORT:?set PROXY_PORT with USAGE_PROXY=1}"
  GW="http://127.0.0.1:$PROXY_PORT/v1"
  GWC="http://$(ip -4 addr show docker0 | grep -o 'inet [0-9.]*' | cut -d' ' -f2):$PROXY_PORT/v1"
  SID=(--ak 'session_id_headers=["X-Session-Id"]')
fi
KEY=$(cat "${GATEWAY_KEY_FILE:-$ACB_WORK_DIR/gw-key}")
JOB="$BENCH-$SHORT${JOB_SUFFIX:-}"
if [[ -e "jobs/$JOB" ]]; then echo "jobs/$JOB exists: a job name is used once (JOB_SUFFIX names a retry)" >&2; exit 2; fi
python3 -c 'import json,sys,time; print(json.dumps({"job": sys.argv[1], "n": int(sys.argv[2]), "retry": sys.argv[3] != "", "usage_proxy": sys.argv[4] == "1", "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}))' \
  "$JOB" "${N:?set N}" "${JOB_SUFFIX:-}" "${USAGE_PROXY:-0}" >> ledger.jsonl
EFF=(); [[ "${EFFORT:-high}" != none ]] && EFF=(--ak "reasoning_effort=${EFFORT:-high}")
REG="{\"openai/$MODEL\":{\"max_tokens\":32768,\"max_input_tokens\":$CTX,\"input_cost_per_token\":0,\"output_cost_per_token\":0,\"litellm_provider\":\"openai\",\"mode\":\"chat\"}}"
tasks() { INC=(); while read -r t; do [[ -n "$t" ]] && INC+=(-i "$t"); done < "${TASKS_FILE:-$1}"; }
case "$BENCH" in
  tb)
    tasks "$TASKS/terminal-bench-subset40.txt"
    OPENAI_API_KEY=$KEY harbor run -p datasets/terminal-bench "${INC[@]}" -a terminus-2 -m "openai/$MODEL" \
      --ak "api_base=$GW" "${SID[@]}" --ak "temperature=${TEMP:-1.0}" --ak "llm_call_kwargs={\"top_p\":${TOPP:-0.95}}" "${EFF[@]}" \
      --ak "model_info={\"max_input_tokens\":$CTX,\"max_output_tokens\":32768,\"input_cost_per_token\":0,\"output_cost_per_token\":0}" \
      -n "$N" --memory limit -o jobs --job-name "$JOB" ;;
  swep)
    tasks "$TASKS/swe-bench-polyglot60-ids.txt"; DS=datasets/swe-polyglot60
    harbor run -p "$DS" "${INC[@]}" -a mini-swe-agent -m "openai/$MODEL" \
      --ak version=2.4.6 "${EFF[@]}" --ak "litellm_model_registry=$REG" \
      --ak "config={\"model\":{\"model_kwargs\":{\"temperature\":${TEMP:-1.0},\"top_p\":${TOPP:-0.95}}}}" \
      --ae "OPENAI_API_KEY=$KEY" --ae "OPENAI_API_BASE=$GWC" --ae "OPENAI_BASE_URL=$GWC" "${SID[@]}" \
      -n "$N" --memory limit -o jobs --job-name "$JOB" ;;
  aider)
    AGENT=aider
    if [[ "${AIDER_SETTINGS:-1}" == 1 ]]; then
      AGENT=aider_settings_agent:AiderWithSettings; export PYTHONPATH="$HERE${PYTHONPATH:+:$PYTHONPATH}"
      ACB_AIDER_EXTRA_PARAMS=$(python3 -c 'import json,sys; t,p,e=sys.argv[1:]; d={"temperature":float(t),"top_p":float(p)}; e!="none" and d.update(extra_body={"reasoning_effort":e}); print(json.dumps(d))' "${TEMP:-1.0}" "${TOPP:-0.95}" "${EFFORT:-high}")
      export ACB_AIDER_EXTRA_PARAMS
    fi
    INC=(); [[ -n "${TASKS_FILE:-}" ]] && tasks "$TASKS_FILE"
    harbor run -p datasets/aider-polyglot "${INC[@]}" -a "$AGENT" -m "openai/$MODEL" --ak version=0.86.2 \
      --ae "OPENAI_API_KEY=$KEY" --ae "OPENAI_API_BASE=$GWC" \
      -n "$N" --memory limit -o jobs --job-name "$JOB" ;;
  *) echo "unknown bench $BENCH (tb, swep, aider)" >&2; exit 2 ;;
esac
