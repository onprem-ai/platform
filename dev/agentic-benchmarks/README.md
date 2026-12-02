# Agentic benchmarks: the coding bundle

The harness that measures how well a deployed model works as a coding agent, and writes the result as an
agentic benchmark file (`benchmarks/<date>-agentbench-coding.yaml`) for the model's card in the deployment
catalog. The method, the file format and the reasons behind both are the proposal
`docs/proposals/agentic-accuracy-benchmarks.md`; the schema is
`planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/v1.0.0/agentic-benchmark.schema.json`.

The coding bundle has three benchmarks. Every task gets one attempt, through the API gateway, with the same
harness versions, task lists and task order for every model:

| Benchmark id | Job key | Tasks | Agent | Task list |
|---|---|---|---|---|
| `terminal-bench-subset40/1.0.0` | `tb` | 40 of Terminal-Bench 2.0 | terminus-2 (Harbor 0.27.0) | `tasks/terminal-bench-subset40.txt` |
| `swe-bench-polyglot60/1.0.0` | `swep` | 60: 12 each of Python, JavaScript, Rust, Go, Java | mini-swe-agent 2.4.6 | `tasks/swe-bench-polyglot60.tsv` |
| `aider-polyglot-pass1/1.0.0` | `aider` | 225 Aider Polyglot exercises, pass@1 | aider-chat 0.86.2 | all tasks of the dataset |

The job key names a job (`<key>-<short>`, for example `swep-coder210`), so it has no `-` of its own;
`swep` is SWE-bench polyglot.

SWE-bench Verified Mini (`swe-bench-verified-mini/1.0.0`, job key `swe`, 50 Python tasks) ran in the first
comparison and is no longer part of the bundle: SWE-bench polyglot covers Python with 12 tasks of SWE-bench
Verified next to four other languages. `tasks/swe-bench-verified-mini.txt` and the `swe` entry of
`control/write_agentbench.py` stay, for the result files of those runs.

`tasks/terminal-bench-categories.json` and `tasks/terminal-bench-timeouts.json` hold each Terminal-Bench task's
category (the file's `group`) and its own agent time limit. The polyglot60 list is chosen by
`host/select_polyglot60.py` (seeded, round-robin over each language's repositories; its docstring has the rule);
`tasks/swe-bench-polyglot60-broken.tsv` lists the tasks it skips and why.

## Layout

| Directory | Runs on | What |
|---|---|---|
| `host/` | the harness host (Linux, Docker, Harbor) | `run_job.sh` (one Harbor job), the usage proxy, `ipmap.sh`, `memwatch.sh`, the Aider agent, `trial_export.py`, `prepare_datasets.sh` |
| `control/` | where the schedule runs (best: the harness host) | `control_plane.py` (control plane), `orchestrate.sh`, `guard.sh`, `detach.py`, `refresh_data.sh`, `write_agentbench.py`, `validate_agentbench.py` |
| `tasks/` | both | task lists and Terminal-Bench tables |
| `schedules/` | `control/` | schedule files for `orchestrate.sh` |
| `models.json` | both | per model: card path, catalog, routing model id, GPUs, context, request limit, sampling |

## Prerequisites

- A control plane with an inference node, a control plane API key in a file, and an API gateway key for the
  models in a file.
- A harness host: Linux, Docker, Harbor 0.27.0 as a uv tool (`uv tool install harbor==0.27.0`), RAM for the task
  containers of 8 agents (`host/memwatch.sh` protects the host) and disk for the SWE-bench images (one per
  task). A second host can take the Aider jobs.
- A copy of this directory on the harness host, and a work directory there (jobs, datasets, logs, keys).
  Prepare the datasets once: `ACB_WORK_DIR=... host/prepare_datasets.sh --oracle`.
- `models.json` entries for the models to run (the card's sampling settings, its request limit).

Settings, all from the environment (nothing machine-specific is in the scripts):

| Variable | Used by | Meaning |
|---|---|---|
| `ACB_CP_URL`, `ACB_CP_KEY_FILE` | `control_plane.py`, `guard.sh` | control plane base URL, file with its API key |
| `ACB_INFERENCE_NODE_ID`, `ACB_GPU_UUIDS` | `control_plane.py` | the inference node, its GPU uuids in index order (comma separated) |
| `ACB_HOST_RAM_GIB` | `control_plane.py check-placement` | host RAM the running cards may book together |
| `ACB_CP_CONNECT_ADDRESS` | `control_plane.py` (optional) | connect to this address instead of resolving the URL's host name |
| `ACB_STATE_DIR` | `control/` | logs, state files, compose copies, pulled data |
| `ACB_HOST`, `ACB_HOSTS` | `orchestrate.sh`, `refresh_data.sh` | SSH alias of the harness host; all harness hosts |
| `ACB_REMOTE_DIR`, `ACB_REMOTE_WORK` | `control/` | this directory and the work directory on the harness hosts |
| `ACB_WORK_DIR` | `host/` | the work directory (the same as `ACB_REMOTE_WORK`) |
| `ACB_GATEWAY_URL` / `GATEWAY_URL` | `orchestrate.sh` / `run_job.sh` | API gateway base URL, without `/v1` |
| `GATEWAY_KEY_FILE` | `host/` | API gateway key file (default `gw-key` in the work directory) |
| `ACB_PROXY_PORT`, `UPSTREAM` | `orchestrate.sh`, `start_usage_proxy.sh` | usage proxy port; the gateway URL the proxy forwards to |
| `ACB_SSH_OPTS` | `control/` (optional) | extra ssh options, for example a control socket |

## Run one model

On the harness host, with the model deployed (`control/control_plane.py deploy coder210 0,1`, then `control_plane.py wait coder210`):

```sh
export ACB_WORK_DIR=~/agentic-benchmarks-work GATEWAY_URL=https://<api-gateway-address>
UPSTREAM=$GATEWAY_URL host/start_usage_proxy.sh 18081
cd $ACB_WORK_DIR && $OLDPWD/host/proxy_probe.sh deepseek-v4.1-flash-coder 18081
USAGE_PROXY=1 PROXY_PORT=18081 TEMP=1.0 TOPP=0.95 EFFORT=high N=6 setsid nohup \
  $OLDPWD/host/run_job.sh swep deepseek-v4.1-flash-coder coder210 204800 > logs/swep-coder210.log 2>&1 &
```

The sampling comes from the card (`models.json`). `EFFORT=none` sends no `reasoning_effort` (for a model without
one). Start `host/ipmap.sh` before Aider jobs and `host/memwatch.sh` on every harness host.

## Run a schedule

`control/orchestrate.sh SCHEDULE` runs runs: each deploys a model, start its jobs, wait, optionally hold the
deployment for another workstream's test (`test_window=MINUTES`, protocol below), undeploy. The grammar is at the top
of the script; `schedules/` has examples. Before each deploy it waits until the GPUs are free and the host RAM
the cards book fits (`control_plane.py check-placement`), and until every `OVERBOOK_WINDOW_*.request` in the state directory has its
`.done`. A job that already started is not started again, so a stopped schedule is started again with the same file.

```sh
python3 control/detach.py $ACB_STATE_DIR/orchestrate.out control/orchestrate.sh schedules/polyglot60-eight-models.txt
python3 control/detach.py $ACB_STATE_DIR/guard.out control/guard.sh
```

Test windows with another workstream: after a run with `test_window=30`, the orchestrator writes
`OVERBOOK_TEST_<card>.ready` (card, catalog revision, compose sha256, service id, routing model id, GPUs, deadline)
and undeploys at `OVERBOOK_TEST_<card>.done` or at the deadline. A workstream that needs the GPUs between runs
writes `OVERBOOK_WINDOW_<name>.request`; no run deploys until it writes `OVERBOOK_WINDOW_<name>.done`.

## Concurrency: at most 8 agents per replica

All jobs against one replica together run at most 8 agents, and never more than the card's request limit
(`request_limit`). With more, requests queue in the engine: agent times and Terminal-Bench timeouts measure the
queue, not the model, and the gateway's first-token deadline cuts requests (see Pitfalls). The agentbench file
records the most agents seen at once on the replica (`replica_agents_observed_max`) and the limit, so a reader
can check it.

## Settings sent to every benchmark, and settings_deviation

Every request carries the card's sampling: `temperature`, `top_p` and `reasoning_effort` (left out when the
model has none). terminus-2 and mini-swe-agent send them on every call. Aider does not by itself:
`host/aider_settings_agent.py` adds them to Aider's model settings (`AIDER_SETTINGS=1`, the default). Check the
first requests in the usage proxy log (`request_sampling`) before trusting it. When a run did not send the card's
settings (for example an Aider run with `AIDER_SETTINGS=0`), the result carries `settings_deviation` with the
values that were sent and the reason; `write_agentbench.py` writes it for every Aider result it builds.

## Token measurement: the usage proxy

The harness's own token counts miss part of the traffic (an agent that retries, a stream it abandons).
`host/usage_proxy.py` sits between the agents and the gateway, forwards every request unchanged (it holds no
key), and logs the engine's own usage report per request: one JSON line with time, client address, session,
model, status, the sampling the client sent, and prompt, completion, reasoning and cached tokens. A count the
response does not carry is null. Requests are matched to trials by the `X-Session-Id` header (terminus-2 and
mini-swe-agent) or by the task container's address at the time (Aider; `ipmap.sh`). A file gets
`token_source: gateway` when every job in it ran through the proxy (`ledger.jsonl`), `harness` otherwise.

## Write and validate the agentbench file

```sh
control/refresh_data.sh                     # pulls exports, ledgers, proxy and ipmap logs into ACB_STATE_DIR
python3 control/control_plane.py save-compose coder210 $ACB_STATE_DIR/compose-coder210.yaml   # the card the runs used
python3 control/write_agentbench.py --state-dir $ACB_STATE_DIR --out out coder210
uv run --with jsonschema --with pyyaml python control/validate_agentbench.py out/*.yaml
```

The file is named after its first task's start time. It holds what the control plane cannot derive: per task the
outcome, start and end, agent seconds, tokens, model calls; per run the settings, concurrency, retry policy and
token source. Commit it to the card's `benchmarks/` directory in the deployment catalog with a journal entry.

## Pitfalls

- **Run detached, on a machine that stays up.** A schedule started from an agent session or a laptop dies with
  it: one ended with its session and the comparison stood still for 3.5 hours. Start it with `control/detach.py`
  (or `setsid nohup` on Linux), ideally on the harness host. Stopped schedules start again where they were.
- **Aider sends its own sampling.** For a model it does not know, Aider 0.86.2 sends only `temperature: 0` (no
  `top_p`, no reasoning setting), whatever the run says. Use `aider_settings_agent.py`, check
  `request_sampling` in the proxy log, and record a `settings_deviation` when the card's settings were not sent.
  Greedy decoding can make a model generate until the client's 600 s timeout.
- **Aider's container names are lower case.** `ipmap.sh` records the trial from the container's compose project
  name, which Docker writes in lower case; Harbor's trial directory keeps capitals. Match trial names without
  case, as `write_agentbench.py` does, or most Aider trials get no gateway tokens. Match addresses only
  within one harness host: every host's task containers use the same Docker subnet.
- **Four polyglot candidates call httpbin.org.** Their tests need the public httpbin service, and their reference
  solutions failed in the task container (`tasks/swe-bench-polyglot60-broken.tsv`). Run the oracle check
  (`prepare_datasets.sh --oracle`) after any change to the list.
- **Host RAM when two models share the host.** Each card books host RAM (`host_bytes` in its `ai-deploy.yaml`);
  two models on one inference node must fit together. `control_plane.py check-placement` checks it before a deploy and
  `control/guard.sh` undeploys every benchmark model before the host runs out.
- **The gateway's first-token deadline.** The API gateway cuts a request that has not produced its first token
  within 10 s. With more agents than the replica serves at once, queued requests hit it and fail as
  `ServiceUnavailableError`: keep within 8 agents and the request limit, and repeat such trials once with
  `host/retry_errors.sh` (the file records `harness_retries: 1`).
- **A card that changes mid-comparison gets its own result file.** An agentbench file has one
  `compose_sha256`. When a card changed between two runs of the same model, write the later run with
  `write_agentbench.py --benches ... --compose <the run's compose file>` into a file of its own; the orchestrator
  saves each run's compose as `compose-<short>-<sha>.yaml`.
