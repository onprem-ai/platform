# Deterministic Go code and tests

Status: accepted architecture. The six confirmed fixes (D1-D6), the three
audits (A1-A3), and the verification (V1, one fresh race-enabled pass per
platform, reduced from ten on the user's instruction) are done and recorded
below with their evidence; the audits' unresolved findings carry their
classification. The draft awaits human review.

Scope: the Go lifecycle manager and its tests, with the same boundary and
ownership principles applicable to the other components. The lifecycle
manager's `go.mod` declares Go 1.27.1, which includes `testing/synctest`.

## Agent handoff

### Task and working-tree state

D1-D6, A1-A3, and V1 are complete in the working tree; the results are in
[Verification and completion](#verification-and-completion). The next step
is human review of the draft. The unresolved audit findings listed under
[Audits](#audits) are follow-up work with their own classification; none of
them is a known flake in the ordinary suite.

The working tree contains extensive **uncommitted tracked changes and
untracked new files**, including this proposal. Begin with `git status
--short`, `git diff --stat`, and the relevant diffs; inspect untracked files
as well, because ordinary `git diff` does not include their contents.

Continue in the same worktree or obtain the complete draft, including the
untracked files. A fresh checkout alone does not contain it. Review the work
before extending it; do not discard it wholesale, assume it is complete, or
overwrite changes that may belong to another contributor.

### The defect that blocked the previous verification

`TestOutputStaysBoundedWhenOnePieceAloneExceedsTheCap` in
`internal/processes/supervisor_test.go` failed on pass 5 of 10 with
`timed out after 30s waiting for the output buffer to hold exactly the cap's
worth of the newest output`. Root cause, confirmed at source level: the
supervisor's `processOutputWriter.Write` applied its retention rule to each
pipe read as it arrived, so the retained bytes depended on how the kernel
fragmented the child's output. With a 2,048-byte cap, 6,144 newline-free
bytes as one read retained 2,048 bytes; the same bytes as four 1,536-byte
reads retained 1,536, because each smaller read emptied the buffer and then
fit. The test polled for the exact length and could only pass on the first
fragmentation.

The fix (D1) frames bytes into lines before redaction and retention in
`internal/processes/output_retention.go`, so identical bytes retain
identical text however they are split; the tests (D2) drive that component
with specified chunks and join the child's exit instead of polling.

### Scope of verification

"Full suite" here means the ordinary lifecycle-manager Go module suite,
`go test -race ./...`. It does not mean the repository's Python/frontend
suites, a Windows run, or the hardware-only `gpuhost` scenarios. The available
environments are macOS ARM64 and Linux ARM64 through Docker. Report any
unexecuted platform or hardware coverage explicitly.

### macOS commands and toolchain

Derive the repository root instead of assuming that every checkout has the
same absolute path. From inside the repository:

```bash
ROOT="$(git rev-parse --show-toplevel)"
MODULE="$ROOT/planes/inference/lifecycle-manager"
export GOPATH="$ROOT/.dev-runtime/toolchains/gopath"
export GOCACHE="$ROOT/.dev-runtime/toolchains/gocache"
export GOFLAGS=-mod=readonly
go version
```

Verify that the compiler is Go 1.27.1 — the toolchain `sudo dev/setup.sh`
installs; do not upgrade the toolchain or dependencies to work around a
test failure.

After making a targeted repair, run its relevant tests. For the current
blocking test, the focused command is:

```bash
go -C "$MODULE" test -race -timeout 1m ./internal/processes \
  -run '^TestOutputStaysBoundedWhenOnePieceAloneExceedsTheCap$'
```

Adapt the selector if the tests are reorganized, and verify that tests were
actually selected. A run reporting no matching tests is not verification.

One fresh full-suite run, with wall-clock timing:

```bash
go -C "$MODULE" clean -testcache &&
  /usr/bin/time -p go -C "$MODULE" test -race -timeout 5m ./...
```

This clears test-result caching, not compilation or dependency caches. The
timeout is a failure watchdog, not an expected completion duration. The
requested ten-pass check consists of ten sequential fresh runs of this shape
after repairs and review, stopping immediately at the first failure. It is
an explicit verification request, not a repetition flag or retry policy to
add to the normal gate.

From the repository root, run the quality checks:

```bash
go -C "$MODULE" vet ./...
"$ROOT/dev/go-quality.sh" --lint
"$ROOT/dev/go-quality.sh" --vuln
git -C "$ROOT" diff --check
```

The native pinned scanners on this machine are:

- `.dev-runtime/toolchains/golangci-lint/v2.13.2/golangci-lint`
- `.dev-runtime/toolchains/govulncheck/v1.8.0/govulncheck`

`--lint` also runs the Go string-literal em-dash gate. The normal Go suite
includes the production-usage audit. Confirm scanner pins in
`dev/go-quality.sh` before provisioning tools on another machine. Its
golangci-lint download path is Linux-specific; if the native macOS binary is
missing, build the same pinned version into the expected location:

```bash
GOBIN="$ROOT/.dev-runtime/toolchains/golangci-lint/v2.13.2" \
  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2
```

### Linux ARM64 verification on this Mac

Docker provides a Linux ARM64 environment. The locally cached bootstrap image
is `golang:1.25-bookworm`; `GOTOOLCHAIN=go1.27.1` selects the actual compiler
required by the module. The source mount is read-only, and the Linux build
cache is separate from the macOS cache. With `ROOT` set as above:

```bash
docker run --rm --pull never --name platform-deterministic-tests \
  -v "$ROOT:/workspace:ro" \
  -v "$ROOT/.dev-runtime/toolchains/gopath:/go" \
  -v platform-deterministic-go-cache:/root/.cache/go-build \
  -e GOTOOLCHAIN=go1.27.1 \
  -e GOFLAGS=-mod=readonly \
  -w /workspace/planes/inference/lifecycle-manager \
  golang:1.25-bookworm \
  sh -c 'go clean -testcache && go test -race -timeout 5m ./...'
```

If the named container is already running, inspect it rather than killing
another agent's test run. If Docker or the cached image is unavailable, report
that limitation; do not silently count Linux coverage as passed.

### Execution and release rules

- A question from the user is to be answered, not treated as authorization
  to continue editing while answering. Resume implementation only on an
  explicit instruction to do so.
- Do not weaken assertions, increase sleeps or deadlines to hide a defect,
  suppress findings globally, or retry a failed test until it passes.
- On an intermittent failure, stop the verification sequence and escalate
  the test name, complete failure detail, completed pass count, and what is
  known versus unproven about the cause. Do not silently patch and continue.
- Distinguish an actual completion signal from a proxy condition. A watchdog
  is legitimate for detecting a hang; its existence does not establish
  that the awaited condition is the correct one.
- Keep failures and cleanup errors actionable and sanitized. Do not lose a
  failure because its surrounding test or goroutine has already returned.
- Update this checklist and status from evidence, not intent. Passing one
  run, or ten runs, does not replace the contract review and targeted cases.
- **RC5 publication remains paused for this task.** Do not move or replace
  `v3.2.0-rc.5`, trigger another publication, promote a release, commit, or
  push without explicit user authorization. Preserve the draft for review.

## Objective

Zero accepted flaky correctness tests. Correctness must follow from explicit
inputs, ordering, and completion contracts, rather than machine speed,
guessed delays, or repeated test execution.

The proposed architecture has three responsibilities:

1. A deterministic decision-making core.
2. A small workflow runtime that owns concurrency and lifetimes.
3. Explicitly injected adapters for external effects.

Dependency injection makes external behavior controllable. Synchronization
makes the relevant ordering explicit. Neither is sufficient on its own.

## What determinism means

Given the same initial state and the same ordered inputs, domain decisions
produce the same results. External outcomes, timestamps, and any randomness
that affects a decision are inputs, not hidden influences.

Concurrent production work may run in different orders. Every permitted order
must preserve the domain's guarantees. Where the winning order matters, the
contract defines it through an explicit mechanism such as a desired-state
revision, a transaction's commit order, or a resource's serialized commands.
Independent operations need not have an artificial global order.

A mutex can prevent a data race while still allowing either of two competing
updates to win. Data-race freedom is necessary but does not establish logical
ordering. Similarly, a clean race-detector run covers the paths exercised by
that run; it is not a proof of all possible executions [1, 2].

The determinism requirement does not mean that a real disk, operating system,
or remote service cannot fail. Required integration gates still fail when
their environment or dependencies fail. That failure remains visible and is
diagnosed; it is not relabeled as harmless flakiness or converted to success
by rerunning the test.

## Implemented boundaries

Paths in this section are relative to
`planes/inference/lifecycle-manager/`.

- `cmd/onprem-ai-node/model_weights_wiring.go` constructs the download runtime and
  finite transfer separately, supplying stores, providers, HTTP, verification
  policy, audit recording, identity, jitter, and logging before work starts.
- `internal/modelweights/manager.go` accepts `ManagerDependencies`. It owns
  worker, request, and heartbeat lifetimes; `Start` and `Close` are serialized,
  and `Close` joins the run. Its finite executor is injected rather than
  configured through mutable setters. `job_transfer.go` contains the real
  snapshot/download/verification adapter. `job_outcome.go` and `retry_after.go`
  hold synchronous outcome and backoff decisions over explicit inputs.
- Download settlement uses the store's atomic state/claim guards. A durable
  cancellation wins over an uncommitted completion, failure, retry, or shutdown
  release; a terminal state already committed is not changed by a later
  cancellation. A worker with an obsolete claim cannot change the new owner's
  job. `settlement_contract_test.go` exercises those orderings with real SQLite.
- `internal/managementstream/progress_decision.go` owns synchronous change
  detection. `progress.go` owns observation, scheduling, and delivery. An
  observation is correlated with the desired-state revision sampled before
  the provider call; it cannot apply a revision that arrived during that call.
  Collection reordering is not treated as a resource change.
- `internal/processes/child.go` defines the `Child` capability and `StartChild`
  OS adapter. `Supervisor` receives its starter, jitter source, logger, and
  redactor through `Dependencies`. The adapter owns process creation, group
  signaling, reaping, and output-copy completion; the supervisor owns policy
  and lifetime. The specification is copied so callers cannot mutate a live
  child's arguments or environment through retained slices or maps.
- `internal/processes/output_retention.go` is the synchronous retention
  policy for a child's captured output: bytes are framed into lines, each
  complete line is redacted whole, and the newest complete lines within the
  byte limit are kept. A line longer than the limit keeps its newest bytes
  on a rune boundary and evicts everything older. The line in progress is
  held back until its newline arrives or `finish` completes it after
  `Child.Wait` returns, so the redactor never sees a fragment and the
  retained text does not depend on how pipe reads split the bytes. Its
  tests run every case as one write, one byte per write, and uneven writes,
  and require identical output.
- `internal/inferenceapitunnel/run.go` snapshots configuration and consumes
  its notification under one lock. Obsolete attempts are refused before
  dialing, and stale failures cannot overwrite newer desired state. Backoff
  calculation has an explicit sample input for exact policy tests.
- `ReplicaReconciler.WaitForTransitions(ctx)` joins the transitions present
  when called, including console-log finalization. Timeout returns an error
  naming an outstanding replica. A transition remains observable while its
  cancellation is being joined; completed channels are not polled repeatedly.
- `internal/testwait` provides condition-based polling. It is appropriate
  where external state has no completion signal, not a replacement for
  completion contracts in components we own.

### Regression coverage

- Pure outcome and delay tables cover success, retry, cancellation, shutdown,
  conflicting cancellation/shutdown, exact jitter samples, and fixed-time
  Retry-After dates. The tests do not sample randomness hoping for variety.
- Controlled in-process tests cover blocked request cancellation, heartbeat
  failure, shutdown, revision changes during observation, startup-grace
  boundaries, exact transport deadlines, and transition completion.
- Transfer and command fakes expose explicit entered/release boundaries for
  cancellation and detachment. A concurrent range fixture permits one actual
  request to complete rather than assuming range 0 acquires a worker first.
- Real adapter tests cover the download store, HTTP/gRPC, process lifecycle,
  and supported platform behavior. Fixtures select their platform explicitly;
  real Linux process-tree tests remain Linux-specific. macOS liveness uses
  its native process table rather than assuming `/proc` exists.
- The normal gate uses `go test -race ./...`. Test commands contain no repeat
  flags, and the Sonar coverage step propagates Go test failures.

A sleep occurrence alone does not prove a flaky test, and the absence of
sleeps does not prove a deterministic one. Remaining waits require review:
some poll proxy conditions or infer correctness from elapsed time. GPU-host
scenarios require their actual hardware and are not implied by the ordinary
suite's success.

## Remaining work

All paths below are relative to `planes/inference/lifecycle-manager/`.

### Confirmed fixes

- [x] **D1: Output retention is independent of I/O chunk boundaries.**
  `internal/processes/output_retention.go`; pins in
  `output_retention_test.go` cover empty, fitting, boundary-sized, one byte
  over, oversized single piece, oversized line among lines, UTF-8 split,
  and a token split across writes, each under three fragmentations.
- [x] **D2: The buffering tests no longer poll for a proxy.**
  `TestStartChildDeliversTheCompleteOutputBeforeWaitReturns` pins the OS
  adapter's contract (Wait returns after exit and output copy) with a finite
  child and no poll. `TestSupervisorPublishesBoundedOutputWhenTheChildExits`
  drives the supervisor over a controlled child under `synctest` with the
  exact read sizes the CI failure had, and asserts the cap after the exit.
- [x] **D3: Collector concurrency is tested through occupancy.**
  `TestTheLauncherBoundsConcurrencyAtTwoChildren` uses `--child-hold`
  children that publish their own entry and exit only on the test's word;
  the assertions are the launcher's held-slot count and the third child's
  non-entry until a release, and every launch is joined, in the cleanup as
  well as in the body.
- [x] **D4: Process termination tests assert signals and reaping.**
  `internal/processgroup/processgroup_test.go` asserts the exit signal
  (SIGTERM for a cooperative child, SIGKILL for one that traps TERM), the
  reaped state, and that a dead PID returns without consulting the exit
  poll. Children start behind a readiness line so a signal cannot precede
  the trap. The only real-time bound is the failure watchdog.
- [x] **D5: PID fixtures publish atomically.** The spawned shells write to a
  temporary name and `mv` into place; `waitUntilSpawnedPIDFile` and
  `waitForPIDFile` parse only a present (therefore complete) file, and a
  malformed record fails with its content.
- [x] **D6: The e2e removal check joins completion.**
  `TestEndToEndDirectProcessReplica` calls `WaitForTransitions` after the
  removal revision and then asserts the observation set, the durable row,
  and the engine process are gone. `testwait.Never` is no longer used there.

### Audits

- [x] **A1: Framing and redaction across chunk boundaries.** Framing is now
  defined before redaction and retention (D1). Pins assert one redactor
  call per complete line, a token split across two writes redacted whole,
  and a multi-byte rune never cut. No production secret disclosure was
  reproduced or is claimed; the prior design redacted fragments, which the
  new contract rules out.
- [x] **A2: Every remaining wait classified.** 228 sites outside the six
  repaired files: 70 PROXY (an in-process completion signal exists or is
  cheap to add), 106 EXTERNAL (real subprocess, socket, or process table;
  polling is legitimate), 32 WATCHDOG (a deadline that only fails), 20
  ELAPSED (13 under `synctest` virtual time and deterministic, 7 real-clock
  bounds). One of the seven then failed under load during V1:
  `internal/redaction/redaction_test.go` bounded a 200 kB redaction at an
  absolute 5 s, which is a measurement of the runner, and took 18 s on a
  Mac with a load average of 148 and 5.2 s on Linux ARM64 at the same
  moment. It now pins the fact it was meant to establish, linear growth: the
  ratio of the cost of 4x the input, minimum of two runs each, must stay
  below the midpoint between linear (~4x) and the quadratic regression it
  guards against (~16x). The remaining real-clock bounds are the two
  now-timestamp sanity checks (one-minute margins), two child-lifetime
  sleeps that only need to outlive their test, a fixture hold in
  `error_report_wiring_test.go:785` (item 2 below), and the detection stub's
  hang (item 6). No other site was found whose failure on a slow runner is
  demonstrated by the code. The PROXY sites are follow-up work, ordered by
  value:
  1. `internal/reconciliation/*_test.go` (53 sites): replace
     `Eventually(Observe().Phase == ...)` with `WaitForTransitions`, and
     give the READY-demotion goroutine at `status_reporter.go:153` a join.
  2. `cmd/onprem-ai-node/error_report_wiring_test.go:785`: the 300 ms `writeHold`
     can silently lose the drain-path coverage on a slow runner; replace
     with the already-declared `inFlightSignal` release channel.
  3. `internal/managementstream/client_test.go:1342`: a hand-rolled 5 s
     loop over a pure in-process retry; `synctest` or `testwait.Eventually`.
  4. `internal/modelimages/fakeclient_test.go:235-294`: join
     `pullAttempt.done` for `waitSettled`; add a `began` signal for the
     stage waits.
  5. Hand-rolled 5-30 s loops that should be `testwait.Eventually` or a job
     settled hook: `cmd/onprem-ai-node/model_weights_wiring_test.go:197`,
     `internal/modelweights/e2e_test.go:275`,
     `internal/modelweights/audit_wiring_test.go:54,182`,
     `internal/telemetry/vmagent_test.go:191`,
     `cmd/onprem-ai-node/error_report_wiring_test.go:1032`.
  6. In-memory tests that qualify for `synctest`:
     `internal/inferenceapitunnel/stream_test.go`,
     `internal/sequenceddelivery/sequenceddelivery_test.go`,
     `internal/engines/detection_test.go:94-110` (saves a real 5 s per run).
  7. `internal/consolelog/consolelog_test.go:60-71`: `waitForChunks` is dead
     polling; `Finish` already joins the flusher and delivers synchronously.
- [x] **A3: Ownership and isolation on failing paths.** Reviewed every test
  fake with a gate, every seam mutation, every real-clock input, and every
  ordering assumption. Fixed in this change:
  - `internal/filetransfers/client_test.go`: the fixture cleanup releases
    held writes and detaches before draining, so an early assertion cannot
    make the cleanup wait the transfer deadline (~600 s).
  - `internal/dcgm/manager_test.go`: the four busy reader goroutines stop in
    a cleanup, not only at the end of the body.
  - `internal/modelimages/reconciler_test.go`: every test that gates a pull
    registers `reconciler.Close`, so a failing assertion cannot leave a
    `runPull` goroutine parked (fatal under `synctest`).
  - `internal/errorreports/writer_test.go`: the fixture drains in cleanup
    and releases any held collector through a one-shot; the blocking
    settings fake honours its context.
  - `internal/reconciliation/console_log_test.go`: the held-terminal test
    joins its transition before the temporary directory is removed.
  - `internal/reconciliation/e2e_test.go`: both e2e tests close their
    stores in cleanup, the orphan engine is killed if the test fails after
    spawning it, and the direct-process test removes and joins its replica
    on every exit path.
  Recorded, not fixed (POSSIBLE or LOW):
  - `cmd/onprem-ai-node/error_report_wiring_test.go` and `vmagent_wiring_test.go`:
    `client.Run` goroutines are cancelled but not joined before the shared
    error-report writer is reset; a late report could land in the next
    test's writer. Fix: join `clientDone` in the cleanup.
  - `internal/reconciliation/e2e_test.go`: `llamacpp.SetSeamsForTest` is
    restored while a transition may still read the seam on a failing path;
    the new transition join in cleanup narrows this but the seam cleanup is
    registered earlier and therefore runs later, so the order is now
    correct only because cleanups run LIFO.
  - `internal/managementstream/client_test.go:1144`: `client.log` assigned
    while `Run` is live (unguarded field).
  - `internal/modelweights/job_outcome_test.go:132`: an unbounded receive
    under `synctest` hangs instead of failing on regression.
  - `internal/errorreports/rings.go`: uninjectable `time.Now()`; test margin
    is the full window.
  The review also listed the absolute wall-clock upper bounds in
  `processgroup_test.go` and `redaction_test.go`; both are gone (D4 and the
  A2 note above).
  No mutable seam is left unrestored, no test calls `t.Parallel()` while
  mutating one, no test samples randomness without a fixed source, and no
  test asserts map or scheduling order the code does not sort.

### Verification and completion

- [x] **V1: Verify the repaired contracts and record the result.** Recorded
  from runs on this Mac (Go 1.27.1, `-race`, fresh test caches, nothing else
  running) and on Linux ARM64 through Docker:
  - `go vet ./...`, `dev/go-quality.sh --lint` (0 issues, em-dash gate
    clean), `dev/go-quality.sh --vuln` (0 vulnerabilities reached), and
    `git diff --check` pass.
  - macOS: one fresh full-suite pass, 43.9 s wall clock. Linux ARM64: one
    fresh full-suite pass. Every package passed on both.
  - The path to that pass found three defects in this change's own tests,
    each fixed at its root rather than by widening a bound: a double-close
    in the writer fixture's release path; an unchecked `awaitExit` result;
    and the dead-PID termination test using a reaped child's PID, which the
    kernel can reallocate before the call, so the test waited its hour-long
    timeout (it now uses a PID above every supported `pid_max`). A fourth
    failure, the redaction wall-clock bound, is described under A2.
  - **The ten-pass verification was reduced to one pass on the user's
    instruction** (the earlier ten-pass attempts stopped on the defects
    above). One pass on each platform is evidence that the contracts hold
    once; it is not the ten-pass statistical claim the original request
    asked for, and this checklist does not make that claim.
  - Not executed: Windows, and the hardware-only `gpuhost` scenarios.

  Release readiness: the confirmed fixes and audits are complete and
  verified; the draft is ready for human review. Whether one pass per
  platform satisfies the release gate is a decision for that review.

### Suite duration

For the reviewer weighing the gate's cost: without `-race` one full run is
~9 s wall clock (35 packages in parallel; the slowest package sets the
floor), with `-race` ~44-70 s. The race detector is the gate, not the
tests' fault. Of the remaining time, five tests wait out real production
timeouts (`engines.TestDetectEnginesReportsATimeoutAsTheDefectItIs` and
`errorreports.TestLaunchReturnsTheContextCancellationWithoutStartingAChild`
at 5 s each, `updater.TestTheSurvivingReaderReportsEachBootRecordVerdict`
4 s, `onprem-ai.TestStartupBookkeepingRunsTheReferenceOrder` 3 s,
`processes.TestSupervisorRestartsAChildThatFailsAfterItsGracePeriod` 3 s);
each is an A2 follow-up for `synctest` or an injected timeout, and together
they are about half the no-race wall clock.

## 1. Separate decisions, workflows, and adapters

| Responsibility | Owns | Test strategy |
| --- | --- | --- |
| Domain decisions | State transitions, retry decisions, revision handling, deduplication, completion rules | Ordinary input-to-output tests |
| Workflow runtime | Executing operations, scheduling, cancellation, bounded concurrency, joining work | Controlled events, barriers, virtual time |
| External adapters | HTTP/gRPC, databases, processes, filesystem, hardware, logging | Contract tests against the real mechanism |

### Synchronous decision-making core

Keep domain decisions synchronous and independent of I/O wherever possible.
For example:

> Previous observation + current observation -> events to emit + updated
> bookkeeping.

The workflow obtains the observation, invokes this decision, and delivers its
outputs. Testing deduplication therefore does not require opening a management
stream and waiting for several reporting intervals.

Use plain domain values at these boundaries. Time-sensitive decisions receive
the relevant time as an input. Ordering-sensitive results define their order;
otherwise tests compare the specified set or invariant, not incidental map or
completion order.

This is the practical application of a functional core and imperative shell
[3]. Pure functions are useful, but a state machine with explicit inputs and
well-defined transitions can provide the same deterministic decision boundary.

### Concurrency-owning runtime

Push concurrency toward the top of the call stack. A finite operation should
normally return after its documented work is complete. Its caller can run
that operation concurrently when needed.

A long-lived component can expose a blocking `Run(ctx) error` whose lifetime
the composition root owns. Goroutines started inside that lifetime are joined
before it returns. This follows Go's recommendations on synchronous functions
and explicit goroutine lifetimes [4].

### External adapters

Adapters translate between domain operations and external systems. Existing
transport and durable-state contracts constrain their implementations.

Keep actual SQL transaction semantics in the persistence adapter, process
signaling and reaping in the process adapter, and protocol details in the
transport adapter. Domain code consumes their documented outcomes rather than
reimplementing their mechanics.

## 2. Inject dependencies at meaningful boundaries

Construct a fully configured component before starting its work. Constructors
should not silently start goroutines or contact external services. Explicit
startup operations establish ownership of resources that can fail to open.

| Dependency | Production implementation | Controlled test implementation |
| --- | --- | --- |
| Logging | `*slog.Logger` | Same logger with a thread-safe recording handler |
| HTTP/gRPC | Real client or connection | Controlled transport or in-memory connection |
| Process execution | OS-backed process runner | Fake process with explicit started and exited signals |
| Persistence | Real repository implementation | Faithful fake for workflow tests; real database for storage contracts |
| Host information | OS and hardware adapters | Explicit platform, path, and hardware fixtures |
| IDs and retry jitter | Production generators | Deterministic per-test inputs or sources |
| Time | Real time at the runtime boundary | Explicit time inputs or `testing/synctest` |

Use small interfaces defined by the consumer, standard-library interfaces
where appropriate, and function parameters for simple dependencies. Return
concrete implementations from constructors when an interface is unnecessary.
Do not introduce a DI framework, an interface for every struct, or one giant
environment interface. Go's interface guidance explicitly discourages defining
interfaces on the implementation side solely for mocking [4].

Replace process-wide mutable test hooks with instance-owned dependencies.
Changing configuration while a component runs is a domain operation with
defined ordering, not an arbitrary dependency setter used by a test.

Logging is an observable output, not a substitute for a completion signal.
Recording handlers must be safe for concurrent use, and tests inspect their
final records only after the relevant work has completed.

Keep cryptographic randomness secure in production. Controlled test IDs and
jitter must not become predictable production credentials. A seeded generator
shared by unsynchronized goroutines also does not guarantee which operation
receives which value: consumption order must be explicit when it matters.

## 3. Specify completion and cancellation contracts

Every concurrent component must document:

1. Who starts its goroutines and owns its resources.
2. Who requests cancellation.
3. What interrupts each potentially blocked operation.
4. Who joins the work and releases the resources.
5. What is guaranteed when the public operation returns.

Cancellation requests termination; it does not establish completion.
`context.CancelFunc` explicitly does not wait for work to stop [5]. Propagate
the operation's context through cancellable I/O and join all owned work before
declaring the operation finished. An intentionally longer-lived task needs
its own explicit owner.

Distinguish these facts:

- Request accepted.
- Resource ready.
- Operation finished.
- Result persisted.
- Result delivered or acknowledged.

Each fact has its own documented meaning. A channel closure, method return,
or acknowledgment must identify the fact it establishes. A READY phase is
not a general-purpose barrier for unrelated finalization work.

Completion errors include failures of required persistence and cleanup.
Preserve actionable, sanitized causes through cancellation and error
translation. Expected errors and defects continue to follow the repository's
classification and error-reporting rules.

### State ownership and competing events

Choose one clear owner for mutable resource state, or document the locking
protocol for it. Related updates and notification consumption must form an
atomic operation where the contract requires it. Reject obsolete asynchronous
results using the resource's current operation identity or desired-state
revision.

For each workflow, specify the rule for cancellation racing completion,
configuration replacement racing connection setup, and shutdown racing new
work. Do not let the scheduler accidentally decide a business rule. Where
multiple outcomes are intentionally legal, tests assert the guarantees that
hold for all of them rather than assuming one undocumented winner.

An in-process lock is not a database or cross-process atomicity guarantee.
Persistence contracts must define the commit boundary. Cross-store or remote
delivery needs explicit acknowledgment, recovery, and idempotency semantics
where relevant.

## 4. Drive test scenarios explicitly

A test of detachment during a command must establish that the command is
actually in flight:

1. The fake dependency signals that the command entered.
2. The fake holds completion.
3. The test detaches the connection.
4. The test releases completion.
5. The test joins the operation and checks the outcome.

Starting a command and immediately detaching does not establish that ordering.
The command could finish first. A short delay does not repair the scenario.

Use named, controlled scenarios for the ordering boundaries:

| Scenario | Required observation |
| --- | --- |
| Cancellation before work registration | The request cannot leave unowned work behind |
| Cancellation during blocked I/O | The I/O is interrupted and the operation completes cleanup |
| Shutdown while a heartbeat runs | The heartbeat exits and is joined |
| Configuration change between snapshot and connection setup | The notification is retained or the obsolete attempt is rejected |
| Completion after a newer desired-state revision | The old result cannot overwrite current state |
| Child exit before startup grace completes | The failure is observed under that deliberately constructed ordering |
| Detachment while a command is held | Delivery follows the documented detachment contract |
| Deadline boundary | Before, at, and after behavior matches the stated rule |

Negative assertions follow completed work, a deliberately held barrier, or
quiescence. Silence for a fixed interval does not establish that a task ran.
Testing both important orderings is scenario coverage, not repeated execution
in the hope of hitting a scheduler window [6].

## 5. Use controlled time and quiescence

Go's `testing/synctest` is available in the declared toolchain. It provides an
isolated group of participating goroutines, virtual time, and a way to wait
for quiescence: the relevant goroutines have finished or are durably blocked
waiting for the next event [7, 8].

- Use `synctest.Test` for self-contained in-process concurrent tests.
- Use `synctest.Wait` before asserting state that concurrent work produces.
- Use `synctest.Sleep` to advance virtual time and wait for resulting work to
  settle. It is not a real-time scheduling delay.
- Use in-memory connections such as `net.Pipe` when the protocol itself is
  part of a virtual-time test.
- Use a clock abstraction when the application genuinely needs one; do not
  wrap the entire `time` package just to duplicate `synctest`.

The passage of time alone is not synchronization. Advancing a fake clock must
be followed by completion or quiescence before dependent assertions.

`synctest` does not impose a deterministic order on arbitrary competing
goroutines and does not control real processes, network sockets, or external
database clocks. Keep these at adapter boundaries. All participating work
must be owned and cleaned up; a test's return cannot leave blocked background
tasks behind.

For real integration tests, use explicit readiness or completion signals.
Where the external system has no signal, poll the actual required condition
with a bounded watchdog. Expiration fails the test and requires diagnosis;
it never establishes success or justifies retrying the whole test.

## 6. Separate test responsibilities without weakening gates

| Layer | Purpose | Dependency policy |
| --- | --- | --- |
| Decision tests | Domain rules for named inputs and boundary cases | No external I/O or scheduling |
| Workflow tests | Concurrency, cancellation, retries, lifecycle ordering | Controlled adapters and virtual time |
| Adapter contract tests | Real SQL, protocol, process, and filesystem semantics | Isolated real dependencies |
| End-to-end tests | Assembled behavior on supported platforms | Provisioned environment and explicit readiness/completion |

Keep real deterministic implementations in tests. Prefer faithful fakes over
collections of mock expectations. Use narrowly scripted failures where they
are needed to exercise otherwise difficult error paths [9].

A fake repository does not prove SQL transaction behavior. A fake process does
not prove OS signaling behavior. Validate shared adapter contracts against the
fake and the real implementation, and test implementation-specific guarantees
against the actual database or operating system. Do not treat SQLite as proof
of PostgreSQL semantics.

Required integration gates remain required. An unsupported platform or absent
GPU must be reported explicitly as untested, never counted as verified by a
passing stub. Dependency provisioning failures, such as an artifact-download
failure, remain distinguishable from application assertions.

## 7. Isolate state and eliminate hidden inputs

Every test owns its data and its resources. It must work independently of
other tests and their execution order [6, 10]. In particular:

- Use per-test stores, resource names, temporary directories, and listeners.
- Supply platform and hardware facts explicitly in fixture-backed tests.
- Avoid process-wide mutations of dependency functions, environment, current
  directory, random sources, and global loggers.
- Join background work before closing its store or deleting its files.
- Make cleanup failures visible; one test must not poison the next.
- Give ordered query results a complete ordering, including a tie-breaker
  when required. SQL does not promise row order without it [11].
- Treat map iteration and concurrent arrival order as unspecified unless
  the contract explicitly establishes an order [12].
- Assert stable error codes, relevant sanitized detail, and domain outcomes
  rather than incidental timestamps, generated identifiers, or log ordering.

## 8. Adoption and further changes

The implemented boundaries above establish the pattern. For each further
component, agree on its boundary and lifecycle contracts, then migrate one
complete vertical slice rather than accumulating test-specific hooks.

The download-job lifecycle provides the reference sequence:

1. Separate retry, cancellation, and terminal-state decisions from execution.
2. Define ownership of the job, its HTTP requests, heartbeat, and cleanup.
3. Construct its dependencies explicitly at the composition root.
4. Drive blocked requests, cancellation, shutdown, and heartbeat failure with
   controlled fakes and virtual time.
5. Verify storage and transport guarantees through real adapter tests.
6. Review the resulting API and test pattern before applying it elsewhere.

Progress reporting, process supervision, inference API tunnel reconfiguration,
reconciliation completion, and platform fixtures apply the same ownership and
dependency principles. Further changes must be reviewed against these
contracts rather than accepted solely because a test run passes.

FoundationDB demonstrates the broader principle: real system logic can run
against controlled network, disk, and time implementations to make fault
scenarios reproducible [13]. Adopt that boundary discipline and replayable
scenarios; a complete distributed-system simulator is not a prerequisite for
this proposal.

## Acceptance criteria

A migrated component is ready when:

- Its dependency, state-ownership, completion, and cancellation contracts are
  documented and exercised through its intended API.
- Every goroutine has an owner, an exit condition, and a join path.
- Cancellation interrupts owned blocking work, and terminal completion
  includes the required cleanup and persistence.
- Tests explicitly establish the relevant ordering and control relevant time
  and external inputs.
- Important competing-event orderings have named regression scenarios.
- Fakes honor their adapter contracts, with real-mechanism coverage where
  a fake cannot establish the guarantee.
- No assertion relies on a guessed scheduling delay or an intermediate state
  being equivalent to final completion.
- Tests are isolated from one another and from incidental host properties.
- Expected error detail remains actionable and sanitized; defects follow
  the error-reporting contract.
- The normal race-enabled gate runs without a repetition flag or
  retry-until-green policy. Every failure remains visible and blocks its
  required gate until resolved.

A passing run is not mathematical proof of all possible interleavings.
Confidence comes from the architecture, explicit contracts, and meaningful
coverage of their boundaries. The objective is to make behavior controllable
and completion observable by design, rather than to make tests wait longer.

## Sources

1. [The Go Memory Model](https://go.dev/ref/mem): synchronization and
   happens-before relationships, including goroutine completion and channels.
2. [Go Data Race Detector](https://go.dev/doc/articles/race_detector): the
   detector finds races on executed paths, not every possible execution.
3. [Gary Bernhardt, Boundaries](https://www.destroyallsoftware.com/talks/boundaries):
   value-based boundaries and functional core / imperative shell.
4. [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments):
   synchronous functions, goroutine lifetimes, and consumer-defined interfaces.
5. [Go context documentation](https://pkg.go.dev/context#CancelFunc):
   cancellation does not wait for the work to stop.
6. [Martin Fowler, Eradicating Non-Determinism in Tests](https://martinfowler.com/articles/nonDeterminism.html):
   isolation, asynchronous behavior, time, remote services, and resource leaks.
7. [Go, Testing Time and Other Asynchronicities](https://go.dev/blog/testing-time):
   fake time, quiescence, and pushing concurrency up the call stack.
8. [testing/synctest documentation](https://pkg.go.dev/testing/synctest):
   virtual time, synchronization, durable blocking, isolation, and limitations.
9. [Google, Increase Test Fidelity By Avoiding Mocks](https://testing.googleblog.com/2024/02/increase-test-fidelity-by-avoiding-mocks.html):
   real implementations, faithful fakes, and the limits of mocks.
10. [Google, Test Flakiness, Part II](https://testing.googleblog.com/2021/03/test-flakiness-one-of-main-challenges.html):
    explicit synchronization, isolated dependencies, and infrastructure causes.
11. [PostgreSQL, LIMIT and OFFSET](https://www.postgresql.org/docs/current/queries-limit.html):
    complete ordering is required for predictable result subsets.
12. [The Go Language Specification](https://go.dev/ref/spec):
    map iteration and selection among ready communications.
13. [FoundationDB, Simulation and Testing](https://apple.github.io/foundationdb/testing.html):
    deterministic fault simulation alongside real performance and hardware tests.

The source material includes mitigation strategies such as quarantine or
automatic reruns. This proposal adopts the prevention and diagnosis guidance;
those mitigations are not substitutes for its acceptance criteria.
