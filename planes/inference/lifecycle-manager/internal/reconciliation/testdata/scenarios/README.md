# Replica reconciler scenarios

Each file here describes the replica reconciler's behavior at its boundary:
what it is given (a desired state, what the container runtime, the engine
runtime, the health probe, the artifact loops and the GPU sample report,
and the passage of time) and what it does in answer (the phases it
reports, the events it records, the container runtime and engine runtime
calls it makes, the rows it persists, the error reports it writes).
Nothing in a scenario names an internal field, a lock, or a goroutine:
`scenario_runner_test.go` is the runner, the one place that maps a scenario
onto the reconciler's seams.

## File shape

```yaml
plans:                      # deployment plans, named, shared by the file's scenarios
  single-engine:
    compose: |              # compose.yaml, verbatim
      services: ...
    marker: |               # ai-deploy.yaml, verbatim; omitted means the plan has none
      runtime: ...
    images:                 # the model images the compose file runs
      - id: registry.example/vllm-openai:v1
        digest: sha256:aaaa...
    weights: [onprem-ai/model-a]   # the model weight directories it mounts
    held: true              # whether the node holds the plan's files at the start (default true)

scenarios:
  - name: a-container-replica-reaches-ready
    known_defect: <the issue's URL>   # optional, see below
    node: {...}             # optional, see below
    steps: [...]
```

A scenario with `known_defect` pins the intended behavior of a defect
reported in that issue, which the current reconciler does not meet yet.
The runner skips it by default, naming the issue, and runs it when
`KNOWN_DEFECTS=1`, where it fails until the fix lands. The fix removes the
key in the same change.

## Node

```yaml
node:
  container_runtime: true   # default true; false is a direct-process node
  hardware_sample: true     # default true; false starts without a GPU inventory
  gpus:                     # the GPUs the hardware sample reports
    - uuid: GPU-abc
      used_bytes: 0         # omitted means the sample did not measure it
  engines:                  # the engines this node answers for (its registry),
    - INFERENCE_ENGINE_LLAMA_SERVER   # as the contract engine names; omitted
    - INFERENCE_ENGINE_MLX_LM         # means every registered direct-process engine
```

The engine registry names which engines the node offers to run as host
processes, with a fake engine process behind each. The engines a scenario
names decide what the fake engine runtime answers for; a launch of an
engine the registry does not name is refused by the engine runtime.

## Steps

Every step is a mapping with exactly one key. After every step that is not
an expectation, the runner **settles**: it lets the reconciler run until
every piece of its work is blocked on time passing or on another input.
Time never passes on its own; only `advance` moves it. The reconciler under
test polls its waits (dependencies, deployment plan arrival, log-phase
markers) every second; health checks keep their own cadence.

When the steps end, the runner tears the node down: it releases every
hold, clears every injected failure and applies an empty desired state,
so every replica is removed and no transition outlives the scenario.

A step that never finishes (a desired state whose application blocks
forever) fails the scenario, naming the step; it never hangs the runner.

One shape cannot be settled by this package's runner and stays out of the
files: two transitions contending for one GPU or one exclusive resource
group while the first waits (on time, or on a held call). The second
waits on a `sync.Mutex`, which `testing/synctest` does not count as
durably blocked, so the bubble never settles. Contention whose holder
finishes without waiting settles fine. Two replicas of one revision that
contend start in no fixed order, so a scenario cannot name which runs
first. The same rule keeps two more shapes out of the files, both because
the runner's observation holds the reconciler's own mutex from its
first inspect to its reply: a revision arriving while an observation is in
flight (the application waits on that mutex), and a second observation
started while one is in flight (it waits the same way). The overlap the
files do pin is the settleable one: an observation overlapping the record
writes an earlier observation's demotion still holds.

| Step | Meaning |
|---|---|
| `apply: {revision, replicas, model_weights?, model_images?, expect_error?}` | Hand the reconciler a desired state. Its application may block on a held call (removing a replica stops it); the step then ends with the application still in flight, and a later `apply` queues behind it, because desired states are applied one at a time, in order. A replica is `{id, service, plan, gpus?, drain?, weights?, exclusive_group?, gpu_mode?}` or `{id, service, engine, weights?, args?, environment?, health_check?, gpus?, drain?, exclusive_group?, gpu_mode?}`; `weights` defaults to the plan's (an engine replica carries its own: exactly one, which validation enforces). `engine` runs the replica as a host process, named as the contract engine name (`INFERENCE_ENGINE_LLAMA_SERVER`, ...), with the engine's `args`, its plain `environment`, and its required `health_check: {path?, port, interval?, timeout?, start_period?, retries?}` — a `path` is an HTTP probe, no path a TCP one, and an omitted timing keeps the node's own floors and defaults. `model_weights` and `model_images` default to everything the replicas reference; an explicit list (even empty) replaces the default. `drain` is `{max_used_vram_bytes, stable_for, timeout, poll_interval}` in seconds. |
| `advance: <seconds>` | Let that much time pass, then settle. |
| `watch: true` | One round of the node's own watch of its replicas, the one it runs every 30 seconds whether or not it is connected to the control plane: it observes (which may demote a READY replica), awaits the demotions, and starts a replica again whose automatic start is due. |
| `observe: {...}` | Ask the reconciler for its observation and assert it. Observing is an input too: a READY replica is probed and may be demoted by the observation itself. See below. |
| `start_observe: <name>` | Begin one observation by name and do not await it. The scenario goes on while it is in flight — this is how a scenario holds a probe mid-inspect and lets something change underneath — and a later `await_observe` receives and asserts it. The runner awaits a started observation the scenario never awaits, at the teardown. |
| `await_observe: {name, ...the same keys as observe}` | Await the observation started under `name` and assert it, with the same keys the `observe` step asserts. A name no `start_observe` began fails the scenario, naming the step. |
| `expect: {...}` | Assert what the reconciler has done so far, without observing. See below. |
| `set_artifacts: {weights: {dir: PHASE}, images: {id: PHASE}, messages: {key: text}}` | What the model weight and model image loops report from now on. PHASE is `READY`, `FAILED`, `IN_PROGRESS` or `PENDING`. A key the map leaves out keeps its value; at the start everything desired is READY. |
| `set_container: {replica, container, state, exit_code?, restart_count?}` | What the container runtime reports for one container from now on. `state` is `RUNNING`, `RESTARTING`, `EXITED` or `DEAD`. |
| `append_logs: {replica, container, stream, text}` | The container writes `text` (one or more lines) on `stdout` or `stderr`. |
| `set_probe: {replica, container, healthy, detail}` | What a health probe of that container's published ports answers from now on. Every container answers healthy until told otherwise. An engine replica's one probe target is named `engine` (the contract's name for "the one engine process"): `set_probe: {replica: r1, container: engine, ...}` scripts the probes of its engine's assigned port. |
| `set_engine: {replica, state, exit_code?, stderr?, ignores_graceful_stop?}` | What the node's engine process of one replica reports from now on. `state` is `RUNNING` or `EXITED`; `EXITED` carries the `exit_code` and the engine's own last `stderr` write, which lands in its captured output and its standard-error tail beside the output it already wrote, exactly as a real engine's last write does. A process that ended cannot run again: a new launch starts a new process with a new identity. `ignores_graceful_stop: true` scripts an engine that survives the graceful stop, so the next stop of it completes only after the grace has passed (the forced stop), and a stop the caller cancels before that is a rollback. |
| `append_engine_output: {replica, text}` | The engine process writes `text` (one or more lines) to its output, exactly as its own readers capture a real engine's writes: the text lands in its captured output (the ring a console log follow reads, each line cut at the engine output's own line bound) and, because the vocabulary's one stream is the standard error the exit diagnostics cite, its raw bytes in the process's standard-error tail (the newest bytes, the same bound the real diagnostics keep). The failure surfaces that cite an engine's output (the demotion's `engine stderr:`, the launch phase's exit failure) cite that raw tail, never the ring's cut lines, so a line longer than the line bound is cited whole; a process that has ended writes no output. |
| `set_engines: [contract engine name, ...]` | From now on the node answers for exactly these engines (its registry): a launch of any other engine is refused by the engine runtime. |
| `reuse_engine_pid: {replica}` | The replica's engine died and the kernel handed its pid to a different process: the pid is alive again carrying a different start identity, the shape the restart adoption's identity gate refuses. |
| `fail: {operation, replica?, error: {code?, message, context?}}` | The container runtime's `operation` fails from now on (`start`, `stop`, `remove`, `pull`, `missing_images`, `inspect`); `replica` narrows `start`, `stop`, `remove` and `inspect` to one replica (an image check or pull names no replica). The engine runtime's operations fail the same way: `launch` and `stop`, both narrowed to one replica. An `error` with a `code` is a classified runtime failure; without one it is a failure nobody classified. Four more operations fail outside the container runtime, all store writes, all reading only `error.message`: `update_phase` (the store refuses to write the replica's phase), `upsert_row` (the store refuses the replica's row — the PENDING row a transition starts with), `set_runtime` (the store refuses the runtime rows of a started replica) and `delete_row` (the store refuses the row's deletion at a removal's end). The event sink's refusal is `record_event`. |
| `clear_failure: {operation, replica?}` | The failure above stops. |
| `hold: {operation, replica?}` | The **next** call of `operation` (`start`, `stop`, `remove`, `pull`, `inspect`, `update_phase`, `upsert_row`, `set_runtime`, `delete_row`, the engine runtime's `launch` and `stop`) for `replica` blocks once it has begun, until `release`. A held call stays in flight while the scenario goes on: this is how a scenario lets a newer revision arrive in the middle of a step. A held container runtime call (the five runtime operations, `inspect` included) and a held engine runtime call (`launch`, `stop`) end early when the reconciler gives it up (a cancelled transition), the way a real call to the Docker daemon or the engine process does; a held store write never ends early. Only the next call is held; later calls pass through. |
| `release: {operation, replica?}` | The held call proceeds (or, if it has not begun yet, the hold is withdrawn). |
| `restart: {store?}` | The lifecycle manager process ends abruptly and a new one starts on the same node. What the old process persisted (the replica store) and started (containers, their networks, their logs, and the engine processes, which were spawned in their own process groups and so survive the restart, as real ones do) stays; everything in its memory is gone, including the desired-state revision it had applied, so the new process starts at revision 0. From the restart on, nothing the old process does reaches the node: every call it makes fails, and a call it had begun and was held fails too (it was recorded when it began). Every hold is withdrawn. When the step names `store` rows, they are asserted between the two processes — the rows the ended process left behind, before the new process's startup sweep adopts or tears down what they name, so what a writer still held when the process ended is visible exactly there. The new process runs its startup sweep (keep what it can adopt, remove the rest) before the step ends, and later desired states go to it. A scenario does not restart while a replica waits for a deployment plan that has not arrived: that wait reads the node's plan files, not a call that can fail, so the old process would wait for ever. |
| `set_missing_images: [pinned reference, ...]` | The container runtime does not hold these images until they are pulled. |
| `hold_plan: <plan name>` | The plan's files arrive on the node. |
| `set_gpus: [{uuid, used_bytes?}]` | What the hardware sample reports from now on. |

## The engine runtime

The fake engine runtime is the node's engine processes, so it survives a
restart like the processes it fakes (they were spawned in their own process
groups). Its facts are deterministic, so every row and call record can be
asserted exactly:

- The Nth process a scenario's engine runtime mints (a launch, or the
  stranger a `reuse_engine_pid` step lands on) carries pid 6000000+N and
  start ticks 100*N — pids above any Linux pid, unmistakably not real ones.
- The first engine's assigned port is 19317 (one above the diagnostics
  port 19316, the floor the node allocates engine ports from); a replaced
  engine's port is free by the time its successor launches.
- The stop grace the reconciler hands its stops is 10s, so the engine call
  record's stop line reads `stop grace=10` and one `advance: 10` crosses an
  engine's refused graceful stop.
- An engine's health probe target is `engine` (`set_probe` above), and its
  port answers healthy until a scenario scripts otherwise.
- A scripted engine's captured output keeps the engine output's own bounds —
  the ring's line count, the line bound that cuts each line, the tail's
  byte bound — because the fake's writes go through the same cut the
  engines package applies, over the real capture. What a scenario can
  assert of them is only what the failure surfaces' citations carry; the
  counts they cannot name stay with the engines package's own tests (see
  "Not pinned here" below).
- An adopted engine's stop is the runner's scripted fake stop, which honors
  the same grace, so a scenario that stops an adopted engine asserts its
  boundary (the phases, the events, the row), never the call record.

## Not pinned here

The engines domain's internals the runner's fakes cannot reach stay pinned
by the engines package's own tests (`internal/engines`), each listed with
why no scenario can drive it:

- The real launch orchestration's own bounds: `launch_test.go` pins a
  launch cancelled after the spawn stopping its engine to completion, and a
  failed launch's reason carrying the evidence the engine left. No scenario
  can drive them: the fake engine runtime launches no process through the
  real orchestration, so no scenario step lands inside it.
- The stop escalation internals: the grace's expiry to the forced stop,
  the identity gates before each signal, the exit waiter
  (`launch_test.go`, `adoption_test.go`). An adopted engine's stop under
  the runner is its scripted fake, so the escalation's own internals keep
  their package-level pins.
- The output capture's counts: which lines the ring evicted and where
  exactly the line bound's cut landed (`output_test.go`). The failure
  surfaces cite the raw standard error, which the line bound never cuts, so
  a scenario can assert only what the citations carry (the raw stream
  whole), never the counts.

## Observation

```yaml
observe:
  revision: 2
  replicas:                 # every observed replica, in the reconciler's order (by id)
    - id: r1
      phase: READY          # the phase without its INFERENCE_SERVICE_REPLICA_PHASE_ prefix
      progress: 0
      message: ""           # exact; omit to leave unchecked
      message_contains: [..]
      error:                # omitted: a FAILED replica's error is unchecked, any other phase carries none
        code: inference-service-replica-container-exited
        retryable: true
        message_contains: [..]
        context: {container_name: engine}   # a subset of the error's context
        report: true        # the context names the error report the failure wrote
      containers:           # omit to leave unchecked; an engine replica carries none
        - {name: engine, state: RUNNING, health: HEALTHY}
      ports:                # omit to leave unchecked; an engine replica's one port carries no
        - {container: "", container_port: 8080, exposure: GATEWAY, protocol: TCP}   # container name
  resource_results:         # omit to leave unchecked
    - {id: r1, phase: READY, error_code: ""}
```

## Expectation

```yaml
expect:
  events:                   # per replica, every event since the scenario began
    r1:
      - PENDING->DEPENDENCIES_LOADING
      - MODEL_LOADING->FAILED inference-service-replica-container-exited
      - cancelled           # cancelled by a newer revision
  container_runtime_calls:  # per replica, every call that changes the runtime, in order
    r1: [start, stop, remove]
  engine_calls:             # per replica, every engine runtime call, in order: the launch
    r1:                     # with its assigned port, resolved model weight path, the spec's
      - "launch port=19317 model=/model-weights/onprem-ai/model-a args=--ctx-size 4096"   # args and GPUs,
      - "stop grace=10"     # and the stop with the grace the reconciler handed it
  image_pulls:              # every image pull, in order (a pull names no replica)
    - registry.example/x:v1@sha256:...
  store:                    # per replica, the persisted row; null means no row
    r1: {phase: READY, network: true, containers: [engine], engine_pid: 6000001, engine_start_ticks: 100}
  error_reports:            # per replica, the codes of the error reports written, in order
    r1: [inference-service-replica-container-exited]
  held: ["start r1"]        # the calls blocked on a hold right now, "<operation> <replica>"
```

The store row's `engine_pid` and `engine_start_ticks` (both optional, like
`network` and `containers`) are the engine identity a replica that runs an
engine process persists beside its pid: the deterministic values the fake
engine runtime mints (above), and 0 for a row that records no engine
process.

Every listed replica is checked exactly; a replica a map leaves out is not
checked. Calls the reconciler repeats while it waits (inspecting containers,
reading logs, probing) are not recorded: how often a wait polls is not
behavior.
