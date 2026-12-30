# Control plane file layout

Where an installed control plane keeps its files, who owns each folder, and what each
folder promises across releases. The layout follows the Filesystem Hierarchy Standard,
as the inference node's does ([inference-node-file-layout.md](inference-node-file-layout.md)):
`/etc` holds the administrator's files, `/opt` the programs, `/var/lib` what the
platform writes. Every change to a path, an owner or a mode is checked against this
page. The paths are in `planes/control/ctl/internal/controlplane/layout.go`; the
operators' page of the same folders is the guide
[Files and folders on the machine](../guides/machine-administration/files-and-folders.md).

## Three folders, three owners, three promises

| Folder | Owner | Compatibility promise |
|---|---|---|
| `/etc/onprem-ai/` | the administrator | not versioned: every release reads every `config.env` |
| `/var/lib/onprem-ai/control-plane/` | the platform | belongs to the release that wrote it; only an update carries it to another release |
| `/opt/onprem-ai/control-plane/` | the release | none needed: replaced whole, reinstalled from the release |

### The administrator's folder: not versioned, like a URL

`/etc/onprem-ai/control-plane/` holds `config.env`, the files its lines name, and
`config-help.env`; `/etc/onprem-ai/trusted-certificate-authorities/` holds the machine's
own certificate authorities, read by the control plane and the inference node on the
same machine. They are the administrator's: a new install creates `config.env` only when
none exists, from its options and the outbound proxy's variables
(`cmd/onprem-ai-ctl/install.go`, `newInstallSettings`), and the trusted certificate
authorities folder only when it is missing
(`ensureTrustedCertificateAuthoritiesDirectory`). No install, `config apply`, start or
variable changes them afterwards, and an uninstall, also with `--remove-data`,
leaves them. Two things write into `config.env` later. A change of an address or a port in the
web UI or through MCP writes these lines, on the administrator's request and by the keeper
([control-plane-address.md](control-plane-address.md), Changing the settings through the web UI
or MCP); every other line and every comment stays as it is, except
the platform's own unedited header of an earlier release, which today's replaces
(`withCurrentHeader`). And one update: a machine whose addresses a release
before 5.10.9 kept in the database gets them as lines of the file, once, because the
file is their only home (`addresses_from_update.go`). The update job's container cannot
write the file, so it leaves the lines in `addresses-from-update.env` in the data
folder, and the keeper of the new release writes them.

`config.env` holds only the settings somebody set; a setting it does not name has
its default. `config-help.env` beside it is the platform's: every setting as a
commented example with its explanation. Nothing reads it, and `install`, `config apply`,
`restart` and `start` write it again when this release's content differs
(`WriteConfigHelpFile`).

A machine installed before release 5.7.0 can have settings in effect that no
`config.env` names: an earlier release, the account server or a hand edit wrote them
into a file of that release, and they are in the generated files since. Such a
machine keeps running with them, but an update does not start on it: it stops before
it changes anything and names each setting and how to write it into `config.env`
(`RefuseSettingsOutsideTheConfigFile`). So a machine reaches this release only with
every setting in `config.env`, or with none but the defaults.

Only a new install takes settings from its options and its environment
([installation.md](installation.md), Settings at an install); `config apply`, `restart`,
`start` and an update read the file alone, so a variable in somebody's shell never changes
a machine that runs.

Because the platform never migrates this folder, any release must read any
`config.env`:

- A setting name of an earlier release keeps working as its new name, with a warning
  that names the new name, for good (`renamedSettings`, `configfile.go`). Both names with
  the same value are accepted; with different values the file is refused, because nothing
  says which one the administrator means.
- An unknown name warns, with the closest known name, and the rest of the file is
  applied (`configfile.go`, `unknownNameWarning`).

### The data folder: belongs to the release that wrote it

`/var/lib/onprem-ai/control-plane/` holds everything the platform writes, and it is the
compose project's directory, so the compose file's relative paths resolve in it. The
installed release's record, `state/installed-release/release.json`, names the release
that wrote it, and that release owns the folder:

- **An install takes it up only with that release.** `refuseAnotherRelease`
  (`install.go`) refuses to install another release over an installed control plane or
  over the data an uninstall kept, and names the two ways that work: put that release
  back and update, or remove the data and start again.
- **Only an update carries it to another release.** An update migrates the database and
  moves files, such as the move of the data out of the install directory into this
  folder (`datamove.go`, `MoveDataOutOfInstallDirectory`; `datamove_release.go`,
  `moveDataFor`); a failed update moves them back (`MoveDataBack`). How a step is
  chosen and taken is in [updates.md](updates.md).
- **The lock of the release before does not move.** The programs of a release before
  5.8.0 know only the install directory, and its keeper runs on the machine until the
  update places the new program. They take the lock `state/control-plane.lock` in the
  install directory. The move leaves that one file where it is, and the update holds
  it from before the move until it ends, so that keeper does nothing meanwhile
  (`moveState`, `moveDataFor`). An update that ends healthy removes the file and its
  folder (`releaseInstallFolderLock`). 5.8.0-rc.2 moved the file with the data: the
  keeper made a new one, took it, and started the release before from a folder
  without its data while the update started the new release.
- **The generated files are written whole, never patched.** Every install, `config apply`,
  `start` and update writes `config.generated.env` from three inputs, each with one
  owner (`generate.go`, `ComposeEnvironmentFor`):
  - the layout's folders, which the release owns: the install directory and the folder
    the data belongs in. `onprem-ai-ctl` also gives them to compose on every command
    (`engine.Command`, `folderEnvironment`), so no file can lack them; the compose file
    reaches the data folder only by relative paths from its project directory;
  - the machine's own facts: the container engine, the trusted-certificate-authorities
    folder and the machine's trust store, looked up on the machine (the update job's
    container cannot see them, so there they are the previous file's);
  - the settings: `/etc/onprem-ai/control-plane/config.env` when it exists; without it,
    the settings in effect, as the previous file has them, with defaults for the ones it
    lacks. `backend.generated.env` is written from `config.env` only, and kept without it.

  A file that an older release wrote, with fewer lines or older names, gives the same
  result. `machine-identity.generated.env` is the exception: the first install writes it,
  and nothing writes it again.
- **The generated files belong to the release that wrote them.** An update keeps them
  byte for byte before it writes anything (`saveGeneratedFiles`), and every way back (a
  stop before the switch, a rollback) puts them back unchanged before the release before
  starts again.
- An uninstall without `--remove-data` keeps the folder with the release record, so an
  install of the same release takes the data up again (`uninstall.go`).

Each `onprem-ai-ctl` installs only itself, and takes no release as an option. On a
machine with a recorded release it installs that release again, and it refuses a record
of another version (`release-of-another-version`). On a new machine it installs the
release candidate it was built as or the stable release that candidate was promoted to;
the release server's published manifests say which
(`cmd/onprem-ai-ctl/install_release.go`,
[installation.md](installation.md)). A release's own `install.sh`
(`get.onprem.ai/control-plane/vX.Y.Z`) chooses the release of a fresh install by
fetching that release's program.

### The install folder: replaceable

`/opt/onprem-ai/control-plane/` holds the programs and the release definition. Every
install and update writes it from the release; nothing in it is edited, and nothing in
it needs a backup.

## Layout (Linux)

Owner root unless the table names another. Modes are the ones the code sets.

| Path | Owner, mode | Holds | Written by |
|---|---|---|---|
| `/etc/onprem-ai/control-plane/` | 0755 | the config file and the files it names | a new install creates it when missing; then the administrator |
| `/etc/onprem-ai/control-plane/config.env` | 0600 | the administrator's settings | a new install, when none exists; then the administrator, and `onprem-ai-ctl run` for the addresses and ports changed in the web UI or through MCP |
| `/etc/onprem-ai/control-plane/config-help.env` | 0644 | every setting as a commented example; nothing reads it | `install`, `config apply`, `restart` and `start`, when its content differs |
| `/etc/onprem-ai/trusted-certificate-authorities/` | 0755 | the machine's own certificate authorities | the install creates it when missing; then the administrator. The reader refuses it when others may write it |
| `/opt/onprem-ai/` | 0755 | the install folders of both parts | the install, when missing |
| `/opt/onprem-ai/control-plane/` | 0755, so a person runs the program without root | the release | every install and update |
| `bin/onprem-ai-ctl`, `bin/onprem-ai-ctl.previous` | 0755 | the release's program, and the one before for a rollback; linked as `/usr/local/bin/onprem-ai-ctl` and, on Linux, `/usr/bin/onprem-ai-ctl` | every install and update |
| `compose.yaml`, `compose.previous.yaml`, `compose.next.yaml` | 0644 | the installed release, the one before, the one an update switches to | every install and update |
| `.env`, `compose.override.yaml` | 0644 | placeholders: a comment that points to the config file; Docker Compose reads both by itself when run by hand in this folder | the install |
| `/var/lib/onprem-ai/control-plane/` | 0755 | everything below | the install or the data move |
| `config.generated.env` | 0600 | the compose variables, passed with `--env-file` | every install, `config apply`, start and update |
| `backend.generated.env` | 0600 | what the services read (compose `env_file`) | every install, `config apply`, start and update |
| `machine-identity.generated.env` | 0644 | `CONTROL_PLANE_NODE_ID` and the container engine; no secret | the first install only |
| `secrets/` | 0700 | each secret, 0400, owned by the user id that reads it (1000, or 70 for the database) | the first install; an update adds a secret a newer release needs |
| `tls/` | uid 1000, 0700 | the certificate files given to the install, 0400 | the install |
| `state/` | 0755 | what the unprivileged update-sidecar reads: no secret | the platform |
| `state/installed-release/release.json` | 0644, directory 0755 | the release that wrote the data; the backend mounts the directory read-only | every install and update |
| `state/release.previous.json`, `state/update-status.json` | 0644 | the release before, the update's status | updates |
| `state/control-plane.lock`, `state/update-running.lock` | | the control plane's one lock, and the lock every running update holds shared | every command that writes |
| `state/operator-stop.json` | 0644 | the record that keeps the control plane stopped until `onprem-ai-ctl start` | `onprem-ai-ctl stop` |
| `state/updates/` | 0755 | each update's log and working files | updates |
| `state/error-reports/`, `state/keeper.json` | | the error reports and the record of `onprem-ai-ctl run`, the unit that keeps the control plane running | `onprem-ai-ctl run` |
| `state/settings-exchange/` | root, 0700 | the two folders below; only root opens it, because uid 1000 can be a person's account on the machine | the platform |
| `state/settings-exchange/request/` | uid 1000, 0700 | a change of the addresses and ports that the web UI or MCP asked for, until the keeper has taken it; the only folder here the backend can write | the backend |
| `state/settings-exchange/answer/` | 0755 | what the config file says about addresses and ports, the edits not applied, and how the last change ended; the backend reads it | `onprem-ai-ctl run` |
| `state/engine-client/` | | the container engine client's settings (`DOCKER_CONFIG`) | `onprem-ai-ctl` |

A machine installed before release 5.7.0 also has `.env`, `settings.env` and `machine.env` in
the install folder: each is copied to its generated name once, and while one exists
every write of its generated file writes it too, so the previous release runs with
the same values (`layout.go`, `LegacyEnvironmentFile`).

### macOS

Docker Desktop shares `/Users` with its containers and not `/opt`, so everything is
under `/Users/Shared/onprem-ai/` with the same roles (`layout.go`):

| Role | Path |
|---|---|
| The administrator's folder | `/Users/Shared/onprem-ai/settings/control-plane/` |
| The trusted certificate authorities | `/Users/Shared/onprem-ai/trusted-certificate-authorities/` |
| The data folder | `/Users/Shared/onprem-ai/var/control-plane/` |
| The install folder | `/Users/Shared/onprem-ai/control-plane/` |

### The container engine's volumes

The database, the object storage and the metrics are named volumes of the compose
project `onprem-ai-control-plane`, under the container engine's own directory, not in
the data folder. Moving them into the data folder is planned, so that two folders hold all of the control plane's state. Of the
volumes in `planes/control/deploy/compose.template.yaml`, `postgres-data` and
`object-storage-data` hold records; `victoria-metrics-data` holds the metrics history;
`edge-certificates`, `machine-addresses`, `alertmanager-config` and
`trusted-certificate-authorities-bundle` are written again at every start, and
`catalog-git-cache` is a cache.

## What a backup needs

- `/etc/onprem-ai/`: the administrator's settings and certificate authorities.
- From the data folder: `secrets/`, `tls/` and `machine-identity.generated.env`. The
  generated settings files are written again by the install and `config apply`; the release
  record names the release a restore installs.
- The volumes `postgres-data` and `object-storage-data`, today by a database dump and a
  `tar` of the object storage volume, close together in time and with the secrets,
  which encrypt the database's root certificate key.
- Not `/opt/onprem-ai/control-plane/`: the install of the same release puts it back.

The commands and the restore are in the guide
[Backing up and restoring](../guides/machine-administration/backup-and-restore.md).
