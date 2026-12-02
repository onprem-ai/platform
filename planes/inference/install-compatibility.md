# Installer command compatibility

This document catalogs every external command the inference node's first
install relies on, how each behaves across the operating systems the node
installs on, the known failure modes, and the verification pattern each use
requires. It is the reference for anyone changing the installer or adding a
platform; the entry template at the end keeps it extendible.

The first install has two parts, and this catalog covers both:

- **The bootstrap** (`release/install.sh`, published
  as `platform/install.sh`):
  POSIX sh, under 200 lines by a gate. It detects the operating system and
  architecture, resolves the release, fetches the inference-node build,
  verifies its digest against the release manifest, and hands the operator's
  flags to the verified binary. It runs `curl`, `tar`, `shasum`/`sha256sum`,
  `awk`, `mktemp`, `uname`, and `id`; nothing else.
- **The installer** (`onprem-ai-node install`, `internal/installer` and
  `cmd/onprem-ai-node/cli_install.go` in the lifecycle manager): Go, the same
  binary the node runs as. It owns the service account, the empty top
  directories the account owns, the programs that run as root, the
  configuration file, the service definitions, the service control, and the
  health gate. Every write into a directory the service account owns runs
  as the service account: the root command re-executes the same binary as
  `onprem-ai-node internal-step <step>` under the account's uid and gid
  (`installer.(*Installer).AsServiceAccount`,
  `cmd/onprem-ai-node/service_account_steps.go`), so nothing is ever handed over
  afterwards (`docs/architecture/inference-node-file-layout.md`). It drives
  the same `updater.Executor` that
  an update from the control plane drives for the
  release mechanics (download by digest, side-by-side install, the current
  symlink, rollback). Every external command it runs goes through one
  `installer.Runner`, so the tests replay each failure mode below against a
  fake without a privileged machine.

The verification patterns are executable. The Go tests
(`internal/installer/installer_test.go`, `cmd/onprem-ai-node/cli_install_test.go`)
replay the failure modes against the fake runner: the silent dscl attribute
loss observed on macOS 26.4.1, the launchd teardown that outlives bootout,
the systemctl and launchctl refusals with their own words, the uid range,
the already-running short-circuit, the health gate's rollback. The bootstrap
gate (`release/test-install.sh`) covers the sh half: syntax across
dialects, shellcheck, the size ceiling, its helpers extracted verbatim, and
the em dash rule over the release tooling and the deploy folders. A change to any pattern this
document describes updates the matching test in the same change.

Two copies of the bootstrap exist at any moment, and one binary:

- the working tree's `install.sh`, and the served `platform/install.sh`,
  which is the copy from the latest stable release's tree (git history names
  the copy that ran: its digest against `release/install.sh` at the stable
  tag);
- the installer binary is the release's own inference-node build,
  digest-verified by the bootstrap before it runs, so "which installer ran"
  is answered by the release version the run header prints.

## Supported platforms

| Platform | State | Deciding factors |
| --- | --- | --- |
| macOS 12+, darwin-arm64 | Supported | launchctl 2 subcommands (bootstrap 10.10+, bootout 10.11+); `dscl` account creation converges with verify-after-write (entries 1–4) |
| Debian 11+, Ubuntu 20.04+ | Supported | shadow-utils `useradd`, systemd ≥ 235 in practice |
| RHEL 8+ / Rocky / Alma, Amazon Linux 2023, SLES 15+ | Supported | same |
| Arch | Expected to work, not exercised | shadow + current systemd; `/usr/sbin` is a symlink to `/usr/bin`, so `/usr/sbin/nologin` resolves |
| Alpine / busybox-only Linux | Not supported (named gap) | no `useradd` without the `shadow` package; busybox `adduser` flags differ entirely (entry 7); the Linux preflight refuses the install naming this gap |
| RHEL 7 / systemd 219 | Not supported | below the systemd 235 floor (entry 9); the Linux preflight refuses the install naming the floor |

## Cross-cutting rules

These rules come out of the failure modes below and apply to every entry.

1. **Verify identity writes by reading back, never by exit code.** `dscl`
   prints `No such key: <attr>` and exits 0 when an attribute is missing; a
   `dscl . -create` on macOS 26.4.1 exited 0 while the attribute write never
   persisted. Parse command output; require a positive answer (`id -u`
   answers, the read prints a value) before proceeding.
2. **Resolvability, not record existence, is the contract.** A user record
   that exists but cannot resolve to a uid/gid behaves like a missing user
   for `chown`, `launchd`, and `id`, while every existence guard passes.
   Guards and verification must test resolution.
3. **Create the record first, then set attributes — never both in one
   `dscl` call.** The canonical macOS recipe (every reference since 10.5)
   runs `dscl . -create /Users/name` bare, then one attribute per call. The
   combined form is exactly the invocation that lost the attribute on
   macOS 26.4.1 (entry 1).
4. **`set -eu` does not guard command substitutions inside arguments.**
   This bit the sh installer once (a uid picked by a failing substitution
   became an empty attribute value). The bootstrap validates every derived
   value explicitly before use; the Go installer has no such hazard, and
   every derived value is a typed return checked at the call.
5. **Feature-detect at install time; never version-sniff.** Behavior drifts
   across and within OS versions. The robust pattern is verify-after-write:
   a write whose read-back fails is a defect (the evidence in entry 1 is a
   silently dropped write, not a slow one), while DirectoryService
   resolution lag is a wait — covered by polling `id -u` (up to 10 s;
   observed ~2 s between record creation and name resolution), never by
   re-running the write.
6. **Operator-visible failures name the next step.** Raw `chown` stderr is
   not an operator message; classify per the repo error rules and translate
   (see entry 4).

## Command entries

### 1. `dscl . -create` — creating the macOS service account

Where: `internal/installer/account.go`, `ensureMacOSAccount`, built from
`dsclWrite` and `ensureMacOSAttribute`; verified by
`TestMacOSAccountIsCreatedBareThenOneAttributePerCall`,
`TestMacOSAccountSilentAttributeLossIsADefectNamingTheRecovery`,
`TestMacOSIncompleteRecordIsCompletedNeverRecreated`, and
`TestMacOSUnresolvableAccountIsADefectCarryingTheRecordState`.

Behavior and requirements:

- The canonical recipe creates the record bare, then sets `UserShell`,
  `RealName`, `UniqueID`, `PrimaryGroupID`, `NFSHomeDirectory`, `Password`
  one call each. `PrimaryGroupID` is part of every canonical recipe — a
  service account uses `20` (staff).
- The installer follows exactly that recipe and converges on every run:
  an existing but incomplete record is completed instead of refusing, an
  already-set attribute is never rewritten, and every write is verified by
  reading the attribute back through `dsclAttributePresent` (entry 2's
  output parsing) — exit codes are never the evidence.
- Observed failure mode (macOS 26.4.1, build 25E253; unified-log evidence
  on the affected machine): a combined create-with-attribute
  (`dscl . -create /Users/name UniqueID N`) exited 0, created the record,
  issued the attribute write — and the attribute never persisted. The
  four subsequent attribute creates, running against the now-existing
  record, all persisted. opendirectoryd logged the record as `missing
  critical identifier dsAttrTypeStandard:UniqueID` two seconds later;
  loginwindow logged `Unable to get a valid uid for _onprem-ai`. The
  resulting uid-less record is unresolvable by `chown`, `id`, and
  `launchd`. Not reproduced on any other version; per rule 1, treat
  `dscl` exit codes as untrustworthy regardless — which is why the
  combined form stays forbidden here.
- `PrimaryGroupID` is load-bearing beyond canonical practice: `launchd`
  derives `GroupName` from the user's primary group when the plist omits
  `GroupName` (launchd.plist(5)).
- The underscore prefix is the Apple convention for service accounts
  (sysusers.d(5) recommends underscore-prefixing system names;
  `sysadminctl -roleAccount` enforces it), and combined with uid < 500
  keeps the account out of the login window. The collision risk lives in
  the uid range, not the name — entry 3.
- Writes require root; unprivileged calls fail with `eDSPermissionError`
  (-14120).

Verification pattern: after the attributes are set, require
`id -u _onprem-ai` to answer, polling briefly (DirectoryService resolves
new records asynchronously; observed ~2 s). A write whose read-back fails
stops the install as a defect with the attribute named and the manual
recovery (`sudo dscl . -delete /Users/_onprem-ai`) in the message; a
record that is written but never resolves stops it with the record's full
state in the message. The Go tests replay the silent-loss behavior
against the fake runner (`loseWrites`), so the read-back verification
itself is regression-tested.

### 2. `dscl . -read` / `-search` / `-list`

- `-read` of a missing record prints a DS error
  (`eDSRecordNotFound`, -1413) and exits nonzero (observed 56) — a valid
  existence guard.
- `-read` of an existing record with a missing attribute prints
  `No such key: <attr>` and exits **0** — attribute checks must parse
  output (rule 1).
- `-search /Users UniqueID N` is exact-value matching (verified: 501 hits,
  50 misses while a uid-501 user exists) — the uid-picking loop in entry 3
  is semantically correct.
- `-list /Users UniqueID` prints every user and uid; it is the basis of the
  alternative max-plus-one uid discovery used by community recipes.

### 3. The macOS uid range (`nextMacOSSystemUID`, `internal/installer/account.go`)

- macOS uid conventions: 0-99 reserved (Apple documentation); 100-199 an
  unused gap; **200-400 the "role account" range** — Apple's
  dynamically-allocated service-account range (`sysadminctl -roleAccount`
  refuses uids outside it); 401-499 historically used by Sharing-pane
  groups; 500+ login users; scattered Apple singles above (for example
  `_oahd` at 441).
- The installer picks the first free uid ≥ 200 — inside Apple's dynamic
  range — and the search stops at 499: an exhausted range fails the
  install instead of stepping outside it. macOS updates claim new uids
  there (the Sequoia releases claimed 301+, forcing Nix to move its build
  users to 351+), so an OS update can collide with a uid chosen at
  install time. There is no reserved range for third-party service
  accounts; moving out of 200-400 trades collision with Apple for
  collision with other vendors.
- The robust pattern either way: record the chosen uid in the install and
  re-verify uniqueness and resolution at every boot (a node-doctor check);
  treat a collision as a reportable defect with the recovery procedure in
  its message.

### 4. `chown`

Where: `Installer.ensureOwnedDirectory` (`internal/installer/service_account.go`),
the one ownership change the installer makes: `chown -h` on each empty top
directory the service account owns (the install root, the data directory,
the cache directory, the macOS log directory), never recursive, never on a
path inside them. Everything inside is written as the service account.
Verified by `TestServiceDirectoriesGiveOnlyTheEmptyTopDirectoryToTheAccount`,
`TestServiceDirectoriesRefuseALinkInTheirPlace` and
`TestOwnershipChangeCarriesChownsOwnReason`.

- Unresolvable user: BSD/macOS prints `chown: NAME: illegal user name`,
  exit 1 (reproduced); GNU prints `invalid user: 'NAME'`; busybox prints
  `unknown user/group`. The refusal is classified as a defect and carries
  chown's own reason in the message (rule 6); the test asserts the reason
  survives that boundary.
- `user:group` colon syntax is supported on BSD, GNU, and busybox.
- macOS: `staff` (gid 20) always exists, so the `:staff` group operand is
  safe. Linux: the named group must exist — see entry 6.
- `-h` changes a link itself, never its target; a link in the place of a
  top directory is refused before any chown, so the service never writes
  where a link points.

### 5. `useradd` (shadow-utils)

Where: `ensureLinuxAccount` (`internal/installer/account.go`); verified by
`TestLinuxAccountCreatesTheGroupExplicitlyAndVerifiesBoth`.

- The same upstream binary ships everywhere shadow-utils does
  (Debian/Ubuntu, RHEL family, SLES, Arch). Debian's `adduser` is a
  different, interactive Perl wrapper with incompatible flags — the
  installer must never call `adduser` on a Debian-family system.
- `--system`/`-r`: allocates from `SYS_UID_MIN..SYS_UID_MAX` (100-999 per
  login.defs defaults; distro-overridable) and creates no home directory
  without `-m`. Home-creation variance across distros is harmless here:
  the installer creates the data directory itself and the account never
  logs in.
- `--shell /usr/sbin/nologin`: resolves on Debian/Ubuntu (real path),
  RHEL/AL/SLES 15 (usrmerge symlinks), and Arch (`/usr/sbin` → `/usr/bin`);
  it does not exist on pre-usrmerge systems (SLES 12 and older). A wrong
  shell path is cosmetic for a service account (no PAM login ever), and
  `useradd` does not validate it.
- Exit codes are specific (9 name-exists, 4 uid-in-use); the `id -u
  onprem-ai` guard makes creation idempotent.
- Verification pattern: after creation, require `id -u onprem-ai` to
  answer (rules 1-2) — one check catches both creation and NSS-odd
  environments; the installer verifies the group the same way (entry 6).

### 6. The `onprem-ai` group (Linux)

Where: `ensureLinuxAccount` (creation), `ensureOwnedDirectory` (the top
directories), the steps run as the service account (its gid), the
tmpfiles.d rule, the proxy unit's `-socket-group` and the machine-identity
helper's `chown root:<group>` (all rendered in `internal/installer`).

- Every group-dependent step names the service group: the top directories
  are chowned `<account>:<group>`, a step runs with the group as its gid
  and only supplementary group, the tmpfiles.d rule makes the runtime
  directory `root:<group>`, the container admission control hands its socket to the
  group, and the machine-identity helper chowns its output `root:<group>`.
- With shadow-utils `USERGROUPS_ENAB yes` (the Debian and RHEL default
  login.defs), `useradd -r onprem-ai` creates the matching group; with
  `USERGROUPS_ENAB no` (hardened baselines) or `useradd -N`, it does not —
  which is why the group is never left to that default.
- The installer creates the group explicitly before the account
  (`getent group onprem-ai` or `groupadd --system onprem-ai`), names it in
  `useradd --gid onprem-ai`, and verifies both resolve after creation
  (`id -u`, `getent group`) — rules 1-2 applied to the group as well as
  the user.

### 7. busybox `adduser` / `addgroup` — Alpine (not supported today)

Where: `Installer.LinuxPreflight` (`internal/installer/report.go`) refuses
the install with a message naming this gap on any machine without
`useradd`/`groupadd`; verified by
`TestLinuxPreflightNamesTheFloorAndTheBusyboxGap`.

- Alpine ships busybox applets rather than shadow-utils; `useradd` is
  absent unless the `shadow` package is installed.
- The equivalent creation is
  `addgroup -S onprem-ai` then
  `adduser -S -D -H -h "$STATE_ROOT" -s /sbin/nologin -G onprem-ai onprem-ai`
  (`-S` system user, `-D` no password, `-H` no home). The flag vocabulary
  is entirely different from `useradd` — `-D` means "print defaults" in
  shadow-utils and "no password" in busybox.
- The Go installer places files and swaps the symlink itself, so the
  busybox questions left are the bootstrap's (`mktemp -d`, tar member
  extraction, `awk`) and the account commands above; verify each with the
  entry template before declaring Alpine supported.

### 8. `systemd-sysusers` (the declarative alternative, not used)

- A `sysusers.d` line (`u onprem-ai - "onprem.ai inference node"`) creates
  the user and matching group, disabled, with an auto-allocated uid; the
  tool ships on every systemd distribution in the supported set (Debian
  10+, Ubuntu 18.04+, RHEL 8+; RPM ≥ 4.19 integrates it natively).
- The installer does not use it because it is a script, not a package;
  the native `.pkg`/`.deb`/`.rpm` packaging track (native-packaging.md) is
  where sysusers.d belongs, and it remains the right target there.

### 9. `systemctl` and the systemd unit directives

Where: `LinuxPreflight` (the 235 floor), the units rendered by
`linuxUnits`, `systemctlChange`, `StartService`/`RestartService`, and
`ServiceLogExcerpt`, all in `internal/installer` (`report.go`,
`service.go`); verified by `TestSystemctlRefusalNamesTheStepAndCarriesTheReason`
and `TestSystemdRestartsAnAlreadyActiveServiceInsteadOfEnabling`.

- The preflight checks `systemctl` presence and the systemd 235 floor
  before any byte is downloaded, so a below-floor machine (RHEL 7's 219)
  is refused with an expected message naming the supported distributions.
- Every systemctl mutation runs through `systemctlChange`, which keeps
  the complete reason on refusal — a
  failing mutation is a defect, since the unit files are the installer's
  own and the account was verified just before. Predicates
  (`is-active --quiet`) stay bare: their nonzero status is an answer,
  not a failure.
- `daemon-reload`, `restart`, `is-active --quiet` — long-standing, safe.
- `enable --now` — added in systemd 220 (2015); RHEL 7's 219 lacks it.
- `StateDirectory=` and `CacheDirectory=` (the node unit) — added in
  systemd 235; with `User=` they create the directories for the service
  account at every start. From systemd 242 they also give back a wrong
  owner recursively; the RHEL 8 family runs 239 and is supported without
  that repair, which the start-up writability check covers by naming the
  fix. The floor is 235, what the units need to work at all.
- `/run/onprem-ai` is not a `RuntimeDirectory=` of either root unit: two
  units owning one runtime directory compete over it, and stopping one
  removes it under the other. One `/etc/tmpfiles.d/onprem-ai.conf` rule
  creates it at boot, and the installer applies it once with
  `systemd-tmpfiles --create <rule file>` (tmpfiles.d: systemd 209+).
- `SupplementaryGroups=systemd-journal` (the node unit) — every systemd
  release in the set; a group the machine lacks fails the unit's start
  (status 216/GROUP), so the line is written only when `getent group
  systemd-journal` finds it (`journal.go`; verified by
  `TestTheNodeUnitNamesNoMissingGroupAndTheRunSaysWhatItCosts`).
- The journald drop-in `/etc/systemd/journald.conf.d/60-onprem-ai-inference-node.conf`
  (`Storage=persistent`): drop-in directories exist since systemd 219; the
  install restarts `systemd-journald.service`, runs `systemd-tmpfiles --create
  --prefix /var/log/journal` and `journalctl --flush` (all in the set).
- `onprem-ai-crash-kernel-log.service` runs `/bin/sh -c` with a POSIX script
  (`-nt`, `tail -c`, `touch -r`, `chgrp`: dash, bash and busybox all have
  them); `$` and `%` are doubled for systemd, which expands both
  (`TestTheUnitsScriptIsTheScriptEscapedForSystemd`).
- `ProtectSystem=full` (the node unit): read-only `/usr`, `/boot`, `/etc`
  for the service; never `strict`, which would make a model weights
  directory moved from the control plane read-only.
- `EnvironmentFile=` without a leading `-` makes a missing file a start
  failure — `WriteConfiguration` always writes the file before the unit is
  loaded; keep that invariant when touching the env-file logic.
- `User=`/`Group=` naming a nonexistent or unresolvable user fails at
  start with a clear journal message — the account verification in entries
  1 and 5 is what prevents reaching that state.
- `network-online.target` is advisory: it delays nothing unless the distro
  enables a wait-online provider; never treat it as a guarantee that the
  network is up.
- `journalctl -u … -n 30 --no-pager` (`ServiceLogExcerpt`) — fine on every
  systemd in the supported set.

### 10. `launchctl`

Where: `StartService` (bootout, the teardown poll, bootstrap wrapped) and
`RestartService` (kickstart wrapped) in `internal/installer/service.go`;
verified by `TestLaunchdTeardownPollWaitsBeforeBootstrap` and
`TestLaunchdRefusalsCarryLaunchdsOwnReason`.

- `bootstrap`, `kickstart`, and `print` exist since macOS 10.10; `bootout`
  works from 10.11 (10.10's `unbootstrap` was broken). The macOS 12+ floor
  is safe.
- `bootstrap` and `kickstart` refusals are wrapped: launchd's own reason
  travels in a defect-class message. A raw
  `Bootstrap failed: 5` line alone is exactly the opaque refusal entry
  11's escaping prevents; the wrap keeps the paste readable when another
  cause slips through.
- The bootout-then-bootstrap sequence is the correct idempotent reload;
  the legacy `load`/`unload` subcommands are deprecated and unreliable
  since 10.14 — do not switch back to them.
- `bootout` is asynchronous: launchd tears the running job down while the
  script moves on, and a bootstrap of the same label issued before the
  teardown completes fails with `Bootstrap failed: 5: Input/output error`
  (observed re-running the installer over a live node on macOS 26.4.1).
  The teardown poll waits, up to 10 s, for
  `launchctl print system/<label>` to stop answering before the
  bootstrap; a first install never waits, because the label was never
  loaded. `print`'s nonzero exit when the label is absent is an answer,
  not a failure — the predicate stays bare, the same rule entry 9 states
  for `is-active`.
- `kickstart -k system/ai.onprem.inference-node` is the restart-by-kill
  form the update mechanism depends on (a version switch is a clean exit;
  `KeepAlive` relaunches through the `current` symlink).

### 11. The launchd plist (`macOSServiceDefinition` and `xmlEscape`, `internal/installer/service.go`)

- LaunchDaemons plists must be root-owned with no group or world write
  (launchctl enforces this). The installer writes the file as root with
  the default umask, which yields 644 root:wheel — keep that write path.
- `UserName` applies only in the privileged system domain (ours is) and
  requires the named user to resolve; with `GroupName` omitted, launchd
  uses the user's primary group — `PrimaryGroupID` is load-bearing
  (entry 1).
- Label/file-name convention matches launchd.plist(5):
  `ai.onprem.inference-node` in `ai.onprem.inference-node.plist`.
- Every value spliced into the plist passes through `xmlEscape`: a raw
  `&`, `<`, `>`, or `"` in a control-plane address would otherwise make
  `bootstrap` refuse the whole file with an opaque error.
  `TestPlistEscapesAHostileAddressAndCarriesTheOperatorsMirror` builds a plist
  from a hostile address and, on macOS, asserts the result passes
  `plutil -lint`.
- `EnvironmentVariables` carries the env file's variables, the data
  directory among them — the same file `ConfiguredHealthEndpoint` reads — so
  the already-running check and the post-install health gate probe the
  health and status socket (`diagnostics.sock` in that data directory) the
  service actually serves, and never roll back a healthy node whose data
  directory was moved. `CONTAINER_ADMISSION_CONTROL_SOCKET_PATH` is deliberately absent from
  the plist and from the macOS env file: the macOS package installs no
  proxy (native-packaging.md).
- `StandardOutPath`/`StandardErrorPath` name the daemon's logs under
  `/Library/Logs/onprem-ai` (created empty and given to the service account),
  so a failed start leaves a service log; `ServiceLogExcerpt` excerpts it
  and runs a bounded unified-log excerpt beside it (entry 20).

### 12. File placement (Go, `os.WriteFile` and a same-directory rename)

The sh installer used `install -m`; the Go installer writes files itself,
and every file is staged in the directory it ends up in and renamed there,
never moved from one tree to another (a rename across filesystems fails
with EXDEV, and under SELinux a moved file keeps the label of the tree it
came from). A release is unpacked by `updater.Install` into a staging
directory inside the install root and renamed into place as its version
directory; the vmagent is placed at the install root by `Switch` through
`atomicWrite` (a same-directory temporary file renamed into place); the
container-admission-control, the helper, the unit files, the tmpfiles.d rule, the
plist, and the configuration file are written by `writeFile` (the same
same-directory rename) with an explicit mode. No reader ever sees a
half-written file, and no external command is involved. busybox has
nothing to verify here.

### 13. `tar`

Where: the bootstrap only (`tar -xzf ... onprem-ai`, one member); the Go
installer unpacks through `archive/tar` and `compress/gzip`
(`updater.extractTarGz`, `updater.singleFileFromTarGz`).

- bsdtar (macOS), GNU tar, and busybox tar all support `-xzf`, `-C`, and
  member-name extraction, which is all the bootstrap uses.
- The build is digest-verified before either unpack, so a tarball that
  still will not unpack is a broken release on the server: the bootstrap
  fails naming the defect; the Go unpack wraps the archive error with the
  file and destination. The container-admission-control member is optional: its
  absence is a normal release shape (macOS), not a failure.
- Go applies the stored modes and defaults a zero mode to 0755; the
  bootstrap still `chmod 0755`s the binary it runs.

### 14. The current-pointer swap (`updater.flipSymlink`)

- The swap is a symlink created under a temporary name and renamed over
  `current`: atomic on the same filesystem, which the version root
  guarantees. It is the updater's one implementation, used by the first
  install (`Switch`), the manual update, the control-plane update, and
  every rollback (`Rollback`), so the sh `ln -sfn` no longer exists.
- This symlink swap plus restart-by-exit is the update mechanism on both
  operating systems; on macOS `KeepAlive` plays `Restart=always`'s role.
- The pending-switch marker `Switch` writes beside the link is the running
  node's to clear once it proves healthy (`updater.Consumer.WatchPendingSwitch`);
  the first install therefore leaves it for the node it just started, the
  same lifecycle an update's restart completes.

### 15. `mktemp -d` / `trap`

Where: the bootstrap's working directory. `mktemp -d` works on BSD, GNU,
and busybox; `trap ... EXIT HUP INT TERM` is portable across the sh
dialects in entry 16. The Go installer stages every file in the directory
it ends up in (`os.CreateTemp`/`os.MkdirTemp` there, then a rename) and
needs nothing here.

### 16. The shell and text-processing tier (the bootstrap)

- `/bin/sh` is bash 3.2 in POSIX mode on macOS, dash on Debian/Ubuntu,
  busybox ash on Alpine. The bootstrap stays inside POSIX sh (no `local`);
  the machine-identity helper the Go installer writes declares
  `#!/usr/bin/env bash` and may use bash features (it uses `local`).
- Rule 4: command substitutions inside arguments are invisible to `set -e`.
- The bootstrap's awk programs (`json_value`, the manifest entry selector)
  are POSIX-conformant (`-v`, `index()`, `substr()`, `length()`, `sub()`
  with BREs, `exit`) and run on gawk, mawk, and busybox awk; keep new awk
  code inside the same subset, and keep escape characters in string
  constants (`"\t"`, `"\342\200\224"`), never inside regex literals.
  The gate extracts both programs verbatim and runs them against fixtures.
- `printf '%s\n'`, `sed -n 1p`, `cut -d... -f...`: POSIX.

### 17. `curl`, `shasum`/`sha256sum`, and the universal tier

- `curl` is a prerequisite of the one-line form itself (`curl | sudo
  bash`); the bootstrap uses `--fail --location --silent --show-error`,
  all long-standing. A machine without curl must fetch `install.sh`
  another way; that is the documented workaround, not a script change.
  The Go installer's own downloads and endpoint probes use `net/http`
  (`updater.download` with its bounded retry; `installer.probeOK` and
  `readReadiness`), so curl's flags are the bootstrap's concern only.
- The readiness poll reads the body of a 503 on purpose (a not-ready node
  answers 503 and that body is what is polled for), so `readReadiness`
  applies no status filter; the health probe (`probeOK`) treats only a 2xx
  as up. The sh installer expressed the same two rules as curl with and
  without `--fail`.
- `shasum -a 256` ships with macOS's perl; coreutils `sha256sum` covers
  Linux; the bootstrap's `sha256_of` tries them in that order. The Go
  installer digests with `crypto/sha256`.
- `uname`, `id`, `chmod`, `mkdir`, `rm`: universal, no flags beyond POSIX.

### 18. The Linux machine-identity helper (`machineIdentityHelper`, `internal/installer/service.go`)

- Runs as root at boot, reads `/sys/class/dmi/id/*` (0400 root) and
  optionally `tpm2_readpublic`; every fact the machine does not answer
  stays an honest empty — the helper never invents values.
- Lives in `/opt/onprem-ai/libexec` (root's, labelled `bin_t` by the
  SELinux policy without a rule of ours) and writes
  `/run/onprem-ai/machine-identity.json`; `chown root:<group>` inside the
  helper is the same group dependency as entry 6.
- macOS deliberately installs no helper: Apple's serial and hardware UUID
  arrive unprivileged through `system_profiler`.

### 19. The run header (`sw_vers`, `/etc/os-release`, `uname -r`, `systemctl --version`)

Where: `Installer.RunHeader` (`internal/installer/report.go`), the first
thing `onprem-ai-node install` prints; the bootstrap prints one line of its
own before it (the target and the arguments). Verified by
`TestRunHeaderNeverFailsAndNamesTheSystem`.

- The header opens every install: the installer binary's release version,
  the download source, the arguments exactly as invoked, the system, and
  the build target. A pasted transcript of a failure identifies the machine
  and the code that ran on it; the binary's version is the copy, because
  the bootstrap verified those bytes against the release manifest before
  running them.
- macOS system line: product and build version from `sw_vers
  -productVersion`/`-buildVersion` — the build version is load-bearing
  evidence (the entry-1 failure was pinned to macOS 26.4.1 build
  25E253). Linux system line: the distribution's `PRETTY_NAME` from
  `/etc/os-release` (the freedesktop standard, present on every systemd
  distribution in the supported set), plus the `systemctl --version`
  first line. Kernel from `uname -r`, machine from `uname -m`.
- Deliberately excluded: host names, user names, serials, hardware
  identifiers — an operator can paste the header into an issue as-is.
- Every probe is best effort (a failing command's output is ignored; an
  empty answer degrades its line to "unknown"): the header must never fail
  an install, so a missing `sw_vers` or `/etc/os-release` is a degraded
  line, never an error.
- Verification pattern: the test runs the header with the probes answering
  and with them silent, and asserts the identifying lines and the degraded
  lines.

### 20. `log show` (the unified-log excerpt, macOS)

Where: `ServiceLogExcerpt` (`internal/installer/service.go`), on the
health gate's failure path in `cli_install.go`; verified by
`TestServiceLogExcerptIsBoundedAndBestEffort`.

- `log show --last 5m --predicate 'process == "onprem-ai"' --style
  compact`, bounded to the last 20 lines. It captures the launch story
  even when the daemon never wrote a line of its own — a refused
  bootstrap, an early crash — which the err-log tail cannot.
- `--style compact` needs macOS 11+; the supported floor is macOS 12.
- The excerpt is best effort (a failing `log show` contributes nothing) by
  design: it runs
  inside an already-failing path, where a refusing `log show` must never
  mask the failure being reported — the err-log tail above it and the
  printed follow-up command are the guarantees. `log show` can take
  seconds; the `--last 5m` window bounds it, and the printed follow-up
  widens it to 30 m.
- Verification pattern: the excerpt is diagnostics output, not a
  functional step, so there is nothing to verify at install time; the
  wraps around the service control that leads here are what the
  functional gate asserts.

## Known defects and gaps (current)

1. Alpine / busybox-only Linux: unsupported — `useradd` is absent without
   the `shadow` package and the busybox `adduser` flag vocabulary differs
   entirely (entry 7). `LinuxPreflight` refuses the install with a
   message naming the gap; the platform list keeps it
   until the entry-7 equivalents are implemented and verified.
2. macOS uid 200-400: OS-update collision risk (entry 3) — the installer
   verifies uniqueness and resolution at install time, but re-verification
   at every boot (a node-doctor check) is not implemented yet.

## How to extend this document

One entry per external command (or per platform mechanism, like entries 3,
6, and 11), never per script line. Each entry records:

1. **Where** — the Go symbol (function and file) or the bootstrap helper,
   and the test that verifies it.
2. **Per-platform behavior** — macOS / shadow-utils Linux / busybox Linux
   as applicable, with the OS or package version each claim was verified
   on. Write "unverified" where a claim has not been exercised; never
   guess.
3. **Known failure modes** — what breaks, on which version, with the
   evidence (a reproduced message, a log line, a citation).
4. **Verification pattern** — the check that proves the step worked, per
   the cross-cutting rules.

Rules for keeping it current:

- Verify empirically on the real OS version before writing a claim, and
  cite version and build. A claim without its evidence is a finding to
  remove, not a precedent to follow.
- Every entry describes the current state. When a platform's behavior
  changes or a gap closes, rewrite the entry in the same change; git
  history is the only archive.
- A change that introduces a new external command into the installer or
  the bootstrap adds its entry in the same change; a command that moves
  from sh to Go rewrites its entry against the Go symbol.
- A closed gap moves out of "Known defects and gaps" and its fix pattern
  becomes part of the entry's verification section — never a note about
  how it once failed.
