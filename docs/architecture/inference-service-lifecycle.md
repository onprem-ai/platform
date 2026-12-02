# Inference service lifecycle

## Scope

This document defines how an inference node stores and reconciles model weights, model images, and inference service replicas. The control plane declares desired state. The inference lifecycle manager validates, persists, and applies it locally.

## Independent resource types

Model weights, model images, and inference service replicas are sibling resources with independent lifecycles.

- **Model weights:** files in an inference-node-local directory.
- **Model image:** an OCI image available to the local container runtime or registry.
- **Inference service replica:** one deployable inference application made of one or more containers.

An inference service is one model served from one catalog entry as one logical endpoint, owned by the control plane. An inference service replica is one running copy of it on one inference node. This is the Kubernetes pairing of a Deployment (or KServe `InferenceService`) and its Pods: the control plane owns the service, its replica count, placement, and gateway routing; the inference node reconciles replicas and never sees the service. One service may run any number of replicas on any inference nodes, several on one node, each on its own GPUs; how replicas are placed and how they book GPU memory is in [`gpu-memory-allocation.md`](gpu-memory-allocation.md).

An inference service replica references model weights and model images, but does not own them. Stopping or deleting a replica does not implicitly delete its weights or images. Their retention and removal are reconciled independently.

This separation permits the control plane to preload new weights and images while the current replica continues to serve traffic.

## Desired-state structure

The desired state is one complete, revisioned snapshot for an inference node:

```text
DesiredState
├── desired_state_revision
├── model_weights[]
├── model_images[]
├── inference_service_replicas[]
└── connections
```

Resource presence means that the resource is desired. Resource removal and cache-retention behavior must be explicit. The lifecycle manager persists an accepted desired state in its local SQLite database before acknowledging it.

Multiple inference service replicas can run concurrently when their resource allocations permit it. Replicas that require the same exclusive GPU resources must use stop-before-start replacement. A direct-process replica can contain one managed process; a container replica can contain multiple containers.

## Inference-node execution classes

An inference node declares one explicit execution class during registration. Starting vLLM, SGLang, or another engine is not a capability common to all inference nodes.

### Container inference node

A container inference node is the preferred and fully managed class. It can:

- pull and retain OCI model images;
- run multi-container replicas;
- create private replica networks;
- map GPU and MIG devices to containers;
- apply restart and health-check policies;
- provide stronger workload isolation and reproducibility.

The scheduler prefers container inference nodes unless placement policy explicitly requires another execution class.

### Direct-process inference node

A direct-process inference node is a constrained fallback for environments such as HPC allocations or hosts where the lifecycle manager already runs inside a container without access to a container runtime. It can:

- download and manage local model weights;
- start supported inference engines as child processes;
- supervise process health and termination;
- allocate only the GPU resources exposed to its environment.

It cannot pull or manage OCI model images, create containers or replica networks, or provide container-level isolation. The control plane uses a direct-process inference node only when explicitly targeted or when scheduling policy permits it as a fallback.

The desired inference service replica selects exactly one execution specification. The control plane must reject scheduling when the selected specification does not match the inference node's declared execution class. Use Protobuf composition with `oneof`; do not model the classes through inheritance.

```text
InferenceServiceReplicaSpec
├── shared identity, weight references, GPU allocation, and transition policy
└── execution
    ├── DeploymentPlanReference
    └── DirectProcessExecutionSpec
```

Model weights remain a sibling resource used by either class. Model images remain a sibling resource supported only by container inference nodes.

## Multi-container replicas

A container replica can contain multiple cooperating containers. Examples include an inference server, a preprocessing service, and a model-specific sidecar.

The replica specification uses a strict, typed subset of the Docker Compose application model. It can describe:

- named containers;
- model-image references;
- an entrypoint that replaces the image's own, and the command that is its arguments;
- environment references;
- env files, by the filenames of the replica's pinned env file versions that are read as variables, in order; their variables reach the container the way Compose resolves them, a later file overriding an earlier one and the service's own `environment` overriding every file;
- model-weight mounts;
- mounted env files: each of the replica's pinned env files with a container path, bound read-only into every container at that path;
- health checks;
- startup dependencies;
- private replica networking;
- container ports;
- restart behavior;
- GPU or MIG allocation;
- transition policy.

The lifecycle manager generates and owns the local Compose project, project name, network names, labels, host paths, device mappings, published ports, secret injection, and cleanup behavior.

The lifecycle manager does not run the Docker Compose CLI: it validates the plan against this subset and translates it into Docker Engine API calls. Why, the rule that keeps the translation faithful to the plan, and when to revisit the choice are in [`deployment-plan-execution.md`](deployment-plan-execution.md).

## Strict schema

Unknown fields are rejected. The accepted format is not arbitrary Docker Compose YAML.

The desired-state schema does not permit:

- host bind mounts or host paths, except the plan's own `container-files/` directory
  bound read-only as `./container-files:<container path>:ro`, which the lifecycle
  manager maps to the directory it wrote the plan's container files to;
- `privileged` containers;
- host network, PID, or IPC namespaces;
- arbitrary device mappings;
- Docker socket access;
- image build directives;
- external networks;
- arbitrary volume-driver options;
- secrets embedded directly in environment values;
- unrestricted Linux capabilities;
- unsupported Compose attributes.

A rejected specification produces a complete sanitized validation error. The lifecycle manager does not silently ignore unsupported fields.

## Independent state machines

Each resource type reports its own state and error.

```text
Model weight:
  missing → downloading → verifying → ready

Model image:
  missing → pulling → verifying → ready

Inference service replica:
  pending → dependencies_loading → [image_pulling] → [waiting_for_gpus]
          → stopping_predecessor → draining_vram → container_starting
          → model_loading → model_starting → ready
```

Each state machine also supports removal, cancellation where safe, retry where configured, and terminal failure with an actionable sanitized error.

An inference service replica cannot become ready until all required model weights and model images are ready and all required containers pass their health checks.

A replica takes its GPUs only after its dependencies are ready. It waits for the deployment plan, the model weights and the model images first, without holding anything, so the downloads of many replicas run in parallel. Then it takes the lock of every GPU it uses, and of its exclusive resource group, and holds them until it is ready or has failed. While another replica's start holds one of those locks, it reports `waiting_for_gpus`, with a status message that names the GPU and the replica starting on it.

## Deploy stages

The replica phases fall into stages with different expectations. Each stage groups the phases that share three properties: whether the replica holds its GPUs, how long the stage can take, and how its time is bounded. The control plane derives the stage of every replica (`deploy_stage` and `deploy_stage_reason` on the replica in `/api/v1/inference-services/list`, `get`, and the `inference_service_inventory` channel), so an expected wait never reads as a problem.

| Stage | Phases | GPUs | Expected duration | Bound | Overlap | Colour |
|---|---|---|---|---|---|---|
| **Preparing** | `PENDING`, `DEPENDENCIES_LOADING`, `IMAGE_PULLING` | not held | minutes to hours | a download that makes no progress for one hour fails (`model-weight-download-no-progress`), and the replica becomes Blocked | many in parallel; a replica that is being replaced keeps serving | neutral, with progress |
| **Blocked** | `DEPENDENCIES_BLOCKED` | not held | until someone acts | none: an operator action or a newer desired state | | amber |
| **Starting** | `WAITING_FOR_GPUS`, `STOPPING_PREDECESSOR`, `DRAINING_VRAM`, `CONTAINER_STARTING`, `MODEL_LOADING`, `MODEL_STARTING`, then the gateway route and the first passing test request | held | seconds to minutes; loading a large model can take up to 30 minutes | a time limit per phase on the inference node; 5 minutes for the route and 10 minutes for the first passing test request on the control plane | one transition at a time per GPU | blue, with a spinner |
| **Serving** | `READY`, the route `ROUTABLE`, the node's connection to the API gateway up, and the service's test requests pass, or failed fewer than 3 times in a row, or clients get answers from the replica | held | | | | green |
| **Saturated** | Serving at its capacity: the newest test request was turned away or timed out for load (`concurrency_budget`, `ttft_deadline`, `timeout`) while clients got 2xx answers from the replica in the last 5 minutes. Evidence of load, not of a fault | held | | | | amber |
| **Unavailable** | `READY`, but something between a client and the engine is broken: the node is not heard from, its report is stale, its gateway connection is down, its route is refused, a time limit after `READY` passed, or 3 test requests in a row failed with no 2xx client answer from the replica in that time | held | | | | amber |
| **Failed** | `FAILED` | released when the node stops it | | | | red, with the error report |
| **Stopping** | `STOPPING`, `STOPPED`, and every replica an operator removed until its inference node confirms the stop | held until the node confirms the stop | seconds | the stop timeout on the node; 10 minutes for the confirmation on a connected node, then Unavailable | | neutral |

The test request is the control plane's one real request per minute through the API gateway to each deployed service. A service with no `READY` replica gets none: the check is recorded with the reason `deploying`, which is no failure. The `ModelTestRequestsFailing` alert leaves those samples out, and does not fire for a model whose clients got 2xx answers in the same 5 minutes. The Status page draws a check that failed for a load reason while clients got answers as `saturated`, not as downtime. Test request results are judged per inference service, so a service that deploys does not mark another service with the same model name.

A restart keeps the replica's id and changes its spec. The restarted replica reports a preparing phase (`pending` to `waiting_for_gpus`) while its old engine still runs, and its route stays `ROUTABLE` until `stopping_predecessor` stops that engine. The control plane judges such a replica as a `READY` one: it is Serving, and its service is still sent test requests. A restart interrupts clients only while the engine restarts.

A replica on a node that is not heard from keeps the stage of its last report, with the node's state in the reason; a `READY` one is Unavailable, because nothing on that node can be shown to serve. A phase a newer inference node reports and this control plane does not name is shown as Starting, in its own words.

One failed test request is not an outage. A `READY` replica whose service's newest test request failed stays Serving, with the failure in its reason, until 3 sent checks in a row failed (`OUTAGE_CONSECUTIVE_FAILURES`, the number the Status page timeline uses) with no 2xx client answer from the replica in the last 5 minutes; then it is Unavailable. Client 2xx answers from the replica are evidence that it serves. Client traffic is read from the API gateway's `onprem_ai_api_gateway_requests_total` and `onprem_ai_api_gateway_rejections_total`, with the smoke test's own key (`service-smoke-test`) left out. A traffic read that fails, or a deployment without a metrics store, leaves the traffic unknown: no saturation is claimed and the failure streak alone decides.

An undeployed replica stays listed until its inference node confirms the stop
(`removal_requested_at` on its desired record, which the desired state leaves out). It is
Stopping, Failed with the node's reason when the stop fails, and Unavailable when a
connected node has not confirmed it for 10 minutes. Its GPU booking stays until then.
The full rule is in [`gpu-memory-allocation.md`](gpu-memory-allocation.md) ("Undeploy").
While Stopping, the node first takes the replica out of the API gateway's routes and lets
the requests already running on it finish, for at most the replica removal grace
(Configuration, Network tab; default 30 seconds), before it stops the workload; the
status message names what the stop waits for
([`inference-api-tunnel.md`](inference-api-tunnel.md), "Failure semantics").

A model name's availability (`routing_models_by_id` in the inventory) is derived from the stages of the replicas that carry it and from its client traffic. Counted replicas are those expected to serve now: Serving, Saturated, Unavailable, Blocked, Failed; a Saturated replica serves. A replica Preparing, Starting or Stopping is not counted. A real fault wins over load: Not serving > Degraded > Saturated > Serving, so a broken replica never hides behind a saturated one.

- **Serving**: every counted replica serves.
- **Saturated**: every counted replica serves, and one is Saturated, or in the last 5 minutes the API gateway turned away at least 3 client requests for load, at least 5% of the model's requests, while other clients got 2xx answers. Refusals with no 2xx answer at all are no saturation.
- **Degraded**: at least one counted replica serves and at least one does not, or a serving replica's newest test request failed (fewer than 3 times in a row).
- **Deploying**: no replica serves, none is counted, and one is Preparing or Starting.
- **Not serving**: no replica serves, and one is counted or none is coming up. When every
  replica is removed, the reason is "Undeploying". A removed replica is not part of the
  availability otherwise: a model whose leaving replica stops while another serves is
  Serving.

The availability's reason is the first replica reason in the order an operator checks: the node, the test request, the load, the report age, the gateway connection, the route, the phase. The rules live in `control_plane/replica_deploy_stages.py`.

The stage and the availability are computed views, never stored. A replica carries `deploy_stage`, `deploy_stage_reason` (an operator sentence that says what the replica does or waits for, or what is broken and where to look; null exactly when Serving) and `serving` (true exactly when Serving or Saturated). A model name in `routing_models_by_id` carries `availability`, `availability_reason` (null exactly when Serving), `serving_replica_count`, `counted_replica_count`, `replica_count` and `inference_node_lost` (some replica's inference node is lost). REST, the `inference_service_inventory` channel and MCP build the same views, and the frontend renders them with the reason the control plane sent; it derives no stage, availability or reason of its own. A GPU wait is Starting ("Waiting for GPUs"), never Blocked: Blocked means an operator action or a newer desired state is needed.

The inference node takes a replica's GPUs only after its dependencies are ready, so a replica that downloads for hours never holds a GPU another replica, whose weights are already on the node, could start on.

## Stop-before-start replacement

Inference service replicas can belong to an exclusive resource group. Replicas in the same exclusive group must not overlap when they compete for the same GPU or MIG resources.

The replacement sequence is:

1. Download the new model weights.
2. Pull the new model images.
3. Verify all new prerequisites.
4. Keep the old replica serving until the prerequisites are ready.
5. Stop and remove the old replica.
6. Confirm that every old replica container has stopped.
7. Confirm that its GPU and MIG allocations have been released.
8. Poll actual per-GPU VRAM usage until it is drained according to policy.
9. Start the new replica.
10. Wait for all required container health checks.
11. Report the new replica as ready.

The lifecycle manager must not start the new replica merely because the old containers exited. GPU memory can remain allocated after container termination.

## VRAM drain policy

A transition defines bounded drain criteria:

```text
maximum_used_vram_bytes
stable_for
poll_interval
timeout
```

VRAM is drained only when every GPU assigned to the stopped replica remains at or below the configured threshold for the complete stability period. The threshold permits expected driver, display, and system allocations.

If the drain timeout expires:

- do not start the replacement replica;
- mark the transition as failed;
- preserve the measured GPU usage and complete sanitized error;
- retry only when an explicit retry policy permits it.

## Failure and recovery

The lifecycle manager persists reconciliation progress in its local SQLite database. After a process or inference-node restart, it compares persisted intent with actual local containers, images, files, GPU allocations, and VRAM use before continuing.

A failed replacement must never create unintended GPU overlap. Automatic rollback to the previous replica is allowed only if its prerequisites remain valid, its GPU allocation can be reacquired safely, and policy explicitly enables rollback. Otherwise, leave both replicas stopped and report the failure.

The control plane and inference node treat reconciliation operations as idempotent. Reapplying the same desired-state revision must not duplicate downloads, images, networks, containers, or replicas.

## Ownership boundaries

The control plane sends logical resource IDs, validated configuration, and policy. It does not send arbitrary host paths or direct Docker commands.

The inference node owns:

- local filesystem paths;
- local image and container names;
- Compose project materialization;
- GPU and MIG device mapping;
- port allocation;
- secret materialization;
- runtime inspection;
- cleanup and crash recovery.
