# Flagged gaps — the workdown register

Status: living register. Rule: **every gap anyone flags lands here in the
same conversation that flags it** — with what, where, why it matters, and
the acceptance that closes it. An entry leaves only by a change that lands
its acceptance, never by being forgotten. "Flagged" without a line here
means it does not exist.

This register versus GitHub tickets: a **ticket** is a unit of work
someone will pick up (triaged, scheduled or explicitly parked, referenced
by commits, closed by landing, where the design settles); this **register**
is the inventory of what the current tree is missing. A gap that will be
scheduled gets both — the ticket carries the work, and its register line
names the ticket as the home. A ticket alone is never the memory of a
tree-gap (tickets close and drift out of view); a register line alone is
never the carrier of scheduled work (nothing to assign, nothing for a
commit to close).

Created 2026-09-11, seeded from the Go-node swap effort's flags (each entry
names its source so the context can be recovered).

## Open — Go inference node

- [x] **A surviving container replica is not adopted at node restart** —
  CLOSED 2026-09-11 (68b20c8): the recovery semantics, case for case (adopt iff READY row + fingerprint labels
  + all running + one network — keeps serving, no second transition;
  orphans and leftover rows stopped/removed/deleted with the recovery's own
  reasons; the port-map read-back the observation lacked). Acceptance MET,
  proven live: the node restarted mid-serving and adopted the one
  surviving engine container (startedAt unchanged, revision replayed with
  no new container, no drain), held the GPU, re-advertised the route, and
  the gateway answered. 10 tests over the full recovery
  inventory, 1:1; undeploy-after-adoption leaves no orphan.

- [x] **The audit ledger's `node.adopted` rows are never written in
  production**: the composition root wires `SetAuditRecorder` AFTER
  `Initialize` (main.go:377 vs :518), and `RecordNodeAdopted` is
  engine-PID-shaped for what is now mostly container adoption. Flagged by
  the adoption fix (2026-09-11). Acceptance: adoption (both paths) writes
  its audit row in production — the recorder wired before Initialize, the
  record carrying the container reality.
  it — READY kept, no second container, no gpu-in-use — and an undeploy
  after a restart stops the surviving container, with tests.
- [x] **Rejected desired states are not durably recorded.** The client
  answered REJECTED and forgot the attempt. Acceptance: the rejection (revision, error detail) persists
  node-side, queryable for the audit timeline.
  CLOSED 2026-09-11 (ec19e32): the arbiter persists rejections as ONE error report per refusal — landed on both rejection paths with the result's own code and redacted reason, this node and the revision involved; no second table exists.

- [x] **Progress-observation failures log unredacted and write no error
  report.** Acceptance: observation failures are
  redacted in logs and produce one error report per streak.
  CLOSED 2026-09-11 (ec19e32): the observe-failure path redacts before the log and records every failed pass (the writer's 60s window coalescing the streak).
  CLOSED 2026-09-11 (1f98418): both adoption paths write their ledger row in production — the recorder wired before Initialize, the record carrying the container reality (container_count, adopted_phase; engine_pid and survival on the direct-process path) per `docs/architecture/audit-log.md` ("The inference node's audit log"); refused writes fail each sweep loudly. 5 regression tests.
- [x] **No capture seam on the compute-device process handlers.** The
  handlers had no unexpected-exception capture.
  Acceptance: the handlers record unexpected failures as error reports
  (domain inference-nodes), wired in the composition root.
  CLOSED 2026-09-11: the seam landed (ec19e32) and is wired at the
  composition root — every compute-device process command's work runs under
  the unexpected-exception capture with domain inference-nodes, the
  operation in the operator's words the debug-guides mapping is
  authoritative for ("inspect this inference node's GPU processes" /
  "stop a GPU process on this inference node" — GPU, not compute device);
  a failing command becomes one error report while its failure is still
  logged in full (asserted in cmd/onpremai's wiring tests).
- [x] **Replay-persisted-desired-state failures are not reported**
  Acceptance: a replay failure writes an
  error report naming the revision.
  CLOSED 2026-09-11 (ec19e32): the five replay failure sites report with the exact domains, operations, and involved ids — internal/managementstream/replay.go; the composition-root calls landed with the same wave's cmd change (the replay block reports every failure through client.ReportReplayFailure, the API-gateway endpoint seam's parse failure included).
- [x] **The vmagent replay failure does not surface on the connection
  resource result.** The replay stores its vmagent
  reconciliation error and the connection
  ResourceResult carries it — FAILED with the exact detail
  (code victoria-metrics-reconciliation-failed, reason redacted,
  retryable), returned ahead of the supervised process's state;
  every live reconcile resets the field before applying and
  re-sets it on failure, and the replayed revision is the one
  whose resource results are reported on the next connection.
  The Go replay block reported the failure (the landed
  ReportReplayFailure) but the workload observer's vmagentConnectionResource
  read only the process state, and the replayed revision was never marked
  reconciling — the error reached no result at all. Flagged by the final
  closure wave (2026-09-11). Acceptance: the replay's vmagent failure
  reaches the connection resource's error through the exact field
  mapping, with a regression test over the composed path.
  CLOSED 2026-09-11: landed field-for-field — the workload observer carries
  the reconciliation error (the replay block sets it; the live
  desired-state observer resets before applying and re-sets on failure,
  feeding the SAME redacted detail to its RECONCILING result, the
  one-detail-two-carriers shape); the connection
  resource fails with it and returns before the process state is read; and
  Client.BeginReconciling marks the replayed revision as the one in force
  (previously unwired), so the failed connection
  resource is reported on the next connection and a fully restored
  revision reports APPLIED exactly once. The composed regression test
  (cmd/onpremai/vmagent_wiring_test.go) runs the replay leg over the real
  vmagent reconciler, store, and observer, asserts the exact mapping
  (kind/phase/code/redacted refusal/retryable), the wire-carried
  RECONCILING result through the real client and a fake control plane, and
  the live revision's reset restoring the resource.

- [x] **Pull fast-path signature re-verification + the snapshot-phase
  bundle verification** — CLOSED 2026-09-11 (8610d67 + cdb1a96): both run
  at their points in the flow, message-for-message — the fast path over
  the destination's pinned SHA256SUMS with the library's exact failure
  semantics (async_client.py:62-82, :262, :76-81); the snapshot phase
  before per-file access (snapshot.py:166-181), so unsigned models fail
  one phase earlier, matching the library's ordering. Acceptance met
  with 8 new tests (virtual Sigstore root, no network).
- [x] **`VerifyDockerContainers` has no production caller — the
  `onprem-ai-node doctor` diagnostics path is half-missing.** Acceptance: a
  `onprem-ai-node doctor`-style CLI command runs the verification against the real
  host and prints its outcome, sharing one implementation.
  CLOSED 2026-09-11: `onpremai node doctor [--verify-containers]` walks the
  doctor path, over the hardware report, and calls the landed
  containers.VerifyDockerContainers against the real host — one
  implementation, shared with the node's own startup, never a second copy.
  The verdict is the exact same computation; the
  outcome prints in the operator-message style (every expected condition
  with its next step, docker-probe-failed flagged as the defect it is)
  above the machine-readable JSON report, and the formatting is tested
  against fake verification results — no Docker in tests. The
  productionusage exception is deleted with the wiring.
- [x] **The deferred lint pass** — CLOSED 2026-09-11: `cmd/` (12) and
  `internal/managementstream` (28) at ZERO under the wired scanner, same
  rules as the completed pass — 30 honest fixes, 10 narrow same-line
  suppressions with true reasons, 0 not-fixed; the suite at 1,047 tests
  green. The whole module is now at zero lint findings.
- [x] **PARITY.md's 21 operator-message deviations were never transferred**
  from `OPERATOR_MESSAGES_AUDIT.md` (file:line pairs live only in the audit
  file). Acceptance: the deviations section exists in PARITY.md with the
  pairs, so it is self-contained. CLOSED 2026-09-11:
  the deviations section transferred from OPERATOR_MESSAGES_AUDIT.md into
  PARITY.md as its self-contained record (every entry with its
  file:line pair and the deviation's reason).
- [x] **downloadqueue's Store API is context-free** (46 callsites use
  `context.Background()` throughout; the store is
  ctx-free by design, a deliberate Go-idiom decision).
  Acceptance: a decision — either thread contexts through (a redesign with
  cancellation semantics) or document the stopgap as the accepted shape.
  CLOSED 2026-09-11: DECIDED — the Store STAYS
  context-free as the accepted shape, not a stopgap. The queue
  seam over opai-models' DownloadManager exposes no cancellation
  parameter by design: a queue mutation that was asked for must land even
  if its caller went away (the row is the truth, a cancel request survives
  its connection), and a dead worker is recovered by lease expiry, not by
  abandoned statements. The decision is recorded in the Store doc comment
  (internal/downloadqueue/store.go); the modelweights queue
  seam above the adapter is where caller deadlines already stop.
- [x] **modelweights does not build on GOOS=darwin** (`diskusage_linux.go`'s
  tag makes it linux-only; darwin has no statfs shim). Platform-support
  decision pending. Acceptance: either a darwin implementation or a
  documented platform-support statement.
  CLOSED 2026-09-11: IMPLEMENTED — the `_linux` filename suffix on a file
  whose own build tag said `!windows` was the entire blocker; the renamed
  diskusage_unix.go compiles the same statfs/Access shim on darwin through
  x/sys/unix (the disk-usage inventory is platform-portable the same way), and
  `GOOS=darwin go build ./internal/...` passes for the whole internal tree.
  Runtime darwin support beyond the build is not claimed (the GPU/container
  paths stay Linux-shaped); cmd/onpremai's darwin link needed
  internal/hardware's constructor moved off its own `_linux` suffix, which
  lands with the hardware wave's rename.
- [ ] **The Windows artifact: one ledger for every deferred piece**
  (2026-09-20; flagged in review of the hardware fingerprint re-identification's slice 6 — "easy to say 'once
  Windows comes', are we keeping track?" — and the answer was that the
  deferral lived in two prose homes and not in this register, whose rule
  says it lands here in the conversation that flags it). Windows is a
  planned fourth artifact, deliberately not a current deliverable
  (`native-packaging.md` §Windows support names the two prerequisites:
  the toolchain and the application). This entry is the workdown ledger
  for every piece the deferral holds, each with its home, so the day a
  Windows build path is pinned the checklist already exists:

  1. **Toolchain**: the pinned Windows cross-build — the Linux NVML
     binding is cgo with no Windows cross-build story in the pinned
     toolchain, and no signing toolchain is provisioned. Home:
     `native-packaging.md` §Windows support. Nothing else on this list
     is buildable until this is.
  2. **Packaging and service**: the
     `onprem-ai-inference-node-windows-amd64` artifact — an
     Authenticode-signed installer registering a Windows service, the
     equivalent of the macOS `.pkg`/launchd and Ubuntu `.deb`/systemd
     flows. Home: `native-packaging.md` (artifact table, signing
     section).
  3. **The hardware inventory's Windows collector**: today the fallback
     branch answers almost no system identity (boot identity, DMI,
     cpuinfo are POSIX reads; cgroup container detection likewise). A
     Windows collector supplies the equivalent facts from the OS
     management interfaces — and, with the hardware fingerprint re-identification shipped, the machine-identity
     signals: WMI's `Win32_ComputerSystemProduct` UUID and the board and
     chassis serials, `MachineGuid`, physical adapters' MACs, disk
     serials through `IOCTL_STORAGE_QUERY_PROPERTY`, NVML GPU UUIDs.
     Home: `docs/proposals/hardware-fingerprint-reidentification.md` (its
     per-platform matrix and its OS-switch acceptance criterion). The control-plane half — the
     ladder, the cross-platform normalization, adoption — is shipped and
     platform-agnostic; only the collection is gated.
  4. **The node-exclusivity scan**: `scan_other.go` is the honest stub
     on Windows — no process scan, so a takeover cannot name a holder;
     only the port probe runs. A Windows scan enumerates node processes
     through the management interfaces. Home:
     `internal/nodeexclusivity/scan_other.go`.
  5. **Boot identity**: `/proc/sys/kernel/random/boot_id` is POSIX; the
     Windows boot identity is whatever the platform seam answers today
     as its fallback. Home: the `platform` package's `BootID()`.
  6. **Execution class**: Windows ships direct-process (Docker Desktop
     over WSL2 places container workloads in a VM with the same
     compute-device-visibility question as macOS — answered by the
     container probe, never assumed). Home: `native-packaging.md`
     §Windows support.

  Already in place, no work: `config.go`'s Windows data-directory case
  (`LOCALAPPDATA`), the platform gate's `windows` vocabulary, the POSIX
  shims (`signal_windows.go`, `process_group_windows.go`,
  `diskusage_windows.go`) that keep the module cross-compiling.

  Acceptance: a Windows build path is pinned, and each numbered piece
  above lands with its own acceptance — the artifact installs and runs
  as a Windows service, the collector reports the full signal set, a
  second node process on the machine is refused by name, and (the
  OS-switch criterion of the hardware fingerprint re-identification) the same machine's Windows-era and
  Linux-era records match at the fingerprint matcher.

- [ ] **The execution-class / capabilities reporting** — fix in flight
  (2026-09-11); this entry closes when the panel shows the node as a
  container node and a deploy succeeds from the panel.

- [ ] **The console log producer is unwired** (2026-09-15; producer wired
  2026-09-16, this entry now tracks the archive flow alone). The console
  log streaming substrate — the `ConsoleLogChunk` contract payload, the
  control plane's `console_logs` package, the node's
  `internal/consolelog` producer, and the frontend's panel — landed with
  no production wiring; the inference service replica deployment
  (CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT, the
  containers' output from their start until the replica's terminal
  phase, the stream id on the replica status) is now its first producer
  and the productionusage register entries closed with it. What remains
  is the console log archive flow: the control plane's request of a
  finished stream's log file through the inference node file transfer
  and its storage under the console-log-archives prefix — the registry
  columns for it exist (migration 0028), the node writes every stream's
  file under `<data-directory>/console-logs/`, and nothing moves those
  bytes to the control plane yet. Direct-process replicas have no
  deployment console log stream (their workload is a process the
  engines package supervises; wiring its output capture is future work,
  named here so it is not forgotten). Acceptance: a finished stream's
  archive lands in object storage with its reference on the registry
  row, the panel's archive download answers, and a direct-process
  deployment streams or this entry records why it does not.

- [x] **The VRAM overcommit guard is built but never called.**
  `gpu_allocation.go` computes the per-GPU already-allocated totals "for
  the overcommit check" (line 99) and `CheckVRAMOvercommit` (line 145)
  carries the spec's rule with the `inference-service-replica-vram-
  overcommitted` message — and no production path invokes it (found by
  the production-usage audit's initial scan; only
  gpu_allocation_test.go calls it). A replica can be placed
  overcommitting VRAM. Acceptance: the allocation path calls the guard —
  an overcommitting placement fails with the overcommit message, with a
  test — or the guard's removal is recorded as a deliberate deviation in
  this register.
  CLOSED 2026-09-11 (1f98418): the guard runs inside the resolution, at the resolution's own step — the refusal verbatim (names the GPU and all numbers), fitting placements pass, unreadable-capacity cards skip; 3 regression tests incl. the full-reconciler refusal with nothing started.
- [x] **The executor health-probe leg is unwired.** The container and
  direct-process adapters implement `ContainerRuntimeExecutor.
  ProbeHealth` (container_adapter.go:226), and the interface carries the
  method — but the live probe loop reads the separate `HealthProbe` seam
  (`HostHealthProbe`), so the executor leg's only caller is
  container_adapter_test.go (the production-usage audit's initial scan).
  Acceptance: either the probe loop reads the executor's `ProbeHealth`
  itself, or the leg — interface method and both
  adapters — is removed with a deviation note; one health-probe
  implementation, wired.
  CLOSED 2026-09-11 (1f98418): DELETED — the probe runs from the host and the executor knows nothing of health probes; the host-side HealthProbe seam is the one implementation, wired at the composition root. Zero parallel implementations.
- [x] **The outbox's direct query/replay API is unwired.** `Outbox.
  EventsAbove`, `ReplayFrom`, and `HighestAppended` (nodeevents/
  outbox.go:263-294) have no production caller — the delivery loop goes
  through `sequenceddelivery.Deliver` inside `Outbox.DeliverEvents`
  (wired at managementstream/client.go:1409), which replays and clamps
  on its own; the direct API's users are outbox_test.go only (the
  production-usage audit's initial scan). Acceptance: remove the
  duplicate direct API, or wire it where the outbox is read
  directly — one query/replay path.
  CLOSED 2026-09-11: DELETED. Direct calls existed only because the delivery loop was
  hand-rolled per consumer; the unified replay/clamp/gap reporting lives in
  internal/sequenceddelivery, and the audit ledger's Phase-B delivery
  plugs into the same machinery (audit.NewDeliveryStream) — so the direct
  API was a test-only duplicate of the one delivery path. Its tests
  migrated to the production surface: outbox_test.go drives DeliverEvents
  connections (stamping, replay-above-cursor, events-lost lead, the
  cursor-above-highest clamp, the mismatched-row refusal through the
  round-failure hook); the phase-2 fixture and error-report read-backs
  collect through DeliverEvents; the high-water-mark assertion reads the
  state seam the adapter carries. Three productionusage exceptions
  deleted with the symbols.
- [x] **The audit recorder's same-transaction primitive is unwired.**
  `Recorder.RecordInTransaction` (audit/recorder.go:61) is the generic
  write-the-change-and-its-audit-row-in-one-transaction primitive, but
  every production dual-write goes through the combined-write seams
  (`RecordInferenceServiceReplicaPhaseTransition` and kin in state); the
  primitive's only caller is audit_test.go (the production-usage audit's
  initial scan). Acceptance: wire it at the next same-transaction write
  site, or unexport it — the same-transaction discipline
  (`docs/architecture/audit-log.md`, "Same transaction as the change") stays in
  one place.
  CLOSED 2026-09-11: DELETED. Read against that section: the same-transaction
  discipline is a property of every dual-write, not a primitive the
  recorder must carry — the recorder belongs at the exact
  state-change sites, and those sites are the state package's
  combined-write seams (UpsertModelWeightDirectory and kin over
  RunInTransaction + AppendAuditRecordInTransaction — the discipline in
  one place, fed by the recorder's Prepare* helpers). Phase B is delivery
  only (NewDeliveryStream over sequenceddelivery), so no same-transaction
  caller is coming; the next dual-write site gets its own state seam by
  the established pattern. The rollback proof in state/audit_test.go now
  runs over the state package's own primitives; the productionusage
  exception deleted with the symbol.
- [x] **Eight helpers had zero production callers** (the
  production-usage audit's initial scan): `containers.ContainerName` (materialization.go:133),
  `containers.AllCheckNames` (probe.go:172), `domain.
  ValidateCanonicalID` and `domain.MissingValueError`
  (computedevices.go:196, 217), `modelweights.
  DesiredStateResultFromObservation` (desired_state_result.go:17),
  `modelweights.ParseRetryAfter` (retry_after.go:16), `modelimages.
  ResourcePhaseForStage` (observe.go:64), and `reconciliation.
  HealthProbeResult` (probes.go:118, a type the live probe seam does not
  use). Acceptance: each is wired, or
  removed with a deviation note.
  AMENDED 2026-09-11 (94d5938): three of the eight resolved —
  DesiredStateResultFromObservation and modelimages.ResourcePhaseForStage
  removed (zero callers; the Go's synchronous pulls never observe
  mid-flight stages), ParseRetryAfter wired where the library floors
  the backoff (download.py:166, 234). Five remain: containers.ContainerName,
  containers.AllCheckNames, domain.ValidateCanonicalID,
  domain.MissingValueError, reconciliation.HealthProbeResult.
  AMENDED 2026-09-11 (node-doctor wave): four of the five resolved —
  containers.ContainerName and containers.AllCheckNames wired where the
  materialization and probe paths call them, domain.ValidateCanonicalID and
  domain.MissingValueError deleted with deviation notes (construction-time
  canonical-id validation has no Go call
  site; the invariants hold where the values arise, at the providers).
  One remains, for its owning agent: reconciliation.HealthProbeResult.
  CLOSED 2026-09-11 (decision wave): the last one resolved —
  reconciliation.HealthProbeResult DELETED with a deviation note: the
  type was the probe
  protocol's return shape, and the Go seam inlines the same
  verdict-and-detail pair as HealthProbe.Check's (bool, string), so the
  exported type was an unused duplicate of the signature it shadowed.
  All eight resolved; the entry closes.
- [x] **The internal API surface is massively over-exported.** The
  production-usage audit's initial scan: 895 exported internal symbols
  have zero production callers outside their own package — 110 of them
  zero production callers anywhere (triaged: 36 fixture/dev-tooling
  symbols, 14 deliberate test-only seams, the Phase-B delivery seam, 42
  contract vocabulary constants, and the 17 registered-gap symbols above,
  VerifyDockerContainers cross-referenced to its existing entry), and 785
  run via their own package only across 32 packages. The gate keeps both
  classes visible (per-symbol exceptions and per-package acknowledgments
  in internal/productionusage/exceptions.go); the blankets are
  acknowledged debt, not acceptance. Acceptance: a per-package
  unexport-or-accept decision — each package either unexports its
  in-package-only surface (its blanket is deleted and the gate holds
  without it) or records the keep in this register's over-export entry,
  the blanket reason naming the decision.
  CLOSED 2026-09-11 (the final closure wave): decided package by package —
  535 of the 782 in-package-only symbols UNEXPORTED (the audit's count
  dropped 782 → 247), five blankets DELETED outright (config, domain,
  filetransfers, telemetry, computedeviceprocesses — every in-package-only
  symbol unexported, the gate holds without them), and the remaining 27
  blankets rewritten so each names its keeps' true reason — constructor
  products behind wired exported constructors (revive's unexported-return
  guards the class), interface seams whose method names are pinned by
  production implementations in other packages (containers, state, nvidia,
  the gpuhost suite), contract vocabulary (the audit log's closed
  action/target/trigger/outcome names, `docs/architecture/audit-log.md`, the reason codes the wiring tests
  assert), and dev tooling (the fake control plane and fake gateway). The
  generic "over-exported surface" acknowledgment is gone from
  internal/productionusage/exceptions.go; git history records the pass. One silent
  break the audit itself caught before it shipped: unexporting the
  inspector seam's method name would have made the runtime assertion
  against nvidia's Provider never match — restored. Gates: build, vet,
  the full suite, -race per touched package, lint zero, and
  go vet -tags gpuhost ./tests/gpuhost/ throughout; 1079 test functions
  before, 1080 after (the same wave's vmagent regression test).
  REOPENED 2026-09-14 (the retirement decision's verification gate): the
  transparency-record landing (bc572ae) added internal/probeevidence with
  its three bounds (OutputLimit, ErrorLimit, ProbeLimit) exported but
  unlisted — the audit had been failing on main since that commit, caught
  when the retirement's full-suite gate ran the audit against a HEAD
  worktree to attribute a failure it did not cause. The package now
  carries the blanket the gate prescribes (the bounds are the hardware
  truncation regression's assertion vocabulary; their production use is
  the package's own capture path), and its unexport-or-accept decision is
  pending — the blanket exists until it lands.

- [x] **dev/run-dev.sh's compose-failure path dies with an unbound
  variable** (`cleanup_started`, line ~301 in its EXIT trap), skipping
  cleanup and orphaning the stop-watcher. Flagged by the capabilities-fix
  agent (2026-09-11). Acceptance: the failure path runs its cleanup
  completely; a test or a documented manual reproduction proves it.
  CLOSED 2026-09-11: FIXED and reproduced manually both ways. Root cause:
  bash destroys a function's locals BEFORE its EXIT trap runs when the
  shell exits on a failing statement under `set -e` — the forced
  `docker compose up` failure inside run_session tore the frame down, and
  cleanup_session died reading the unbound `cleanup_started` (the
  explicit `fail()`/exit paths and the signal paths keep the frame, which
  is why only the compose-failure path died). Fix: the three trap-read
  variables (inference_node_pid, stop_watcher_pid, cleanup_started) are
  script-scope now, so every exit path's trap finds them bound.
  Reproduction (PATH-shimmed docker: `compose up` forced to fail,
  `compose down` intercepted so the shared dev stack stayed up):
  pre-fix — "dev/run-dev.sh: line 302: cleanup_started: unbound
  variable", no "Stopping development services", no compose down call,
  status stuck at "starting", the stop-watcher subshell orphaned (PPID 1,
  killed by hand); post-fix, identical forced failure — cleanup ran
  completely: "Stopping development services", the watcher killed,
  compose down attempted, stop.request removed, status "failed", exit 1,
  no orphan.

- [x] **Streaming Docker calls die on a TOTAL deadline where only IDLE
  should time out**: DockerCallTimeout (300s) is applied as
  `context.WithTimeout` to every call including the streaming ones
  (PullImageEvents — live: two 20GB baidubce images failed "context
  deadline exceeded" at ~7min), but the right shape for a
  streaming response is a PER-READ timeout — 300s between progress events,
  unlimited total for a healthy stream. Acceptance: the streaming
  endpoints (the pull events, the container logs, the daemon events) use
  an idle watchdog — no total deadline, cancel only after
  DockerCallTimeout of silence; non-streaming calls keep the total
  deadline; a regression test proves a slow-but-flowing stream outlives
  the timeout while a silent one dies. Found live 2026-09-11 (Stage-4
  burn-in).
  CLOSED 2026-09-11: the idle watchdog landed as `withIdleTimeout`
  (internal/containers/idle.go) — a goroutine resets its timer on every
  read notification and cancels the call when it expires — on all four
  streaming endpoints: PullImage and PullImageEventsStream (the pull
  reads through a notifying body wrapper, so every delivered byte
  restarts the window at the byte level), ContainerLogsTail,
  and DaemonEvents (converted from the total-deadline read to a streamed
  one, matching the per-read wait while the daemon holds the
  window open until `until`). The idle interval is the client's own call
  timeout — the same per-client `timeout_seconds` setting:
  300s for the replica/model-images client
  (REPLICA_DOCKER_API_TIMEOUT_SECONDS / MODEL_IMAGE_DOCKER_API_TIMEOUT_
  SECONDS, both 300.0), 5s for the probe-shaped clients
  (docker_probe_timeout_seconds). Non-streaming calls keep the total
  deadline (withTimeout); a caller's own deadline still bounds a stream
  through the parent context, which sits
  above the read timeout. The silent-stream failure keeps the
  "context deadline exceeded" vocabulary (what a timed-out Docker call
  reports; the timeout surfaces with its complete
  text) and names the silence window plus the
  underlying transport error. Seven regression tests
  (internal/containers/engine_idle_test.go) run through the Dial
  constructor seam at a 150ms call timeout: flowing pulls outlive the
  timeout and complete (both stream shapes), a stream that flows past the
  timeout and then goes silent is cancelled one idle window after its
  LAST event with the complete reason, non-streaming calls still die at
  the total, a caller's deadline still bounds a stream, and the log tail
  and daemon events carry the same semantics.
- [ ] **The snapshot phase is invisible and the CohereLabs snapshot stalls
  past 13 minutes**: the weight-download snapshot phase produces no live
  observation (the panel shows "waiting for the node" the whole time —
  live: CohereLabs--cohere-transcribe sat 13+ min in `snapshotting` while
  PaddleOCR settled and showed its bar), and the stall watchdog defaults
  to an hour. Acceptance: the snapshot phase reports live (a transfer
  observation with a snapshot phase the panel renders), and the snapshot
  stall timeout is bounded to minutes, not an hour; investigate the
  CohereLabs stall itself (provider listing vs the brokered-access path).
  Found live 2026-09-11 (Stage-4 burn-in).
  AMENDED 2026-09-11 (the streaming-deadline wave): the Go-side suspicion
  is DISPROVEN and pinned — internal/modelweights' observation is
  reference-faithful line-for-line (jobStatePhases "snapshotting" →
  TRANSFER_PHASE_DOWNLOADING + RESOURCE_PHASE_IN_PROGRESS,; status "Resolving file list", :988-1011;
  every _transfer_observation field, :1013-1036), and the new regression
  test over the REAL durable queue
  (observe_snapshot_phase_test.go) proves a claimed snapshotting job
  reports the live transfer (resource id resolved through the tracked
  record — the panel's join key), the IN_PROGRESS directory, and the
  IN_PROGRESS resource result. The blind window is CROSS-PLANE and
  remains open for its owning planes: a snapshotting transfer's
  comparable fields never move (0 bytes, no total, fixed message), so the
  node emits exactly ONE transfer event (identical comparable fields
  dedup) and the control plane's
  Redis observed-progress cache expires it after 60s
  (observed_progress.py:33): a snapshot listing longer than a minute
  shows no live transfer on the panel in EITHER implementation, and the
  row survives only through the ingested observed-directory phase (a
  missing PostgreSQL observed row is what renders "Waiting for inference
  node"). The stall-timeout half needs a design decision first: the
  hour is the library's own design (opai-models no_progress_timeout
  3600.0, manager.py:938; this node's 3600s follows it) —
  bounding it to minutes is a deviation to decide against the library, not
  a Go-side gap. The CohereLabs stall itself sits in the snapshot walk's
  listing requests over the model-storage channel (each bounded by the
  channel's request timeout — the 30s
  MODEL_STORAGE_REQUEST_TIMEOUT_SECONDS default) and in the control
  plane's provider listing behind them — the provider-vs-broker
  investigation belongs to the control plane's packages.

- [x] **The management stream's reconnect backoff never resets.** Found by
  the reference-erasure sweep (2026-09-23):
  `internal/managementstream/client.go`'s run() doubles `backoffSeconds`
  per cycle up to `ReconnectMaxSeconds` and never resets it — not after a
  completed connection, not after long uptime — so a node reconnecting
  after days of stable operation waits the max backoff. The tunnel run
  loop already does the right thing (it resets to the floor when the ended
  connection had served). Acceptance: a connection that stayed up past a
  stability threshold resets the backoff to the floor for the next cycle,
  with tests over the cycle. CLOSED 2026-09-23: nextReconnectBackoff
  (internal/managementstream/client.go) decides each cycle's backoff —
  doubling up to ReconnectMaxSeconds, and resetting to the floor when the
  ended connection completed AND stayed up at least ReconnectMaxSeconds:
  one full maximum-backoff period of stable service proves the endpoint
  healthy, while a shorter completed connection keeps the accumulated
  backoff, so a flapping endpoint is never hammered at the floor. The pure
  function carries the rule (unit-tested over doubling, capping, reset,
  flap-keeps, and failure-ignores-uptime); the cycle measures the attempt's
  uptime, logs the reset, and feeds the function; the wiring test flips the
  fake control plane from flapping connections to ones held past the
  threshold and asserts the reset fires and the reconnect completes (the
  fake gained HoldStreamsFor for exactly that).

- [x] **The tunnel run loop's clean-return backoff reset is unreachable
  dead code.** Found by the same sweep:
  `internal/inferenceapitunnel/run.go`'s `else { backoff = 1.0 }` branch
  cannot fire — `connectOnce` documents "every end is an error" and every
  path returns non-nil — so the clean-return reset has no test and cannot
  get one while unreachable. The live reset is the served-connection path
  (pinned by test). Acceptance: the dead branch is removed, or marked
  defensive with its reason, and the reset behavior stays pinned by its
  test. CLOSED 2026-09-23: the dead else branch is removed — connectOnce
  documents and guarantees that every end is an error (verified: its paths
  return context.Canceled, fmt.Errorf, or HandleStream's result, and
  HandleStream has no nil return), so the run loop classifies ends solely
  by their error value and the served-connection reset stays the one live
  reset, pinned by its test; the test's doc comment now states the present
  rule instead of narrating the branch's history.

- [x] **Three deliberately capitalized operator-facing messages are pinned
  by no test.** Found by the same sweep: the freeze on operator wording is
  enforced by tests everywhere else, but
  `internal/telemetry/collector.go`'s two collector messages ("Cannot
  initialize the inference-node telemetry collector: …", "Cannot collect
  inference-node telemetry: …") and `internal/telemetry/vmagent.go`'s
  loopback refusal ("The lifecycle-manager metrics listener must be
  loopback-only, got %q") ride only their `//nolint:staticcheck`
  suppressions. Acceptance: each text is asserted verbatim by a test in
  its package. CLOSED 2026-09-23: internal/telemetry/collector_test.go
  asserts both closed-collector refusals verbatim (the closed state has
  no production setter yet, so the tests set the field directly, pinning
  the wording for the day a close path exists), and vmagent_test.go
  asserts the loopback refusal verbatim; the nolint justifications now
  say "pinned by tests", which is true.

- [x] **modelweights/reconciler.go's queueLifecycle doc claims an interface
  the real Queue does not have.** Found by the same sweep: the doc says
  production queues implement `Start() error` and `Close() error`, but
  `internal/modelweights/queue.go`'s Queue is errorless (which is what
  queueLifecycle requires). Functionally fine; the comment is wrong.
  Acceptance: the doc states the real interface. Same entry covers its
  stale citations: the "transition.go's SetErrorReportRecorder" seam does
  not exist (the seam is the `ErrorReportRecorder` dependencies field,
  `internal/reconciliation/replicas.go`), and the "next to
  bindReplicaErrorReports, add …" instruction names a nonexistent cmd
  function for wiring that already landed
  (cmd/onpremai/error_report_wiring.go wires both recorders);
  the reconcileLocked docs also misnumber the return values.
  Acceptance: every name in those docs exists in the tree. CLOSED
  2026-09-23: the doc states the Queue's errorless Start()/Close(), names
  the replica seam as the ErrorReportRecorder dependencies field, states
  the landed bindModelWeightErrorReports wiring by its real name, and
  numbers reconcileLocked's returns correctly.

- [x] **Restart-adoption failures bypass failReplica, so they carry no
  error report id.** Carried from the operator-messages audit's open
  control-flow list (2026-09-23): a failure while adopting a surviving
  container at restart never reaches the recorder seam. Acceptance:
  adoption failures produce their error report like every other replica
  failure, with a regression test. CLOSED 2026-09-23: the composition root
  no longer logs-and-forgets the reconciler's Initialize failure —
  wiring.reportAdoptionFailure records it as this node's own defect
  (domain inference-nodes, operation "adopt replicas after restart") with
  the complete reason, the startup log names the generated report, and the
  node still starts so the next reconcile re-drives whatever the sweep
  could not classify. Pinned by
  TestTheAdoptionFailureRecorderWritesItsDefectReport.

- [x] **Sibling-spec parse errors pass through bare, without the replica
  id and revision.** Carried from the same list: a spec whose sibling
  fails to parse surfaces without the identifiers an operator needs to
  find it. Acceptance: the parse failure carries the replica id and
  revision it belongs to. CLOSED 2026-09-23: pinnedImageReferences wraps
  both sibling parse errors (a desired model weight, a desired model image)
  with the replica id and the desired-state revision, preserving the
  sibling's complete reason word for word through %w — the caller's
  spec-invalid classification is unchanged (errors.As still finds no
  specInvalidError on the raw parse chain), and the capitalized wording
  carries its targeted staticcheck justification. The weight-side test
  asserts replica, revision, and the sibling's reason; a new image-side
  test asserts replica and revision on that path too.

- [x] **observe.go's "Unknown download job state" produces no error
  report.** Carried from the same list: an unclassifiable job state is a
  defect and must reach the recorder, not only a resource result.
  Acceptance: the unknown-state path records an unexpected-exception
  error report. CLOSED 2026-09-23: the observation's report collection now
  scans for jobs whose state is outside the closed set and records one
  defect report per job — once, not once per poll, with the entry resetting
  when the state returns to a known one — through the same
  outside-the-mutex channel the terminal download failures use. The
  resource result and the report carry one shared defect wording
  (unknownJobStateMessage): an impossible state is a defect in the node's
  software, an error report has been generated, and the node retries on the
  next configuration. Pinned by
  TestAnUnknownJobStateRecordsItsDefectErrorReportOnce (report,
  once-per-job, and the resource wording).

- [x] **The Docker pull-event parser coerces a non-string status to empty,
  dropping the raw value.** A recorded burn-in finding (2026-09-23,
  `internal/containers/pull_event_fuzz_test.go`): a non-string "status"
  in a Docker event-stream line becomes the empty string instead of
  carrying the raw value; neither errors. Acceptance: a decision — carry
  the raw value, or document the coercion as accepted — with the fuzz
  test's finding updated to match. DECIDED and CLOSED 2026-09-23: carry
  the raw value. A coerced empty is an invented value indistinguishable
  from a real one Docker sent, so stringField now carries any non-string
  JSON value as its JSON spelling — the line's own bytes as evidence —
  with an omitted field still absent (the zero string, as before); the
  pull tolerates the weird line instead of dying on it, and the folding
  logic already ignores unrecognized statuses. The fuzz test pins the
  carry (a non-string status must equal its JSON spelling) and 2.4M
  fuzz executions pass.

- [x] **failTransitionError's default relabels executor codes as
  reconciler-error on the start/pull paths.** Carried from the
  operator-messages audit's follow-ups: the executor's own error code
  should carry through so the operator sees the real class of failure.
  Acceptance: executor codes survive the transition's default path, with
  a regression test. CLOSED 2026-09-23 as ALREADY MET when filed: the
  entry was carried from the operator-messages audit's follow-ups
  paragraph, which described the pre-fix state. The current code preserves
  the executor's classification everywhere (failTransitionError's
  errors.As branch passes the executor's code, message, and context
  through; only a failure nobody classified keeps the reconciler's code),
  and TestAClassifiedExecutorFailureKeepsItsOwnCodeAndContext pins code,
  message, and context through the transition. The audit doc's stale
  follow-up line is removed in the same change.

- [x] **The `pinned_image_reference` context key still rides error
  reports.** Carried from the same follow-ups: the key names the concept
  in engineering terms; renaming it is contract-adjacent (it appears in
  error-report context payloads). Acceptance: a rename decision — either
  the operator-facing vocabulary lands in the contract discussion, or the
  keep is recorded with its reason. CLOSED 2026-09-23: DECIDED — renamed to `image_reference`, the
  spelling the model-images contexts already use (one concept, one name).
  The rename is not contract-adjacent after verification: nothing in the
  control plane, the frontend, or the contracts keys on the old name — the
  control plane stores and serves error context generically — but the
  error report page renders context keys verbatim to operators, and
  "pinned reference" is engineering vocabulary the operator-surface rules
  ban. All five production sites and the test renamed; the digest rides in
  the value, so no precision is lost.

- [ ] **Three test waits predate the deterministic-waits rule.** Found by
  the 2026-09-23 clean-repo audit: tests/gpuhost/e2e_test.go and
  tests/gpuhost/common_test.go each carry a hand-rolled
  `for time.Now().Before(deadline) { ...; time.Sleep(100ms) }` poll helper,
  and internal/modelweights/reconciler_test.go sleeps 200ms to let a
  background settle get in flight before asserting — exactly the shapes the
  repository's deterministic-test-waits rule bans (testwait.Eventually for
  the polls; a latched wake token or a blocking fake for the in-flight
  fact). The other sleeps the audit found are child-process service time
  (re-exec'd helpers and a 120s helper process), which the rule permits.
  Acceptance: the two poll helpers become testwait.Eventually with loud
  failures naming what was waited for, and the settle wait gates on a fact
  the code owns (a channel or latch), with the tests green under -race.

- [x] **A fresh database beside a retained pre-migration snapshot cannot
  boot.** Found live by the 2026-09-23 dev-stack bring-up: deleting and
  recreating the node's database at the same path (an operator resetting a
  node's identity in a kept data directory) fails every boot with "could
  not snapshot ... SQL logic error: output file already exists" -- VACUUM
  INTO refuses to overwrite, and the write-first-evict-second retention
  order never reaches the eviction. Acceptance: the fresh database boots,
  writes its own snapshot, and retention stays exactly one. CLOSED
  2026-09-23 in the same change: the snapshot name carries a creation
  stamp (pre-migration-<db>-<stamp>-schema-<from>-to-<to>.db), so the
  write collides with nothing and the eviction removes the previous
  database's snapshot second -- the write-first order the retention rule
  exists for, and an interrupted eviction still leaves two, never zero.
  Pinned by TestAFreshDatabaseMigratesBesideAnExistingSnapshot.

- [ ] **The inference API tunnel reconnects every ~2 minutes on a gRPC
  keepalive mismatch.** The node's
  tunnel client pings every 30s with PermitWithoutStream (the route-poll
  gaps carry no stream), the API gateway's gRPC server enforces a much
  longer default minimum ping interval, and the server evicts the
  connection with "too_many_pings" on a steady ~2-minute cycle. Found in
  the 2026-09-23 dev-stack stabilization round while investigating the
  unrelated deploy failure; confirmed live again 2026-09-24 (40
  occurrences in the node's session log since the previous evening, the
  connection flap briefly emptying the gateway's route table each cycle).
  Acceptance: the tunnel stays up through
  stream-less route-poll periods, with the keepalive policy explicit and
  documented on both sides.

- [ ] **A redeploy of a model whose weights are already cached fails the
  cache's own re-verification, with no fallback and no operator-facing
  reason.** Redeploying
  `rtx6k--qwen38-27b-nvfp4` (weights `onprem-ai/unsloth--Qwen3.8-27B-
  NVFP4--model`, already downloaded and cached on the node) after the
  2026-09-24 replica teardown, the node's download job refused its own
  cache — "fetching the download snapshot: .source.json file inventory
  does not match model objects" — and the replica died FAILED instead of
  verifying-and-reusing the cache or falling back to a clean re-download.
  That specific refusal no longer exists: the node does not read or
  cross-check `.source.json`, which is an ordinary model file (SHA256SUMS
  and the optional signature are the integrity checks). What stays open is
  the dead end for any other snapshot or cache mismatch: nothing
  reconciles it (refresh the inventory, or invalidate and re-download). The
  reason also stopped short of the operator: the replica's status message
  read empty a minute after the failure, with the complete detail only in
  the node's session log. Acceptance: a redeploy over a mismatched cache
  either reconciles the manifest and reuses the cache or re-downloads
  cleanly — never a dead-end FAILED replica — and the failure's complete
  reason reaches the replica's operator-facing status message.

- [x] **The advisory lock key hashes past PostgreSQL's signed int64
  slot.** Found live by the 2026-09-23 deploy test: every deploy from the
  `onprem-ai` catalog failed as an unexpected exception
  (asyncpg DataError, "value out of int64 range", on
  pg_advisory_xact_lock) because advisory_lock_key read the key's SHA-256
  digest as an UNSIGNED 64-bit value -- any key whose digest has its top
  bit set, a 50% coin flip per key, cannot fit the signed BIGINT the lock
  takes, and the dev catalog's key is one of the unlucky ones. The catalog
  publisher's content replace takes the same key, so a catalog content
  update would have hit the same wall. Acceptance: every key maps into
  the signed range, the same key always maps to the same number, and the
  deploy path passes the lock. CLOSED 2026-09-23 in the same change: the
  digest is read signed (int.from_bytes(..., signed=True)) through the
  extracted, named advisory_lock_key, preserving the uniform mapping over
  the full lock space; pinned by TestAdvisoryLockKey (range over lucky and
  unlucky keys, determinism, and the exact dev-catalog key's pinned
  value). Landed with commit "fix(control-plane-backend): sign the
  advisory lock key into int64 range".

- [x] **The GPU process modal renders a flat list; the tree shape it
  already receives is invisible.**
  `ComputeDeviceProcess` already carries parent links, user, container,
  command line, and attribution -- the modal's table just never groups
  them. The flat list stays untouched; a tree view is appended beside it,
  which also becomes the operator's window into exactly what the drain
  study's attribution join sees (the 2026-09-23 foreign-tenant incident
  would have been self-explanatory at a glance). Acceptance: the flat
  list unchanged, the forest per GPU with user/container/command/memory
  and attribution coloring, grouping-util tests. CLOSED 2026-09-23
  (2d0a7b6): the flat list stays the default and untouched;
  a Tree view is one click beside it, built by buildDeviceProcessForests
  from the node's own parent links -- biggest holder first per GPU, pure-CPU
  parents as roots, cycles losing no row, unreported memory marked on the
  root sum and never shrinking it. Gates: the full panel suite 386/386,
  ESLint clean project-wide, vue-tsc at its pre-change error count.

- [x] **The quick-fix audit: hand-rolled state where an established
  library pattern owns the job.** A
  sweep of the Go plane for liveness latches, gates, and wait/notify
  scaffolding born as local crash fixes — each site migrated to the
  established pattern or carrying the rule-required comment naming the
  rejected tool and the differing semantic. Acceptance: every site of the
  class named with a decision, and no hand-rolled copy of library-owned
  state without its comment.
  AMENDED 2026-09-24 (the sweep landed): every candidate
  site in the lifecycle manager and the docker admission control named with its
  decision (the proxy itself is clean: `signal.NotifyContext` and
  `Shutdown` under `WithTimeout`, the library tools throughout). Eight
  findings stand — five migrate, three document — each its own open
  entry directly below; this entry closes when the last of them closes.
  CLOSED 2026-09-24: all eight landed in one change — five migrations
  (each pinned by a regression test; the poll-gap and re-probe tests
  proven by failing against the previous code) and three comments naming
  the rejected tool and the differing semantic. Acceptance met: every site
  named with a decision in the inventory, and no hand-rolled copy of
  library-owned state remains without its comment. Gates: the full module
  suite under -race (41 packages), the production-usage gate, and
  dev/go-quality.sh --lint at 0 issues over both modules.

- [x] **The download manager's job-cancel carries a second copy of the
  shutdown fact.** `internal/modelweights/manager.go`: `jobCancel.shutdown`
  duplicates the manager's closed `stop` channel — the same fact in two
  places, both written under one mutex in `Close`, both read through
  checks that test the channel first. The sibling `cancelled` flag is
  real classification (the control plane's per-job request, which no
  channel carries); the `shutdown` flag is the copy, and a future
  per-job shutdown path would set one and not the other. Found by the
  quick-fix audit's sweep (2026-09-24). Acceptance: the flag is deleted, the stop
  channel owns manager-shutdown everywhere, and the settle
  classification is unchanged (the settlement-contract, job-outcome, and
  manager-lifecycle tests green). CLOSED 2026-09-24: the flag is deleted;
  `jobCancel` keeps only the per-job `cancelled` request and the interrupt,
  and the closed stop channel is the one owner of shutdown — `shouldCancel`
  reads it, `shuttingDown()` (replacing the per-job `shouldShutdown`
  closure) settles on it, and the registration-race check only
  interrupts. The settlement-contract, job-outcome, and manager-lifecycle
  suites green under -race.

- [x] **The streaming idle watchdog's fired flag duplicates what a
  cancellation cause owns.** `internal/containers/idle.go`:
  `fired atomic.Bool` is the "the idle deadline itself expired"
  classification, hand-maintained with its own ordering guarantee
  ("stored before the cancellation fires, so any reader that observes
  the cancelled context already sees it") — exactly the fact
  `context.WithCancelCause` carries through the library's own
  mechanism. The watchdog's timer/notify mechanics stay (no established
  pattern owns a per-read idle bound; the file header already rejects
  the total-deadline sibling). Found by the quick-fix audit's sweep. Acceptance: the
  classification rides a cause sentinel read through `context.Cause`,
  the flag is gone, and the seven idle regression tests stay green.
  CLOSED 2026-09-24: the watchdog cancels through
  `context.WithCancelCause` with the `errIdleDeadlineExpired` sentinel,
  and `idleDeadlineExpired()` reads `context.Cause` (the call sites are
  unchanged). The seven engine idle tests stay green, and
  `internal/containers/idle_test.go` pins the three-way classification —
  the watchdog's own expiry is claimed, a parent cancellation and a
  natural stop never are — joined on the watchdog's done channel.

- [x] **The process-group stop's poll gap sleeps where its comment
  promises the context exits.** `internal/processgroup/
  processgroup_unix.go`: `Terminate`'s wait uses a bare
  `time.Sleep(50ms)` gap while the comment above it says the context is
  "the wait's own cancellation path" and a cancelled stop exits "instead
  of sleeping its interval out" — a cancellation exits up to one
  interval late, so the comment claims what the select spelling
  delivers. Found by the quick-fix audit's sweep. Acceptance: the gap is the repo's
  ctx-aware select (`ctx.Done()` / `time.After`), a cancelled stop exits
  within the round, and comment and code agree. CLOSED 2026-09-24: the
  gap selects on `ctx.Done()` beside `time.After`. Pinned in virtual time
  by TestTerminateExitsOnACancellationThatArrivesDuringThePollGap
  (testing/synctest): a cancellation 10ms into the 50ms gap returns at
  exactly 10ms; restoring the sleep fails it at 50ms.

- [x] **The two bounded Drains copy the deadline by hand where
  `WithTimeout` owns it.** `internal/filetransfers/client.go` `Drain`
  (`time.Now().Add` + per-transfer `time.Until` arithmetic) and
  `internal/errorreports/writer.go` `Drain` (a timer re-used as a
  deadline channel plus the nil-channel-blocks-forever trick) spell the
  bounded multi-join's deadline as copied time state, where one
  `context.WithTimeout` over the caller's context owns the deadline and
  every per-task select reads `ctx.Done()`. Found by the quick-fix audit's sweep.
  Acceptance: both Drains join their tasks over one deadline context
  with identical observable behavior (bounded; the rest cancelled and
  named at the deadline; the caller's context still cuts the wait
  short), and the copied arithmetic and nil-channel trick are gone —
  the clean spelling `computedeviceprocesses/commands.go`'s `Drain`
  already uses. CLOSED 2026-09-24: both Drains wait over one
  `context.WithTimeout` derived from the caller's context (the caller's
  context alone when the timeout is zero); the filetransfers Drain's two
  branches collapsed into one loop. The existing bounded-drain tests
  stay green, and
  TestACancelledCallerEndsABoundedDrainAndNamesWhatIsStillRunning pins
  the caller-cancellation exit of the same select.

- [x] **The hardware registry's initialized flag is written and never
  read, and the telemetry collector keeps its own copy.**
  `internal/hardware/registry.go` writes `r.initialized`; nothing reads
  it. `internal/telemetry/collector.go` keeps a second copy that goes
  stale whenever the composition root initializes the registry directly
  (the collector's own doc calls that the normal wiring), so a collector
  over an externally initialized registry re-probes every provider. Two
  owners, one fact, one of them dead. The collector's `closed` flag is
  deliberately not this finding: no close path exists yet, its tests pin
  the refusal wording for the day one lands, and that day's path should
  be a context per the founding rule. Found by the quick-fix audit's sweep.
  Acceptance: the registry owns the fact (`Initialize` idempotent on its
  own state), the collector's copy is deleted, an externally initialized
  registry is never re-probed through the collector, and the
  closed-state refusal wording stays pinned. CLOSED 2026-09-24: the
  registry owns the fact — `Initialize` is idempotent once it has
  succeeded (serialized, so concurrent callers never both probe; a
  failure leaves it uninitialized) and `Initialized()` exposes it — and
  the collector's copy is deleted. The re-probe was real: both new tests
  (TestRegistryInitializeIsIdempotentOnceItSucceeded,
  TestACollectorOverAnInitializedRegistryNeverProbesAgain) fail against
  the previous code with a second probe. The closed-state tests stay
  green.

- [x] **The delivery gate's comment names its panic but not the rejected
  tools.** `internal/managementstream/client.go` `deliveryGate`: the
  bool+WaitGroup refuse-and-join gate (the founding-case family — Add
  under the same mutex as the closed check) documents the closed-channel
  panic it prevents, not the alternatives the idiomatic-patterns rule
  requires named. Found by the quick-fix audit's sweep. Acceptance: the comment names
  them — a per-connection context refuses but cannot join in-flight
  sends; `errgroup` is fail-fast group execution, not a gate; the
  mutex-guarded Add/Wait pair is the WaitGroup contract's honest
  spelling for refuse-and-join. CLOSED 2026-09-24: the comment names
  both (the context has no join; errgroup is not an admission gate) and
  the mutex discipline the Add/Wait contract requires.

- [x] **The outbound flush state is a hand-rolled bounded condition
  variable without its rejected-tool comment.**
  `internal/managementstream/client.go` `outboundFlushState`: the
  pending count plus close-and-remake broadcast channel is wait/notify
  scaffolding — `sync.Cond`'s job — with a bound `Cond` cannot express.
  Found by the quick-fix audit's sweep. Acceptance: the comment names `sync.Cond` as
  considered and rejected (`Cond.Wait` is unbounded and cannot compose
  with the flush deadline's timer or the caller's context; the
  channel-remake broadcast is the composable spelling). CLOSED
  2026-09-24: the comment names `sync.Cond`, the bound it cannot
  express, and why the remade channel composes.

- [x] **The transfer client's shutdown latch carries no
  rejected-alternative comment.** `internal/filetransfers/client.go`
  `accepting`: a terminal shutdown latch behind an operator-facing
  refusal (the `codeShuttingDown` answer with its next step, answered
  now rather than left to the control plane's deadline). Found by the
  quick-fix audit's sweep. Acceptance: the comment names the shutdown-context
  alternative and the semantic that keeps the bool — the refusal is a
  positive operator answer with its own stable code, not a cancellation
  propagation, and the latch is terminal by design (`BeginShutdown` has
  no re-open; the node exits). CLOSED 2026-09-24: `BeginShutdown`'s
  comment names the shutdown context and both semantics that keep the
  bool.

- [x] **After any management-stream reconnect, the compute-device process
  commands are refused forever.** Found live by the 2026-09-23 UI round:
  the stream blipped at 12:57, and every later GPU-process inspection
  died on the control plane's 30-second deadline ("the management stream
  is ending" in the node's own log, while snapshots kept flowing). The
  draining gate was a hand-rolled latch set at connection end and cleared
  nowhere. Acceptance: commands run again after a reconnect, pinned by a
  reconnect-shape regression test. CLOSED 2026-09-23 (8b1a4ef, founding
  case of the quick-fix audit): acceptance is now the per-connection context
  Attach mints and Drain cancels — liveness is the context, so the gate
  re-opens with the next attachment by construction — deliberately the
  gate only (in-flight commands complete through the drain window;
  overstayers past the timeout are cancelled individually, as before),
  with each attachment minting its own WaitGroup so no generation's join
  is ever reused. Pinned by TestAReattachedHandlerAcceptsCommandsAgain
  and the dying-window gate test; the full -race suite 41/41.

- [ ] **A development-tree inference node reports the machine's
  installed release instead of its own build.** Found live 2026-09-23:
  the dev node on this machine serves /version "3.2.0-rc.4" and
  registers with the control plane as that release while actually
  running the 3.2.0-cbbf845 working-tree build — the update machinery's
  identity rule (cmd/onpremai/main.go, "the node's identity is what it
  runs from") resolves /opt/onprem-ai/inference-node/current, which
  exists on any machine that also hosts an installed node, and
  overwrites settings.Version with the installed release. The code's own
  comment says a development tree keeps its stamped identity; on a
  shared machine it does not. The confusion is not cosmetic: the control
  plane reconciles the reported version against a pinned release, so a
  dev node can be counted as satisfying a pin it is not running.
  Acceptance: a development-tree node never adopts an install root's
  release identity — the discrimination lives where the install root is
  chosen, and a test pins a dev-tree process on a machine whose
  /opt/.../current names a release.

## Open — control plane / cross-plane

- [x] **The real-control-plane e2e test port** — the cross-component e2e
  variants and the plane-level reconciler-integration loop had no Go
  tests (the live dev stack had covered the node side manually). Acceptance:
  the Go tests run in CI's non-gpu_host tier where feasible. CLOSED
  2026-09-11 (ecf9a3f): the cross-component tests moved to the Go
  suites — five test files deleted with per-test coverage mapping to the Go
  suites (the management handshake, the tunnel, the package retrieval, the
  downloads, the gpu-host e2e), the plane-level reconciler loop landed as
  gpuhost/reconciler_loop_test.go (deploy → replace → restart-adopt →
  undeploy on real Docker + GPU), the CI job losing its Python leg. The honest
  remainder lives in the plan: the real-CP + Go-node pairing is the live
  dev stack.
- [x] **The known modelimages deviations, recorded and accepted**: the
  settled-transfer observation is not live; no storage inventory in the
  image loop; a refused removal deletes the row; a present-but-mismatched
  digest fails without re-pull; no duplicate-id detection inside the
  reconciler. Acceptance: a deliberate keep-or-close decision per item,
  recorded in this register either way.
  CLOSED 2026-09-11: decided per item, three closed by implementation and
  two kept, all recorded in this register. CLOSED — a refused removal now
  keeps the row, records the complete retryable reason, reports
  RESOURCE_PHASE_REMOVING, and retries on the next omitting revision; a present-but-mismatched
  digest re-pulls (inspect-present → new pull) with the
  failed-pull rule that a same-revision mismatch never re-downloads,
  and a digest change removes the previously pinned image
  best effort; duplicate model_image_ids are reported per
  resource with the duplicate-id wording, and undetermined ids are never
  removed. KEPT — the settled-transfer observation (the
  synchronous pull inside Reconcile is the accepted architecture; closing
  it is a background-task redesign for live progress numbers) and the
  image-loop storage inventory (the observed state already carries the
  model-weights inventory; the Docker-root disk is that same disk on the
  default single-node install; the append is a composition-root change —
  revisit when the panel needs image-store pressure). 8 regression tests
  cover the closes.

- [x] **The control-plane-initiated inference-node update is missing**
  (2026-09-16; flagged by the release-and-distribution design review,
  docs/architecture/release-and-distribution.md). The CLI
  path existed — the sh installer performed the first install and manual
  updates, digest-verified against the release manifest, health-gated, with
  rollback to the previous version — but the control-plane path did not: the
  contract's `DesiredState` carries no lifecycle-manager version or
  manifest digest, the node has no updater, and the control plane has no
  operator surface for updates, so the promotion gate's update-process test
  can only run through the manual path. The updater work also lands the
  agreed download tree (`components/inference-node/`, `components/vmagent/`
  under release-keyed folders), the manifest's binding-record extension
  (the vmagent digest and the control-plane image references), and
  `notes.md` beside each manifest. Acceptance: `DesiredState` pins the
  release version and the manifest digest; the node downloads by digest,
  installs the version side by side, readiness-gates the switch, keeps the
  previous version for rollback, and reports progress and outcome over the
  management stream; the promotion gate's update-process test runs through
  the control-plane path on a test inference node. CLOSED 2026-09-18, the
  implementation plan's tasks 1 through 6 landing in order: the contract
  pin `DesiredState.lifecycle_manager_release` with the
  `SoftwareUpdateNotice` progress payload (31c1b04, d13a778); the executor
  as `internal/updater` behind the shared `onpremai node update` command
  (1bbdebb) and the installation ownership it needs (57e345b); the agreed
  download tree with the binding-record manifest — node files, the vmagent
  digest, and the control-plane image digests — notes.md, and the direct
  route (8eb0940); the desired-state consumer driving the same executor
  with restart-by-exit, the pending-switch watch (healthy clears, never
  healthy rolls back and restarts), and progress as operator-worded
  notices over the management stream (d13a778); and the operator surface —
  the validated pin request and the offer on the control-plane backend
  (9073962) with the panel's version picker, phase badge, and toasts on the
  Servers page (9fac4d0). Both paths share the one executor per the
  operator-surface rule; the suite is green on all three components (Go
  under the race detector, backend 842/842, frontend 350/350). The
  acceptance's "on a test inference node" clause completed live on
  2026-09-18: v3.1.0-rc.4 was published through the new tree, installed on
  the test node by the one-line installer, promoted to the stable 3.1.0,
  and the operator drove the update from the Servers page — the pin landed in
  the desired state, the node downloaded by digest, installed beside,
  switched, restarted, and reported 3.1.0; the request's origin row and the
  panel's history recorded the attempt. The exercise also surfaced and
  fixed three live-only defects on the way — the unfollowed 307 redirect
  and the doubled platform/ path in the control plane's offer client, and
  the node database's payload-kind CHECK refusing the software-update
  notice kind, fixed by the node's first schema migration (the
  snapshot-and-restore machinery's first customer).

- [ ] **The control-plane distribution is missing** (2026-09-16; same
  review). The publish workflow pushes the control-plane images
  (`platform.registry.onprem.ai/platform/control-plane/{backend,frontend,api-gateway}`)
  and gates them on the component suites, but nothing deploys them:
  `install.sh`'s `control-plane` and `all` modes answer with the not-yet
  message. The update mechanism is decided — sidecar plus job container,
  the sidecar holding no raw socket and the proxy whitelisted to the
  manifest's job image, recorded in the proposal's "One entrypoint, two
  deployment processes" section. Acceptance: the control-plane distribution
  spec documents the compose file shape, the configuration and secrets
  handling, and the state-component migration procedure; the control plane
  installs and updates through the same one-line entrypoint, pulling the
  release manifest's image references, with an update exercised end to end.
  HALF-CLOSED 2026-09-18: the specification
  (`docs/architecture/release-and-distribution.md`) documents every decided
  question — the sidecar-plus-job-container update mechanism with the
  socket-proxy whitelist, one machine first with the split as later
  parameters, public state images digest-pinned, secrets generated at first
  install with the operator supplying only the license key and TLS,
  startup forward-only migrations with rollback-keeping-the-database, the
  docker-admission-control as one component with two whitelists, and the compose
  file and manifest from the download service under `platform/control-plane/`.
  Landed
  2026-09-28: the images (the API gateway from its lock, the migrations as a
  one-shot `init` under an advisory lock that refuses a newer database),
  the edge proxy, the compose renderer with its gate, the compose file in the
  release manifest, and promotion that tags the candidate's images instead of
  rebuilding them. Landed 2026-09-29: `install.sh` installing both by
  default, `node` or `control-plane` alone, on Linux or a Mac, with the
  release's `install-control-plane.sh` (secrets and settings generated once), and the update from the Configuration page
  (update-sidecar, update-job, the docker-admission-control's control-plane mode, the
  `control_plane_software_update_requests` record), run end to end on one
  clean Ubuntu machine for every release candidate by
  `release/e2e/run-machine-e2e.sh`: the one-line install of both planes,
  updates of both through the control plane, a broken release rolled back
  with an error report, and the published candidate's update from the newest
  promoted release, installed as published. This entry stays open until the
  same runs on a machine that is not a test runner.

- [ ] **The control-plane frontend's types are hand-written against the
  backend's schemas, with nothing enforcing that the two sides agree.**
  The gRPC planes get their types from
  the contract (`contracts/gen/generate.sh {go|python}`, `--check` in CI),
  while the frontend transcribes the backend's Pydantic response models
  and Socket.IO channel payloads by hand
  (`planes/control/frontend/src/types/index.ts`, 758 lines) — a renamed
  field or a reshaped payload passes every backend gate and surfaces later
  as a runtime defect in the panel, a class the frontend typecheck gate
  (d067162) could catch if the type it checked against were generated
  rather than transcribed. Flagged by the 2026-09-24 architecture question
  whether one language for both planes (Nuxt/Next) would be cheaper; the
  answer located the cost here, in the duplicated unenforced type surface,
  not in the language split. Acceptance: the control plane's REST schema
  is a committed generated artifact with `--check` parity in CI, the
  frontend imports its REST types from it, and a backend field rename with
  no frontend edit fails the frontend typecheck — the drift class is dead
  (Socket.IO channel typing is the separately decided second step).

- [ ] **The release notes' operator section is a hand-maintained second
  record** (2026-09-26; flagged by the CHANGELOG-maintenance decision).
  Every change is written down twice — the commit body (the long-form
  record) and CHANGELOG.md's `[Unreleased]` — while the publish workflow
  already generates the release notes (`notes.md`: the annotated tag's
  message plus the commits since the previous tag, published beside every
  manifest and carried to the stable key at promotion) as a raw oneline
  list: no grouping, and no place in the pipeline for the operator words
  CHANGELOG.md alone carries (what breaks, what to do after upgrading),
  which DEVELOPMENT.md's commit table names CHANGELOG.md as the carrier
  of. The design is
  `docs/architecture/release-and-distribution.md` (Release notes). Acceptance: no
  hand-maintained changelog exists; every release's notes are generated
  per candidate and regenerated at promotion over the whole
  previous-stable range; the rendering is total (every commit in the
  range appears exactly once, and a publish fails otherwise); the
  operator section rides the release tag's message from the first
  candidate through retries and promotion; and DEVELOPMENT.md names that
  message as the breaking-change release-note carrier.

- [x] **The admin UI calls control plane routes that do not exist.** Done 2026-12-01: the release log page and the unused registry GC card are removed, and `operatorSurfaceAdminUi.test.ts` now fails on any page request the control plane does not serve. Flagged
  2026-09-30 while building the operator surface table (MCP access page,
  "Operations by surface"). These pages send requests the control plane
  answers with 404, each writing an error report:
  `components/RegistryGcCard.vue` (`/api/registry-gc/status`, `/api/registry-gc/run`)
  and `pages/ReleaseLogPage.vue` (`/api/updates/release-notes`).
  Each is a feature whose control plane half is
  gone, or a caller that was never pointed at the current route. Acceptance:
  per call, either the UI and its call are removed, or it calls the current
  route that serves it; and `operatorSurfaceAdminUi.test.ts` gains the check
  that every `/api/` path the pages request is served (it checks today only the
  routes that are served).
- [ ] **Control plane routes no page calls.** Flagged 2026-09-30 with the
  entry above; the operator surface table shows them with Admin UI ✗:
  `POST /api/v1/live-channels/get` and `GET /api/v1/live-channels/list` (by
  design: scripts read live channels here, the pages subscribe over Socket.IO),
  `GET /api/auth/me` (the pages use `/api/auth/status`),
  `GET /api/config/api-gateway-endpoints` (the Configuration page only writes
  it), `GET /api/control-plane/status`, `GET /api/v1/alerts/active`,
  `GET /api/v1/control-plane/software-updates/available`,
  `POST /api/v1/inference-services/get`, and `GET /api/v1/inference-services/list`
  (the pages read the inference service inventory channel). Acceptance: per route, a
  recorded reason it exists without a page (an agent or script surface,
  reachable over OpenAPI and MCP), or its removal.
- [ ] **No control plane command line.** Every operation's CLI column in the
  operator surface table is ✗; the only CLI is the inference node's
  `onpremai node install`. The operator-surface rule (README) allows a CLI
  beside the control plane path. Acceptance: a decision recorded here --
  a control plane CLI over the same commands, or the column removed with the reason.
- [ ] **Configuration routes are not command-oriented.** `/api/config/*`
  (`api-gateway-endpoints`, `error-reports`, `inference-node-endpoints`,
  `license-key`, `system`, `test-request-failures`) use REST verbs on one path
  (GET/PUT/DELETE), where the API rule (CLAUDE.md, command-oriented HTTP) wants
  `/api/v1/<domain>/<method-name>`; their MCP tools are named `config_*_put` and
  `config_license_key_delete` accordingly. Also `/api/auth/*`, `/api/docs/*`,
  `/api/gateway/endpoints`, `/api/control-plane/status` and `/api/version` sit
  outside `/api/v1/`. Acceptance: the routes follow the command shape, the
  frontend and the MCP tool names follow them, no old spelling left.
- [ ] **Whether an MCP operation only reads is inferred from its route's verb,
  and its title from its function name.** The catalog
  (`control_plane/mcp_endpoint.py`) marks an operation read-only when its route
  is a GET or its last path segment is one of a fixed list of read verbs, and
  destructive when that segment contains one of a fixed list of taking-away
  verbs; its title is the route's `summary`, else its function name ("List
  Error Reports Command", "Control Status"). A new read-only POST with another
  verb is marked as changing state until the list learns the verb. Every
  operation now has a title and the two reads flagged on 2026-09-30
  (`read-archive`, `retrieve-package`) are marked read-only. Acceptance: each
  route declares whether it only reads, whether it takes something away, and
  an operator-worded title, beside its other route metadata; the catalog takes
  all three from the route, and a test fails on a route without them.

## Deliberately scoped out — not gaps

- The inference node audit log's **delivery to the control plane** (the wire,
  the receiver, the joined who→revision→machine query): described in
  `docs/architecture/audit-log.md` ("Delivery to the control plane"), lands as
  its own change without schema changes.
- **Eviction on desired-state apply is NOT wired, correctly**: eviction
  runs only in the collector child
  (collect.go:459); wiring it on apply would add a
  second caller it does not have.

## Closed (kept for the trail)

- [x] No internal-API usage audit — landed 2026-09-11 as
  `TestProductionUsageAudit` (internal/productionusage): a source-scan
  gate, ~0.1s, no tooling beyond the toolchain, that fails the module on
  any exported `internal/**` symbol without a production (non-test)
  caller outside its own package — findings split into UNWIRED (no
  production reference anywhere, the Reconcile/
  VerifyDockerContainers class; per-symbol exception or register entry
  required) and IN-PACKAGE ONLY (running but over-exported; per-package
  acknowledgment required) — with a two-way-validated exceptions ledger
  (internal/productionusage/exceptions.go: entries for symbols that
  vanished or gained a caller, and blankets covering nothing, fail the
  gate). The initial scan: 895 findings — 110 unwired, all triaged (the
  five machinery-gap entries above carry the 16 newly-registered symbols,
  VerifyDockerContainers cross-references its existing entry; the rest
  are fixtures, test seams, the Phase-B seam, and vocabulary constants),
  and 785 in-package-only (the over-export entry above). The method-call
  approximation and its limits are documented on the test.
- [x] The inference API tunnel's run loop / connection-status — landed
  2026-09-11 with the endpoint flow and composition wiring.
  Tests run the loop over a real-gRPC fake API gateway
  (connect → advertise → serve → reconnect → reconfigure → disable), the
  route rules follow the observation's route table with the
  port-allocation filter the container path needs, and the live proof ran
  the whole swap's acceptance: the deployed model's panel card flipped to
  `API gateway: Serving` (route ROUTABLE on session
  e60730e9-f11d-48a7-808b-0119db0e7ef8) and a chat-completion request
  through the gateway on 127.0.0.1:8450, authenticated with a
  control-plane-created key, was answered by `qwen3.8-27b` on the node's
  GPU.
- [x] The execution-class *display* gap as originally flagged — superseded
  by the blocking entry above when it blocked deploys (same fix).
- [x] `invalid-connection-endpoint` unredacted — fixed 2026-09-11 (same
  change as the recorder wiring).
- [x] The model-weights/model-images failure recorder seams — landed and
  wired (operator-messages directive, second half).
- [x] Transfer-progress reporting (weights) — restored with live evidence;
  images audited clean (2026-09-11).
- [x] The removal defect set (four defects) — fixed with regression tests,
  the click sequence proven clean live (2026-09-11).
