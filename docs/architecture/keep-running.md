# Keeping each plane running

Each plane has exactly one owner on its machine that brings the plane to its recorded
target and keeps it there: at boot, when a container dies or is removed, and when a
container stays unhealthy. It never acts while a person stopped the plane or an update
replaces it. The owner talks to the container engine only through its plane's seam
([container-engine-seam.md](container-engine-seam.md)), so Docker and Podman are
adapters behind one interface.

The promise, for both planes, in operator words: **the plane runs the release that is
installed, healthy, after a reboot and after a container dies or is removed, until you
stop it or an update replaces it.**

| | Owner | Its target | Where the target lives |
|---|---|---|---|
| Inference node | the lifecycle manager (systemd unit) | the desired state: replicas from the control plane, plus the node's own containers | the node's SQLite database, replayed at start without the control plane |
| Control plane | `onprem-ai-ctl run`, the systemd unit `onprem-ai-control-plane.service` (the keeper) | the installed release: its `compose.yaml` and `state/installed-release/release.json` | the install directory and the data folder ([control-plane-file-layout.md](control-plane-file-layout.md)) |

Nothing else restarts a plane's containers on its own. An engine restart policy is at
most the fast path under the owner, never a second owner with other rules.

## Why an owner of our own

- **A restart policy is not a start at boot that honours dependencies.** Docker's daemon
  starts containers with a restart policy all at once, without `depends_on` or health
  ordering. Podman has no daemon: `podman-restart.service` is off by default and starts
  every container at once.
- **A removed container is never recreated by the engine.** The restart policy goes with
  the container; only the next `compose up` creates it again.
- **Docker never acts on health,** and Podman does only with an option compose does not
  set. Health is the owner's job, the same on every engine.
- **The owner is never a container an update replaces.** It must outlive the stack it
  repairs, so it is the release's own program run by systemd.
- **A long-running loop, not a timer:** the unit is then the owner for systemd too
  (`systemctl status onprem-ai-control-plane` shows whether it keeps the plane), with
  systemd's restart limits, watchdog and journal, as for the inference node.

## The control plane's keeper

### The units

`install` writes the unit for the engine the machine records and enables it;
`uninstall` removes it (`planes/control/ctl/internal/controlplane/unit.go`,
`UnitContent`). `ExecStart` runs the install directory's `bin/onprem-ai-ctl run`, which
every install and update replaces; the loop executes itself again when that file was
replaced, so a repair always follows the installed release's rules.

- **`Wants=` and `After=` the engine's unit, never `Requires=`** (`docker.service`, or
  `podman.socket` on Podman). A package update that restarts the engine would stop a
  unit that `Requires=` it, and `Restart=` does not start a unit stopped that way. The
  keeper copes with an engine that does not answer.
- **Ordered after `podman-restart.service`** and after the shutdown unit, so at shutdown
  the keeper stops first and starts nothing while the services are stopped.
- **Ready means healthy.** The unit is `Type=notify`: `run` reports ready only after the
  first convergence, so `systemctl start` returns when the plane is healthy, and
  `TimeoutStartSec=30min` leaves room for a long migration or a database recovery.
- **The watchdog outlasts the longest engine call.** Every engine call has its own
  deadline, shorter than the watchdog; the keeper reports alive between calls and while
  it waits for the lock, so a hung engine call ends a round with a reason, and a hung
  loop is restarted by systemd.
- **Hardened:** `ProtectSystem=strict`, writes only the install directory and the data
  folder, `PrivateTmp`, `NoNewPrivileges`. It runs as root, because the engine's socket
  is root's.

A second unit, `onprem-ai-control-plane-shutdown.service`, is a one-time unit that stays
active after boot (`RemainAfterExit=yes`), ordered after the engine's unit and
`podman-restart.service`. Its stop (`onprem-ai-ctl shutdown-stop`) stops the services in
reverse dependency order while the machine shuts down, so the database gets its full
shutdown time before the engine stops; stopped while the machine keeps running, it
changes nothing. On Podman it finds no engine to talk to at shutdown (Podman's API
service exits shortly after its last request), and systemd stops every container's
scope at once. Podman still gives each container its service's `stop_grace_period` and
stop signal, so the database shuts down cleanly; only the order between services is
lost, which costs in-flight requests, never data.

The update from the Configuration page runs in a container without the host's systemd,
so it cannot write the unit. A machine without the unit gets it at its next `install`
or `start`; until then `doctor`, `status` and the Configuration page say that the
control plane is not kept running after a reboot, and to run `sudo onprem-ai-ctl start`
once on the machine.

### `onprem-ai-ctl run`

`run` refuses to run from a terminal: it is the unit's program (`cmd/onprem-ai-ctl/keeper.go`,
`internal/controlplane/keeper.go`).

1. **At start,** under the lock, it reads the records and decides:
   - the operator stopped the plane: it reports ready and only watches the records;
   - an update is recorded as running but no update's process runs: the update died.
     It is closed as described below, then the stack is converged;
   - otherwise it brings the stack to the installed release (`StartAndWaitHealthy`). The
     first start after the machine started, and one with no service of the stack running,
     is a start and applies the config file (below). A stack that runs in part is
     repaired with the settings in effect, because a repair must not take an edit nobody
     applied. A stack that runs whole is left alone. Which services run does not say
     whether the machine started: Docker starts some of them itself at boot, before the
     keeper (Restart policies, below). So the keeper records the machine's boot id
     (`/proc/sys/kernel/random/boot_id`) in `keeper.json`.
2. **Every 30 seconds,** under the lock (skipping the round while someone else holds
   it), it reads the records again and lists the services (`ListServices`):
   - a service that is missing or stopped is started again, alone and without pulling
     (`StartService`); a long-running service that exited with 0 counts as stopped;
   - a one-time step that exited with 0 is finished; one that exited with an error is
     reported, never run again outside an install or update;
   - a service that stays unhealthy for 3 minutes (longer than any health check's own
     retries in the release) is restarted only when the release marks it restartable with the label
     `ai.onprem.keep-running: restart-when-unhealthy` (the stateless services: the
     backend, the API gateway, the edge proxy, the transport endpoint). A stateful
     service (PostgreSQL, Redis, object storage, metrics) is reported, never restarted
     for its health: a restart during a long checkpoint turns slowness into an outage;
   - drift (a hand-edited `compose.yaml` or generated file) is reported, never applied
     outside `install` or `update`;
   - a previous port that is still open for inference nodes is closed when they have all
     moved: every two minutes the keeper asks the control plane
     ([control-plane-address.md](control-plane-address.md), The previous port stays open
     during the change).
3. **Every second** it looks for a change of the addresses and ports that the web UI or MCP
   asked for, and carries it out under the lock: it checks the request, writes the lines into
   `config.env` and applies the file as `config apply` does
   ([control-plane-address.md](control-plane-address.md), Changing the settings through the web
   UI or MCP). While an operator's stop or an update that died is recorded, the request waits.
   A keeper that is stopped in the middle leaves the change to the next one, which finishes it.
   After each round it writes what the file says into `state/settings-exchange/answer/`, so the pages
   show it.
4. **It reports, it does not hide.** Each repair is a line in the journal and in
   `status`. After three repairs of one service within 15 minutes it writes one error
   report for the streak and backs off: it retries that service after 15 minutes, then
   every hour, so a fault the operator removes (a full disk freed) heals without a
   person, and a fault that stays costs one report, not a loop. A service that becomes
   healthy ends the streak. The reports are kept in `state/error-reports/`;
   `sudo onprem-ai-ctl error-reports list` shows them.

The keeper undoes `docker stop` of one service on purpose: `onprem-ai-ctl stop` is the
operator's way to stop the plane.

Each service's container log is capped at 150 MB on both engines (`json-file`: three
files of 50 MB on Docker; one file of 150 MB on Podman, which ignores `max-file`).

### `start`, `stop`, `restart`, `status`

| Command | What it does |
|---|---|
| `sudo onprem-ai-ctl start` | removes the stop record, installs the unit when it is missing, enables and starts it, applies the config file, and waits until the stack is healthy; it names a service that is not, with its log command. It downloads nothing but an image the machine lacks |
| `sudo onprem-ai-ctl stop` | writes the stop record and stops the stack's containers in order, removing none, the API gateway included; the unit keeps running so `status` still answers, and after a reboot the stack stays stopped |
| `sudo onprem-ai-ctl restart` | checks the config file, and stops nothing when it has a mistake; then `stop` and `start` |
| `onprem-ai-ctl status` | the release, whether the plane is kept running or stopped by an operator, each service's state, and the keeper's last repairs; changes nothing |

**Every start applies the config file.** An administrator expects it of a Linux service: a
service reads its configuration when it starts. So `config.env` is applied by
`onprem-ai-ctl config apply`, by `start`, and by the keeper's start after a reboot
(`GenerateForStart`, `settingsStart`). A file with a mistake never keeps the control plane
down: it starts with the last settings that worked, `start` ends with exit status 1 and the
mistake, and `status` shows it. The same holds for settings with which the control plane
does not become healthy: the ones before are put back. An update applies no edit; it says
which ones wait.

`doctor` names `start` as the fix for a stopped service and checks that the unit is
enabled. The inference node has the same verbs (`onprem-ai-node start`, `stop`).

### Restart policies

Every long-running service has `restart: on-failure`; the one-time steps have `"no"`.
The render gate refuses `unless-stopped` and `always`, and a long-running service
without `on-failure` (`planes/control/deploy/compose.template.yaml`).

- **The engine's start at boot is only a fallback.** Docker starts a container at its
  own start when the policy says so for the container's last exit: `on-failure` only
  when it exited with an error. A container stopped by `onprem-ai-ctl stop` exited
  cleanly, so the plane stays stopped across a reboot or `systemctl restart docker`. A
  machine that lost power left its containers killed, and Docker starts those at boot
  in no order; the keeper then converges them in order and by health, as it does on
  Podman, where `podman-restart.service` stays disabled.
- **`always` would undo `stop`** at the next daemon start; `unless-stopped` behaves
  differently on the two engines and does not survive a reboot on the Podman versions
  customers run.
- **It is the fast path** for a process that crashes: back within a second, before the
  keeper's next round.

### One lock for everything that changes the stack

`state/control-plane.lock` is a `flock` held by every writer of the stack or its
records: `install`, `update`, the return to the previous release, `start`, `stop`,
`uninstall`, and each round of `run`. The update job's container mounts the same
folder, so the host and the job take the same lock. The kernel releases it when its
holder dies, so a dead holder leaves no lock.

- **The holder is named.** The lock file holds the holder's command, its process, where
  it runs (the host, or the update job's container) and since when. `status` and
  `doctor` show it, and a command that waits says whom it waits for.
- **Waiting is bounded.** `install`, `update`, `start`, `stop` and `uninstall` wait up
  to 30 minutes, then stop with the holder's name; `run` skips its round and writes
  nothing.
- **An update counts as running before it holds the lock.** It writes the phase
  `queued` first and holds `state/update-running.lock` shared for its whole life, so an
  update that waits is never taken for one that died.
- **The install takes it after its checks,** so a refused release writes nothing.

### The records

All in `state/`, written only by `onprem-ai-ctl` while it holds the lock (the request of the
web UI, in a folder of its own, is no record: the keeper trusts nothing in it), each written
to a temporary file, synced and renamed into place, and opened without following a
link. A record that cannot be read stops the keeper's repairs with an error report: the
keeper never guesses. Paths and modes are in
[control-plane-file-layout.md](control-plane-file-layout.md).

| Record | Meaning | Written by |
|---|---|---|
| `installed-release/release.json` | the release installed: its exact name with its suffix (`5.1.0-rc.2`) and the manifest digest; the backend mounts its directory alone, read-only, and reports this release as the control plane's version | `install`, `update` at the switch, and the return to the previous release |
| `operator-stop.json` | the plane is kept stopped, since when and by which command: an operator's `stop`, or the recovery of a died update whose database could not be put back | `stop`, that recovery; removed by `start` |
| `update-status.json` | the current or last update: its phase (`queued` first), the database save it took before its migrations (recorded before they start), the digest of the compose file it switched to, and its outcome | `update`; closed as failed by `run`, `start` and the next `update` when the update died |
| `keeper.json` | what `status` shows of the keeper's last check and actions; and the machine's boot id at the keeper's last start, by which it knows the first start after a reboot | `run`, `start`, `stop` |
| `settings-exchange/answer/answer.json` | the addresses and ports as the config file has them, the edits not applied, and how the last change through the web UI or MCP ended; the backend reads it | `run` |

- **The switch is crash-safe.** The previous pair is kept, then `compose.yaml`, then the
  record are renamed into place, each file and the directory synced. Which release runs
  is decided by the compose file's content (its digest in `update-status.json`), not by
  the record, so a power loss between the two renames is still taken back.
- **An update without an outcome is closed on both sides.** On the machine, `run`,
  `start` and every new update find `update-status.json` in a running phase with no
  update alive (`RecoverInterruptedUpdate`, `internal/controlplane/recovery.go`): they
  put the previous release back if the switch happened, put the database back from the
  save the status names when the migrations may have run (the previous release refuses
  a database a newer one migrated), and close the status as failed with the last lines
  of its log. A save that is missing or cannot be restored keeps the plane stopped
  (`operator-stop.json`) with a message that names the save and the backup guide. In
  the control plane, a request whose update job is gone is closed as failed with one
  error report (`control-plane-update-job-gone`; the row is claimed first, so several
  control-plane backend instances write one report), and a new update may start.

### macOS (Docker Desktop)

There is no systemd: no unit is written, and `status` and `doctor` say to run
`sudo onprem-ai-ctl start` after each restart of the Mac or of Docker Desktop (with
`restart: on-failure`, Docker Desktop does not start a stack it stopped cleanly). The
lock does not cross Docker Desktop's file sharing, so the update job and a host command
are not kept apart there.

## The inference node

The lifecycle manager is the owner, and engine restart policies on replica containers
stay `"no"` (`internal/containers/materialization.go`), so it is the one restarter.

- **It watches without a connection.** It checks its replicas every 30 seconds on its
  own (`WatchReplicas`, `internal/reconciliation/automatic_restart.go`), whether or not
  it is connected to the control plane: the same observation its connection reports,
  which fails a replica that stopped serving after it was READY. An event stream from
  the engine is not used: the 30-second check is simple and enough.
- **It restarts a replica whose container (or engine process) died, or whose health
  check keeps failing, after it was READY,** by applying the desired state in force
  again under the same lock as every desired state, like a Retry: only while the
  replica is still in the desired state with the same spec on the same GPUs, and its
  start stops the dead runtime and waits for its GPUs as a Retry does.
- **The same limits as the keeper:** three starts in 15 minutes, then one after 15
  minutes, then one every hour, until the replica stays READY for 15 minutes. One error
  report per cause in a streak; each automatic start is a FAILED to PENDING change in
  the replica's history and names the newest report. A Retry or a changed spec from the
  control plane starts the count over; a revision sent again after a reconnect starts
  nothing.

## Kubernetes

The rule is one restarter per layer. A Kubernetes executor for the inference node
([kubernetes-container-executor.md](../proposals/kubernetes-container-executor.md))
keeps the lifecycle manager the one restarter for replicas, with the rules above, and
watches its Pods with an informer on its own namespace in place of the 30-second
check. The control plane's seam is written for "a stack of services in a release", so a
Kubernetes adapter could implement it; there, the cluster's controllers keep the
services running and `run` would only check and report.
