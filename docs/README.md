# Documentation

This directory holds two kinds of documentation, apart by folder.

**For the people who use and run the platform** (user-facing). These three folders are the documentation the control plane shows on its Documentation page, the agents read, and the website publishes for each release. They are written in operator words and name no internal component.

- [`guides/`](guides/): how to do a task, and what to do when something fails; listed under topics.
- [`concepts/`](concepts/): how the platform behaves and what it guarantees, explained to the people who run it.
- [`reference/`](reference/): every operation of the control plane.

**For the engineers who develop the platform** (very technical). These folders ship nowhere: not in the app, not on the website.

- [`architecture/`](architecture/): how the platform is built, and why. `concepts/` says what the platform does for its user; `architecture/` says how the code does it.
- [`proposals/`](proposals/): designs before and while they are built, and the register of flagged gaps.
- [`learnings/`](learnings/): recorded incidents and what they taught.

What is published is decided by the folder's name, in one list: `PUBLISHED_GROUPS` in `planes/control/backend/control_plane/docs_content.py`, which the backend image's `Dockerfile` and its `Dockerfile.dockerignore` follow. A new folder here is unpublished until it is added there. A developer document becomes user-facing by moving into one of the three folders, rewritten in operator words. The image is built from the repository root so these folders and the backend can share a build context. Keep each guide with its topic under `guides/` and update the image allowlist together with `PUBLISHED_GROUPS`.

This file is the only file at this folder's first level. Keep component setup instructions next to the component. Use this directory for information that applies to more than one component.

## Security

- [`concepts/performance-and-accuracy-benchmarks.md`](concepts/performance-and-accuracy-benchmarks.md) (user-facing): the two families of benchmark figures, performance (how fast) and accuracy (how correct), which benchmark file carries which, and that the platform runs replica benchmarks itself and only reads agentic benchmark files.
- [`concepts/security-overview.md`](concepts/security-overview.md) (user-facing): the platform's security for a customer's security review: privileges at runtime (the unprivileged inference node service, the four root programs, the Container admission control that creates only containers of the node's own shape), containers and GPUs, network exposure, credentials, backups, logs and audit, vulnerability handling and the supply chain, each with what is in place and what is not yet.

## Architecture

- [`architecture/inference-node-operations-requirements.md`](architecture/inference-node-operations-requirements.md): binding requirements for installing, updating, uninstalling and moving an inference node to another organization.
- [`architecture/inference-node-file-layout.md`](architecture/inference-node-file-layout.md): where an installed inference node keeps its files, one owner per directory tree, what runs as root, and the rules that keep the layout working under SELinux and AppArmor, and why image-based systems are not supported yet.
- [`architecture/control-plane-file-layout.md`](architecture/control-plane-file-layout.md): where an installed control plane keeps its files: the administrator's folder, the data folder and the install folder, the owner, mode and compatibility promise of each, the container engine's volumes, and what a backup needs.
- [`architecture/installation.md`](architecture/installation.md): how a control plane and an inference node are installed: the principle that a program installs itself and only itself, how `install.sh` decides the release and hands over to that release's own program, why a release is named only in the installer's address, where a setting lives and how it is given at an install, the two programs `onprem-ai-ctl` and `onprem-ai-node`, uninstall keeping the data, and what an install never does.
- [`architecture/release-and-distribution.md`](architecture/release-and-distribution.md): how one release of both planes is built, published and promoted: the release manifest, the release server's layout and rules, candidates promoted without a rebuild, the generated release notes, and the control plane's compose deployment.
- [`architecture/keep-running.md`](architecture/keep-running.md): one owner per plane that keeps it running: the control plane's keeper (`onprem-ai-ctl run`, its systemd units, `start`, `stop`, `restart`, `status`, the one lock), and the inference node's automatic restart of replicas.
- [`architecture/inference-node-maintenance.md`](architecture/inference-node-maintenance.md): an inference node's maintenance: its phases and grace period, the reasons and who may start it, machine shutdown, and what the control plane shows and offers.
- [`architecture/updates.md`](architecture/updates.md): how the control plane and its inference nodes are updated: the principle that an update has one defined next step, how release candidates are tested and corrected, the release server's update API that decides every step, who asks it, what the request and answer carry, the update rules, what the platform still checks, and the frozen files kept for control planes up to 5.7.0.
- [`architecture/error-trace-policy.md`](architecture/error-trace-policy.md): which traces a failed request leaves (error report, audit event, log line) by caller, authentication, status and path, the shipped defaults, and the warnings for a rule that gives something up.
- [`architecture/error-reports.md`](architecture/error-reports.md): the error report system: what writes a report on each plane, the report and its package, coalescing, the known errors and the evidence a failure collects, storage, the transfer of a node's package to the control plane, the commands, the operator surfaces and redaction.
- [`architecture/audit-log.md`](architecture/audit-log.md): the control plane's audit log (actors, the record, the action vocabulary, triggers, redaction, written once, who may read it) and the inference node's own audit log.
- [`architecture/network-requirements.md`](architecture/network-requirements.md): binding requirements for every connection into the control plane: plain IP addresses always work, the two published ports, disjoint paths, nodes connecting from anywhere, no proxy holding a node identity, HA without a virtual IP, encryption, joining with a join token, certificates, self-descriptive names.
- [`architecture/certificate-management.md`](architecture/certificate-management.md): the control plane as its own certificate authority, mutual TLS between the planes, where every private key lives, joining with a join token, renewal, revocation, one valid certificate per party, and the additional certificate names.
- [`architecture/authentication.md`](architecture/authentication.md): every way into the control plane (password, single sign-on, control plane API keys, recovery links from the machine), the login methods, sign-out, when an account may act, and where each fact lives.
- [`architecture/inference-mesh-connectivity.md`](architecture/inference-mesh-connectivity.md): outbound-only connectivity, endpoint discovery, failover, sessions, leases, version compatibility, and persistence boundaries.
- [`architecture/control-plane-address.md`](architecture/control-plane-address.md): the control-plane address for inference nodes: its detection, the certificates and topology that follow it, a change without losing an inference node, and a connection that works while new ones fail.
- [`architecture/inference-node-transport.md`](architecture/inference-node-transport.md): how every inference node connection is carried (a WebSocket, an inner TLS 1.3 session with the node's certificate, HTTP/2), through forward proxies and TLS inspection, the transport endpoint, byte streams, and why each layer is what it is.
- [`architecture/inference-api-tunnel.md`](architecture/inference-api-tunnel.md): the inference API tunnel, route acknowledgements, and separate runtime-versus-routability status.
- [`architecture/gpu-memory-allocation.md`](architecture/gpu-memory-allocation.md): each replica's GPU memory booking, free VRAM, one inference service with many replicas, and replica placement.
- [`architecture/hardware-detection.md`](architecture/hardware-detection.md): how an inference node finds out what its machine can run: GPUs, vendor stacks and host engines as capabilities, the detection chains, what a detection reports, and where the operator sees it.
- [`architecture/gpu-observability.md`](architecture/gpu-observability.md): what the inference node reads about GPU memory, utilization and health, from which source, and why: the NVML process tables and their join with the host's processes, the `nvidia-smi` fallback, the engines' own metrics, and the DCGM exporter.
- [`architecture/host-ram-allocation.md`](architecture/host-ram-allocation.md): each replica's host RAM booking, free host RAM per inference node, the overbooking warnings, and the replicas' OOM score.
- [`architecture/catalogs.md`](architecture/catalogs.md) explains how catalog revisions, drafts, profile reads and deployed files relate.
- [`architecture/hardware-catalog.md`](architecture/hardware-catalog.md): the hardware catalog that resolves the hardware facts inference nodes report to products, its format with vendor blocks, and its import.
- [`architecture/ai-deploy-profiles/`](architecture/ai-deploy-profiles/README.md): where the deploy profile format (`ai-deploy.yaml`) is specified (the deployment catalog's `spec/`: the format, the compose subset an inference node runs, ignores and refuses, one example document per section, versioning, the JSON Schemas), the control plane's schema copy and its equality check, and the cold reads behind each shape.
- [`architecture/deploy-profile-checker.md`](architecture/deploy-profile-checker.md): the one checker for deploy profiles: the check report with errors, warnings, hints, passed and not checked rules, engine knowledge kept in its code, what may refuse a profile, who calls it, and the check route agents use through MCP.
- [`architecture/replica-benchmarks.md`](architecture/replica-benchmarks.md): how the control plane measures one deployed replica: the kinds of benchmark (text generation with its coding workloads, embeddings, OCR, decisions), performance figures and the full pass's accuracy figure, the generic replica job layer and its one public use, which part knows what, data sets published once and pinned by content, the checks before a run, and where the figures go.
- [`architecture/inference-service-lifecycle.md`](architecture/inference-service-lifecycle.md): container and direct-process inference nodes, model weights, model images, inference service replicas, the safe Compose subset, replacement ordering, and VRAM draining.
- [`architecture/timeouts-and-liveness.md`](architecture/timeouts-and-liveness.md): every limit on a request's path and on the long-lived gRPC connections, how the limits relate, how each side notices the other is gone, and which alert catches a broken limit.
- [`architecture/writing-skills-and-guides.md`](architecture/writing-skills-and-guides.md): how a skill and a user-facing guide are written, what goes where, and the terminology table that is the authority for every text an operator reads.
- [`architecture/agent-reads.md`](architecture/agent-reads.md) explains how MCP and the API share writes and select reads for each audience.
- [`architecture/devops-agent.md`](architecture/devops-agent.md): the DevOps agent: it acts as the signed-in operator through the control plane's commands, its tools, how a run works, and its knowledge in three levels (the skill list in the prompt, a skill read on demand, the documents a skill points to) with the skill format and its rules.
- [Design principles](architecture/design-principles.md) describe how to group controls and explain responsibility.

## Proposals

The [gap register](proposals/flagged-gaps.md) tracks specific problems and
their acceptance criteria. The proposals below contain outstanding design
questions or work in progress.

### Operator workflows and access

- [Agent-first evaluation](proposals/agent-first.md) covers GPU fixtures, held-out tasks and release criteria.
- [MCP writes](proposals/mcp-and-api-reads.md) asks how usage varies by installation.
- [Custom roles](proposals/permissions-roles-and-scoped-keys.md) considers user-defined permission sets.
- [Manual locations](proposals/locations.md) would let an operator override a machine's estimated location.
- [Moving an inference node](proposals/inference-node-move.md) considers keeping cached models across a move.

### Hardware and placement

- [Provider detail](proposals/detection-communication.md) asks how much an inapplicable provider should report.
- [Dependency presentation](proposals/operator-responsibility-surface.md) and [engine runtime reporting](proposals/engine-accelerator-runtime-reporting.md) cover runtime versions in images.
- [Machine identification](proposals/hardware-fingerprint-reidentification.md) covers Windows collection and matching across an OS change.
- [GPU partitioning](proposals/gpu-partitioning-mig.md) covers detection and placement on MIG slices.
- [GPU draining](proposals/gpu-drain-semantics.md) considers memory held by unrelated processes.
- [Engine memory shares](proposals/engine-memory-share-at-start.md) would calculate a share when the engine starts.
- [Host RAM](proposals/host-ram-booking.md) covers measurement, reserves, start admission and sharing.
- [Node-managed volumes](proposals/node-managed-volumes.md) would extend weights storage to kernel caches and shared memory.

### Models, measurements and diagnostics

- [Catalog references](proposals/catalogs.md) covers hardware products, path reuse and private upstreams.
- [Deploy profile research](proposals/ai-deploy-profiles/README.md) covers evidence, alternate deployment targets and tooling.
- [Embedding workloads](proposals/embedding-benchmark.md) considers image data sets and batching.
- [Benchmark energy](proposals/benchmark-energy.md) describes GPU energy measurements per level.
- [Log sources](proposals/gpu-memory-breakdown-and-logs.md) covers previous processes, more journals and service logs.
- [Abandoned streams](proposals/console-log-streaming.md) asks when to mark a stream interrupted.
- [Resource alerts](proposals/control-plane-machine-resource-alerts.md) covers CPU, memory and disk on control plane machines.

### Installation and distribution

- [Machine roles](proposals/one-machine-agent-with-roles.md) and [Kubernetes execution](proposals/kubernetes-container-executor.md) explore alternative deployment models.
- [Build tools](proposals/build-tools-built-once.md) describes reuse across release builds.
- [Pull-through caches](proposals/pull-through-caches.md) covers model images and files.
- [Release signatures](proposals/signed-releases.md) covers verification and rollout.
- [Docker Hub trust](proposals/trusted-certificate-authorities-per-machine.md) considers mirroring images behind a TLS inspection proxy.
