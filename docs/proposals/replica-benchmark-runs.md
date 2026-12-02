# Replica benchmark runs on the inference node

Status: built, 2026-11-09; tested on the development inference node

## Problem

The replica benchmark was a load generator written in the control plane: Python that sent
streamed chat completions through the API gateway, answered on the request, and therefore
ended within 240 seconds. That capped it at a few concurrency levels far below the point
where a large engine stops gaining throughput, measured one request shape, and ran a load
generator inside a control-plane backend instance.

The load generator is our own program, `onprem-ai-load-generator`
(`planes/inference/load-generator`): Go with only the standard library, one static binary
in a distroless image, built and published with every release.

## Decision

A replica benchmark is a one-off job next to the replica, on its inference node. A job
is a deployment plan whose compose file runs once: the same format, the same transfer,
the same checks and the same node rules as a replica's plan. The node runs
the load generator as that job's one service on the replica's own network, so the
measurement is the engine alone, without the API gateway or the inference API tunnel.
Nothing of a run is stored by either plane: the node holds each replica's latest job in
memory, and the result is kept by committing it to the deploy profile as a benchmark file,
where the model card reads it and where anyone can add a benchmark on other hardware.

The Python load generator, its route and its service API key are removed.

### Replica jobs

A job knows nothing of benchmarks; the benchmark is one use of it.

- **The plan.** Format 6 (`JobFormatVersion` on the node, `JOB_DEPLOYMENT_PLAN_FORMAT_VERSION`
  in the control plane): a `compose.yaml` with exactly one service, its image pinned by
  digest, joining the replica's network declared as an external network named for the
  replica. The node reads it with the replica plans' loader and container translation
  (`reconciliation/job_plan.go`) and refuses anything else by name: a second service, a
  network it would create, a port, a volume, a GPU. Env files, ports and GPUs are later
  additions to this format, each with its own version.
- **The control plane** renders the plan (`control_plane/replica_jobs/plans.py`), stores it
  in object storage and indexes it in `deployment_plans` like a replica's plan, and sends
  `InferenceServiceReplicaJobRequest` with the plan's reference. The plan transfer wants
  the plan on the node until the node holds it, beside the desired state's plans
  (`DeploymentPlanTransfers.want_job_plan`). A plan is content-addressed: the same job on
  the same replica is stored and fetched once.
- **The node** (`internal/replicajobs`) answers the start at once in state `RUNNING`,
  waits up to 10 minutes for the plan's files, reads it, pulls a missing image, runs the
  service with the node's ownership label (not the replica's, so a node restart sweeps a
  leftover and adopts the replica), keeps its output lines, and removes the container.
  Cancel stops it with 10 seconds to end; a replica that is stopped or replaced ends its
  job first. One job per replica at a time; it survives a reconnect and ends with the
  node's process.

### Benchmark workloads

The load generator defines the workloads (`planes/inference/load-generator/WORKLOADS.md`), each a versioned id; the
control plane names the ids it may ask for and passes them on the command line.

| Workload | Prompt tokens | Answer tokens | Plateau decided by |
|---|---|---|---|
| `max-prefill/1.0.0` | 8192 | 64 | prefill tokens per second |
| `max-decode/1.0.0` | 256 | 1024 | decode tokens per second |
| `mixed-load/1.0.0` | 128 to 8192, log-uniform, seed 1 | 64 to 1024, log-uniform, seed 1 | both |

`max-decode/1.1.0` and `mixed-load/1.1.0` continue the ladder to 1024 (below) and are the
control plane's defaults beside `max-prefill/1.0.0`. `max-decode/1.2.0` and
`mixed-load/1.2.0` continue it to 4096 and run only when named.

Results compare when name and major version match. A prompt that would not fit the
profile's `model.capabilities.max_context_length` with its answer is shortened to fit.

### The concurrency ladder and the figures

The levels are 1, 2, 4, 8, 12, 16, 20, 24, 32, 40, 48, 64, 80, 96, 112, 128, and for
`max-decode/1.1.0` and `mixed-load/1.1.0` then 160, 192, 256, 384, 512, 768, 1024 (and for
1.2.0 then 1536, 2048, 3072, 4096). Every
level up to 32 is measured; after 32 a workload stops when 2 levels in a row gained no
more than 5 percent over the best earlier level, when a request fails, or at its last
level. Each level keeps
exactly `concurrency` requests in flight and measures in a steady window after a warm-up,
over at least max(20, 2 x concurrency) requests. The plateau concurrency is the lowest
level that reaches 95 percent of the best throughput. The figures of a level (throughput,
its stability, time to first token, inter-token and request latency at p50/p90/p95, the
lengths served) are defined in the load generator's `WORKLOADS.md`.

A start may name `concurrency_levels` (increasing, 1 to 4096) and `requests_per_level` (at
least 4, only with them) instead: the load generator's `--concurrency` and
`--requests-per-level`. It measures exactly those levels with no plateau rule, each workload
stops with `requested-levels`, and the run answers its figures in `results` but no
benchmark file, so a quick comparison of engine settings never replaces a full benchmark
on a model card. A load generator image from an earlier release refuses the
flags, and the run fails with the image and the next step.

### The load generator (`planes/inference/load-generator`)

`onprem-ai-load-generator --base-url <url>/v1 --workload <ids>` writes one JSON object per
line (start, calibration, one per finished level, end; or error), so a cancelled run keeps
its finished levels; `--list-workloads` writes the definitions. It speaks the
OpenAI-compatible streaming protocol itself, on the standard library: a measurement needs
the raw stream and no hidden retry.

### The image: on demand, pinned by the release

The release builds the load generator with its other images and publishes it as an
on-demand image (`release/control-plane-images.txt`, the fourth field): in the release
manifest with `"on_demand": true`, scanned, with its SBOM (target `image-on-demand`), but
in no compose file, so no install or update pulls it. The installer writes its reference
and digest into the installed release's record (`on_demand_images`), which the control
plane mounts read-only. A benchmark runs that image by digest, so it runs exactly the
build its release scanned, even when a node pulls it weeks later; the inference node
pulls it from `platform.registry.onprem.ai` (anonymous pull) the first time a benchmark
starts.

An operator may run another image: `PUT /api/config/replica-benchmark`
(`control_plane_settings.replica_benchmark_image`, `<repository>:<tag>@sha256:<digest>`,
audited `settings.replica-benchmark.update`); null returns to the release's. A
development checkout runs from no installed release, so it needs the setting.

### In the control plane

- `POST /api/v1/inference-services/replicas/benchmark/start` (audited
  `inference-service-replica.start-benchmark`), `.../get`, `.../cancel` (audited
  `inference-service-replica.cancel-benchmark`). MCP: `inference_services_change`
  operations `replicas_benchmark_start` and `replicas_benchmark_cancel`,
  `inference_services_read` operation `replicas_benchmark_get`.
- `start` refuses a replica that is not ready, one the API gateway routes clients to unless
  `measure_while_serving_clients` is true, a node that does not run format 6, and a
  control plane with no image to run (no installed release names one, and no setting).
- `get` reads the job's output lines and answers the results, and once it ended,
  `benchmark_file` and `benchmark_file_path`, or `benchmark_file_unavailable_reason`.

### The deploy profile's benchmark files

The marker's `benchmark` block is removed (no published profile carried it). A profile
keeps each benchmark as `benchmarks/<YYYY-MM-DD>-<HHMM>Z-llmperfbench.yaml`, named after
the UTC date, hour and minute its run started (a second file of the same minute adds a
short id of its own before `.yaml`), written
against `json_schemas/ai-deploy-profiles/v1/benchmark.schema.json`. A file names its own
GPUs and engine image, so a benchmark on other hardware than the profile is qualified on is
a file added beside the others. The card shows the newest benchmark on the qualified GPUs.
The checker warns about a file that does not match its schema (`benchmark.file-schema`)
and about a series without one value per level (`benchmark.series-length`).
The format is specified in https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md
("The benchmarks").

## New data structures

No table, no object storage prefix, no Redis key, no metric series. A job's plan is a row
in `deployment_plans` and objects under `deployment-plans/`, as a replica's plan is. Added:

- the Protobuf messages above, on the existing management stream payloads (additive);
- deployment plan format 6, the job plan;
- `control_plane_settings.replica_benchmark_image`, the operator's image (approved);
- on-demand images in the release manifest and the installed release's record;
- the benchmark file format, a document of the deploy profile (a schema beside the
  marker's).

## Operator surface

Starting, reading and cancelling a run are reachable from the control plane's API and
MCP. No page calls them yet; the UI (a "Benchmark" action on the replica row, a dialog
with the run's levels and its benchmark file) is a suggestion, not built.

## Later: through the API gateway

A second measurement path of the same run, through the API gateway and the inference API
tunnel, so the result includes what clients pay for the path. It needs a place to run the
load generator that is not a control-plane backend instance. It adds a `measured_through`
field to the run and to the benchmark file.

## The cold reads

Each by a fresh agent shown only the excerpt, before the interfaces were built.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `start-benchmark` and `get-benchmark-run`, request and response | Correct: a background load test with a stepped concurrency search, polled by id. Asked whether live traffic is hit, whether a cancel exists, p50 or p90, which throughput plateaus, interrupted against cancelled, the default for `workloads`. | Passes with gaps. A replica that serves clients is refused unless `measure_while_serving_clients`; the threshold is named `max_time_to_first_token_p90_seconds`; `stop_reason` per workload; the states are defined in the response; null and missing take the default, an empty list is refused. The routes became `.../benchmark/start`, `/get`, `/cancel`, so the read is a read for MCP. |
| A run table | Correct: one record per run. Asked about retention and a stuck `running` row. | Superseded: no table. The node holds the run; a node restart ends it. |
| Protobuf request, cancel and result | Correct: the node runs a pinned image against one replica. Asked what zero means, what the result JSON holds, whether a resend starts a second run. | Passes with gaps. Zero is refused where it has no meaning; the run is typed messages, not JSON; a second start while one runs is refused with the running run's id. |
| `InferenceServiceReplicaBenchmarkRequest` to `...Level`, the benchmark messages | Correct: the node runs a load generator per workload and holds the run in memory. Asked whether a start replaces an unread run, how long a run may take, whether the container and image are removed, whether the node checks the container name. | Superseded by replica jobs: the node no longer knows benchmarks. |
| `InferenceServiceReplicaJobRequest`, `StartInferenceServiceReplicaJob` and `DeploymentPlanReference` | Correct: a one-off container from a one-service plan on the replica's network, its output kept in memory. Asked how a fetch or pull failure is learned, whether the job's env files can overwrite the replica's, whether output and run time are bounded, whether it gets GPUs, whether a resent start runs twice, what a replica stop leaves. | Passes with one defect, fixed: a job wrote its env files into the replica's env files directory; it now writes nothing there and refuses a mounted env file. The start's comment now says a late plan, a plan outside the subset or a failed pull ends the job FAILED, that a resent start is refused while the job runs, that a job has no time limit, gets no GPU, volume or port, and ends CANCELLED with its replica. |
| `GET` and `PUT /api/config/replica-benchmark` | Correct: one global setting for the benchmark image, the release's own when null; PUT writes the setting and an audit entry, and nothing reaches a node until the next benchmark. Asked whether the image is checked, which wins when tag and digest disagree, whether an override survives an upgrade, and what happens with neither image. | Passes with gaps, answered in the field's description: only the form is checked and a bad image fails the next benchmark with the registry's reason; the digest decides; the setting stays across updates and replaces each release's image until reset to null. With neither, a benchmark is refused naming the setting. |
