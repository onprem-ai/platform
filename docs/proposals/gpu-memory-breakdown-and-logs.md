# GPU memory breakdown, and reading logs like a file

Status: accepted (2026-11-08, the two bookings 2026-11-09). Phase 1 is
implemented: the two GPU memory bookings, the measured GPU memory at the peak and its
checks, `logs/list` and `logs/read` over the logs the control plane
keeps, the permission `inference-node-logs:read`, and the `measure-gpu-memory` skill.
Phases 2 to 4 wait for their own work; `control-plane-logs:read` and `access-logs:read`
arrive with the logs they open (phase 4), because a permission no route asks for grants
nothing.

## Why

- **A profile's GPU memory is one number.** `hardware.gpu.memory_bytes_per_device` says
  how much a replica books on each GPU, and nothing about what the engine does with it.
  A user who sees "55 GiB" cannot tell how much of it is weights, how much KV cache, and
  how much a smaller booking would cost. The catalog journals hold these numbers, by
  hand and in different words.
- **One number cannot be both what the engine is told and what the replica holds.**
  Engines take more than they are told under load: vLLM told 83.58 GiB held 86.3 GiB at
  its peak, whatever the booking
  ([`261109-engines-exceed-their-gpu-memory-budget.md`](../learnings/261109-engines-exceed-their-gpu-memory-budget.md)).
  A booking equal to the engine's option lets the replica hold more than it booked.
- **The agent cannot search a log.** `console-log-streams/read-archive` answers the last
  2 MiB of a log as one text. The DevOps agent cuts every tool answer at 64,000
  characters and keeps its start, so the end of a long engine log (where vLLM prints its
  KV cache size, and where a failed run says why) is lost. Nothing narrows the read.
- **Most logs are out of the API's reach.** Of the logs that explain a failure at a
  customer's site, only the operation logs the control plane keeps are readable: a
  running replica's output reaches only a browser that follows it live, and the
  inference node's journals and the control plane's own service logs not at all. The
  DevOps agent is support's best help on a machine support cannot reach, and it can
  only read what the API reads.

## Decisions

1. **The measured breakdown lives under `runtime`.** It describes how the engine used the
   booked memory, and every part of it changes with the engine's options in the compose
   file; `hardware` says what a machine must have, `model` what the model is anywhere.
2. **Its name says it is a measurement.** `runtime.measured_gpu_memory_bytes_per_device`
   and `runtime.measured_kv_cache_tokens_per_replica`. Without `measured_`, every cold
   reader took the values for engine settings.
3. **Five fixed keys, one flat level, each optional:** `model_weights`, `drafters`,
   `cuda_graphs`, `runtime_overhead`, `kv_cache`. A free label set drifts
   (`kv`, `kv_cache`, `KV Cache`); a nested one gives two sums that must agree. No
   `unused`: the headroom is the hardware booking minus the peak, computed, not stored.
4. **Optional, with a hint when missing.** A profile without a measurement leaves the
   block out; the checker answers a hint. A profile with it is held to rules: the parts
   add up to the peak, which stays at or below `memory_bytes_per_device` (a warning when
   it does not), and `kv_cache` and the token count come together.
4a. **Two bookings.** `hardware.gpu.memory_bytes_per_device` (required, unchanged) is the
   hardware booking: what the replica holds. `runtime.engine_memory_booking_bytes_per_device`
   (optional) is the engine booking: what the engine is told; the engine's option is
   checked against it, and computed from it at deploy once that is built. Without
   it, the option is checked against the hardware booking, as before.
4b. **Measured at the peak, while benchmarked.** At rest the replica held 3.2 GiB less
   than at its peak. The run that measured it is named by the benchmark file and the
   journal entry of the same commit, never by a field.
5. **The agent measures, a skill tells it how.** `measure-gpu-memory` names the facts to
   find in the engine's start-up log and the format to write; the agent reads the log
   and does the matching. Engines word their lines differently and change them between
   versions; a person-like search is more resilient than a parser per engine.
6. **One read operation for every log, with the options of grep, head and tail.**
   `POST /api/v1/logs/list` answers the logs there are, like `ls /var/log`;
   `POST /api/v1/logs/read` reads one, filtered. The options are named after the tools
   every operator knows. Later sources add a kind of log, never a parameter. The console
   log window's whole-log reads move into the same area (`logs/read-archive`,
   `logs/download-archive`): one area for every log, and one MCP tool pair.
7. **Log permissions follow where a log is kept, with personal data apart.**
   `inference-node-logs:read`, `control-plane-logs:read`, `access-logs:read`. Topics
   (inference, networking, system) failed the cold read: a reader looks for a log by
   where it is written, and many logs fit two topics or none.
8. **A log store is a later, separate decision.** The control plane's own service logs
   need one, because no control-plane backend instance holds them all. VictoriaLogs is
   the candidate (the family of the VictoriaMetrics already run, one binary). It is a
   new state component and a decision of its own.

## The two GPU memory bookings and the measured peak

```yaml
hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    count: 1
    memory_bytes_per_device: 94489280512            # hardware booking: 88 GiB
runtime:
  engine: vllm
  compose: compose.yaml
  engine_memory_booking_bytes_per_device: 90194313216   # engine booking: 84 GiB
  measured_gpu_memory_bytes_per_device:             # at the peak, while benchmarked
    model_weights: 23761906565
    cuda_graphs: 762356695
    runtime_overhead: 5599983043
    kv_cache: 62513248993
  measured_kv_cache_tokens_per_replica: 1671168
```

| Key | What it holds |
|---|---|
| `model_weights` | the model's weights loaded on the GPU (its share under tensor parallelism); a drafter inside the main weights' files counts here |
| `drafters` | every speculative-decoding drafter together whose memory can be told apart: its weights, its own KV cache and buffers |
| `cuda_graphs` | the captured CUDA graphs |
| `runtime_overhead` | the activation peak, the CUDA context, communication buffers (NCCL), and what the engine took beyond its booking |
| `kv_cache` | the KV cache pool the engine allocated (Mamba and linear-attention state included) |

- Every value is a whole number of bytes above zero, measured at the peak on a running
  replica of the profile as it is written, while it was benchmarked. A part the profile
  does not have is left out, never 0.
- The parts add up to the peak. The headroom (hardware booking minus the peak) and the
  overshoot (the peak minus the engine booking) are computed from the fields.
- With more than one GPU, the block holds the GPU that uses the most memory.
- `measured_kv_cache_tokens_per_replica` counts the whole replica, across its GPUs, as
  the engine reported it ("GPU KV cache size: N tokens" in vLLM).
- It configures nothing. A change to the compose file needs a new measurement in the
  same commit.

### Checks

| Rule | Severity | When |
|---|---|---|
| `runtime.measured-gpu-memory-missing` | hint | the profile runs on a GPU and has no measured block |
| `runtime.measured-gpu-memory-sum` | warning | the measured peak is above `hardware.gpu.memory_bytes_per_device`, or the block is present and the profile names no GPU |
| `runtime.engine-memory-booking` | warning | the engine booking is not below the hardware booking |
| `replica.engine-gpu-memory` | warning | the engine's share comes out at another amount than the engine booking (the hardware booking without one) |
| schema | error | `kv_cache` without the token count, or the token count without `kv_cache` |

A peak above the booking never blocks a deploy: it is information, and the checker's
error means "a deploy as written cannot work".

## Reading logs

### `POST /api/v1/logs/list`

```text
Request:  { inference_node_id?: uuid, inference_service_replica_id?: string,
            kind?: inference-service-replica-deployment | node-software-update |
                   verification-run | model-image-cleanup,
            since?: RFC 3339 with offset (the operation's start), limit?: int }
Response: { logs: [ { log: <selector for logs/read>, kind, title, description,
                      inference_node_id, inference_service_replica_id,
                      log_starts_at, log_ends_at, outcome,
                      readable: bool, unreadable_reason } ] }
```

The newest first. A log with no kept copy is listed with `readable: false` and the
reason, so the answer never hides that a log existed.

### `POST /api/v1/logs/read`

```text
Request:
  log            { console_log_stream_id }       (phase 1; later kinds below)
  pattern        regular expression               like grep -E
  ignore_case    bool = false                     like grep -i
  invert_match   bool = false                     like grep -v
  context_lines  int = 0, at most 50              like grep -C
  head_lines     int, at most 2000                like head -n
  tail_lines     int, at most 2000                like tail -n; not with head_lines
  after_line_number int                           continue after this line, like paging in less
Response:
  lines: [ { line_number, output_source, text, is_match } ]
  matched_line_count, scanned_line_count, truncated, truncation_reason,
  log_starts_at, log_ends_at
```

- **Order:** the pattern selects the matching lines (every line without a pattern);
  `head_lines` or `tail_lines` keep the first or last N of them; `context_lines` adds
  up to N lines around each kept match. `pattern: "error", tail_lines: 20` is
  `grep error | tail -n 20`.
- **Limit:** at most 2000 lines and 256 KiB of text per answer; beyond that the answer
  is cut, `truncated` is true and `truncation_reason` names the next step (a narrower
  pattern, or `after_line_number`).
- **Secrets** were removed on the inference node before a line was kept, so a pattern
  never matches a secret.
- **The pattern** is a regular expression (Python syntax, the `regex` package) with a
  time limit per line; one that takes too long is refused with the reason. A pattern
  that does not compile is refused with the compiler's message.
- **Counts:** `matched_line_count` counts every selected line, also those `head_lines`,
  `tail_lines` or the answer's limit left out, like `grep -c`; the read always scans the
  whole log for it.
- **Time windows** (`since`, `until`) arrive with phase 2: the lines of the logs the
  control plane keeps today carry no time of their own, and the operation does not
  pretend they do.

### Permissions

| Permission | Logs | Personal data | Roles |
|---|---|---|---|
| `inference-node-logs:read` | everything on an inference node: the model engines' output, the operation logs (deployment, software update, verification run, model image cleanup), and from phase 3 the inference node's own service, its kernel log, Docker and the GPU driver services | none expected; engines log no prompts unless a profile turns that on | administrator, operator, viewer |
| `control-plane-logs:read` | the control plane's own services (phase 4) | little | administrator, operator, viewer |
| `access-logs:read` | who signed in and who sent which request: the sign-in service, the API gateway's and the edge proxy's request logs (phase 4) | user names, client IP addresses, API key names | administrator, viewer; an operator does not hold it, the way it does not hold the audit log |

`inference-node-logs:read` replaces `console-log-streams:read` everywhere: the kept log's
read and download, following a replica's output, and the live channel; and
`inference-node-logs:write` replaces `console-log-streams:write` (stopping another
account's follow). One name for one concept: those are all inference node logs. A stored
control plane API key scope is renamed by migration 0117.

A key made for the support team gets the first two scopes; it reaches `access-logs:read`
only when the customer adds it.

## The `measure-gpu-memory` skill

The steps, in `agent-skills/measure-gpu-memory/SKILL.md`; the detail of each engine's
lines in `docs/guides/models-and-deployments/measuring-gpu-memory.md`:

1. Agree on the plan with the operator: the profile, a copy or draft with its own model
   name, a test service and GPUs.
2. Load: deploy the test service and wait until it is ready.
3. Benchmark it, and read the replica's measured GPU memory every half minute while the
   benchmark runs: the highest value is the peak.
4. Find its deployment log with `logs/list`, and search it with `logs/read`: the
   weights, the CUDA graphs, the KV cache memory and its tokens, the engine's budget.
5. Work out the parts: `runtime_overhead` is the peak minus the others; a drafter folded
   into the weights stays in `model_weights`, and the journal says so.
6. Compare the peak with the hardware booking: above it, propose raising the booking.
7. Write the block, the benchmark file and the journal entry, check, commit, undeploy.

## Phases

1. **This change.** The block, its checks, the three permissions and the rename,
   `logs/list` and `logs/read` over the logs the control plane keeps, the skill and its
   guide.
2. **A running replica's recent output, read once.** Built: `logs/read` with `log`
   `{inference_service_replica_id}`, the newest lines or those of a time window, each with
   its time. It extends `HostLogReadRequest` and not `ConsoleLogFollowRequest`: a live
   follow drops lines a slow connection cannot take and cuts a line at 500 characters,
   and an inference node of an earlier release would start a follow instead of refusing.
   Still to come: the output of a process that crashed and was replaced (like
   `kubectl logs --previous`).
3. **The inference node's journals:** the lifecycle manager, root programs, the kernel
   by boot (`journalctl -b -1`), Docker, `nvidia-persistenced`, `nvidia-fabricmanager`,
   time sync. A fixed list of units, read by the inference node, redacted there. Reading
   the kernel log and other units needs a privilege decision. Built: the lifecycle
   manager's own service, the kernel log across boots and the out-of-memory daemon
   (earlyoom, systemd-oomd), as `log: {inference_node_id, host_log}` of `logs/read` with
   `since` and `until` (`HostLogReadRequest` on the management stream). The node reads
   them as its service account, which needs the `systemd-journal` group; without it the
   read is refused with that cause. Root programs, Docker and the NVIDIA services are
   still to come.
4. **The control plane's service logs and the access logs**, through a log store
   (Decision 8).

## The cold reads

Each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| Breakdown in four places: `runtime.gpu_memory_bytes_per_device`, `hardware.gpu.memory_breakdown_bytes_per_device`, `model.memory_bytes_per_device`, `runtime.gpu_memory_breakdown_bytes_per_device` | All read the per-GPU split of the booking. Readers expected a launcher to pass the values to the engine; editing `kv_cache` would change the engine. Under `model`, the same name as the booking read as one thing. | Fails in every place. The section did not change the reading, the name did. |
| `runtime.measured_gpu_memory_bytes_per_device`, flat, `drafters` / `drafter`; nested `measured_gpu_memory: {bytes_per_device, ...}` | All tasks right: an edit to `kv_cache` is refused or ignored, more KV cache needs the booking, the compose file and a new measurement, tokens count the replica. `drafters` asked "one or several?"; the nesting added nothing. | Passes with gaps. Flat, plural, defined as every drafter together. |
| The measured name under `hardware.gpu` and under `runtime`, two readers each | Identical readings; under `hardware` one reader saw a split of the requirement, under `runtime` one tied it to the compose file. All asked how a stale measurement shows. | Passes in both; `runtime` on the design reason (Decision 1). Staleness is a rule of the format, as for `benchmark`. |
| Block with `headroom`, and with `unused`, schema descriptions shown | Both right. `headroom` read as a margin someone chose; `unused` as left over. | Passes with a gap: named `unused`; dropped later, below. |
| The engine booking named `runtime.engine_memory_bytes_per_device`, `runtime.engine_memory_booking_bytes`, `runtime.engine_memory_booking_bytes_per_device`, two readers each | All read the engine's budget, for the vLLM flag. Without `_per_device` both asked "per GPU or per replica?". All six read `hardware.gpu.memory_bytes_per_device` as the GPU's size, and most expected the measured parts to fit inside the engine booking. | `engine_memory_booking_bytes_per_device` passes. The hardware field keeps its name; its description calls it the hardware booking, and both descriptions say why there are two. |
| The final pair with descriptions, the block at the peak without `unused`, two readers | All tasks right: placement by the hardware booking, the flag from the engine booking, use above the hardware booking alerts, headroom and overshoot computed correctly, a higher peak raises the hardware booking. Asked which GPU with several, whether the sum rule is enforced, what an alert does, why the overshoot has no field. | Passes with gaps, closed in the descriptions. |
| `logs/read`, first shape | Right: read-only. Asked the order of pattern and tail, how to find a log id, whether matching runs before secrets are removed, what happens with an offline node. | Passes with gaps: the order is written in the description, secrets are removed before a line is kept, and `logs/list` finds the logs. |
| `logs/list` with `logs/read`, two readers | Both right on every task, both computed at most 140 lines for `error`, tail 20, context 3. Asked for the lines of a crashed process, how to continue a cut answer, and whether one permission is too wide. | Passes with gaps: `after_line_number`; a crashed process's lines in phase 2; the three permissions. |
| Log permissions by topic: `inference-logs`, `networking-logs`, `system-logs`, two readers | Many tasks fit two scopes or none: the node's own service log, the control plane side of a connection, single sign-on, the API gateway. | Fails. |
| By source: `model-logs`, `inference-node-logs`, `control-plane-logs`, two readers | Better; single sign-on, the API gateway and the model/node boundary were guesses. | Fails at the edges. |
| By source with personal data apart: the three permissions above, two readers | Nine tasks, all right; both would withhold `access-logs:read` from support by default. Asked whether model output holds prompts. | Passes with a gap, closed in the description. |
| The logs area as built, the MCP tool `logs_read` with `list`, `read` and `read_archive`, two readers | Both right on every task: read-only; the KV cache line through `list` then `read` with a pattern; a failed cleanup's last 30 lines with `tail_lines`; a count from `matched_line_count`; a long log in parts with `after_line_number`; live output of the last minutes not reachable. Both would never search with `read_archive`. Asked: a filter by kind, whether a deployment log ends when the replica is ready, whether `since` compares the start, how context counts toward head, tail and the limit, how `after_line_number` and `tail_lines` combine, the regex dialect, `invert_match` without a pattern. | Passes with gaps, each closed in the interface: `list` takes `kind`; the deployment log's description says it ends when the replica is ready; `since` says "started"; `context_lines`, `after_line_number` and `pattern` say how they count and which syntax works; `invert_match` without a pattern is refused. `read_archive` keeps its flat id: it is the console log window's read, and its description sends a search to `read`. |
| `HostLogReadRequest`, `HostLog` and `HostLogReadResult`, the proto excerpt | Right: a remote `journalctl --since --until` for one of three logs, read-only, nothing stored; picked the kernel log, the OOM daemon log and the service log for the three tasks, and read `cropped` as the oldest lines left out. Asked the node's own bounds, the read time limit, whether redaction keeps process ids and names. | Passes with gaps, closed in the comments: 10000 lines and 2 MiB, 30 seconds, a wide window can crop the event out, process ids and names kept. |
| `logs/read` with `log: {inference_node_id, host_log}`, `since`, `until` | Right: reads a machine log through the node's connection, never kept; wrote correct bodies for the kernel's kills in a window, the service's last 50 lines with `tail_lines`, and a deployment log by `console_log_stream_id` without `since`. Asked whether the pattern runs before or after the node's cap, whether `after_line_number` pages a host log, whether a call is audited. | Passes with gaps, closed in the descriptions: `until` and `truncation_reason` say the pattern runs on the newest lines the node answered; `line_number` says paging needs the same `since` and `until`. It is a read and, like every read, not audited. |
