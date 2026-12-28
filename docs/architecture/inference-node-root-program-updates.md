# Updating an inference node's root-run programs

Status: implemented; decided by the human (2026-10-07).

An inference node runs two services as root: `container-admission-control` (the service account's
only access to Docker) and `collect-machine-identity` (the machine identity facts only
root can read). It keeps two more root programs that run only while they answer one
request: `directory-preparation`, which prepares a model weights directory the
operator moves from the control plane
([inference-node-file-layout.md](inference-node-file-layout.md), L6) and, before every start of
the inference node, the directories the node's containers read and the group they
read them with (`onprem-ai-container-directories.service`), and `update-root-programs`,
the root updater. They live in the root-owned
`/opt/onprem-ai/libexec` ([inference-node-file-layout.md](inference-node-file-layout.md),
L1). A software update requested from the control plane runs as the unprivileged service
account `onprem-ai` and writes nothing there: the root updater is what brings the
programs that run as root to a new release, so an update from the control plane reaches
them with nobody on the machine. What stays a command on the machine: the first install,
the uninstall, a node that cannot reach the control plane at all, and one command run
once on a node installed before the root updater existed ("Elsewhere in the system").

The mechanism does one thing beyond its work: it gives the update from the control
plane a way to replace them without giving the service account a way to make root run
anything else.

## The threat it must hold against

The service account is the boundary. Assume it is fully compromised: it can write
anything in the trees it owns, and send any request it can send. It must still not be
able to make root run, install or restart anything except a program from a release
that was genuinely published on the distribution service this machine's root
configured.

Two consequences:

- **Root trusts nothing the service supplies except as a request.** Not the manifest's
  digest (the service could write its own manifest and hash it), not a cached file
  without verifying it against a manifest root fetched itself, not a path.
- **Root fetches the manifest itself**, from `SOFTWARE_RELEASE_URL` in
  `/etc/onprem-ai/inference-node/config.env`, a file only root writes. A manifest root
  fetched from there is a published release; every file it names is verified by its
  digest before root uses it.

## The pieces

### 1. The root updater: a program root runs, in `libexec`

`/opt/onprem-ai/libexec/update-root-programs`, built from the lifecycle manager's
module as its own small binary and shipped in the inference node build beside
`container-admission-control`. It is a root program like the others: installed by
`onprem-ai-node install` and by itself on every update from the control plane, never
stored where the service writes (L1).

It does exactly one thing, with no options that change what it may do:

1. Read the request (below) and validate it strictly: a release version, nothing else.
2. Refuse a release older than the one the root programs were last installed from
   (recorded in a root-owned file, `/var/lib/onprem-ai/root-programs.json`): the
   service cannot make root downgrade to an older published release with a known
   defect. No record is a machine whose root programs were never installed this way
   (the install command put them there and writes no record), and any release then
   suits.
3. Fetch that release's manifest from the root-configured distribution service, and
   the inference node build it names for this machine's build target, verifying each
   by its digest (the manifest's own digest is published beside it as
   `manifest.json.sha256`, as the first install already verifies it). What is
   downloaded lands in the cache root owns, `/var/cache/onprem-ai/root-programs`,
   and never in the inference node's (L1).
4. Install every root program the release names: its build carries `root-programs.json`
   (`installer.RootSet`: the programs and the units of the services that run as root),
   read from the verified build and checked (plain program names, units named
   `onprem-ai-<name>.service` or `.path`; anything else refuses the release). The
   reader ignores a field it does not know ("How `root-programs.json` grows", below). A
   release without the file is read as the set this version renders. Each program is installed
   into `libexec` by staging and renaming (L5),
   the new root updater started once to check itself before it replaces the old one
   (below), then restore their SELinux labels (L4). What also runs as root without
   being a build file, the `collect-machine-identity` helper the installer renders,
   is no update's to install from an archive.
5. Record the installed release in the root-owned file, with the set it installed
   beside it; until the end of step 6 the record names the union of the earlier set
   and the release's, so a run interrupted in between still knows what to remove. The record goes down before
   anything restarts and before the answer can say installed, so no service is
   restarted onto bytes no record on the machine names the origin of, and no answer
   exists without the fact that makes the next downgrade refuseable.
6. Write the systemd units of the root-run services and of the root updater itself
   (`onprem-ai-container-admission-control`, `onprem-ai-machine-identity`,
   `onprem-ai-root-programs.path`, `onprem-ai-root-programs.service` and
   `onprem-ai-root-programs-previous.service`), run `systemctl daemon-reload`, and
   restart the services those programs run as (`onprem-ai-container-admission-control`,
   `onprem-ai-machine-identity`); not the inference node's own service. The units
   are the release's: the root updater that runs the update is the version installed
   before it, so it starts the release's version, now in place, with
   `--write-units`, which writes them from the installer code that version was built
   with and does nothing else. A release that changes a unit (a new hardening
   option, a new argument) reaches the node in the update that carries it, with no
   one on the machine. A version that cannot write them (one from before the flag
   existed) leaves the writing to the running version, which logs that the units
   are the release's at the next update.

   Then what the record names and the release no longer does is removed: each such
   unit is disabled and stopped and its file removed, and each such program (and its
   kept previous version) is removed from `libexec`. Only names in root's own record
   are removed, only from the unit directory and `libexec`, and never the root updater
   itself or the inference node's own unit. The removal comes after the restart, so a
   renamed service runs under its new name before the earlier one stops, and every
   removal is skipped when its file is already gone, so an interrupted run converges
   when it runs again. The record is then written with the release's set alone.
7. Write the result (below): which request it answers and how it ended, in operator
   words.

### Updating the root updater itself

The root updater is a root program like the others, so a release that changes it is
installed by the root updater already on the machine: the old, trusted version fetches
and verifies the release and decides whether the new one is installed. The trust
anchors never move: the manifest's digest and the distribution address in `/etc`.

The one risk is a new root updater that cannot run, which could then install no fix.
Two safeguards:

- **Self-check before switching.** Before replacing itself, the root updater starts the
  staged new binary once with `--self-check` (it parses its configuration, reaches
  nothing on the network, and exits 0). Only on success is it renamed into place;
  otherwise the run fails with the reason and the old root updater stays.
- **The previous version is kept.** The replaced binary stays as
  `update-root-programs.previous`. If the current binary fails to start or crashes
  (an exit code other than its answers: a refusal and an install failure are answers,
  written to the result file), systemd starts `onprem-ai-root-programs-previous.service`
  through `OnFailure=`, which runs the kept version on the same request. The kept
  version is replaced only by the next successful self-update.

Replacing a running binary is safe: the rename is atomic, and the running process keeps
its open file.

### 2. The trigger: a path unit

The service asks by writing a request file in a directory it owns:
`/var/lib/onprem-ai/inference-node/root-programs/request.json` (the release version and
a request id). The node creates that directory itself before writing a request: it sits
inside the data directory, which `onprem-ai-node remove-data` also removes, and an account creates
the directories it writes inside its own tree (L2). The request is data root reads,
never something root executes, so L1 holds.

`onprem-ai-root-programs.path` (root, `PathChanged=` on that file) starts
`onprem-ai-root-programs.service` (root, `Type=oneshot`), which runs the root updater.
systemd serializes the runs: one at a time.

systemd does not see every write. While it reloads its units (each `systemctl
daemon-reload` on the machine, about 0.1 s and more) and while a run goes on, a changed
file starts nothing (measured with systemd 255). So the node writes a request that has no
answer after 10 seconds a second time (`rootProgramsRequestRepeatAfter`). A run whose
request has its answer already installs nothing, so the kept previous version stays the
previous one. The request to `directory-preparation` is written a second time too;
preparing a directory twice changes nothing.

An inference node up to 5.10.8 writes its request only once. The control plane reloads
systemd when it writes its own units, often seconds before the update of an inference node
on the same machine, so it starts the root updater for a request that came during its
reload (`planes/control/ctl/internal/controlplane/unit.go` `Install`).

Considered and not chosen: a socket unit (a request/answer channel the service could
hold open; more moving parts for one request per update), and a timer polling the
request (latency, and a run with nothing to do).

### 3. The result

The root updater writes `/run/onprem-ai/root-programs-result.json` (root-owned,
group-readable by `onprem-ai`, the existing runtime directory): the request id, the
release, `installed` or `refused` or `failed`, and the complete reason in operator
words. The service reads it and reports it as a phase of the software update, like the
others (a software update notice), and an error report for `failed`.

### 4. Where it sits in an update

The node's updater, after the release is installed beside the running one and before
switching `current`:

1. if a program the release's build carries differs from the one installed in `libexec`
   (it hashes each and compares; a program missing from the machine differs), write the
   request and wait for the result, bounded (2 minutes, reason written in
   [timeouts-and-liveness.md](timeouts-and-liveness.md));
2. on `installed`, switch as today; on `refused` or `failed`, stop the update with the
   reason, nothing switched.

A machine missing the root updater's watcher or the program it starts is stopped before
a request is written, with the reason naming the missing path and the one-time machine
step for an older node (below).

The root programs are therefore updated before the node's own software, so a new node
never runs against an old proxy. A rollback of the node's software does not roll the
root programs back: each root program must stay compatible with the previous release
(the container-admission-control's allowlist only grows within a major), and the release check
says so.

## Elsewhere in the system

- The installer installs the root updater's binary, its three units (`onprem-ai-
  root-programs.path`, `.service` and `-previous.service`) and root's cache and record
  directories; it gives the request directory to the service account while it is still
  empty and enables the watcher before the node's own service. `onprem-ai-node uninstall` removes
  them. The ownership invariant test covers the request directory (service-owned) and
  the record (root-owned).
- `RootPrograms` names the three build-carried root programs, `container-admission-control`,
  `directory-preparation` and `update-root-programs`, and the build ships all three; a
  release that adds one is installed by the root updater of the release before it. That
  updater restarts only the root services it knows, so the new release's own
  `--write-units` step starts the watchers the release brings
  (`onprem-ai-directory-preparation.path`) and enables
  `onprem-ai-container-directories.service` and `onprem-ai-crash-kernel-log.service`,
  each only when it is not enabled yet. Those two units are wanted by the inference
  node's own unit and ordered before it, because no update writes the node's unit: from
  the update on, every start of the node runs them first. The crash kernel log unit runs
  `/bin/sh` with its script in the unit, so it needs no program of the release and is
  enabled on every machine. `collect-machine-identity` also
  runs as root but is the installer's own rendered script, not a build file, so it is
  not in `RootPrograms`. The build writes the release's set, `root-programs.json`, with
  `update-root-programs -print-root-set <os>`, from the same list and the installer's
  own units, so the set has one definition.

### Renaming, adding or dropping a root program

Because the release names its set and root records what it installed, a release can
rename, add or drop a program that runs as root with nobody on the machine: the root
updater installs the release's programs, writes its units, starts its services, and
removes what the earlier set had and this one does not.

- An update from the control plane updates the programs that run as root too: when a
  release changes one, the node's request starts the machine's root updater and the
  update proceeds only on its answer. An operator never runs a command for it. The
  operator guide says this and names where to read the root updater's own log
  (`sudo journalctl -u onprem-ai-root-programs`).
- Nodes installed before the release that brought this have no root updater. The
  release server answers `reinstall` for them (`updates.md`): they get it by an
  uninstall and the install command from Servers, Add Inference Node; from then on
  every update, the root programs, their units and the root updater included, comes
  from the control plane. What stays local by design: the first install, the uninstall,
  and a node that cannot reach the control plane at all.

### How `root-programs.json` grows

A newer release writes `root-programs.json`, and the root updater already installed on
the machine reads it. Installed code cannot change, so the file follows the rule in
[updates.md](updates.md) ("What more than one release reads is read tolerantly"):

- **The reader ignores a field it does not know.** It takes `programs` and `units` and
  leaves the rest. An unknown field adds nothing the root updater acts on: every
  program name and unit name it reads is checked against its pattern
  (`installer.ValidateRootSet`), and the file comes from the build root verified itself.
  A bad name refuses the release, with or without an unknown field beside it.
- **The writer only adds.** `programs` and `units` keep their names, types and meanings.
- **A new fact for the root set gets a new file name beside `root-programs.json`,** not a
  new field in it. The inference nodes of the releases up to 5.8.1 have a reader that
  refuses the whole file for one unknown field, and then the update stops with
  "nothing was installed". While one of those releases is in support, a release keeps
  `root-programs.json` at its two fields, and puts a new fact in a file of its own that
  older nodes do not read.

We do not use a strict reader here, also not "to catch a broken release early": the release
that adds a field cannot repair the reader that refuses it, because that reader is on
the machine.

## Decided (2026-10-07)

1. The trigger is a path unit.
2. Downgrades are refused, by the root-owned record of the last installed release.
3. The root updater is its own small binary in `libexec`, never a mode of the
   `onprem-ai-node` binary, which lives in the service-owned tree.
4. The root updater updates itself from the control plane, with the self-check and the
   kept previous version; it also writes the root-run services' units.
5. Nodes installed before it get it by a reinstall, as the release server's update API
   answers for them.
