# Inference plane

The inference plane runs on GPU hosts and applies deployment requests.

A privileged node service manages GPU allocation and containers. Inference workloads remain unprivileged and receive only their assigned GPU or MIG device.

The lifecycle manager sends current host and per-GPU telemetry on the outbound management gRPC stream every three seconds. For historical metrics, lifecycle-manager-owned `vmagent` scrapes the node's `/metrics` on its health and status Unix socket and writes through the lifecycle manager's loopback relay to the control-plane machine the management stream is connected to. No inference-node metrics listener is exposed to the network. See [`../../contracts/metrics.md`](../../contracts/metrics.md) for the authoritative contract.

See [`hardware-providers.md`](hardware-providers.md) for the prioritized hardware landscape and the proposed modular discovery, telemetry, and allocation architecture.

See [`direct-process-engines.md`](direct-process-engines.md) for native engine priorities, adapter boundaries, model ownership, and delegated host runtimes such as Ollama and LocalAI.

See [`development.md`](development.md) for containerized and native direct-process development workflows.

See [`docker-runtime-detection.md`](docker-runtime-detection.md) for how an inference node determines its execution class, the Docker reason codes, and the diagnostic trace.

See [`native-packaging.md`](native-packaging.md) for the accepted packaging: one Go binary per operating system and CPU architecture paired with the pinned vmagent, startup detection of the execution class, service privileges, native installation, bucket distribution, signing, upgrade, and rollback.

See [`install-compatibility.md`](install-compatibility.md) for the installer's external-command behavior across the supported operating systems, the known failure modes, and the verification pattern each command requires.
