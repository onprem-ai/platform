# Inference node operations requirements

Binding requirements for installing, updating, removing the data of, removing and moving an
inference node.
Network, certificate and joining requirements are in `network-requirements.md`.
Where the installed files live and who owns them is in `inference-node-file-layout.md`.

## O1. Uninstall removes the software and keeps the data

- `onprem-ai-node uninstall` removes the software: services, running models and their
  containers, the installed versions, the configuration and the caches. It keeps the
  node's data directory, its model weights and its model images, and the control plane
  keeps the node's record, shown as not connected: a later install comes back as the
  same inference node. This is the common rule of enterprise software (`apt remove` and
  `purge`, `docker compose down` and `down -v`): destroying data is a separate act,
  asked for by name.
- `--remove-data` also removes the data directory, the model weights, the model images,
  the service account and the node's record in the control plane: everything the
  installation created or downloaded. `--dry-run` shows the plan.
- A broken installation can still be uninstalled through the install command
  (`install.sh uninstall`).
- A run that stopped part way is finished by running the command again: every step
  takes "already gone" as done, and the order is chosen for it
  (`cmd/onprem-ai-node/cli_uninstall.go`). The inventory (the configured data
  directory, the model weights directory, the tracked model weight directories, model
  images and direct-process engines) is read before anything is removed; the services
  stop first, so nothing re-creates what the next steps remove; the workloads the node
  keeps running across its own restarts (its labelled containers and networks, the GPU
  health monitoring container, its direct-process engines) stop next; the node's
  identity and control-plane addresses stay until the control plane was told; the
  files go last.
- A direct-process engine is stopped only when its process still has the start time
  the node recorded, so a reused process id is never signalled.
- Docker that cannot be reached while the node recorded containers stops the uninstall
  before anything is removed, naming the next step (start Docker, run it again). A node
  that recorded nothing needs no Docker.
- Model images are removed by the references the node pulled; an image a container
  that is not the node's still uses is kept and named in the summary, never forced, and
  no other image is touched.
- Model weights in a directory the operator chose are removed only as far as the node
  tracked them, the directory itself only when that leaves it empty. No recursive delete
  ever runs on an operator-chosen path, which may hold unrelated files.
- With `--remove-data`, the uninstall tells the control plane the node is leaving, with
  the node's own certificate (`LeaveInferenceNode`, `certificate-management.md`), within
  15 seconds. When the control plane cannot be reached or does not answer the call, the
  uninstall still completes: a machine taken out of service is not held back by a
  network path, and the summary names the one step left (Servers, the node's menu,
  Remove).
- A defect after the data directory is gone writes its error report into a new
  temporary directory, and the command prints the path, so the report never re-creates
  the data directory the uninstall removed.

## O2. Updating only from the control plane

- An inference node is updated only from its control plane, to the control plane's
  release, as the release server's update API names it (`updates.md`). No command on the
  machine updates the node or chooses its release.
- An update that does not become healthy goes back on its own to the version before it,
  which the node keeps beside the running one. This automatic one-step rollback of a
  failed update is the only rollback.
- A broken inference node is uninstalled (`onprem-ai-node uninstall`, O1) and installed
  again with the command from Servers, Add Inference Node; its model weights and model
  images stay unless `--remove-data` is given.
- We do not offer an update on the machine, because a second update path chooses its
  release by itself and can disagree with the control plane.

## O3. Removing an inference node's data, and moving it to another organization

- `onprem-ai-node remove-data` removes everything the inference node holds: its models,
  containers and networks, engines, model images, model weights, and its database (the
  desired state, the audit log and the history), error reports, console logs and caches.
  It keeps the installed software, the service definitions, the service account, the
  configuration file, and the node's identity (`<data directory>/node-identity/`: its key,
  its certificate, its trust bundle and pinned root), and records the identity's id in
  the fresh database. Started again, the node connects as the same inference node and
  the control plane sends its configuration again; removed in the control plane, it comes
  back as the same node with `onprem-ai-node connect` and a new join token, proving it
  holds its key.
- `--reset-identity` removes the identity too: the machine is exactly a freshly installed
  node that has never joined.
- `onprem-ai-node disconnect --remove-data` (leaves the control plane first) and
  `onprem-ai-node connect --remove-data` follow the same rule; all three are built on one
  shared data removal. `onprem-ai-node install --if-installed reset` takes the same
  removal before it installs again. Joining
  a different control plane replaces a kept identity with the new enrollment, so a
  machine handed to another organization keeps nothing of the first but software, and
  `--reset-identity` removes even the key before it joins.
- The identity directory belongs to the service account: before it is kept, it must be a
  real directory of regular files, never a link; the data removal refuses otherwise and names
  `--reset-identity`, which removes the link itself and never what it points to.

## O4. One data directory

- A root command on the machine always works on the installed node's data, the same
  directory the service uses.

## O5. Old versions are cleaned up

- Only the running software version and the one before it are kept.
- The cleanup runs once a switched version answered its health check after the
  restart, whoever started the switch, in one place (`internal/updater/consumer.go`,
  `pruneAfterHealthySwitch`). It removes every directory in the version root whose name
  is a release version, except the running one and the one before it, and empties the
  update cache (`distribution-cache/`): a kept version is already unpacked, and the
  automatic rollback needs no download.
- Nothing else in the version root is touched (`current`, `vmagent`). A version that
  cannot be removed is logged with its reason and stays; it never fails the update,
  which has already succeeded. The node's audit log records the removed versions and
  the freed bytes (`software-update.pruned`).

## O6. The node reports vm.panic_on_oom and does not change it

`vm.panic_on_oom` decides what the kernel does when the machine runs out of memory.
At 0, the kernel's default, it stops one process: the replica that held the memory
fails with its own error report (`inference-service-replica-host-out-of-memory`),
and the machine and the other replicas keep running. At 1 or 2 it panics the whole
machine; with `kernel.panic` set the machine reboots, the inference node starts the
same replicas again from its desired state, and a model that does not fit in RAM
reboots the machine in a loop (one machine rebooted 809 times). A panic with
kdump gives a crash record of every out-of-memory event, and that record is the
reason an administrator sets it.

- The node reports the setting wherever it reports this machine's checks: the install
  prints it as a warning beside its system checks, `onprem-ai-node doctor` shows it in
  its report (`panic_on_oom`, a warning that never makes the node "not working as
  configured"), and the `inference-node-restarted-out-of-memory` report names the
  value, the sysctl file and line that set it (context `vm_panic_on_oom`) and the fix.
- Each warning names the cost (the machine restarts instead of one replica failing,
  in a loop for a model that does not fit) and the fix: set `vm.panic_on_oom = 0` in
  the sysctl file the warning names, or in `/etc/sysctl.d/90-panic-on-oom.conf` when
  no file sets it, then `sudo sysctl --system`.
- We do not change the setting, because it is a setting of the machine's kernel that
  its administrator may have chosen on purpose (the crash record), and the node
  installs itself and only itself. The node never writes a sysctl file and never
  runs `sysctl`.
- The control plane learns the setting only through the out-of-memory restart report.
  The node's hello and snapshot carry no machine-settings field, and none is added for
  this one setting.

The same rule holds for `kernel.io_uring_disabled`, which decides whether a container
may use io_uring at all (0: every process; 1: privileged processes and one group; 2: no
process; some distributions ship 2). A replica whose deploy profile ships a seccomp
filter that allows io_uring (`security_opt`) cannot run where the kernel refuses it,
whatever filter its container runs under. The node reads the setting at the start of such a replica
(`internal/hardware/io_uring.go`) and, where the kernel refuses for certain, fails the
start with the setting, its value and the fix (`kernel.io_uring_disabled = 0` in
`/etc/sysctl.d/90-io-uring.conf`, then `sudo sysctl --system`). It does not change the
setting: at 0 every process on the machine may use io_uring, and whether that is
acceptable on this machine is its administrator's decision.

And it holds for the machine's SELinux policy, which refuses a confined container its
io_uring whatever the kernel setting says (Podman on a Red Hat family system, Docker
with `selinux-enabled`). At the start of such a replica the node asks the kernel what
the loaded policy says (`internal/hardware/selinux_io_uring.go`) and, where it refuses,
fails the start with the one policy rule that allows it and the command that loads it
(`sudo semodule -i`). It does not load the rule: a policy module holds for every
confined container of the machine, which is its administrator's decision as well.

## O7. The node stops a model that restarts its machine, at the third restart

A machine that dies while it loads a model restarts, the inference node starts the
same replica from its desired state, and the machine dies again (more than 650
times in a day, unnoticed). The node stops that loop on its own, before it connects,
because the control plane may be out of reach and the next death may come first.

- **One report per streak.** Every start after an unclean shutdown records one death
  (`errorreports/machine_restart_streak.go`). The first death of a streak writes the
  report (`unclean-shutdown`, or `inference-node-restarted-out-of-memory` when the
  kernel log of the boot that ended names the panic); each further death counts on it
  and rewrites its message and context. The context entry `machine_restart_streak`
  lists the deaths, newest last (at most 30; the count and the first and last time are
  the report's own): the boot and process that ended and the ones that found it,
  whether the machine restarted, the cause, the replicas that were starting with their
  phase and spec fingerprint, and the replicas the node stopped. The package carries
  the kernel log of the boot that ended whenever the start read one, and the dead
  process's own journal lines.
- **A streak** is deaths that follow each other: the process that ended is the one that
  recorded the death before it, and the death comes within one hour of the last. A clean
  stop in between, or an hour without a death, starts a new streak and a new report.
- **The stop.** When the machine restarted (the boot id changed) three times in a row
  while the same replica was in the same starting phase with the same spec, the node
  does not start that replica: it is FAILED with
  `inference-service-replica-stopped-after-machine-restarts`, naming the count, the
  phase, the next step and the streak's report. The node's other replicas start and
  serve. A death where only the node's process stopped neither counts nor breaks the
  run; a death where the replica was not starting (it reached READY) breaks it.
- **What ends the stop.** A restart of the replica or a new deploy (a new spec
  fingerprint or a new replica id), and a clean stop of the node. A desired state that
  sends the same replica with the same spec again, a newer revision included, does not
  (a failed replica re-run by a newer revision must not
  lose its stop). A further death keeps the replica stopped.
- **The control plane escalates through its alert rules**, like every other alert, so
  both reach the Alerts page, the alert counts and the configured notifications. The
  liveness push (`control_plane/node_liveness_series.py`) writes, per registered node,
  the machine restarts of its open streak
  (`onprem_ai_control_plane_inference_node_machine_restart_streak`, counted from the
  streak's report by `control_plane/machine_restarts.py`; a streak is open until one
  hour after its newest death), and per desired replica whether the node stopped it
  (`onprem_ai_control_plane_inference_service_replica_stopped_after_machine_restarts`,
  1 while it is FAILED with that code). Both are written whatever the node's
  connection, since a restarting machine is not connected. `InferenceNodeMachineRestarted`
  (critical, `alert-rules/inference-node-service.yaml`) fires from the first machine
  restart of a streak and resolves when the streak closes;
  `ModelStoppedAfterMachineRestarts` (critical, `alert-rules/model-serving.yaml`)
  fires while the replica is stopped and resolves when the operator restarts or
  redeploys it. A streak of stops of the node's process alone, without a machine
  restart, counts 0 here: `InferenceNodeServiceRestartLoop` covers it. The Status page shows
  "Machine restarted ×N while loading <model>" on the inference nodes lane at the
  streak's newest death, linked to the report; the count is the report's occurrence
  count. The replica shows the failure's headline and message, with the report.
