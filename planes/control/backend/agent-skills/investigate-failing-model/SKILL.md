---
name: investigate-failing-model
description: >-
  Find out why a deployed model does not serve, fails requests, answers wrongly, or is
  slow: its replicas' stages and reasons, error reports, logs, containers, GPU processes,
  metrics and capability tests, then the likely cause and the next step. Use when the
  operator says a model is down, unavailable, degraded, failing, stuck deploying, slow,
  giving errors, or that its tool calls, streamed answers or picture input do not work.
metadata:
  task: a model that fails or is slow
---

What each replica stage and availability means is in docs:guides/models-and-deployments/deploying-models.md
("After you deploy"). Read it first when a stage is unclear.

## 1. Where it stands

- `inference_services_read`, operation `overview` (or `inference_services_read`,
  operation `get` for one service): each replica's stage, its reason, and its error
  report id when it has one.
- When it was not operational, by the control plane's test requests: `service_uptime_read`,
  operation `overview`; what happened then (outages, lost connections, GPU alerts, deploys):
  `service_uptime_read`, operation `timeline_events`.
- Open alerts on its inference nodes and GPUs: `alerts_read`, operation `active`. For a
  firing alert, follow the skill `triage-alert`.
- When clients say it does not answer: whether their requests reach the API gateway, and
  how they end: refused, left by the client, or failed in the engine. Read `usage_read`, operation
  `gateway_unsuccessful_requests_timeline`. What each reason means and who acts on it:
  docs:guides/inference-api/api-overview.md ("Every request without a usable answer").
  A client's own reason (a wrong key, a wrong model name, a prompt that is too long) is
  not a defect of the model.

## 2. What the control plane recorded

- Error reports for the model's service and replicas: `error_reports_read`, operation
  `search`, then `error_reports_read`, operation `detail` for one report.
- When its replicas started, failed or stopped, removed ones included:
  `inference_services_read`, operation `replica_events_search`.
- What changed just before it broke, and who did it: the deploys and redeploys in
  `service_uptime_read`, operation `timeline_events`; everything else in `audit_log_read`,
  operation `search`.
- After a deploy or redeploy, what is different in its files: `inference_services_read`,
  operation `deployed_profiles_get`, of a replica that failed, compared with one that
  worked. Replicas that are removed count too.

The cause in an error report is the platform's conclusion. Start with it, and act on it when
the evidence beside it fits. Look further only when something contradicts it, evidence is
missing or was not read, its fix did not help, or a mistake would be costly. Then read the
evidence itself (the engine's log, the kernel's lines, the events), not a second place that
repeats the conclusion. Stop when the next safe step is clear.

## 3. The replica itself

- Its log: the deployment log and the model's own output
  (docs:guides/models-and-deployments/model-logs.md says which is which). Find the deployment log with
  `logs_read`, operation `list`, and search it with `logs_read`, operation `read`, which
  filters like grep, head and tail (for example for error, Traceback or out of memory).
  Never read a long log whole. What the running replica prints now is the same operation,
  with the log named by the replica's id: its last lines, or those around the time of the
  failure.
- Its containers: `inference_nodes_containers_read`, operation `inspect`: state, exit
  code, Docker's memory kill mark (Docker misses kills), restarts. Exit code 137 = killed:
  for lack of RAM, or from outside. The failure's error report says which, from what it
  was concluded, and what could not be read.
- What runs on its GPUs: `inference_nodes_compute_devices_read`, operation
  `inspect_processes`. A process that is not the replica's may hold the GPU memory.
- Its load: `time_series_read`, operation `query`. Look the series names up first:
  `time_series_read`, operation `list_names`.

## 4. Slow, not down

- The overview says the profile was edited at deploy: read what was changed first
  (`inference_services_read`, operation `deployed_profiles_get`: a diff per file, also of a removed
  model, and against another deploy that worked). A
  smaller KV cache or context is a common cause of waiting requests.
- Requests that wait or are refused: docs:concepts/concurrency-and-overload.md.
- Long requests and time limits: docs:concepts/long-requests-and-timeouts.md.
- Which replica a request reached: docs:concepts/replica-routing.md.
- To measure speed, or to make it faster: the skill `optimize-model`.

## 5. Serving, but the answers are wrong

When clients get answers that their code cannot use (a tool call that arrives as text, a
tool choice setting the model ignores, streamed tool calls a client merges, a picture not seen,
template tokens in the text):

- Run the capability tests (`inference_services_change`, operation
  `capability_tests_run`), once per reasoning mode: pass or fail per case, with what the
  model answered (docs:guides/models-and-deployments/capability-tests.md). They send test
  requests to the serving model: tell the operator before you run them.
- When only some requests fail and the service has several replicas, run them against each
  replica (name the replica's id as the target, not the service's) to find the one that
  differs.
- A failed case names the defect: the guide's "When a case fails" says where its fix lives
  (the engine image, a parser, the chat template). The fix is a change to the deploy
  profile: the skill `optimize-model` works in a draft.
- Every case passes and the defect is real: the set has a gap. Write down the smallest
  request that shows it, and offer to report it (the guide's "When the set misses a
  defect").

## 6. Answer

- What fails, where (by the control plane's ids), since when, and the evidence.
- The likely cause, how sure you are, and what would confirm it.
- When the platform named a wrong cause: say so, with the evidence against it, and offer to
  report it as a defect of the platform.
- The next step. A step in the control plane (retry or restart a replica, redeploy,
  move the model to other GPUs) runs only after the operator confirms. A step on the
  machine itself is the operator's: say so.
