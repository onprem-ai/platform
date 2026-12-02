# GPU drain semantics — what "drained" should mean

Status: study, opened 2026-09-23; **preliminary decision recorded
2026-09-23: C2** (our-PIDs primary, C1 baseline-delta fallback, admission
re-measure backstop, plus the two amendments the evaluation surfaced) --
see the Preliminary decision section at the end. The catalogue and the
evaluation matrix precede it; implementation is the follow-up change.

## The question

The drain that runs when a replica is replaced (stop the predecessor, then
start the successor on the same GPU) currently waits for an absolute
condition: memory not attributable to surviving tracked co-tenants must
fall to or below the policy's threshold — 1 GiB for every GPU replica, a
constant the control plane fills (spec decision 5) — and stay there 5 s,
within a 120 s timeout. The condition is unreachable whenever any foreign
process holds the GPU: the drain ends up waiting for memory no action of
ours can ever reclaim. A wait for something unreachable is not a safety
margin; it is a deadlock with a timer.

The design question: what should the drain wait for? The leading intuition
from the live incident and the discussion since — **wait only for what can
realistically be expected to become drained: this node's own release** —
has measurement subtleties (two numbers: allocated vs actually used;
multiple processes per deployment; attribution that is best-effort), which
is exactly what the scenarios below exist to pin down.

## The facts the scenarios assume

- The drain is the replace path's guard; it runs on GPUs the predecessor
  held, with the predecessor already stopped. A plain undeploy runs no
  drain (nothing starts; nothing needs the synchronous guarantee).
- The per-PID GPU process table (when the driver exposes it) attributes
  used memory to host processes; the node can walk its own containers'
  process trees and already spares surviving tracked co-tenants by PID.
- Without a per-PID table the drain falls back to whole-GPU readings,
  which cannot tell anyone's share from anyone else's.
- Paper allocation (the spec's claim) and actually used memory (what the
  engine really holds) are two different numbers; engines oversubscribe
  and grow caches.
- On timeout the failure is the designed safe state: the predecessor stays
  stopped, nothing new starts, and the error carries the live numbers.
- The stacking admission rule independently measures live free VRAM
  against the new replica's paper allocation before any start.

## The scenario catalogue

### Group A — Occupancy at replace time (the static cast)

- **S1 EMPTY-GPU** — the dedicated-GPU world the current policy assumed:
  only the predecessor holds memory; no foreign tenants, no co-tenants.
  Current semantics: works exactly as intended (the threshold is
  reachable). Any new semantics must not regress this case.
- **S2 STEADY-FOREIGN** — a foreign process holds a stable share of the
  GPU (the live 2026-09-23 incident: a k3s vLLM pod holding 80.7 of
  96 GiB; fresh deploy admitted by stacking, replace deadlocked on the
  absolute threshold). The canonical broken case.
- **S3 STACKED-SURVIVOR** — the studied stacked case: foreign 20 GiB,
  model A (ours, 8 used / 10 allocated) and model B (ours, 20 used / 24
  allocated) co-tenants; A is removed and B is redeployed. The survivor's
  share must never be waited for; the foreign share must not be waited
  for either; only A's release may be waited for.
- **S4 UNATTRIBUTED-RESIDUE** — used memory the per-PID table cannot
  attribute to any process (driver overhead, orphaned contexts). Nobody
  can name its owner; the drain must still terminate.
- **S5 MIG-PARTITIONED** — the GPU is MIG-partitioned; the replica owns
  one instance whose memory is isolated from other instances.
  Whole-GPU readings mislead here; per-instance readings are the honest
  measurement.

### Group B — Drain-window dynamics (the foreign cast moves)

- **S6 FOREIGN-GROWS** — a foreign tenant's usage rises during the drain
  window (a serving engine's cache swelling). The drain must not credit
  growth to our release, and must not hang forever on a moving target
  that was never ours.
- **S7 FOREIGN-APPEARS** — a new foreign process starts on the GPU
  mid-drain. Same requirement as S6 for an arrival instead of growth.
- **S8 FOREIGN-VANISHES** — a foreign tenant exits mid-drain, freeing its
  share. The drain must not interpret the freed foreign memory as
  evidence our release completed.
- **S9 FOREIGN-SHRINKS-COMPENSATING** — the pathological double failure:
  a foreign tenant shrinks by (almost exactly) our whole footprint during
  the same window in which our own release somehow lingers (containers
  stopped but memory not reclaimed). An aggregate-only rule can be fooled
  into passing; the admission re-measure is the backstop that must catch
  it. Also the honest upper bound of what any measurement-based rule can
  promise.

### Group C — Our side's measurement

- **S10 NO-PID-TABLE** — the driver exposes no per-PID table; only
  whole-GPU readings exist. Whatever rule wins must define its fallback
  here, and the fallback's failure modes are the design's floor.
- **S11 ATTRIBUTION-ESCAPE** — one of our predecessor's processes escapes
  the process-tree walk (a daemonized child re-parented away), so our own
  release is partially misread as foreign. The rule must be robust to
  mis-attributing our own memory.
- **S12 LINGERING-RELEASE** — our containers die but the driver reclaims
  their memory slowly (async teardown). The drain's real job: wait this
  out. Every semantics must wait for exactly this and nothing else.

### Group D — The two numbers

- **S13 PAPER-OVER** — the predecessor actually used more than its paper
  allocation (oversubscribed engine, grown caches). The drain works from
  measured reality; the paper number must never gate the wait.
- **S14 PAPER-UNDER** — the predecessor used less than allocated. Same
  requirement from the other side; also the case where the GPU's live
  free VRAM was never tight, and a pessimistic drain buys nothing.

### Group E — Paths and outcomes

- **S15 UNDEPLOY-NO-SUCCESSOR** — plain removal, nothing follows: no
  drain runs at all. The boundary that keeps this study scoped to
  replaces.
- **S16 REPLACE-DOES-NOT-FIT** — the drain completes (our release is
  reclaimed) but the new replica does not fit the remaining free VRAM:
  the admission rule refuses. The two gates are sequential and
  independent; the drain must not try to do the admission's job.
- **S17 MULTI-GPU-PREDECESSOR** — the predecessor held several GPUs; the
  drain runs per GPU. Dynamics from groups A–C can differ per GPU in one
  replace.
- **S18 TIMEOUT-RETRY** — the drain times out (whatever the reason), the
  operator or the control plane retries later, and the condition is now
  reachable. The failure must leave the state retryable and honest.
- **S19 NODE-RESTART-ADOPTION** — a node restart adopts a surviving
  replica (no second transition, no drain). The boundary case that
  adoption must never acquire a drain by accident.
- **S20 CONCURRENT-TRACKED-RELEASE** — added by the evaluation itself:
  another tracked replica is being removed at the same time, so its
  release races inside our drain window. A rule must neither wait for the
  neighbor's release (not this replace's business) nor start into the
  neighbor's still-lingering memory.

## Solution candidates

- **C0 — the current absolute threshold** (status quo): non-survivor
  memory <= 1 GiB, per-PID table with survivors spared, whole-GPU
  fallback. The baseline every candidate is compared against; known to
  deadlock S2/S3.
- **C1 — baseline-delta**: capture the non-ours residue at drain start
  (used minus everything attributable to tracked replicas); wait for used
  to return to that baseline within a tolerance. Waits only for the delta
  we caused; needs no foreign attribution; aggregate-only, so S9 is its
  open exposure.
- **C2 — our-PIDs primary, baseline-delta fallback**: watch only the
  predecessor's own PID rows in the per-PID table; fall back to C1 when
  no table exists. Ignores all foreign dynamics (S6-S8) by construction;
  S11 (attribution escape of our own process) is its open exposure.
- **C3 — admission-only**: drop the drain as a gate and rely on the
  stacking admission re-measure plus engine-start failure handling.
  Listed for completeness; S12 (lingering release) is why it exists as a
  candidate to reject.

## The evaluation matrix

Legend: **OK** the drain completes exactly when it should. **LATE** it
completes late or times out although our own release is done -- safe
(fail-closed, honest numbers) but blocks legitimate replaces.
**EARLY** it completes while our own release is not done -- unsafe
without the backstop, and the stacking admission re-measure before the
engine starts IS the standing backstop (S16). **FAIL** unreachable
condition, permanent deadlock. **--** the scenario does not exercise the
candidate (no drain runs, or the dimension is orthogonal).

| # | Scenario | C0 absolute | C1 baseline-delta | C2 our-PIDs (+C1 fallback) | C3 admission-only |
|---|---|---|---|---|---|
| S1 | EMPTY-GPU | OK | OK | OK | EARLY |
| S2 | STEADY-FOREIGN | FAIL | OK | OK | OK* |
| S3 | STACKED-SURVIVOR | FAIL | OK | OK | OK* |
| S4 | UNATTRIBUTED-RESIDUE | FAIL (residue > 1 GiB) | OK (residue lands in the baseline) | OK (no PID row, not ours) | -- |
| S5 | MIG-PARTITIONED | FAIL (other instances count) | OK (the delta is still ours) | LATE/OK -- needs instance-scoped sampling | -- |
| S6 | FOREIGN-GROWS | FAIL | LATE (spurious timeout, honest numbers) | OK (foreign invisible to our PIDs) | EARLY (growth between admission and load) |
| S7 | FOREIGN-APPEARS | FAIL | LATE | OK | EARLY |
| S8 | FOREIGN-VANISHES | OK (eventually unblocks) | EARLY (used falls to baseline while ours lingers) | OK (our PIDs still wait) | -- |
| S9 | FOREIGN-SHRINKS-COMPENSATING | OK (absoluteness waits; its one virtue) | EARLY (aggregate fooled by exact compensation) | EARLY (orphaned memory has no PID row) | EARLY |
| S10 | NO-PID-TABLE | FAIL (even survivors count whole-GPU) | OK (aggregate-native) | OK (falls back to C1 by design) | -- |
| S11 | ATTRIBUTION-ESCAPE | OK (waits for it; it dies with the cgroup) | EARLY, moot post-stop (unattributed-ours sits in the baseline) | EARLY, moot post-stop (not in the PID watch set) | -- |
| S12 | LINGERING-RELEASE | OK (the one thing C0 does right) | OK (the aggregate sees memory with no owner) | EARLY (blind to orphaned memory: dead PIDs drop out of the table) | FAIL (never waits; the case the drain exists for) |
| S13 | PAPER-OVER | OK (measured, never paper) | OK | OK | OK |
| S14 | PAPER-UNDER | OK | OK | OK | OK |
| S15 | UNDEPLOY-NO-SUCCESSOR | -- | -- | -- | -- |
| S16 | REPLACE-DOES-NOT-FIT | OK (hands off to admission) | OK | OK | merges the two gates (its appeal and its flaw) |
| S17 | MULTI-GPU-PREDECESSOR | OK per GPU | OK per GPU | OK per GPU | -- |
| S18 | TIMEOUT-RETRY | FAIL (retry is futile while the condition is unreachable) | OK (retry succeeds once the world settles) | OK | -- |
| S19 | NODE-RESTART-ADOPTION | -- | -- | -- | -- |
| S20 | CONCURRENT-TRACKED-RELEASE | OK but slow (waits for the neighbor too) | LATE (the neighbor's release was promised into the baseline; a slow neighbor times us out) | OK (precise: only our PIDs) | -- |

\* C3's OK on S2/S3 assumes the foreign state is steady through the
start; its exposure is the race between admission and engine load (S6/S7)
and S12 outright.

## Verdicts

**C0 is rejected.** Its absoluteness is a safety virtue in exactly two
scenarios (S9, and S12 which it shares with C1) and a permanent deadlock
in every occupied-GPU scenario (S2, S3, S4, S6-S8, S10, S18). Waiting for
memory no action of ours can reclaim is not a safety margin.

**C3 is rejected.** S12 is the drain's reason for existing; delegating
everything to admission plus engine-start OOM handling converts a
designed wait into a loud failure after the fact, and merges two gates
whose independence (S16) is load-bearing.

**C1 is sound but pessimistic.** Every failure it has is in the safe
direction (LATE: S6, S7, S20), plus the EARLY exposures S8/S9 that the
admission backstop covers. As the no-table fallback it is exactly right:
aggregate-native, no attribution required.

**C2 wins the evaluation, with two amendments surfaced by it.** It is the
only candidate that is OK on every occupied-GPU and foreign-dynamics
scenario (S2-S8, S20) because it structurally ignores everything that is
not the predecessor's own PIDs. Its one real weakness is S12/S9: memory
whose owning process is already dead drops out of the per-PID table, so
the PID watch cannot see a lingering or orphaned release. The amendments:

1. **Instance-scoped sampling under MIG (S5):** the per-PID watch must
   read the replica's compute instance, not the whole device, or a
   MIG-partitioned GPU misreports neighbors as noise in the device total.
2. **An aggregate cross-check as hardening, not a gate:** after the PID
   watch reports zero, compare used memory against the drain-start
   baseline once; a gap larger than tolerance means orphaned memory (S12)
   or exact foreign compensation (S9) -- log it into the status line and
   let the admission re-measure own the verdict. S9's exact compensation
   is information-theoretically undetectable by ANY reading-based rule:
   two explanations produce the same reading, and the backstop exists for
   precisely that residue.

**The recommendation:** C2 as specified -- our-PIDs primary, C1
baseline-delta as the no-table fallback, the stacking admission
re-measure as the standing backstop, the stable window and timeout
unchanged, the failure state unchanged (predecessor stays stopped,
nothing new starts, live numbers in the error) -- plus the two
amendments. The control-plane side of the change: the fixed
`GPU_DRAIN_MAXIMUM_USED_VRAM_BYTES = 1 GiB` constant (spec decision 5)
becomes the no-table fallback's tolerance, and the drain policy's meaning
shifts from "GPU near-empty" to "this node's release complete" -- a spec
decision to record when the change lands.

## Preliminary decision (2026-09-23)

**C2**, as recommended by the evaluation: the replace-path drain waits for
the predecessor's own PID rows in the per-PID GPU table to reach zero --
structurally ignoring foreign tenants, survivors, and every
not-this-replace release -- with the C1 baseline-delta as the fallback
when no per-PID table exists, the stacking admission re-measure as the
standing backstop, and the stable window, timeout, and failure state
(predecessor stays stopped, nothing new starts, live numbers in the
error) unchanged. The two evaluation amendments land with it:
instance-scoped sampling under MIG, and the one-shot aggregate
cross-check against the drain-start baseline as hardening (orphaned
memory surfaces in the status line; exact foreign compensation, S9,
belongs to the backstop by information-theoretic necessity). The
control-plane side is one spec decision replacing the fixed
`GPU_DRAIN_MAXIMUM_USED_VRAM_BYTES = 1 GiB` empty-GPU constant (spec
decision 5): the constant becomes the fallback's tolerance and the
policy's meaning shifts from "GPU near-empty" to "this node's release
complete". Recorded as preliminary pending the implementation change;
the implementation re-evaluates against S1-S20 as its acceptance.

## Implementation draft (for review -- not implemented)

### The rule, as a specification

A replace's drain, per released GPU, waits for **this node's release of
that GPU to complete**: the GPU-attributable memory of the processes the
predecessor ran reaches zero within the policy's tolerance, stable for
the policy's window, within the policy's timeout. When the per-PID table
cannot express that (no table, or entries it will not size), the drain
falls back to the aggregate form: used memory returns to the baseline
captured at drain start -- used minus everything attributable to tracked
replicas -- within the same tolerance. Foreign processes, surviving
co-tenants, and concurrent neighbors are never waited for. On timeout the
failure state is unchanged: the predecessor stays stopped, nothing new
starts, the error carries the live numbers. The stacking admission
re-measure before the engine starts remains the standing backstop.

The wire field and its value do not change:
`GpuDrainPolicy.maximum_used_vram_bytes` stays, 1 GiB stays; its meaning
shifts from "the GPU must be near-empty" to "this node's release is
complete within this tolerance" -- the semantic shift is the spec
decision, not a contract change.

### Node-side changes (planes/inference/lifecycle-manager)

1. **Capture the predecessor's process IDs at stop time.** The
   STOPPING_PREDECESSOR phase already inspects the tracked runtime before
   stopping it: capture, per container, `State.Pid` and run the existing
   `HostProcessTree` walk over it (the direct-process path walks the
   supervised engine PID the same way). The captured set is the drain's
   `PredecessorProcessIDs` -- dead by drain time in the clean case, which
   is exactly what the primary rule watches for. One pass collects the
   tree and the per-PID GPU table together (kills the PID-reuse window).
2. **`drainInputs` grows two fields**: `PredecessorProcessIDs
   map[int]bool` (symmetric to the existing `SurvivorProcessIDs`) and
   `Baseline map[string]int64`, captured on the first poll: used minus
   the survivors' sized entries (the predecessor is excluded from the
   baseline -- its release is the delta being waited for).
3. **`measureDrainGPU` becomes two rules.** Primary (per-PID table
   present and every relevant entry sized): compared bytes = the sum over
   entries whose PID is in `PredecessorProcessIDs`; survivors' and
   foreign entries are invisible to the comparison. Fallback (no table,
   or unsized entries): compared bytes = used minus the GPU's baseline.
   Both compare against the same tolerance; both feed the same stable
   window and timeout. A skipped walk branch or an unsized entry is
   logged into the drain's status line (the operator sees attribution
   gaps in the moment, not only via a backstop refusal).
4. **The aggregate cross-check as hardening, not a gate.** When the
   primary rule reports zero, one comparison of used against the
   baseline: a gap larger than the tolerance means orphaned memory (S12)
   or exact foreign compensation (S9); it rides the status line and the
   audit context, and the admission re-measure owns the verdict. The
   drain does not wait on it.
5. **Wording.** The timeout's operator message shifts with the policy's
   meaning: "waited Ns for this node's GPU release to complete; the
   replica's own GPU memory (X GiB) had not been reclaimed" in the
   primary form, with the fallback form naming the baseline and the last
   measured used. No internal vocabulary reaches the message.
6. **MIG instance scoping (the S5 amendment)** lands as a hardware-
   provider change beside this one: the process and used tables keyed by
   the replica's compute instance when the GPU is MIG-partitioned.
   Scoped here, specified in the hardware providers document, gated by
   its own acceptance; the drain rules are unchanged by it.

### Control-plane-side changes (planes/control/backend)

One spec decision, replacing decision 5's drain paragraph: the same
field, the same 1 GiB value, the shifted meaning ("this node's release
complete within the tolerance", both rules), and the scenario catalogue
referenced as the decision's record. The builder code changes only its
comment; no contract edit, no migration.

### Acceptance: the catalogue as tests

- Unit tier (`drain_test.go` rewritten as a scenario table): one test per
  scenario S1-S8, S10-S14, S16-S18, S20, each with fake samplers driving
  the exact occupancy and dynamics; S9 asserted as the documented
  undetectable (the cross-check surfaces it; the backstop owns it); S15
  and S19 as boundary assertions (no drain runs).
- The existing survivor test (S3's core) must pass unchanged in intent.
- GPU-host tier: the attribution walk and the per-PID join against a real
  driver, including the vLLM EngineCore shape, plus one replace on a GPU
  holding a foreign process -- the S2 incident as the manual acceptance.
- Gates: the full -race suite, golangci-lint at zero, the productionusage
  gate; the control-plane suite and pyright-gate at baseline.

### Sequencing

One change, both sides, one commit each: the node's rule and the spec
decision land together (the node enforces the new meaning; the decision
records it). No wire change means no version coupling; the register
entry for the implementation closes against this section.
