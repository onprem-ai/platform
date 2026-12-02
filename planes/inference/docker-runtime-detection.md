# Docker runtime detection

Status: accepted, 2026-09-02

## Purpose and scope

An inference node must declare exactly one execution class during registration. This document defines how the lifecycle manager determines that class, how it reports the reason, and how an operator inspects the decision after the fact.

It covers Docker and Podman. On Podman the node reaches Podman's Docker-compatible socket (`/run/podman/podman.sock`, served by `podman.socket`) through the container admission control, and every check below runs unchanged against it. The engine is chosen once, at the first install: Podman when its socket is on the machine, else Docker, written into the node's configuration as `CONTAINER_ENGINE=podman|docker` and never detected again, so installing the other engine later changes nothing. Where Podman answers differently, the adapter reads it from the daemon's own facts: Podman registers no `nvidia` runtime but resolves GPUs by their CDI names (`nvidia.com/gpu=<UUID>`), and it knows no `local` log driver, so a replica's output is kept by `k8s-file` with the same rotation. Podman confines containers on any machine with SELinux, so the install labels every directory containers mount (the model weights, the deployment plans, the GPU monitoring counters) `container_file_t`. The control plane on a Podman machine runs with the `podman` command and `podman compose`, and the install starts `podman.socket` itself. We do not accept `podman-compose` as the compose provider, because it does not support `--project-directory` ([containers/podman-compose#542](https://github.com/containers/podman-compose/issues/542)) or `ps --format json` ([containers/podman-compose#807](https://github.com/containers/podman-compose/issues/807)), which every compose call and the service checks use. The provider is Docker's compose program (`docker-compose-plugin`), a client only that runs no Docker daemon, and `podman compose` chooses it first. `podman-compose` is to be accepted once those are fixed. containerd is out of scope.

## Decision

The lifecycle manager runs two independent probes.

- **The light probe** runs once during startup. It is passive, requires no network, has no side effects, and is the sole input to the declared execution class.
- **The full verification** runs when the control plane requests it. It starts a throwaway container that requests the reported compute devices and confirms they are visible inside it. It is diagnostic only and never changes the declared execution class.

The execution class does not change for the life of the process. A host whose Docker daemon starts later reports container capability after the lifecycle manager restarts.

## Execution-class determination

The light probe is an ordered list of named checks. Each check returns a `DockerRuntimeCheck`; the probe appends every outcome to a trace and stops at the first fatal failure. Checks that do not run are still recorded, with `result = skipped` and the name of the check that short-circuited them, so the trace always accounts for every check in the sequence.

| # | Check | Fatal on failure |
|---:|---|---|
| 1 | `host-platform-supports-containers` | yes |
| 2 | `docker-socket-present` | yes |
| 3 | `docker-daemon-reachable` | yes |
| 4 | `docker-api-version-supported` | yes |
| 5 | `container-admission-control-configured` | yes |
| 6 | `docker-not-desktop-on-linux` | yes |
| 7 | `gpu-reachable-from-containers` | yes |

Check 1 fails on macOS. Docker Desktop and the Apple container runtime execute workloads in a Linux virtual machine with no Metal passthrough, so no accelerator of any kind reaches a container. This is true even when a healthy Docker daemon is installed and running, so the check is evaluated before any daemon contact.

Check 2 discovers the socket. An inference node installed with the install command has `CONTAINER_ADMISSION_CONTROL_SOCKET_PATH` set (the installer writes it), and then the container-admission-control's socket is the only candidate: the node never reaches Docker's own socket past the proxy's allowlist, and an absent or broken proxy is reported, never bypassed. The path alone says a proxy is installed. Without it (the development session, macOS), an operator is never required to supply a path; `DOCKER_API_SOCKET_PATH` exists only as an escape hatch. Candidates are then tried in this order, and only Linux reaches this check because macOS is already fatal at check 1:

```text
DOCKER_API_SOCKET_PATH        explicit override, when set
DOCKER_HOST                   respected when set; a non-unix:// value is recorded as unusable
/var/run/docker.sock          standard installation
/run/docker.sock              systemd hosts where /var/run is a symlink
$XDG_RUNTIME_DIR/docker.sock  rootless Docker
/run/user/<uid>/docker.sock   rootless Docker, explicit form
~/.docker/desktop/docker.sock Docker Desktop for Linux
```

The check records every candidate it tried and the outcome for each, so an operator can see that discovery ran and what it found rather than inferring it from a single failure code. An outcome is one of `present`, `absent`, `denied(EACCES)`, `unreadable(...)` or `unusable-scheme(...)`, and a candidate the node could not check is never recorded as absent, so a socket under a directory the service account cannot traverse is visible in the trace as a permissions problem rather than a missing file. The distinction is in the trace, not in the verdict: the reason code still comes from whether a `docker` binary is on `PATH`, so an operator reading only the code may still see `docker-not-installed` and must consult the trace to learn the path was denied. `unusable-scheme` is how a `DOCKER_HOST` the node recognises but cannot use -- `tcp://`, `ssh://` -- reaches the trace instead of being passed over, which would leave the verdict describing a different daemon than the operator configured.

The same treatment applies to `/dev/kfd` in check 7: a device node that cannot be stat()ed reports why, because a permission problem and a missing driver have different remedies.

Two outcomes are distinguished, because their remedies differ. No socket at any candidate and no `docker` binary on `PATH` yields `docker-not-installed`. No socket at any candidate while the binary is present yields `docker-socket-not-found`, whose remedy is to supply the path or start the daemon as the expected user. Reporting the second as the first would tell an operator to install software they already have.

A socket path that exists is not evidence that the daemon is running; only check 3 establishes that.

Check 3 issues `GET /_ping`. A refused connection, a timeout, and an authorization failure are three different operator problems and produce three different reason codes. A plain Docker socket has no authentication, so an authorization failure there is an `EACCES` at `connect(2)` rather than an HTTP status; a restricted proxy in front of the socket answers `401` or `403` instead. Both yield `docker-socket-permission-denied`. Checks 4, 6 and 7 issue their requests through the same mapping, so the same fault reports the same code whichever check reaches the daemon first.

Check 4 issues `GET /version` and compares the reported API version against the configured minimum. The default minimum is `1.44`, the first version whose `GET /info` reports `CDISpecDirs`, which check 7 relies on.

Check 5 fails with `container-admission-control-bypassed` when configuration requires the restricted Container admission control and the resolved socket is not its socket. A node configured with the admission control whose socket is missing (check 2), or does not answer (check 3), reports `container-admission-control-not-running` instead of the codes for Docker's own socket: the fix is to start the admission control, not Docker. See `native-packaging.md` for why the service account must not hold the real Docker socket.

Check 6 issues `GET /info` and fails when the daemon reports Docker Desktop on a Linux host. Docker Desktop for Linux also runs a virtual machine, so a developer host running it instead of Docker Engine cannot pass accelerators through.

Check 7 runs only when the hardware providers reported at least one accelerator; on a node with none it is recorded as `skipped` and the probe succeeds. Having no accelerator is a hardware-inventory fact reported separately, and conflating it with a container-runtime fault would make a CPU-only node look broken. When accelerators are present, the check confirms the daemon exposes a route to them: a registered `nvidia` runtime or a non-empty `CDISpecDirs` for NVIDIA devices, and `/dev/kfd` for AMD devices. A reported accelerator whose vendor has no known route yields `gpu-not-available-in-docker`.

## Reason codes

A reason code is a stable `CanonicalId`. The code names the condition; the platform and other specifics belong in `context`.

| Reason code | Retryable |
|---|---|
| `gpu-not-supported-in-docker-macos` | no |
| `gpu-not-supported-in-docker-desktop` | no |
| `gpu-not-available-in-docker` | yes |
| `nvidia-container-runtime-not-registered` | yes |
| `amd-gpu-devices-not-available-in-docker` | yes |
| `docker-not-installed` | yes |
| `docker-socket-not-found` | yes |
| `docker-daemon-not-running` | yes |
| `docker-daemon-timeout` | yes |
| `docker-socket-permission-denied` | yes |
| `docker-api-version-too-old` | yes |
| `docker-api-version-unreadable` | yes |
| `container-admission-control-not-running` | yes |
| `container-admission-control-bypassed` | yes |
| `docker-probe-failed` | yes |
| `docker-verification-image-unavailable` | yes |
| `docker-verification-container-failed` | yes |

A code containing `not-supported` describes a condition the host can never satisfy and is never retryable. A code containing `not-available` describes a condition configuration can fix and is always retryable. A test enforces this over the whole table.

Vendor-specific codes are preferred where a vendor-specific remedy exists. `nvidia-container-runtime-not-registered` names its own fix; a neutral code would send an operator to the source.

## Verdict

```text
DockerRuntimeProbeResult
├── status                  AVAILABLE | UNSUPPORTED | MISCONFIGURED | FAILED
├── execution_class         CONTAINER | DIRECT_PROCESS
├── reason_code             CanonicalId | None
├── message                 complete sanitized detail | None
├── retryable               bool
├── docker_api_version      ObservedText | None
├── docker_server_version   ObservedText | None
├── checks                  tuple[DockerRuntimeCheck, ...]
└── observed_at             datetime
```

```text
DockerRuntimeCheck
├── name                    CanonicalId
├── result                  PASSED | FAILED | SKIPPED
├── detail                  sanitized text | None
└── elapsed_milliseconds    int
```

Both are carried by the probe's structs in `planes/inference/lifecycle-manager/internal/containers/probe.go` (`ProbeResult`, `CheckResult`). `status` reuses the existing provider status vocabulary rather than introducing a parallel one. `status = AVAILABLE` yields `execution_class = CONTAINER`; every other status yields `DIRECT_PROCESS`.

An explicit configuration override pins the execution class. Pinning `direct-process` is always legal, because every host can run a supervised process. Pinning `container` on a host whose probe did not reach `AVAILABLE` fails startup with the complete probe reason; it does not fall back.

`declared_execution_class(probe_result, override)` combines the probe and the pin, and is the only place that does. `NodeHello`, the startup pin check, and `onprem-ai-node doctor` all read it, so what an operator is shown can never disagree with what the node registered.

`onprem-ai-node doctor`'s exit code answers "is this node working as configured?", not "is this node maximally capable?". It reports `degraded` and exits non-zero when, and only when, the probe status is `FAILED` (the probe itself broke, so the execution class rests on no evidence), or `EXECUTION_CLASS=container` is pinned and the probe did not reach `AVAILABLE`, or no hardware provider is usable.

Being direct-process is never degraded on its own, whatever the reason -- macOS, no Docker, a stopped daemon, a permission problem. Without a pin the operator has expressed no requirement for container execution, so a node that comes up direct-process has done nothing wrong; the verdict, reason code and trace still report exactly what happened. This is what makes the pin useful rather than merely restrictive: an operator who requires containers says so, and `doctor` then enforces it.

## Diagnostic trace

The trace is emitted as structured log lines. It is not persisted and not exposed over HTTP. The lifecycle manager runs under `launchd` or `systemd`, whose journals capture service output by default, so the operator's existing log retention is the collection mechanism.

Every line carries an identical prefix so one search returns the whole decision:

```text
Docker runtime check: name=docker-daemon-reachable result=failed elapsed_ms=3 detail=ConnectionRefusedError: [Errno 61] Connection refused
Docker runtime check: name=gpu-reachable-from-containers result=skipped detail=short-circuited by docker-daemon-reachable
Docker runtime probe: status=misconfigured execution_class=direct-process reason_code=docker-daemon-not-running retryable=true passed=2 failed=1 skipped=4
```

`onprem-ai-node doctor` re-runs the light probe and prints the same result as JSON, alongside the existing hardware-provider report. One concept, one name: the model is `DockerRuntimeProbeResult`, the runtime-state attribute is `docker_runtime_probe_result`, and the JSON key is `docker_runtime_probe_result`.

## Wire exposure

`NodeCapabilities` gains one field:

```proto
ErrorDetail container_runtime_error = 10;
```

The field name stays neutral to match the adjacent `container_runtime` and `container_runtime_version` strings, whose value is `"docker"`. It carries the reason code, sanitized message, retry classification, and a bounded `context` holding the check counts and Docker versions. It is absent when the probe succeeds.

The complete trace is not sent. The control plane needs the verdict to explain reduced capacity in the fleet view; the step-by-step detail belongs in the node's log.

## Full verification

The control plane requests full verification over the management stream; an operator triggers it from the fleet view. Per the core operating principle in the repository README, no routine operation may require a shell on the inference node, so this cannot be a CLI-only capability. `onprem-ai-node doctor --verify-containers` runs the same code path and remains a break-glass path for a node that cannot reach the control plane.

Full verification runs the light probe, and on success continues with:

| Check | Failure code |
|---|---|
| `docker-verification-image-available` | `docker-verification-image-unavailable` |
| `docker-verification-container-runs` | `docker-verification-container-failed` |
| `gpu-visible-inside-container` | vendor code from the table above |

Full verification pulls its image from a registry. `DOCKER_VERIFICATION_IMAGE` names it and defaults to a minimal image such as busybox, pinned by BOTH tag and digest in the form `busybox:1.36.1@sha256:...`. The digest is the guarantee; the tag is documentation, so a reader can tell what the image is without resolving the digest. A tag alone would let the artifact under test change beneath a fleet.

TODO: embed a minimal rootfs in the inference-node artifact and import it with `POST /images/create?fromSrc=-` instead of pulling. A static binary that stats the device nodes is roughly 20 KB per architecture, or about 5 MB if busybox is shipped rather than written. That removes the registry dependency entirely and makes full verification work on an air-gapped node. Deferred because it adds a cross-compilation step to the node build. Image acquisition failure and device invisibility are separate codes, so a registry or network fault is never reported as a GPU problem.

This is the one part of detection that requires network access, and only when an operator asks for it. The light probe remains offline, so the packaging requirement that a release start without network access is unaffected.

Two consequences follow. An air-gapped inference node cannot run full verification unless its image is already in the local image store; `docker-verification-image-unavailable` is the expected, correctly-reported outcome there. And an on-premises deployment with a private registry or a pull-through proxy must be able to point `DOCKER_VERIFICATION_IMAGE` at its own registry, so the setting takes a full image reference and never assumes a public default is reachable.

Pre-pulling the image during installation, where network access is available, makes later verification work without network. This is an installer option, not a runtime requirement.

The full verification removes its container and reports the removal outcome. It never writes the declared execution class and never runs during startup.

### Privileges

Full verification is reachable two ways, and the privilege question differs between them.

Triggered from the control plane, it runs as the lifecycle-manager service account. That account needs container-create rights, and `native-packaging.md` forbids granting it the real Docker socket, so the control-plane path depends on the `container-admission-control` component.

Run as `onprem-ai-node doctor --verify-containers`, it executes with the invoking operator's own Docker access and needs no proxy. This path is also what an operator uses on a node that cannot reach the control plane.

The two paths share one implementation and differ only in who triggers them and whose credentials reach Docker. The CLI path can therefore ship before the proxy exists; the control-plane path cannot.

The verification call set is small and fully known, so the proxy's initial allowlist is exact rather than speculative. The first three entries are read-only and are what the light probe itself requires: on a node with the proxy configured the light probe reaches the daemon only through the proxy, so a proxy that omits them makes every proxied node fail check 3 or check 4 and report `docker-daemon-not-running` for a daemon that is running.

```text
GET    /_ping                light probe: daemon reachability (check 3)
GET    /version              light probe: API version (check 4)
GET    /info                 light probe: Docker Desktop, runtimes, CDI directories (checks 6 and 7)
POST   /images/create        pull the verification image; pull a desired model image by digest
GET    /images/{name}/json   inspect a pulled model image: recorded digest and size
DELETE /images/{name}        remove a model image no longer in desired state
POST   /containers/create    create with the device request
POST   /containers/{id}/start
GET    /containers/{id}/json inspect result
GET    /containers/{id}/logs read device visibility output; read a replica container's log for its log-phase markers and for the log tail an error carries
DELETE /containers/{id}      remove
GET    /containers/json      list containers by ownership label (replica recovery and drift)
POST   /containers/{id}/stop stop a replica container with the stop timeout
POST   /containers/{id}/wait wait for a replica container to exit
POST   /networks/create      create a replica's private network
GET    /networks/{id}        inspect a replica's network
DELETE /networks/{id}        remove a replica's network
GET    /networks             list networks by ownership label (recovery)
GET    /events               read Docker daemon events for an error report package's timeline
```

The proxy rejects everything outside the endpoints listed above. Within them it rejects privileged containers, host namespaces, bind mounts outside the model weights root, `PortBindings` on any address but `127.0.0.1`, and device mappings other than GPU device requests.

The light probe issues only read-only requests and is safe over any resolved socket. Where the proxy is configured, it must allow `GET /_ping`, `GET /version` and `GET /info`, because those are the only endpoints the light probe uses. A configured proxy whose socket is absent fails check 2 with the proxy named as the one place the node looked.

## Contract additions

Full verification needs a request and a result on the management stream:

```proto
// ControlPlaneMessage.payload
DiagnosticRequest diagnostic_request = 15;

message DiagnosticRequest {
  string request_id = 1;
  DiagnosticKind kind = 2;   // DIAGNOSTIC_KIND_CONTAINER_VERIFICATION
}

// NodeEvent.payload
DiagnosticResult diagnostic = 13;

message DiagnosticResult {
  string request_id = 1;
  DiagnosticKind kind = 2;
  bool succeeded = 3;
  ErrorDetail error = 4;
}
```

`NodeEvent` already carries `event_id` and `occurred_at`, and the control plane already processes events idempotently by `event_id`, so no new delivery semantics are required.

## Startup ordering

Hardware providers initialize during application startup, before the Docker probe and before the management client starts. Check 7 requires the discovered devices, and `NodeHello` capabilities are currently built before any hardware is known because the telemetry collector initializes only after the gRPC handshake. The probe result is stored on the runtime state and read when the hello message is built.

## Configuration

```text
DOCKER_HOST                        respected when set
DOCKER_API_SOCKET_PATH             explicit socket override
DOCKER_API_MINIMUM_VERSION         default 1.44
CONTAINER_ADMISSION_CONTROL_SOCKET_PATH       set by the installer; the node's only Docker access when set
DOCKER_PROBE_TIMEOUT_SECONDS       default 5
DOCKER_VERIFICATION_IMAGE          full verification only
EXECUTION_CLASS                    auto | container | direct-process; default auto
```

## Error handling

Every check preserves the originating detail as `f"{type(exc).__name__}: {exc}"`. No check discards an exception.

An unexpected exception inside a check marks that check `FAILED`, sets the probe status to `FAILED` with `docker-probe-failed`, and preserves the message. The probe never raises into startup: a broken probe degrades the node to direct-process rather than preventing it from starting. The degradation is never silent, because it appears in both the log trace and `container_runtime_error`.

Detail text is sanitized before it is logged or sent. Redact userinfo from any URL, such as credentials in a TCP `DOCKER_HOST`. Cap each detail at a bounded length.

## Testing

- One test per reason code against a mocked Docker transport, asserting the exact ordered check sequence including which checks were skipped and why.
- macOS short-circuits at check 1 with a healthy daemon reachable. This is the regression that matters most: a Mac with Docker Desktop running must never declare container class.
- A socket path that exists while the daemon refuses connections yields `docker-daemon-not-running`, not `docker-not-installed`.
- A node reporting no accelerators skips check 7 and still reaches `AVAILABLE`.
- The retryability invariant holds across the entire reason-code table.
- Sanitization: credentials in a TCP `DOCKER_HOST` never reach a detail string, a log line, or `container_runtime_error`.
- An unexpected exception yields `docker-probe-failed` with the original message preserved, and startup completes.
- A pinned `EXECUTION_CLASS` the probe does not support fails startup with the probe reason.
- Every reason code has a matching section in the control-plane debug guide `inference-node-container-detection.md`, and the guide documents no code the table does not define. Adding a code without documenting its remedy fails the build.
- The reason-code table in this document matches the enum exactly, in both membership and retryability, and the proxy allowlist above permits every endpoint the light probe issues. A change to either side that is not made on both fails the build.

## Out of scope

containerd support. Persisting the trace. Serving the trace over HTTP. Re-probing after startup. Changing the execution class of a running process. Container replica execution itself, which is milestone 6. The `container-admission-control` component is a dependency of full verification and is specified separately; this document defines only the allowlist that verification requires.
