# Bare-Metal Go Test Exhausts 60 GB Node: Reclaim-Thrash "Crash" With No OOM Kill

> **Issue:** The node "crashed" twice within ~85 minutes (operator report: "crashed twice in
> the last 1h"). Crash #1 (09:24) needed a hard power cycle; crash #2 (10:37-10:50) was a
> 12-minute SSH freeze that recovered on its own. Neither was a kernel panic, a k8s
> failure, or an OOM kill -- `dmesg` clean, `oomkill` counter 0 throughout.
>
> **Root cause:** a developer-session Go test binary (`reconciliation.test`, from the
> platform `lifecycle-manager` repo) run **directly on the host** as user `ops`. It
> ballooned to 36.5 GB RSS within ~3 minutes (still growing +18.4 GB per 30 s sample) and
> exhausted all 60 GB RAM. With **no swap**, the kernel never OOM-killed it: allocations
> kept "succeeding" by squeezing the page cache, so the whole box entered a
> direct-reclaim livelock (sys up to 1374% of 24 cores, iowait up to 1452%, loadavg1 543,
> fork rate 30/s -> 0.2/s, SSH dead) until either the power was cut or the test process
> died.
>
> **Same failure class as** the 2026-04-26 incident (bare-metal pip install + model
> download exhausting RAM; the origin of the "NO HEAVY PROCESSES ON THE HOST -- PODS
> ONLY" rule) and the same *symptom class* as 260214-qemu-kvm-interrupt-storms (load
> 300-550 host lockout from test workloads). The rule's wording covers AI/ML loads; this
> time the hazard was an ordinary `go test`.

**Date:** 2026-09-25, 09:24 and 10:37-10:50 node-local (+02:00)
**Node:** a development host, 60 GiB RAM, **no swap** (ADR-015)
**Trigger workload:** `go test` of `planes/inference/lifecycle-manager/internal/reconciliation`
in a repository checkout -- host-level (no pod/cgroup), as the developer user,
launched from the remote dev session (VS Code Remote-SSH + an agent CLI were running; the
test's process tree died with the SSH session at 10:49:28, so it hung off that session)
**Collateral:** several k3s control-plane pods restarted around 10:47 from probe timeouts
under the thrash (cert-manager, cainjector, trust-manager, cloudnative-pg, envoy-gateway);
the vLLM predictor survived (0 restarts); several dev-stack docker containers exited 255 at
the 09:30 power cycle

---

## Timeline (node-local, +02:00)

| Time | Event |
|------|-------|
| 09:18 | Test files edited (`audit_wiring_test.go`, `containers_test.go`, `console_log_test.go`) -- active edit/test loop |
| 09:20-09:23 | Test running: usr ~115% (one core), loadavg ~1.4 -- looks completely normal on every dashboard |
| 09:24:01 | Reclaim storm begins: sys 391%, wait 221% |
| 09:24:31 | Last sample of the previous boot: sys 1662%, wait 528%. Same `reconciliation` process present. |
| 09:24:31-09:30:34 | **atop logging gap (6 min):** the hang was deep enough to stop even the atop daemon. No OOM kill, no panic, nothing recoverable over SSH. Operator power-cycles. |
| 09:30:34 | atop "logging restarted" marker (fresh boot); wtmp records the 09:30 boot with no clean shutdown entry for the previous one |
| 09:36 | k3s, vLLM predictor restart; baseline memory fine (~14 GB free) |
| 10:33:04 | `reconciliation.test` (PID 108219) reappears -- tests re-run after the reboot |
| 10:33-10:36 | usr 111-135%; memfree 13.7 GB -> <500 MB; at 10:36:04 the test shows VSIZE 42.5 G, RSIZE 36.5 G, VGROW +10.1 G, RGROW +18.4 G, 28 threads, CPU 113% |
| 10:37-10:49 | Livelock: memfree pinned 340-480 MB; sys 521-1374%, iowait up to 1452%; loadavg1 peaks at **543**; clones/s 30 -> 0.2; SSH unresponsive; k3s probe failures -> pod restarts |
| 10:49:28 | SSH client of the dev session disconnects (`sshd`: "disconnected by user") |
| 10:49:31 | Session teardown kills the test (SIGHUP tree): **memfree 0.4 GB -> 35 GB in one sample**; machine fully functional seconds later |
| 10:52 | `deployment_plan_test.go` edited again -- the loop continued; the next uncapped run would have hung the box again |

## Key mechanics

### 1. Why the OOM killer never fired (and why "it will OOM eventually" is wrong)

`oomkill` stayed 0 through the whole event (visible in atop's PAG line, so no root
needed to check). The kernel's last resort only triggers when reclaim completely fails.
A node with a multi-GB page cache almost never reaches that state: every allocation
"succeeds" by taking another bite out of the page cache, so the system grinds instead of
dying. Dmesg stays clean, no process gets killed -- the box is strangled over minutes.

This is the trade-off of the no-swap design (ADR-015): no swap-thrash, but also no
kernel circuit breaker for anonymous-memory blowouts. **No swap + big page cache =
livelock instead of OOM.**

### 2. What the livelock looks like in numbers

- `sys` 521-1374% and `%wait` up to 1452% across 24 CPUs -- ~14 cores in kernel/reclaim,
  ~14 cores in iowait, while the victim itself used only ~1.1 core of user CPU.
- `clones/s` 30 -> **0.2**: forks stall (page faults under direct reclaim). Even `kill`,
  `top`, or a new SSH shell cannot start -- which is why it feels like a hard crash, and
  why crash #1 could not be recovered without a power cycle.
- `pswch/s` ~26k -> 346k: threads churning on reclaim, not doing work.
- The victim grew **+18.4 GB RSS in 30 s**; nothing legitimate on a serving node does that.
- vLLM workers were 4.2 GB each and **shrinking** (-31 MB/30 s, losing page cache to the
  host hog): they were victims, not the cause. GPUs were fine (96/98 GB used, 0% util).

### 3. Recovery asymmetry between the two crashes

- Crash #1: deep hang (atop itself could not log for 6 min) -> power cycle.
- Crash #2: atop kept logging (lighter livelock); the test died with the SSH session
  teardown and freed ~35 GB within 3 s. **Memory coming back all at once is the
  signature that distinguishes this from a hardware/panic crash.**

### 4. Host processes are outside every k8s protection

Kubelet cgroup limits, eviction thresholds, and pod QoS only see pods. A host-level `go test` competes with the whole node
and with every pod, but nothing caps it and nothing evicts it. Kubelet evicted nothing
here; its own probe targets were already failing.

## How it was diagnosed (atop forensics, no root required)

The raw atop files (`/var/log/atop/atop_YYYYMMDD`, world-readable, 30 s samples,
~2 weeks retention) carried everything:

1. **`atopsar -r <file> -b HH:MM -e HH:MM -c|-m|-p`** -- windowed reports. `-c` showed
   the two storms (sys/wait explosion), `-m` the memfree pin + the instant release,
   `-p` the loadavg curve and the fork stall.
2. **Both boots live in one daily file.** The sample-grid offset (`:01/:31` = previous
   boot's atop, `:04/:34` = current boot) and the `logging restarted` marker separate
   them; a missing-sample gap marks a hang deeper than the atop daemon.
3. **`atop -r <file> -P PRC`** -- parseable per-process records (timestamp + comm):
   pipe through `grep` for a PID/name to get first-seen times. The comm
   `reconciliation.` (exactly 15 chars) identifies a Go *test* binary
   (`<package>.test`), not a service -- which is what reframed the whole investigation
   from "which service leaks" to "who ran a test on the host".
4. **Interactive replay via pty** (`atop -r <file>`, key `b` to jump to a timestamp,
   `m` to sort by memory): RSIZE/RGROW per process at the exact storm sample -- this
   named the culprit (PID 108219, user `ops`, 36.5 GB, +18.4 GB/30 s, host-level).
5. **wtmp** (`last reboot`): duplicate "still running" entries = boots that never shut
   down cleanly = hard crash/power cycle.

### False leads worth remembering

- **`journalctl` is uid-filtered for non-privileged users** (the easy-to-miss "Hint"
  banner). `--list-boots` showed the previous boot "ending" 22:04:50 the evening before
  -- that was just the last message of *our* user session; the machine actually ran
  calmly all night (atop samples continuous and idle). Filtered journals can both
  invent and hide crashes.
- **The heavy-looking neighbor was innocent:** an `onprem-ai` (lifecycle-manager runtime)
  process had accumulated 86 min of sys CPU and 22 GB of disk writes by midnight --
  suspicious-looking, but flat and calm all night. Suspects must be caught *growing at
  the moment of exhaustion*, not just big.
- **Restarting k3s pods around 10:47 were a symptom** (probe timeouts under thrash),
  not the cause.

## Detection gaps

- The node runs the full monitoring stack (node-exporter, vmagent, VictoriaMetrics,
  vmalert, alertmanager, grafana). Nothing fired: there is no alert on host-level memory
  pressure (PSI / MemAvailable), and during the livelock the scrape path itself stalls.
  Detection also cannot arrive in time for a 3-minute blowout -- this class needs
  **prevention (caps), not alerts**.
- The host-process rule from the 2026-04-26 incident covers only AI/ML loads. An
  ordinary `go test` / build / benchmark of a GB-scale repo is the same hazard but
  falls outside that wording -- so nobody's reflex fired.

## Prevention candidates (1 implemented; 2-5 evaluated, NOT yet implemented)

1. **Hard cgroup ceiling as the default for host-level dev runs (implemented
   as `dev/go-test.sh`).** The wrapper runs the documented `go test` gate
   (CONTRIBUTING.md, DEVELOPMENT.md) through `systemd-run --user --scope -p
   MemoryMax=8G` (`GO_TEST_MEMORY_MAX` to change): a transient cgroup that
   OOM-kills *the scope only* if exceeded, works without swap, needs no
   infra, and would have prevented **both** crashes. The default sits ~4.7x
   the measured peak of the full `-race` gate (~1.7 GB on this 24-core node),
   so an honest run never hits it. Verified on this node: a probe test allocating
   past a 256M cage was
   kernel-OOM-killed inside its scope (`oom-kill` in the user journal) and
   the machine never paused. Where no cage can exist (no systemd-run user
   scope: a dev laptop, some sandboxes) the wrapper warns loudly and runs
   uncapped; CI keeps plain `go test` inside its own capped runner
   containers. **`GOMEMLIMIT` was rejected as the mechanism** -- it is a
   soft GC target and live references can push RSS far past it; a hard cap
   requires a cgroup.
2. **Write the host-process rule into this repo's dev workflow docs**
   (CONTRIBUTING.md, DEVELOPMENT.md): not just AI/ML loads -- *any potentially
   unbounded dev workload* (tests, builds, benchmarks, data wrangling) on a node
   that also serves must run capped (the wrapper from 1) or in a capped environment.
3. **Node-side early-oom guard (earlyoom) as defense in depth.** Polls MemAvailable from
   `/proc`, SIGKILLs the largest RSS consumer before total exhaustion; works without
   swap (unlike systemd-oomd, which is swap-centric and largely inert on these nodes).
   Needs careful thresholds and `--avoid` for root-owned serving processes (vLLM
   workers, k3s) so it prefers killing dev-session runaways. Ship it with the
   inference node's system package, as a root `systemd` unit installed by the same
   signed package that installs the lifecycle manager (the machine-identity helper
   in `planes/inference/native-packaging.md` is the precedent for a root unit, and
   the package must already start without network access beyond the initial
   download). This protects every inference node from future host-level runaways
   that no convention will catch.
4. **Host memory-pressure alert rule** in `planes/control/alert-rules/`, evaluated by
   the control plane's vmalert service against central VictoriaMetrics, on the host
   memory gauges the vmagent already remote-writes from the lifecycle manager
   (`onprem_ai_inference_node_memory_total_bytes` / `_used_bytes`); a PSI-based rule
   would need a new exported gauge. Helps for slow leaks; will arrive too late for a
   3-minute blowout and delivery is impaired while the node thrashes. Detection only --
   never the primary control.
5. **Structural: risky dev workloads belong in capped environments.** The exposure is
   the colocation itself: one shared 60 GB box runs the serving workloads, a docker dev
   stack, and interactive agent sessions. Tests of GB-scale repos should run in a
   capped dev VM (or the wrapper's cgroup from 1) -- the same reasoning that keeps
   AI/ML loads off serving nodes. Consider reserving a memory budget for dev sessions
   (e.g. `MemoryMax` on the ops user slice) so a serving node always keeps headroom.

The root cause inside the repo was investigated and is resolved: the runaway
never landed in git. It lived only in the uncommitted working tree between
`6f8704c` (08:27, the deployment-plan feature) and `a32d425` (11:00, the
refactor that removed the container execution spec) -- an intermediate edit
state of the test files the timeline already records. The committed suite is
verified tame: the whole `internal/reconciliation` package, uncached, peaks
at ~0.8 GB in 6 s through the cage, the full gate over both modules peaks
at ~1.7 GB, and no test in the tree allocates more than kilobyte-scale
fixtures (the `<< 30` literals are value assertions, not allocations). A
test that wants gigabytes is still a bug to fix at the source; none exists
in the tree.
