# Lifecycle-manager packaging

How the inference node's software is packaged. How a release is built, published
and promoted is `docs/architecture/release-and-distribution.md`, which this document
follows.

## Decision

Package the lifecycle manager as **one Go binary per operating system and
CPU architecture**, paired with the pinned vmagent binary, a manifest, and
gzip. The build entry point is `planes/inference/deploy/build.sh`;
a release is opened by `release/release.sh`, and its candidates are cut when its pull request is merged.

One artifact serves both execution classes. The operator chooses only their
operating system and CPU architecture. The lifecycle manager probes the
container runtime at startup and declares its execution class from that
result. There is no separate container installer and no separate
direct-process installer.

Each tarball contains:

- the `onprem-ai-node` lifecycle-manager binary;
- the pinned vmagent binary (the node supervises it, fetched and
  digest-verified once at build time by the packaging scripts).

| Artifact | Execution class | Status |
|---|---|---|
| `onprem-ai-inference-node-macos-arm64` | direct-process only | supported |
| `onprem-ai-inference-node-linux-amd64` | probed: container or direct-process | supported |
| `onprem-ai-inference-node-linux-arm64` | probed: container or direct-process | supported |
| `onprem-ai-inference-node-windows-amd64` | direct-process | deferred; see Windows support |

macOS ships arm64 only, and an Intel Mac has no Metal GPU to schedule, so
its direct-process capability would be CPU-only.

Artifacts are immutable and identified by version and SHA-256 digest. Build
the Linux targets on native builders (cgo compiles the NVML binding);
darwin-arm64 cross-compiles as pure Go.

### Version identity

The lifecycle manager's release identity is the `StableReleaseVersion` constant in
`internal/version/version.go` — the single place a version is named — and
cutting a release commits the bump together with its annotated
`node/vX.Y.Z` tag. Nothing derives a version from history at build time. A
built artifact compiles the constant in and reports it, so an installed
inference node names the release it was built from without git, without the
repository, and without an operator-set environment variable. `onprem-ai
version` prints the same value.

That is the version the node sends to the control plane as
`NodeHello.lifecycle_manager_version`, stored as
`inference_nodes.lifecycle_manager_version`, and shown per node on the
Servers page. A node that reports `unknown` was started from a tree with no
compiled-in identity; the UI shows the absence instead of substituting a
number.

A working tree is not an artifact and has no release version of its own, so
`dev/run-dev.sh` stamps `APP_VERSION` from `dev/build-version.sh`, which
reports the declared release together with the state of the tree:
`3.0.0-dirty` for a dirty tree, `3.0.0-716559a` for a clean commit that
carries no tag, and `3.0.0` for the commit the release tag names.

The control plane's version is a separate number on a separate artifact
from a separate machine, under its own tag rule, read back through
`control_plane.build_version.installed_build_version()` and answered on
`GET /api/version` for the browser to label the header and footer. The
frontend is deliberately not handed that number as a build argument or
baked-in constant -- it is built and upgraded separately from the API, so a
baked value would eventually advertise a release the control plane behind
it is not running. Two disagreeing numbers mean an upgrade has not rolled
through the inference plane yet, which is the fact to show, not a
discrepancy to average into one "cluster version".

A Linux artifact carries every Linux hardware observation binding (NVIDIA
NVML through cgo) rather than one vendor variant per artifact. A binding
that cannot initialize reports an explicit status, so bundling them costs
nothing and removes a second axis of installer choice.

## Execution-class detection

The lifecycle manager must not infer its execution class from the operating
system. It probes the container runtime the same way a hardware provider
probes its device access, and reports:

```text
status        AVAILABLE | UNSUPPORTED | MISCONFIGURED | FAILED
reason_code   stable canonical ID
message       complete sanitized detail
retryable     whether operator action can change the result
observed_at
context       bounded non-secret specifics
```

Use the `ErrorDetail` shape already defined in `inference_management.proto`. Do not encode the reason into the status enum: a closed enum drives scheduling and presentation, and an open `reason_code` vocabulary carries specificity without a contract change for every newly discovered condition.

Container-runtime reason codes:

```text
gpu-not-supported-in-docker-macos    containers run in a Linux virtual machine; no GPU reaches them
gpu-not-supported-in-docker-desktop  Docker Desktop on Linux has the same limitation
gpu-not-available-in-docker          daemon is healthy but exposes no route to the reported devices
docker-not-installed
docker-daemon-not-running
docker-socket-permission-denied
container-admission-control-not-running
container-admission-control-bypassed
docker-api-version-too-old
```

`docker-runtime-detection.md` defines the complete check sequence, the full reason-code table, and the retryability invariant.

Availability alone is not the signal. The question is whether the container runtime can reach the compute devices this inference node reports. On macOS, Docker Desktop and the Apple container runtime execute workloads in a Linux virtual machine with no Metal passthrough, so a container receives CPU only while the Apple GPU stays idle. The macOS container probe therefore returns `UNSUPPORTED` with `gpu-not-supported-in-docker-macos` and `retryable = false` **even when a healthy container runtime is installed and running**. The same rule applies to a Linux virtual machine whose GPUs are not passed through.

A failed probe must never silently downgrade an inference node to direct-process. A container runtime that is present but unusable is `MISCONFIGURED` with the actionable reason preserved, so an operator sees why scheduling capacity disappeared.

An explicit configuration override pins the execution class. A pinned class whose probe does not support it fails at startup with the complete probe reason; it does not fall back.

## Privileges

Installation requires root. A signed system package writes immutable version directories, service-owned state directories, and a `launchd` daemon or `systemd` unit. This is a one-time, auditable operation performed by the package manager.

The lifecycle-manager process runs as an unprivileged service account. It needs:

- its own state, cache, log, and model-weight directories;
- read access to vendor device nodes and management libraries for telemetry, which default to world-readable and do not require root;
- on a container inference node, access to the restricted Docker API socket described below.

Do not add the service account to the `docker` group. Docker socket access is root-equivalent, because any client holding it can start a privileged container that mounts the host filesystem. Granting it to a network-connected agent would defeat the unprivileged-workload boundary.

A container inference node installs the `container-admission-control` component instead. The proxy holds the real Docker socket and exposes a restricted socket owned by the service account, permitting only the operations the container executor requires and rejecting privileged containers, host namespaces, arbitrary bind mounts, arbitrary device mappings, and exec. The lifecycle manager speaks the ordinary Docker HTTP API over that socket through one reusable asynchronous client.

The proxy runs as root, so it lives where only root may write: `/opt/onprem-ai/libexec/container-admission-control` (root:root 0755), never in the service account's version root. The install runs as root and installs it there from the release archive, verified against the release manifest in the root process. An update from the control plane runs as the service account and writes nothing there: when a release changes the proxy, the node asks the machine and the root updater — `/opt/onprem-ai/libexec/update-root-programs`, run by `onprem-ai-root-programs.service` — fetches that release from the distribution address configured under `/etc`, verifies it by digest, and installs the release's root-run programs, itself included, before the node switches. The design and its trust rules are `docs/architecture/inference-node-root-program-updates.md`.

The macOS package never installs the proxy. Because macOS is permanently direct-process, the lifecycle manager needs no container socket, so it installs as a plain system daemon rather than a per-user agent.

### The machine-identity helper

Linux installs one more deliberately-privileged component: `onprem-ai-machine-identity.service`, a oneshot that runs as root at every boot and writes `/run/onprem-ai/machine-identity.json` (mode 0640, `root:onprem-ai`) through `/opt/onprem-ai/libexec/collect-machine-identity`. It exists because the hardware fingerprint's strong tiers read facts the service account cannot: the SMBIOS identity files (`product_uuid`, `product_serial`, `board_serial`, `chassis_serial`) are `0400 root` with no permission mechanism — sysfs attributes take neither an ACL nor a udev mode — and the TPM's endorsement-key public half needs the `tss` device. The helper reads them once and hands them to the node as a file (the node reads its path from `MACHINE_IDENTITY_FILE`); the node's own reads stay unprivileged and always win, the file only fills what they could not make. The helper deliberately does not exist on macOS: Apple's serial number and hardware UUID arrive unprivileged through `system_profiler`.

The helper lives in `/opt/onprem-ai/libexec`, root-owned and outside the service account's writable version root — a script a root unit executes must never live where the service account can rewrite it — and its output in `/run/onprem-ai`, root's runtime directory the service account's group may read, created at every boot by `/etc/tmpfiles.d/onprem-ai.conf`. `tpm2-tools` is optional: without it the endorsement-key tier is an honest absence and the fingerprint answers from the tiers below. The full layout and its ownership rules are `docs/architecture/inference-node-file-layout.md`.

## Distribution and trust

Distribute through the S3-compatible distribution bucket under immutable,
tag-derived version prefixes, per
`docs/architecture/release-and-distribution.md`: tag-based
candidates staged by CI, promotion as a byte-identical copy, a one-line
installer over plain HTTPS for the first installation, and
operator-initiated, digest-pinned updates from the control plane
afterwards. Version-prefixed keys are write-once; the manifest carries the
SHA-256 of every file; consumers pin the digest.

Registry distribution stays where it already applies: model images and
catalog images are OCI artifacts. The node's own software is not.

Operating-system signing still applies on top:

- **macOS:** wrap the binary in a Developer ID-signed and notarized `.pkg`, install a `launchd` daemon, and sign all nested Mach-O files.
- **Ubuntu:** wrap the binary in a signed `.deb` and install a `systemd` service.
- **Windows:** wrap the binary in an Authenticode-signed installer and register a Windows service.
- **Developer convenience:** a Homebrew tap can install the same signed macOS artifact, but Homebrew is not the canonical artifact store.

Install immutable versions side by side and switch an active symlink only after the new service passes readiness checks. Keep the previous version for rollback.

Suggested locations:

```text
macOS:
  /Library/Application Support/onprem.ai/versions/<version>/
  /Library/Application Support/onprem.ai/state/

Ubuntu:
  /opt/onprem-ai/inference-node/<version>/
  /opt/onprem-ai/libexec/
  /var/lib/onprem-ai/inference-node/
  /var/cache/onprem-ai/inference-node/
  /etc/onprem-ai/
```

Runtime caches, SQLite state, credentials, logs, model weights, and engine installations must remain outside the immutable application directory.

## Runtime policy

Use explicit writable cache locations because a service account might not have a normal home directory. The package must start without network access beyond the initial download; the binary is self-contained, with no interpreter or language runtime to install.

The lifecycle manager does not update itself autonomously. An operator initiates upgrade and rollback from the control plane, per the core operating principle in the repository README; the node then applies the requested version through its version-switch capability. Reaching a shell on the inference node is a break-glass path, not the supported upgrade procedure.

Hardware drivers and inference engines are not bundled into the lifecycle-manager artifact:

```text
lifecycle manager != hardware driver != inference engine != model weights
```

The macOS artifact includes the Apple Metal observation binding. Linux artifacts include the Linux vendor observation bindings. Vendor drivers and native management libraries remain host prerequisites. Direct-process engines such as llama.cpp, MLX-LM, or vLLM-Metal are independently installed, versioned, discovered, and approved.

## Windows support

Windows is a planned fourth artifact, not a current deliverable. Two independent prerequisites are unmet. Every piece the deferral holds -- toolchain, packaging, the inventory collector's Windows reads, the exclusivity scan, boot identity, the execution-class decision -- is kept as one checklist in the workdown register (`docs/proposals/flagged-gaps.md`, the Windows artifact entry), so the day a build path is pinned the list already exists.

**Toolchain.** Go cross-compiles to Windows, but the Linux NVML binding is cgo and has no Windows cross-build story in the pinned toolchain, and the signing/installer toolchain for Windows is not yet provisioned. The artifact stays deferred until a Windows build path is pinned and gated.

**Updates.** Windows is not a supported install target for the updater's
`current`-symlink version switch in this slice: flipping a symlink on
Windows requires a developer-mode or elevated privilege the node's
unprivileged service account does not carry, so the software update
(download, install side by side, switch) is Linux and macOS only until a
Windows restart mechanism that does not depend on symlink privilege is
pinned. This is the interim state, stated here explicitly per the
current-state documentation rule; whether to invest in closing it is the
Windows roadmap decision, not a defect.

**Application.** The lifecycle manager assumes POSIX in several places: boot identity reads `/proc/sys/kernel/random/boot_id`, system and processor identity read `/sys/class/dmi/id` and `/proc/cpuinfo` or `system_profiler`, and container-environment detection reads `/proc/1/cgroup`. On Windows these fall through to the inferred `go-platform` identity branch and produce almost no system identity. A Windows provider would supply the equivalent facts from the operating-system management interfaces. NVML is available on Windows, so the NVIDIA provider would largely work unchanged.

Windows would ship as direct-process. Container execution on Windows means Docker Desktop over WSL2, which places workloads in a virtual machine and raises the same compute-device-visibility question as macOS; it must be answered by the container probe, not assumed.

Until then, keep the platform-specific code behind the existing provider and inventory seams so that adding Windows is additive. Do not introduce further unguarded POSIX assumptions.

## Required acceptance tests

A release is valid only if it:

1. starts without network access beyond the initial download, with no language runtime installed, and without a writable home directory;
2. reports its compiled-in version through `onprem-ai-node version` and `NodeHello.lifecycle_manager_version`, shown per node on the Servers page;
3. discovers the target hardware, and reports NVML honestly unavailable where the vendor userspace is absent instead of failing;
4. connects through gRPC and persists SQLite state;
5. starts under `launchd` or `systemd` without a writable home directory;
6. runs as an unprivileged service account that is not a member of the `docker` group;
7. probes the container runtime and declares the expected execution class, including `gpu-not-supported-in-docker-macos` on macOS with a container runtime installed;
8. reports an actionable sanitized reason, and does not fall back silently, when a container runtime is present but unusable;
9. handles termination signals cleanly;
10. passes package-signature and, on macOS, Gatekeeper/notarization checks;
11. upgrades atomically with a readiness-gated switch and rolls back to the previous version directory.

## Alternatives considered

- **Separate container and direct-process installers:** rejected. The execution class is a property of the host at runtime, not of the download. Two installers make the operator predict a fact the node can determine for itself, and a wrong choice produces an inference node that advertises capabilities it does not have.
- **OCI registry for the node's own software:** rejected for the node binary (retained for model images); a single file per target gains nothing from image machinery and loses the one-line install. See `docs/architecture/release-and-distribution.md` (What a release contains).
- **Homebrew alone:** good developer installation channel, but not suitable as the canonical enterprise or offline distribution mechanism.

## References

- `docs/architecture/release-and-distribution.md` — the release and distribution design this packaging follows.
- `planes/inference/deploy/build.sh` and `release/release.sh` — the build entry point and the release script.
- [Apple software distribution](https://developer.apple.com/documentation/xcode/packaging-mac-software-for-distribution)
- [Apple notarization](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution)
- [Homebrew bottles](https://docs.brew.sh/Bottles)
