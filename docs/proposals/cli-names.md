# CLI names: one clear name per concept

Status: accepted (2026-10-21), built. The addresses, the ports and the outbound proxy follow https://github.com/onprem-ai/platform/issues/215. This document owns the names and shapes of every flag and command of `install.sh`,
`onprem-ai-node` and `onprem-ai-ctl`. What each command does stays in the documents
that own it: [`installation.md`](../architecture/installation.md),
[`inference-node-operations-requirements.md`](../architecture/inference-node-operations-requirements.md),
[`catalogs.md`](catalogs.md), [`control-plane-address.md`](../architecture/control-plane-address.md).

## Why

One concept has one name in every program, and a name says what it is to somebody who
reads it for the first time. The cold reads at the end show what goes wrong otherwise:
`--base-url` read as the control plane's API, `--host` and `--port` as the address to
connect to, `--version` as "print the version", and four commands that remove the same
state under four words.

## Rules

1. **One name per concept, in every program.** A flag that names the same fact has the
   same name in `install.sh`, `onprem-ai-node` and `onprem-ai-ctl`.
2. **An address flag says whose address it is**, and its help text says whether other
   machines dial it, this machine listens on it, or both, and which traffic it carries.
3. **No aliases.** A renamed flag or command is refused under its old name, with the new
   one in the message and nothing changed. Scripts break once, in one minor release. Three
   exceptions:
   - `--version`, `-h` and `-y` work beside `version`, `--help` and `--yes`, because
     everyone types them.
   - `config.env` reads the setting names of earlier releases for good
     ([`control-plane-configuration.md`](control-plane-configuration.md)): the file
     outlives every release.
   - `install.sh` is one file for every release. It takes
     `--control-plane-gateway-address` and `--control-plane-admin-address` when it installs
     a release before 5.11.0, whose control plane shows them in its install command, and
     refuses them for a newer one.
4. **Shared flags mean the same everywhere:** `--yes`, `--dry-run`, `--json`, `--limit`.
5. **Every command that deletes something has `--dry-run`.**
6. **Placeholders are uppercase** (`PATH`, `ID`), never `<path>`.
7. **An option and its setting have the same name**: `--api-https-port` is
   `API_HTTPS_PORT`. Nobody has to look up which option writes which line.
8. **The outbound proxy has no option.** `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY` and
   `ALL_PROXY` are the names every program reads, `curl` in the one-line install included.
   An option beside them would be a second value to compare.

## Networking flags

An address is a host name or an IP address, without a protocol and, on the control plane,
without a port.

| Flag | Where | What it sets | Default |
|---|---|---|---|
| `--api-address HOST` | `install.sh`, `onprem-ai-ctl install` | The address API clients use | This machine's own addresses, detected |
| `--api-https-port PORT` | `install.sh`, `onprem-ai-ctl install` | The port for API clients and inference nodes. This machine listens on it, so a router in front forwards it unchanged | 443 |
| `--api-tls-mode https-only\|allow-http` | `install.sh`, `onprem-ai-ctl install` | Whether the API answers over plain HTTP too, on a port of its own and without encryption. HTTPS stays on | `https-only` |
| `--api-http-port PORT` | `install.sh`, `onprem-ai-ctl install` | The port for plain HTTP. It opens nothing without `--api-tls-mode allow-http` | 80 |
| `--node-connect-address HOST` | `install.sh`, `onprem-ai-ctl install` | The address inference nodes connect to on this machine | This machine's own address, detected |
| `--node-connect-https-port PORT` | `install.sh`, `onprem-ai-ctl install` | A port of its own for inference nodes. The API's port then takes none | The API's port |
| `--admin-address HOST` | `install.sh`, `onprem-ai-ctl install`, `recovery sign-in-link` | The address of the web UI, the control plane API and MCP, in every link the platform makes | The API address, else this machine's own |
| `--admin-https-port PORT` | `install.sh`, `onprem-ai-ctl install` | Their port | 3443 |
| `--control-plane-addresses HOST[:PORT],...` | `install.sh`, `onprem-ai-node install`, `connect` | The control-plane machines an inference node connects to, one or several | Port 443 |
| `--software-release-url URL` | every installer, `onprem-ai-ctl update` | Where the platform's own programs and release manifests come from. Kept for updates. License checks, model weights and Docker images do not use it | `https://get.onprem.ai` |

`install.sh` without a word installs both planes on one machine; its inference node connects
to `127.0.0.1` on the control plane's port for inference nodes (`NODE_CONNECT_HTTPS_PORT`,
else `API_HTTPS_PORT`).

## onprem-ai-node

| Command | Flags and arguments |
|---|---|
| `install` | `--control-plane-addresses`, `--join-token TOKEN`, `--control-plane-root-certificate-sha256 HEX`, `--join-token-file PATH`, `--release X.Y.Z`, `--release-manifest-sha256 DIGEST`, `--software-release-url`, `--container-engine`, `--if-installed restart\|reinstall\|reset`, `--yes` |
| `run` | `--replace-running`, `--join-token-file` |
| `connect` | the join flags of `install`, `--control-plane-addresses` (alone when only the control plane's address changed), `--remove-data`, `--reset-identity`, `--dry-run`, `--yes` |
| `disconnect` | `--remove-data`, `--reset-identity`, `--dry-run`, `--yes` |
| `remove-data` | `--reset-identity`, `--keep-model-weights`, `--keep-model-images`, `--dry-run`, `--yes` |
| `config apply`, `config check`, `config show` | `--json` (`check`, `show`) |
| `stop`, `start` | |
| `uninstall` | `--remove-data`, `--dry-run`, `--yes`, `--json` |
| `doctor` | `--verify-containers`, `--json` |
| `error-reports list`, `error-reports export ID [DESTINATION]` | `--limit N` |
| `audit-log list` | `--filter-action ACTION`, `--revision N`, `--since TIME`, `--limit N` |
| `cached-file-set-dir get`, `cached-file-set-dir set PATH` | |
| `maintenance start`, `maintenance end`, `maintenance status` | `--note TEXT`, `--grace-period` |
| `version` | |

Why these names:

- **`--control-plane-root-certificate-sha256`** says which certificate is pinned; the help
  text states the format (hexadecimal, colons optional).
- **`--join-token-file`:** the help text says the file is deleted when read, before the
  join, so a failed join needs a new command from the control plane.
- **`--release`**, not `--version`, which reads as "print the version".
  **`--release-manifest-sha256`** is checked, and the install stops when it differs.
- **`--if-installed`** says what to do when a node is already installed here. `reset`
  removes the same as `remove-data`.
- **`run --replace-running`** stops another running node process on this machine.
- **Removing state has one word, `remove-data`.** The software stays, the service stays
  stopped, and the control plane keeps listing the node. `--keep-model-weights` is refused,
  with the reason, when the weights are inside the data directory.
- **`stop`** stops everything the node runs, frees the GPUs, and keeps the node stopped
  after a reboot until `start`. Stopping only the service is not offered: it leaves the
  models holding the GPUs without traffic.
- **`audit-log --filter-action`** filters; `--action` read as "do this". `--since` states
  its time zone (UTC unless the value names one).
- **`config apply`, `config check`, `config show`** are the same three on both programs.
  `config` says what is applied; `check` is a command and not `--dry-run`, because it is
  also the way to test a file before a script applies it.

## onprem-ai-ctl

| Command | Flags and arguments |
|---|---|
| `install` | `--api-address`, `--api-https-port`, `--node-connect-address`, `--admin-address`, `--admin-https-port`, `--tls-certificate-file PATH`, `--tls-private-key-file PATH`, `--software-release-url`, `--container-engine`, `--release-manifest-sha256` |
| `update` | `--dry-run`, `--json`, `--software-release-url` |
| `start`, `stop`, `restart`, `status` | `--json` (`status`) |
| `config apply`, `config check`, `config show` | `--json` (`check`, `show`) |
| `uninstall` | `--remove-data`, `--dry-run`, `--yes` |
| `doctor` | `--json` |
| `join-token` | |
| `login CONTROL_PLANE_ADMIN_ADDRESS` | `--control-plane-ca-file PATH` |
| `logout` | |
| `api METHOD PATH` | `--data JSON\|@FILE\|-` |
| `api-key create --bypass-sign-in` | `--username NAME \| --create-administrator NAME`, `--name KEY_NAME`, `--scope SCOPE`, `--lifetime-days N \| --never-expires` |
| `api-key revoke` | `--username NAME --name KEY_NAME \| --id ID` |
| `recovery show-sign-in` | |
| `recovery sign-in-link` | `--username NAME \| --create-administrator NAME`, `--admin-address` |
| `error-reports list`, `error-reports export ID [DESTINATION]` | |
| `version` | `--build` |

Why these names:

- **`config apply`**, not `apply`: the word says what is applied. `apply` alone is refused
  and names it.
- **`install` takes no release.** The program installs its own
  ([`installation.md`](../architecture/installation.md)).
- **`uninstall --remove-data`** lists what it removes: the database, the object storage,
  the secrets and the certificates.
- **`login`** names the admin address and the API key in its usage line. The certificate
  authority file is the flag `--control-plane-ca-file`, stored with the sign-in and read
  on every command.
- **`api`'s usage line** says PATH starts with `/api/`.
- **`api-key create --bypass-sign-in`**: the flag says why the command needs root on this
  machine. The key is an ordinary control plane API key with the account's rights, and an
  account made with `--create-administrator` has no password until one is set.
- **`recovery sign-in-link`** prints a whole link, on `ADMIN_ADDRESS`, else `API_ADDRESS`,
  else this machine's own address. `--admin-address HOST` is for another one; `--base-url`
  read as where the link is sent. `--create-administrator` refuses a name that exists and
  names `--username` instead.
- **`error-reports`** keeps its name; its usage line says these are this program's own
  reports, not the control plane's.

## install.sh

`node | control-plane | uninstall` (no word: both). For a control plane: the options of
`onprem-ai-ctl install`. For an inference node: `--control-plane-addresses`,
`--join-token`, `--control-plane-root-certificate-sha256`, `--if-installed`. For both:
`--release`, `--software-release-url`, `--yes`; with `uninstall`: `--remove-data`,
`--dry-run`, `--yes`.

## Decisions

| Ref | Decision |
|---|---|
| G1 | The release URL's default is `https://get.onprem.ai`; the help text says what does not use it. |
| G2 | The node's observed public address check keeps asking the release URL. With a mirror the Servers page shows the address as not observed, with the reason. |
| L1 | `onprem-ai-ctl install` refuses another release on an installed control plane and names `update`. |
| M2 | `recovery` keeps `sign-in-link` and `show-sign-in`; the key is `api-key create --bypass-sign-in`. |
| O2 | `onprem-ai-ctl error-reports` keeps its name; the usage line says whose reports. |
| H4 | Nothing is built: removing a node's model weights stays the control plane's (its `model-weights/remove` route, one weight at a time, reachable with `onprem-ai-ctl api`). The control plane decides which weights a node keeps, so a weight the node removed on its own would come back with the next desired state. |
| H5 | `stop` and `start` stop and start everything the node runs and free the GPUs; the node stays stopped after a restart of the machine until `start`. Maintenance, which keeps the node connected and ends by itself, is a command of its own. |
| D1 | The inference node listens on no TCP port of its own for its health and status endpoints: a Unix socket in its data directory. vmagent's own listener is off. The metrics relay stays on TCP 127.0.0.1:8430, because the pinned vmagent sends its metrics over TCP only. `onprem-ai-ctl login` therefore always takes the admin address. |
| D2 | An address has a setting and an option, never a URL: `API_ADDRESS` and `API_HTTPS_PORT`. The platform builds the URL API clients use from the two. |
| D3 | A changed port keeps the inference nodes: https://github.com/onprem-ai/platform/issues/210. |
| D5 | The stored sign-in keeps its field names, so nobody signs in again after an update. |
| D6 | `stop` disables the service on macOS too, so it stays stopped after a restart; every path that starts it enables it again. |
| D7 | `dev/run-dev.sh` takes `--control-plane-addresses` and `--node-replace-running`. |

## The cold reads

Run per [`CLAUDE.md`](../../CLAUDE.md) ("the cold-read test for every interface"), each
by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `--base-url` | First guess: the control plane's API URL; the mirror was one of four | Fails. `--software-release-url`. |
| `--host`, `--port` (`run`) | Read as the control plane address or the inference listen address | Fails. Removed: the endpoints moved to a Unix socket. |
| `install.sh -cp host:port` (control plane) | Read as "forwarded to the machine's own port"; the port is dropped | Fails. `--control-plane-gateway-address`. |
| `--inference-port`, `--control-plane-port`, `--control-plane-address HOST` | Correct; a router cannot map another port | Passes with gaps. Replaced by two addresses. |
| `--control-plane-address HOST[:PORT]` with `--control-plane-port` | Read as "443 is forwarded to 3443 by a proxy" | Fails. |
| `--control-plane-address HOST[:PORT]` with `--admin-port` | 4 of 8 tasks right; no flag found for the inference API or MCP | Fails. |
| `--api-gateway-address` with `--admin-ui-address` | 5 of 8; "admin UI" hides the control plane API and MCP; "API gateway" suggests nodes pass through it | Fails. |
| `--control-plane-gateway-address`, `--control-plane-admin-address` | 8 of 8; asked "listen or dial" and "does admin cover the API and MCP" | Passes with gaps, closed in the help text. |
| `--download-mirror`, `--release-source`, `--platform-download-url`, `--software-update-mirror`, `--software-release-url` | All read correctly; the `license.api` default made every reader unsure about license checks | `--software-release-url`; the default is decided separately (G1). |
| `--https-proxy`, `--no-proxy` | Read as HTTPS traffic only | Fails. |
| `--https-proxy-address`, `--no-proxy-addresses` | HTTPS only; "address" read as a listen address | Fails. |
| `--outbound-proxy-url`, `--outbound-proxy-exceptions` | All outbound traffic, a URL value | Passes with gaps, closed in the help text. |
| node `uninstall`, `reset`, `disconnect --wipe`, `connect --wipe` | Could not tell the four removals apart; no command for "delete only the weights" or "stop"; `--wipe` beside "keeping identity" read as a contradiction | Fails. One word, `remove-data`; `stop`, `start` added. Removing only the weights is the control plane's (H4). |
| node `install --version/--takeover/--action/--manifest-sha256`, `run --takeover` | `--version` read as "print the version"; `--takeover` two meanings; `--action reset` scope unknown; `--manifest-sha256` read as a verification bypass | Fails. `--release`, `--if-installed`, `--replace-running`, `--release-manifest-sha256`. |
| node `update` | `--rollback` "before the pending switch" read as unusable after the restart; "pin" undefined | Fails. Help text; `--install-root` removed. |
| `--join-token`, `--ca-sha256`, `--join-token-file` | Correct; fingerprint format and which certificate unclear | Passes with gaps. `--control-plane-root-certificate-sha256`. |
| `catalog pull`, `catalog push` | `--delete` without a place; push removes remote files without a flag; `--yes` two meanings | Fails. Renamed flags, help text. |
| ctl `install`, `update`, `uninstall` | `install --version` with another release unclear; `--remove-data` scope; certificate ports | Passes with gaps. L1 refusal, help text. |
| node `audit-log`, `doctor`, `error-reports`, `model-dir` | `audit-log --action` confused with `install --action`; two shapes of `error-reports`; `model-dir set` read as a plain setting | Fails. Renamed, one shape, help text. |
| ctl `recovery` | `--base-url` read as a destination; `api-key` is not a recovery; "status of what" | Fails. `api-key create --bypass-sign-in`, `show-sign-in`. |
| ctl `login`, `api` | Address and credential not in the usage line; the CA variable read once or on every command | Passes with gaps. Usage line, `--control-plane-ca-file`. |
| `api-key create --without-sign-in` | Read either as "no sign-in needed to run it" or "the account is API-only and cannot sign in" | Fails. |
| `api-key create --as-machine-root` | Unclear whether "root" is the caller or the key's rights | Fails. |
| `api-key create --bypass-sign-in` | Skips sign-in; root on the control plane machine; an ordinary key usable from anywhere; asked whether the new account has a password | Passes with gaps, closed in the help text. |
| `model-weights remove`, `remove --all`, `remove-all` | All read as this node only; none said whether running models stop | Fails on scope. Not built: the control plane owns which weights a node keeps (H4). |
| `stop`, `start` | Read as stopping the service and probably the models; unsure whether it stays stopped after a reboot | Passes with gaps, closed in the help text. |
| `--allow-unreadable-profiles`, `--allow-unparsable-profiles`, `--allow-profiles-with-syntax-errors` | All read as "profiles that do not parse"; unsure whether a file without read permission counts | `--allow-unreadable-profiles`, the checker's own term; the help text defines it. |
| ctl `config apply`, `check`, `show`, and `start` | Every command chosen right; a typo, a stopped control plane and a reboot read right; asked how a start after a reboot reports settings it could not use | Passes with a gap, closed in the help text: such a start runs with the last settings that worked, and `status` names the mistake. |
| node `config`, and `connect --control-plane-addresses` | Read right; asked whether `config apply` stops the models, and whether the list replaces the addresses the node has | Passes with gaps, closed in the help text: the models keep running; the addresses replace the ones before. |
| `install.sh --help` with `--api-address`, `--api-https-port`, `--node-connect-address`, `--admin-address`, `--admin-https-port`, `--control-plane-addresses` | Every command line right; asked for the settings' names in the file, what "without options" leaves out, and what a second run with another port does | Passes with gaps, closed in the help text: each option names its setting, and an option that differs from an installed machine's file is refused. |
| `recovery sign-in-link --admin-address HOST` | A link that starts with that address; no stored setting changes; no port in it | Passes. |

Every final help text is read cold again before the change that ships it; the readings
go into that change's description.
