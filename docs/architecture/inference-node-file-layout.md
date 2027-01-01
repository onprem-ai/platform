# Inference node file layout

Where an installed inference node keeps its files, who owns each place, and the rules
that keep the layout working on the Linux machines we support: the classic
distributions (Ubuntu, Debian, Fedora, Rocky, RHEL, openSUSE), including with a
mandatory access control policy enforcing (SELinux, AppArmor). Image-based systems
(Fedora CoreOS, Silverblue, RHEL image mode) are not supported yet; L8 says why.
Every change to a path, an owner, a service unit or a
command that runs as root is checked against this page before it is proposed; a design
that breaks a rule here is not offered.

Wider compatibility wins over a tidier layout: a path the textbook prefers but one
supported system cannot write is not used.

## Layout (Linux)

| Path | Owner, mode | Holds | Created by |
|---|---|---|---|
| `/etc/onprem-ai/inference-node/` | root:root 0755 | the folder of the node's config file | the installer, as root |
| `/etc/onprem-ai/inference-node/config.env` | root:root 0600 | the node's settings (the proxy variables `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` and `ALL_PROXY`, upper and lower case, among them); the unit reads it last, so it wins | the installer, as root; the administrator edits it |
| `/etc/onprem-ai/inference-node.env` | root:root 0600 | the older place of the settings, a redirect: the unit reads it first (`EnvironmentFile=-`, so it may be missing), the new file second. The installer copies its values into the new file when only this one exists, and never changes it; `onprem-ai-node` commands read it only when the new file does not exist, with a warning. `onprem-ai-node doctor` reports when both exist (the new file shadows it for every name it sets) and when only this one exists | the installer (an earlier release wrote it); never again |
| `/etc/onprem-ai/onprem-ai-container-io-uring.cil` | root:root | only on a machine whose SELinux confines the containers and that runs a model which needs io_uring: the one policy rule that allows a confined container its io_uring, as the failed replica's error gives it | the machine's administrator, by hand, who loads it with `sudo semodule -i`; the inference node and its installer never write or load it, and an uninstall leaves the file and the loaded rule (`sudo semodule -r onprem-ai-container-io-uring` takes the rule back) |
| `/etc/systemd/system/onprem-ai-*.service` | root:root 0644 | the service units | the installer, as root |
| `/etc/systemd/system/onprem-ai-root-programs.path` | root:root 0644 | the unit that watches the root programs' request and starts the root updater at it | the installer, as root |
| `/etc/systemd/system/onprem-ai-directory-preparation.path` | root:root 0644 | the unit that watches the directory preparation request and starts `directory-preparation -policy inference-node` at it; the service unit names the owner, never the request | the installer, as root; a release's version, by the root updater |
| `/etc/tmpfiles.d/onprem-ai.conf` | root:root 0644 | the rule that creates `/run/onprem-ai` at every boot | the installer, as root |
| `/etc/systemd/system/onprem-ai-crash-kernel-log.service` | root:root 0644 | the oneshot unit (root, wanted by the node's unit, ordered before it) that copies the end of the newest kdump kernel log into `/run/onprem-ai` before every start of the node (L9) | the installer, as root; a release's version, by the root updater |
| `/etc/systemd/journald.conf.d/60-onprem-ai-inference-node.conf` | root:root 0644 | `Storage=persistent`: the system journal is kept across restarts of the machine (L9). Not written where the administrator set `Storage=` in `/etc` | the installer, as root; the uninstall removes it, and only it |
| `/opt/onprem-ai/` | root:root 0755 | only the two directories below | the installer, as root |
| `/opt/onprem-ai/libexec/` | root:root 0755 | the programs that run as root: `container-admission-control` (forwards the inference node's Docker operations and creates only containers of the node's own shape: no privileges, no host namespaces, mounts only of what the service account owns), `collect-machine-identity`, `directory-preparation` (prepares a model weights directory the operator moves: one path per request, never another account's data, never a system tree; and, before every start of the node, the directories its containers read, with the group `onprem-ai-readers`), `update-root-programs` | the installer, as root; a replacement from a release, by the root updater |
| `/opt/onprem-ai/libexec/update-root-programs.previous` | root:root 0755 | the version of the root updater the one in place replaced, which a run that wrote no answer falls back to | the root updater, when it replaces itself |
| `/opt/onprem-ai/inference-node/` | onprem-ai:onprem-ai 0755 | the release versions, `current`, `vmagent` | the installer creates the empty directory; every file in it is written as `onprem-ai` |
| `/var/lib/onprem-ai/` | root:root 0755 | only the record below and the inference node's directory | the installer, as root |
| `/var/lib/onprem-ai/root-programs.json` | root:root 0600 | root's own record of the release its root-run programs were last installed from, the fact that makes a downgrade refuseable | the root updater, when it installs a release |
| `/var/lib/onprem-ai/inference-node/` | onprem-ai:onprem-ai 0750 | the database, the node identity, model weights, error reports, console logs, state backups | systemd `StateDirectory=` |
| `/var/lib/onprem-ai/inference-node/cached-file-sets/` | onprem-ai:onprem-ai-readers 2750 | the cached file sets (model weights, benchmark files), laid out as below; every directory inside 2750 (or 0750) and every file 0640, with the group `onprem-ai-readers`, which the setgid bit hands down | `directory-preparation`, before every start of the node; the node writes what is inside |
| `/var/lib/onprem-ai/inference-node/deployment-plans/` | onprem-ai:onprem-ai-readers 2750 | the held deployment plans with their `container-files/` (directories 0750, files 0640, the group `onprem-ai-readers`), `.partial/` and `.staging/` for plans being fetched, and `.env-files/<replica>/`, each replica's env files: 0700 and 0600 (secrets the group never reads), a mounted one 0644 because it is mounted on its own | `directory-preparation`, before every start of the node; the node writes what is inside |
| `/var/lib/onprem-ai/inference-node/dcgm-exporter/` | onprem-ai:onprem-ai-readers 2750 | the GPU metrics exporter's counters file (0644, mounted on its own) | `directory-preparation`, before every start of the node; the node writes the file |
| `/var/lib/onprem-ai/inference-node/diagnostics.sock` | onprem-ai:onprem-ai 0600 (a socket) | the inference node's health and status endpoints (`/healthz`, `/readyz`, `/version`, `/metrics`); root and the service account connect, no other user can reach the directory; the node listens on no TCP port of its own but the metrics relay `127.0.0.1:8430` | the inference node, at every start; a socket file a crashed node left is removed by the next start |
| `/var/lib/onprem-ai/inference-node/root-programs/` | onprem-ai:onprem-ai 0750 | `request.json`, the inference node's request to have a program that runs as root replaced | the inference node, before it writes a request (a wipe of the data directory removes it); the installer lays it down empty too |
| `/var/lib/onprem-ai/inference-node/directory-preparation-request/` | onprem-ai:onprem-ai 0750 | `request.json`, the inference node's request to have a new model weights directory prepared (one path and an id); not named `directory-preparation`, because a directory in this tree named like a root program reads as that program | the inference node, before it writes a request; the installer lays it down empty too |
| `/var/cache/onprem-ai/inference-node/` | onprem-ai:onprem-ai 0750 | the update cache (`distribution-cache/`) | systemd `CacheDirectory=` |
| `/var/cache/onprem-ai/root-programs/` | root:root 0750 | the release manifest and the inference node build the root updater verified (`distribution-cache/`) | the root updater, when it installs a release |
| `/run/onprem-ai/` | root:onprem-ai 0750 | `machine-identity.json`, the container-admission-control socket, on Podman its copies of the admitted seccomp filters (`seccomp-filters/`, root:root 0755, the files 0644: Podman reads a filter only from a file), the root updater's answer `root-programs-result.json`, the directory preparation's answer `directory-preparation-result.json`, the copy of the newest kdump kernel log `crash-kernel-log.txt` (0640, with the kdump file's modification time) and its answer `crash-kernel-log-result.txt` | `systemd-tmpfiles`, from the rule above |
| `/usr/local/bin/onprem-ai-node` | root:root | a link to `current/onprem-ai-node`, for the operator's shell | the installer, as root; optional |
| `/usr/bin/onprem-ai-node` (Linux) | root:root | the same link where `sudo` finds it: Red Hat family systems leave `/usr/local/bin` out of sudo's `secure_path`, and every command the product prints is `sudo onprem-ai-node ...` | the installer, as root; optional |

A cached file set directory an operator moves elsewhere (`/data/models`) belongs to
`onprem-ai` and the group `onprem-ai-readers`, 2750, like the directory it replaces
(`directory-preparation` prepares it when the operator moves it).

### Who reads what the node mounts

The node's containers run as whatever user their image names (the load generator as
uid 1000, NVIDIA's NIM images as uid 1000, many engines as root), and they read the
cached file sets and the plans' `container-files` the node mounts into them read-only.
Model weights and profile files can be licensed or private, so none of it is readable
by every user of the machine. Instead:

- The system group `onprem-ai-readers` has no members. The installer creates it, and
  so does `directory-preparation` before every start of the node, so a machine updated
  from a release before the group has it at the first start of the new release. The
  uninstall deletes it.
- The three directories above are the service account's and the group's, 2750: the
  group reads and traverses, others nothing, and the setgid bit gives everything the
  node creates inside the group. The node creates directories 0750 and files 0640, and
  never runs a `chmod` that would clear the setgid bit (the kernel clears it on a
  `chmod` by an account outside the group, which the service account is).
- Before every start of the node, `directory-preparation` also shares what the service
  account owns inside those directories with the group: each directory gets the group,
  group read and traverse and setgid, each regular file the group and group read
  (group execute where the owner may execute it). It never gives the group write and
  never gives others a bit, never follows a link, never leaves the directory's file
  system, never touches another account's file, and never enters `.env-files`. A run
  on a tree that is right changes nothing; a tree an earlier release wrote 0700 and
  0600 is shared at the first start after the update.
- The node adds the group, by its numeric id, as the one supplementary group of every
  replica container and every replica job container. The container admission control
  admits that group and no other: not `docker`, not `onprem-ai`, not root's, not two.
  A machine without the group (a development node, `dev/run-dev.sh`) adds none.

### Inside the cached file set directory

| Path | Holds |
|---|---|
| `<provider>/<model weights cache key>/` | one model weight: ordinary files, the path every replica mount names (read-only) |
| `<provider>/.<model weights cache key>.<job id>.partial/` | a download or update in progress |
| `<provider>/.<model weights cache key>.replaced.<job id>/` | the previous files of an updated model weight, kept while a running replica still uses them |
| `.blobs/sha256/<two hex characters>/<sha256>` | every verified model weight file, stored once: a hard link to the file in its model weight directory, so a file several snapshots or models share takes its space once |
| `.downloads.sqlite` | the download records |
| `README.txt` | explains the above to an operator at the disk, and that removing model weights in the control plane is the way to free space |

The content store and the model weight directories must be on one filesystem, which
they are as long as nothing is mounted below the cached file set directory. Where a hard
link cannot be made, the node copies instead and keeps no content store. No path in it
is a symbolic link. How an update uses these is in
[model-weight-providers.md](model-weight-providers.md) ("A changed snapshot: the update").

macOS follows its own convention under `/Library/Application Support/onprem.ai/`,
`/Library/Caches/onprem.ai/` and `/Library/Logs/onprem-ai/`, with the same ownership
rules; there is no systemd, so rule L2 is what guarantees ownership there.

## L1. One owner per directory tree

- Every tree has exactly one owner, all the way down. The trees the service writes
  (`/opt/onprem-ai/inference-node`, the data directory, the cache directory) belong to
  `onprem-ai` and contain nothing root writes. The places root writes (`/etc`,
  `/opt/onprem-ai/libexec`, `/run/onprem-ai`, root's own cache directory
  `/var/cache/onprem-ai/root-programs`, and root's record `/var/lib/onprem-ai/root-programs.json`)
  are not writable by `onprem-ai`.
- Nothing that runs as root is stored where `onprem-ai` can write: the service account
  could otherwise replace a program root starts, which is a privilege escalation. The
  service updates the programs root runs without writing one of their bytes: it writes
  a request inside a directory it owns, and systemd starts the root updater at that
  file; the root updater is the only writer of root's program directory beyond the
  commands in L2
  ([inference-node-root-program-updates.md](inference-node-root-program-updates.md)).
- There is no list of exceptions and no ownership handover afterwards. A list of paths
  to hand back goes stale the day someone adds a path; that is how the update cache
  ended up owned by root and every first update failed.

## L2. Root does only what needs root

- A command that runs as root (`onprem-ai-node install`, `onprem-ai-node connect`,
  `onprem-ai-node remove-data`, `onprem-ai-node uninstall`) creates the service account, writes `/etc`, creates
  the top-level directories, installs the programs in `/opt/onprem-ai/libexec`, and
  starts and stops the services.
- The programs in `/opt/onprem-ai/libexec` are not only those commands' to update: a
  release that changes one is installed by the root updater
  (`/opt/onprem-ai/libexec/update-root-programs`), a root run systemd starts when the
  inference node writes its request, so an update requested from the control plane
  carries them too and no operator step on the machine is needed
  ([inference-node-root-program-updates.md](inference-node-root-program-updates.md)).
- Every write into a service-owned tree (downloading into the cache, unpacking a
  release, the join's identity files and database, a state backup) runs as `onprem-ai`,
  so every file is created with the right owner from the start.
- The invariant test runs every root command against a test root and fails on any path
  in a service-owned tree not owned by the service account, and on any root-run program
  stored in one. Its list of allowed exceptions is empty.

## L3. systemd keeps the directories right

- The inference node's unit declares `User=onprem-ai`, `StateDirectory=` and
  `CacheDirectory=`. systemd creates both directories at every start and, when their
  owner is wrong, changes it back recursively, so an ownership mistake is repaired by a
  restart.
- `/run/onprem-ai` is shared by two root services (the machine identity collection and
  the container-admission-control), holds the root updater's answer, and is read by the inference
  node, so it is created by one `tmpfiles.d` rule rather than by `RuntimeDirectory=` in
  two units, which would make the two units compete over one directory.
- The recursive repair of a wrong owner needs systemd 242 or newer, which every
  supported release of every supported distribution has.

## L4. Nothing is installed under /usr

- The installer writes only `/etc`, `/var`, `/opt` and `/run`; `/usr` belongs to the
  distribution's packages, and image-based systems mount it read-only.
- Root-run programs live in `/opt/onprem-ai/libexec`, not `/usr/libexec`; the service
  units live in `/etc/systemd/system`, not `/usr/lib/systemd/system`.
- Programs systemd starts must carry the SELinux label `bin_t` (RHEL 9 and later refuse
  others). The policy labels `/opt/<anything>/libexec` and `/opt/<anything>/bin` as
  `bin_t` by default, so the directory name `libexec` gives the right label with no rule
  of ours. A file root writes keeps the label of the writing process, not the one the
  policy names for its path, so the installer runs `restorecon -R` on
  `/opt/onprem-ai/libexec` after writing the programs, on every machine with SELinux.
- The links `/usr/local/bin/onprem-ai-node` and, on Linux, `/usr/bin/onprem-ai-node` are a
  convenience; an uninstall removes the ones that point into this installation. Where one
  cannot be placed, the install succeeds and says to run
  `/opt/onprem-ai/inference-node/current/onprem-ai-node`.

## L5. Files are staged in the tree they end up in

- A new file is written under a temporary name in its destination directory and renamed
  there, never moved from one tree to another. A downloaded release is read from the
  cache and unpacked into a temporary directory inside `/opt/onprem-ai/inference-node`,
  then renamed into place.
- A rename across trees fails when they are on different filesystems (`/var` is often its
  own disk), and under SELinux a moved file keeps the label of the tree it came from
  instead of the label of the tree it is in.

## L6. Security policies

- The inference node's unit may harden with `ProtectSystem=full` (read-only `/usr`,
  `/boot` and `/etc` for the service). It does not use `ProtectSystem=strict`, which also
  makes `/var` and `/opt` read-only except for paths listed in the unit: moving the model
  weights directory from the control plane would then need a root edit of the unit, and
  that operation runs without root.
- When SELinux is enabled and the container runtime enforces SELinux on containers, an
  engine container reads only files labelled `container_file_t`. A runtime does when its
  own info reports `name=selinux` among its security options: Docker started with
  `--selinux-enabled` (the default of Fedora's `moby-engine`) says so, and Podman's
  compatibility socket reports the same on any machine with SELinux, because Podman
  enforces it there always. On such a machine the install gives the model weights
  directory that label through a persistent rule: it records the file context
  (`semanage fcontext -a -t container_file_t '<directory>(/.*)?'`) and applies it
  (`restorecon -R`), creating the directory for the service account first so a directory
  and weights created later are labelled from the rule too and everything survives a
  later relabel. Not the `:z` mount option: it relabels the whole volume the first time
  a container uses it, hours of work over terabytes of weights, and a rule survives a
  later `restorecon` or full relabel where a one-time relabel does not.
- The install first lists the machine's local rules (`semanage fcontext -l -C -n`) and
  acts on what it finds: a rule already recorded with `container_file_t` is kept, a rule
  for the directory with another label is changed (`semanage fcontext -m`), and only a
  missing rule is added. The label is applied on every install, also when the rule was
  recorded before, because a rule labels only what is created under a directory that
  already carries the label: a directory made again keeps its parent's `var_lib_t`
  until `restorecon` runs. For the same reason every removal of the node's data
  (`onprem-ai-node remove-data`, and `connect` or `disconnect` with `--remove-data`)
  makes these directories again for the service account and applies the label right
  after it empties the data directory, before the node starts again: the node would
  otherwise make them under the emptied data directory, and the GPU health monitoring
  exporter could not read its counters file. And before every start of the node,
  `onprem-ai-container-directories.service` (root, oneshot, wanted by the node's unit
  and ordered before it) runs `directory-preparation -policy inference-node
  -container-directory ...` for the three directories: each is made the service
  account's and the group `onprem-ai-readers`'s, 2750, with the type
  `container_file_t` on the directory itself, so a
  directory made since by any path carries the label again when the node starts, and a
  file the node writes into it afterwards inherits it (the GPU health monitoring
  exporter's counters file is written anew at every start). It never relabels what is
  inside a directory: files written while a directory had another label keep theirs
  until `restorecon -R` runs on it. What it does inside is the group read of the
  previous section. A software update installs and enables the unit,
  and the next start of the node applies it. The small directories (the
  deployment plans, the DCGM exporter's counters file) are relabelled whole
  (`restorecon -R`); the model weights only at their top directory when their rule was
  recorded before (a reinstall never walks terabytes of labels), and whole when the rule
  is new or changed. It does not
  read the answer of an add instead, because that answer differs by release: semanage
  up to 3.6 refuses an existing rule as "already defined", later releases modify it and
  succeed. The uninstall lists the rules the same way and deletes the rule for the
  default weights directory and for the directory in effect only where one is recorded:
  an SELinux machine without one (a runtime that confines nothing, a moved directory)
  is changed nothing, and the uninstall goes on.
- A machine that needs the rule needs the tool that records it: one without `semanage`
  stops the install with an expected error naming the package to install
  (`policycoreutils-python-utils`; `python3-policycoreutils` on Fedora). A machine that
  needs no label (no SELinux, or a runtime that does not confine containers, Docker
  CE's default with `selinux-enabled` off: containers run unconfined) is changed nothing.
- On an SELinux machine the runtime must answer before anything is decided: a Docker
  that is installed but does not answer (its daemon not started, as Fedora leaves
  `moby-engine` after installing it) stops the install with Docker's own words and the
  next step (start Docker, run the install again), never a silently skipped label; a
  machine with Podman needs the label whatever Docker answers, and a machine with
  neither runtime is changed nothing.
- The rule and the relabel are root's work, and the change of the cached file set
  directory through the control plane runs as the inference node's service account. So
  the change asks `directory-preparation`, a program that runs as root, through its
  request file: it creates the directory for the service account and, wherever SELinux
  is enabled, records the rule and applies it to the directory itself. It deletes no
  rule: the change is not committed when root answers, and a rule left for a directory
  no longer used labels nothing anyone mounts. The spec escapes the path, and the
  installer builds it with the same function, so the uninstall finds either rule, and
  a rule an earlier release recorded without escaping too. A node whose root programs predate `directory-preparation` is answered
  with the exact commands, and `onprem-ai-node doctor` reports a weights directory
  whose label containers may not read as the reason the node is not working as
  configured, and names those commands.
- `directory-preparation` is one program with two policies, chosen by a required
  `-policy control-plane|inference-node` flag with no default: the control plane's
  compose file runs it over the release's directory list at every start, and the
  inference node runs it as a root program of its own. One implementation keeps one
  copy of the directory rules. It uses the Go standard library only, as every root
  program does.
- The request (`directory-preparation-request/request.json`) names a `request_id` and
  the `cached_file_set_directory`, nothing else: the owner is the service account the
  unit names (`-owner`, looked up by name at each run, root refused), the mode 0755,
  the label `container_file_t`. The answer (`/run/onprem-ai/directory-preparation-result.json`)
  echoes both and carries an `outcome`: `prepared` (ready, perhaps already; a machine
  without SELinux answers `prepared` and says no label was needed), `refused` (root did
  not act; the message says why and what to choose instead, an expected error) or
  `failed` (root acted and could not finish, answered as a defect with an error report).
  The lifecycle manager writes the request under the same lock as the directory change,
  so there is one request slot, and accepts only an answer with its own `request_id`
  within two minutes: an answer from an earlier run, or one lost to a reboot (`/run` is
  a tmpfs), never matches. The change asks root first for every new directory, also one
  the service account could have created, so every moved directory gets its label rule;
  the CLI path (`onprem-ai-node cached-file-set-dir set`, run as root with the node
  stopped) calls the same package in process.
- Root never gives away another account's data. The container admission control lets a
  container mount any directory the service account owns, so a directory handed to the
  account is handed to every model container. The program therefore creates a new
  directory, or takes an existing one only when the account owns it already, or when it
  is empty, owned by root and the top of a mounted file system (an empty disk at `/data`
  or `/mnt/models`). Any other existing directory root owns is refused (a machine has
  empty directories root services read, such as `/var/spool/cron`), and so is a path
  through a directory another account owns (`/home/alice/x`). It refuses a relative
  path, a link anywhere on the path (walked one component at a time with `O_NOFOLLOW`
  on an open directory descriptor, so no link can be swapped in between check and
  change), the machine's system trees (one list in the container admission control's
  `systemtrees` package, shared by both programs) and the shared top directories
  `/home`, `/mnt`, `/opt`, `/srv` and `/var` themselves, though not a directory below
  them. It reads a request of at most 4 KiB, opened with `O_NOFOLLOW`, writes its answer
  staged with `O_EXCL | O_NOFOLLOW` in root's own `/run/onprem-ai`, never deletes a
  directory, and never changes a file inside one.
- Docker installed as a snap is not supported: its sandbox lets containers mount only
  directories under the user's home, so the model weights cannot be mounted. The
  installer recognises it before it changes anything (the docker command resolving
  under `/snap` (its symlink chain followed), or snap's own list holding a docker snap,
  read row by row because the list answers as a pattern) and refuses with the supported
  installs named (the distribution's packages or docker.com). A machine with no `snap`
  command holds no snapd and so no snap Docker, and a snapd whose list holds no docker
  snap answers no in its own words ("no installed snaps matching"); either passes. A
  snap command that is present and does not answer (snapd installed and not running) is
  not read as a no: the install stops there with snap's own words and the next step.

## L7. Writability is checked, and every failure says why

- At start the inference node writes and removes a probe file in each directory it
  writes. A failure is an expected error, reported to the control plane, with a next
  step for its cause:
  - wrong owner or mode: the owner and mode found, and the command that fixes them;
  - read-only filesystem: the mount, and that it must be writable;
  - no space left: the path and the free space;
  - permission denied although owner and mode allow the write: a security policy
    (SELinux, AppArmor) is denying it, with the SELinux mode when the machine has
    SELinux.
- The software update panel shows the failure as the reason Update cannot run, and a
  write failure during an update fails the update with the same detail. A fixed
  directory clears the reason at the node's next start.

## L8. Image-based systems are not supported yet

On Fedora CoreOS, Silverblue and other ostree systems only `/etc` and `/var` are
writable, `/usr` is read-only, and `/opt` is a link to `/var/opt`. Files placed there get
the SELinux label `var_t`, which systemd may not execute, and these systems ship no
`semanage` to add a rule. Our services would not start. On RHEL image mode (bootc) `/opt`
is read-only at runtime. Supporting them needs a different delivery (the software in a
container image, or the system image itself), not different paths; the installer refuses
them with that reason until then. It learns the machine's kind before it changes
anything: `/run/ostree-booted`, which an ostree system leaves from its boot, and
`bootc status --json`, which reports a booted image through its non-null `status.booted`
(bootc's own documented detection). A machine with neither marker (and a `bootc`
command that is simply absent, or answers in its own words that it is not booted via
bootc) is a classic machine and passes. A bootc that is present and does not answer
(its broken-status failure is exactly what happens on some real image systems) is not
read as a no: the install stops there with bootc's own words.

## L9. The node reads the machine's logs without root

The cause of a restart of the machine or of a replica killed for lack of RAM is in
the kernel's log, which the service account cannot read by default. Three settings
let it, each the narrowest one that works:

- **The journal group.** The node's unit names `SupplementaryGroups=systemd-journal`,
  the group whose members read the system journal on every systemd distribution. systemd
  refuses to start a unit that names a group the machine lacks, so the install writes the
  line only when `getent group systemd-journal` finds it, and otherwise warns with what
  the node then cannot read and the fix (`groupadd --system systemd-journal`, then the
  install again). The unit is written by the install only, so a node installed before
  the line reads the journal from its next reinstall.
- **A journal that survives a restart.** Where journald keeps the journal in memory only
  (`Storage=auto` without `/var/log/journal`, the default of many distributions), the
  previous boot's lines are gone when the node starts again. The install writes its own
  drop-in with `Storage=persistent`, restarts journald, applies systemd's own rule for
  the journal directory (`systemd-tmpfiles --create --prefix /var/log/journal`, which
  gives it the `systemd-journal` group) and moves the journal to disk
  (`journalctl --flush`). An install over a machine that has the drop-in changes nothing.
  A `Storage=` the administrator set in `/etc/systemd/journald.conf` or a drop-in under
  `/etc/systemd/journald.conf.d` is kept, with a warning naming what it costs. A failed
  step is a warning with its reason, never a failed install: the node works without it.
  journald's own limits bound the disk it takes (10 % of the filesystem, at most 4 GiB,
  by default). The uninstall removes the drop-in and leaves `/var/log/journal`, which
  holds the whole machine's logs and is journald's.
- **The kdump file, copied by root.** kdump writes the kernel log of a boot that panicked
  to `/var/crash/<crash>/vmcore-dmesg.txt`, mode 0600, root's.
  `onprem-ai-crash-kernel-log.service` runs `/bin/sh` with a script in the unit itself,
  before every start of the node: it copies the last 4 MiB of the newest such file to
  `/run/onprem-ai/crash-kernel-log.txt` with the kdump file's modification time, for the
  service group (0640), and writes its answer last (`copied <path>`, or `none`). It
  reads only root's crash directory and writes only root's runtime directory (L1), and
  decides nothing: the node, which knows when its previous process started, judges
  whether the copy is its restart's, and a missing answer is a unit that did not
  complete, said with its own log's command. The script lives in the unit, not in
  `/opt/onprem-ai/libexec`, so every software update writes it with the other root
  units and no new program needs its label restored (L4).

## Verification

- Rocky Linux 10.2 with SELinux enforcing, systemd 257 and Docker CE (host-a), a
  fresh install of 4.3.0-rc.2: every path owned as the layout table says, nothing in a
  service-owned tree owned by another account, no root-run program in one, nothing
  under `/usr`; the policy resolves `/opt/onprem-ai/libexec` to `bin_t`,
  `/opt/onprem-ai/inference-node` to `usr_t`, `/var/lib/onprem-ai` to `var_lib_t`; our
  services run as `unconfined_service_t`; Docker CE runs without SELinux enforcement on
  containers, so the model weights need no label there. The install showed the written
  root programs labelled `usr_t` (the writing process's label), which the `restorecon`
  step in L4 corrects.
- Ubuntu: the classic layout, AppArmor.
- Not yet run: a machine whose container runtime enforces SELinux on containers (Fedora
  with `moby-engine`, or Podman), which verifies the weights label in L6.
- Sources: systemd.exec (`ProtectSystem=`, the `*Directory=` ownership repair), the
  ostree and bootc filesystem documentation, Red Hat's guidance on container volume
  labels, and the snapd confinement documentation.
