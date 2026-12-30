# Installation

How a control plane and an inference node are installed, and which release a machine
gets. How an installed machine reaches a later release is in [updates.md](updates.md).

## The principle: a program installs itself, and only itself

**A program installs itself, and only itself. You download version X, so X is what you
get.**

This is one of the two principles of install and update; the other one,
"an update has one defined next step", is in [updates.md](updates.md). Both are binding
for every change to the platform.

What the principle means:

- The release is chosen once, before the download. From then on nothing chooses again:
  the program that was downloaded is the release that is installed.
- The program of one version holds no code path that installs another version. It does
  not download, unpack or start the files of another version.
- On a machine where a release is installed, an install never changes the release. The
  only way to another release is an update, and an update has one defined next step.

Why it exists: the install code of version X is written and tested for the files, the
folders, the compose file and the database of version X. A program of version X that
installs version Y runs install code that was never tested with what it installs, and
every pair of versions would be one more path. With this principle there is one install
path for each release, and it is the one the release's own tests ran.

We do not add an option, an environment variable or a hidden command that makes a
program install another version, also not "only for testing" or "only for support".

## Two programs, one per plane

Each plane has its own program, named for its plane, so no command repeats the plane's
name (`onprem-ai-node install`, `onprem-ai-ctl install`):

| Program | What it does | Code |
|---|---|---|
| `onprem-ai-node` | The inference node's service (`run`) and every command that acts on this machine's inference node, locally and with no sign-in: `install`, `uninstall`, `doctor`, `connect`, `disconnect`, `remove-data`, `stop`, `start`, `error-reports`, `audit-log`. It works when the control plane cannot be reached, which is when an operator needs it most. | `planes/inference/lifecycle-manager/cmd/onprem-ai-node` |
| `onprem-ai-ctl` | Installing, updating, repairing, diagnosing and uninstalling a control plane on this machine, as root (`install`, `update`, `uninstall`, `doctor`, `join-token`, `recovery`, `api-key create --bypass-sign-in`), and every command that acts on a control plane through its admin API, as a signed-in person, from any machine that reaches it (`login`, `logout`, `catalog push`, `catalog pull`, `error-reports`). | `planes/control/ctl/cmd/onprem-ai-ctl` |

- **They share no commands and no code beyond the contract.** A capability belongs to
  the plane it acts on. Each program verifies the release manifest it reads itself,
  against the one manifest format the release pipeline defines. Both write error
  reports in the same package format, so support reads them the same way; each has its
  own writer.
- **Each program lives in its plane's directory and is updated by its plane.**
  `onprem-ai-node` is in the node's version root behind `current`, and the node's
  update replaces it ([inference-node-file-layout.md](inference-node-file-layout.md)).
  `onprem-ai-ctl` is in the control plane's install directory (`bin/`), and the
  control plane's update replaces it with the build of the same release for the
  machine's platform, so the program and the control plane never disagree about a
  version. Each is linked from `/usr/local/bin/` and, on Linux, `/usr/bin/` (Red Hat
  family systems leave `/usr/local/bin` out of sudo's `secure_path`). A machine with
  both planes has both programs, each at its plane's release; no plane touches the
  other's files.
- **On a machine without its plane, a program says so.** A command that acts on this
  machine's plane names that no such plane is installed and what to run instead. On a
  machine with neither plane, `onprem-ai-ctl` is a single downloaded file with no
  install directory, used for the admin-API commands.
- **Platforms:** linux-amd64, linux-arm64 and darwin-arm64, for both programs
  (`release/install.sh` names any other machine and stops).

**Signing in for the admin-API commands.** `onprem-ai-ctl login
CONTROL_PLANE_ADMIN_ADDRESS` checks a control plane API key against `/api/auth/me` and
stores the address and the key in `~/.config/onprem-ai/control-plane.json`, readable
only by the user, as `gh auth login` does; a refused key is never stored, and `logout`
removes the file. Every admin-API command reads it; none takes the address or the key
per call. The key is a person's own key, never one shared per machine, so the audit log
says who acted. A control plane whose certificate comes from a private certificate
authority is trusted with `--control-plane-ca-file PATH`, stored with the sign-in. The
admin address is always given: the inference node's local endpoints are reachable only
by root and its service account, and `login` runs as the person. An admin-API command
works only where the admin API is reachable (an inference node is promised only the
inference port, [network-requirements.md](network-requirements.md)); no path through
the inference node's connection to the control plane exists for it.

**Error reports of `onprem-ai-ctl`** are written where it runs: on the control plane's
machine, the unit that keeps the control plane running writes into the install
directory's `state/error-reports/`; a command run as a person writes into the user's
state directory (`~/.local/state/onprem-ai/error-reports/`, or
`$XDG_STATE_HOME/onprem-ai/error-reports/`; on macOS
`~/Library/Application Support/onprem-ai/error-reports/`), never into the current
directory or a downloads folder. `onprem-ai-ctl error-reports list` shows them, and
`error-reports export ERROR_REPORT_ID` copies one into the current directory (or a
path given), never replacing a file.

## How an install runs

1. **`install.sh` decides the release, before it downloads a program.** A release's
   own copy (`get.onprem.ai/<namespace>/vX.Y.Z`) has it written in. Otherwise the script asks the release server,
   which names the release for a new machine. On a machine where a control plane is
   installed, or where an uninstall kept its data, it is the release that wrote the
   data.
2. **`install.sh` downloads that release's own programs** (`onprem-ai-ctl`,
   `onprem-ai-node`) and checks them against the digests in the release manifest.
3. **`install.sh` hands over to the program it downloaded:** `onprem-ai-ctl install` for
   the control plane, `onprem-ai-node install` for the inference node. It passes
   `onprem-ai-ctl install` the digest of the release manifest it checked
   (`--release-manifest-sha256`), and no release. It passes `onprem-ai-node install`
   the release and that digest (`--release`, `--release-manifest-sha256`).
4. **The program installs itself, and only itself.** `onprem-ai-ctl install` takes no
   release as an option. Its options are settings of this machine (below, Settings at an
   install), `--container-engine` and `--release-manifest-sha256`. `onprem-ai-node
   install` takes `--release` only as one of its own two names, and refuses any other
   release (`release-of-another-program`).

The release is chosen in one place, `install.sh`: the release written into its
copy, the release server's answer, or the installed release. No option names a
release, so a release's own copy installs that release only. The script then downloads the program of
that release.

`onprem-ai-ctl install` chooses nothing. It finds the release it installs in this way
(`planes/control/ctl/cmd/onprem-ai-ctl/install_release.go`):

- **On a machine with a recorded release,** it installs that release again, when the
  record is one of the program's two names: the release candidate the program was built
  as (`ReleaseCandidateVersion`) or its stable release (`StableReleaseVersion`). A
  build without a candidate version has only the stable name. A record of another
  version is refused (`release-of-another-version`), and so is a record of the same
  version number under another name, for example another release candidate
  (`release-of-another-build`). Both change nothing.
- **On a new machine,** the release is one of the same two names. A promotion builds
  nothing, so the program cannot know which one it is. The release server's published
  manifests say it:
  - **With the digest from `install.sh`** (`--release-manifest-sha256`), it is the name
    whose published manifest has that digest. The program reads the manifests
    themselves, so a mirror needs no digest files. A digest that belongs to neither
    name is refused (`release-manifest-of-another-release`).
  - **Without a digest** (the program was run by hand), each manifest is checked
    against the digest published beside it. It is the stable release when that is
    published and the manifests show that it is this program's build; otherwise it is
    the candidate, when that is published. A program of which no release is published
    is refused (`release-not-published`).

**When the stable release is this program's build.** A promotion copies the
candidate's files, so the stable manifest and the manifest of the promoted candidate
list the same files with the same digests. The program compares the two:

| The candidate's manifest | With a digest | Without a digest |
|---|---|---|
| published, same files as the stable manifest | installs the stable release | installs the stable release |
| published, other files (another candidate was promoted) | refuses (`stable-release-of-another-build`) | installs the candidate |
| not published any more | installs the stable release: `install.sh` downloaded this program from the release with that digest | refuses (`stable-release-not-shown-as-this-build`) |

A build without a candidate version has no manifest to compare: it takes the stable
release by its name alone.

Only the answer "no such file" (404) means that a release is not published. Any other
failed answer of the release server stops the install with that answer.

`onprem-ai-node install` follows the same rule more simply
(`planes/inference/lifecycle-manager/cmd/onprem-ai-node/release_resolution.go`). With
`--release`, as `install.sh` runs it, the release must be one of the program's two names;
the manifest is checked against the digest `install.sh` passes, or the one published
beside it. Run by hand without `--release`, it is the stable release when the release
server publishes it with the same files as the candidate's manifest, and the candidate
otherwise; a build without a candidate version takes its stable release.

**Each program installs only its own plane; the one-line installer combines them.**
`install.sh` with no word (`get.onprem.ai/platform`) installs both planes on one
machine: `onprem-ai-ctl install`, then `onprem-ai-ctl join-token` (run as root, it
prints a join token for this machine's inference node into a file written under
`umask 077`), then `onprem-ai-node install` against `127.0.0.1` with that file
(`--join-token-file`), on the port for inference nodes that
`onprem-ai-ctl config show --json` names. `install.sh node` and `install.sh control-plane` install one
plane. `onprem-ai-ctl` never installs an inference node.

## Where a setting lives

Each setting has exactly one home, so nobody has to know which of two values wins.

| Question | Home |
|---|---|
| Is it needed to start or to reach the control plane, or does it differ between machines? For example addresses, ports, the proxy, certificate files | `/etc/onprem-ai/control-plane/config.env` on that machine. The web UI, the API and MCP change addresses and ports in this file ([control-plane-address.md](control-plane-address.md), Changing the settings through the web UI or MCP) |
| Everything else. For example users, the license, alert settings | The database, through the pages, the API and MCP |

- **Before anything runs.** The ports, the proxy and the certificates are needed before an
  API can answer.
- **Unattended installs.** A script writes one file and installs. It needs no running
  control plane and no API key first.
- **Recovery.** A wrong port or address can lock everyone out of the pages. The file can
  still be corrected on the machine.
- **One machine or all.** The file belongs to one machine; the database is shared by every
  control-plane machine.

Single sign-on, the session settings and the minimum TLS version of a port can be given in
both: the file's value wins, and the page shows it read-only.

## Settings at an install

How a setting is given depends on what it is, the same on both planes:

1. **The outbound proxy: only the standard variables** `HTTPS_PROXY`, `HTTP_PROXY`,
   `NO_PROXY` and `ALL_PROXY`, which `curl` and every other program read too. There is no
   option for it: a second way to give it would be a second value to compare.
2. **What an install needs to get running: options.** Addresses, ports, the TLS certificate
   files, and on an inference node the control plane's addresses, the join token and the
   root certificate's fingerprint.
3. **Every other setting: the config file.** For an unattended install, write the file
   first and install without options.

A new control plane install writes the options into `config.env`, each as the setting of the
same name (`--api-https-port 8443` is `API_HTTPS_PORT=8443`; `installSettingOptions`,
`install.go`). A file that exists is read and never changed by an install: an option that
gives another value than the file is refused (`install-option-differs-from-settings-file`;
a line the file does not hold means the default). The one-line installer passes its options
to the program it downloads and checks them there before it asks for `sudo`
(`onprem-ai-ctl install --print-settings-from-environment`).

A variable with the name of a setting, in the environment of a new install, is written into
the file too. No document offers it, because an option says in `--help` that it exists and a
misspelled variable says nothing. An option and a variable that give two values are refused
(`install-option-differs-from-variable`).

`config.env` is applied by `sudo onprem-ai-ctl config apply` and by every start
([keep-running.md](keep-running.md)). On an installed machine a variable changes nothing.

A new install that fails removes the `config.env` it wrote only while no release is
recorded. After the record, the machine is no new install any more and the next run
writes no file, so the file stays.
`config-help.env` in the same folder lists every setting. The file layout is in
[control-plane-file-layout.md](control-plane-file-layout.md).

## What an install never does

- **It never changes the release of an installed machine.** `onprem-ai-ctl install` on a
  machine with an installed control plane installs the installed release again, over
  itself: the data, the secrets and the settings stay. It refuses a record of another
  version than the program and names `onprem-ai-ctl update`.
- **It never takes up the data of another release.** The data folder that an uninstall
  kept is installed again only with the release that wrote it.
- **It never updates.** There is no install option that moves a machine to a newer
  release.

An inference node is installed at the release its control plane runs: the install
command from Servers, Add Inference Node names that release.

## Uninstall keeps the data

Both planes follow the common rule of enterprise software (`apt remove` and `purge`,
`helm uninstall` leaving its volumes, `docker compose down` and `down -v`): removing
the software and destroying the data are separate acts, and the destructive one is
asked for by name.

- `onprem-ai-ctl uninstall` stops and removes the control plane's containers and
  release files, and keeps the data, the images, the program and the administrator's
  folder: a later `onprem-ai-ctl install` comes back as the same control plane, and its
  inference nodes connect again on their own. `--remove-data` also removes the
  database, the object storage, the metrics, the secrets, the settings, the images, the
  program and the install directory; an install afterwards is a new control plane with
  a new root certificate. `/etc/onprem-ai/` stays even then
  ([control-plane-file-layout.md](control-plane-file-layout.md)).
- `onprem-ai-node uninstall` keeps the node's data, model weights and model images, and
  the control plane keeps its record; `--remove-data` removes them
  ([inference-node-operations-requirements.md](inference-node-operations-requirements.md), O1).
- Both show the plan and ask the person to type the machine's name as `hostname`
  prints it; `--yes` confirms for scripts, and a run without a terminal and without
  `--yes` changes nothing. `--dry-run` shows the plan. Neither uninstall touches the
  other plane on the same machine.

## Command names and configuration

`install.sh`, `onprem-ai-ctl` and `onprem-ai-node` use the same flag for the same
setting. The flag `--api-https-port` writes `API_HTTPS_PORT`. Address flags name
the party whose address they set. The outbound proxy comes from the environment
so the installer and the programs it calls agree.

A removed command or flag fails before any change and names its replacement.
The short forms `-h` and `-y` and the spelling `--version` stay available. The
installer also understands the gateway and admin address flags when installing
a release before 5.10.9. An administrator's
`config.env` survives updates and its old setting names remain readable.

`onprem-ai-ctl config check` previews the whole file, `config show` reports the
effective settings and `config apply` applies the file. An unknown key produces
a warning with a suggested spelling. Invalid values prevent the change. An
unchanged file triggers no restart. On startup the keeper can fall back to the
last working values. See [the keeper](keep-running.md) for recovery and
[network settings](control-plane-address.md) for how a web UI port change
keeps the previous port open until a sign-in succeeds on the new one.
