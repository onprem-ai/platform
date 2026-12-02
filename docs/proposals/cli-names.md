# CLI names: one clear name per concept

Status: accepted (2026-10-21). Not implemented. This document owns the names and shapes of every flag and command of `install.sh`,
`onprem-ai-node` and `onprem-ai-ctl`. What each command does stays in the documents
that own it: [`installation.md`](../architecture/installation.md),
[`inference-node-operations-requirements.md`](../architecture/inference-node-operations-requirements.md),
[`catalogs.md`](catalogs.md), [`control-plane-address.md`](../architecture/control-plane-address.md).

## Why

- **One concept, many names.** The address inference nodes dial is
  `--control-plane-address HOST` on the control plane, `HOST[:PORT]` on the node, and
  `-cp host:port` in `install.sh`, which drops the port for the control plane without a
  message. The ports are three more flags (`--inference-port`, `--control-plane-port`,
  `--api-gateway-public-base-url`), although every inbound connection reaches one edge
  proxy with two ports.
- **Names that fresh readers misread.** In the cold reads below, `--base-url` was first
  read as the control plane's API URL; `--host`/`--port` as the address to connect to;
  `--https-proxy` as "HTTPS traffic only"; `--version` as "print the version";
  `--takeover` has two meanings; four commands remove the same state under four words.
- **The same flag means different things.** `--action` changes the node in `install`
  and filters a list in `audit-log`; `--yes` answers every question in `catalog pull`
  and two cases in `catalog push`; `error-reports` has two shapes.

## Rules

1. **One name per concept, in every program.** A flag that names the same fact has the
   same name in `install.sh`, `onprem-ai-node` and `onprem-ai-ctl`.
2. **An address flag says whose address it is**, and its help text says whether other
   machines dial it, this machine listens on it, or both, and which traffic it carries.
3. **No aliases.** A renamed flag or command is refused under its old name, with the new
   one in the message. Scripts break once, in one minor release.
4. **Shared flags mean the same everywhere:** `--yes`, `--dry-run`, `--json`, `--limit`.
5. **Every command that deletes something has `--dry-run`.**
6. **Placeholders are uppercase** (`PATH`, `ID`), never `<path>`.
7. **Configuration and environment names stay** where a library or the update job reads
   them (`HTTPS_PROXY`, `NO_PROXY`, `DISTRIBUTION_BASE_URL`, `INFERENCE_PORT`,
   `CONTROL_PLANE_PORT`). Only the operator-facing names change.

## Networking flags

| Flag | Where | What it sets | Default |
|---|---|---|---|
| `--control-plane-gateway-address HOST[:PORT]` | `install.sh`, `onprem-ai-ctl install`, `onprem-ai-node install`, `connect` | The address inference nodes and inference API clients (OpenAI-compatible) dial. On the control plane, this machine listens on its port, and it is also the API gateway's public base URL (`https://HOST[:PORT]`). | This machine's LAN address, port 443 |
| `--control-plane-admin-address [HOST]:PORT` | `install.sh`, `onprem-ai-ctl install`, `recovery sign-in-link` | The admin UI, the control plane API and MCP. This machine listens on its port. | Same host, port 3443 |
| `--software-release-url URL` | every installer, `update` | Where the platform's own programs and release manifests come from. Kept for updates. License checks, model weights and Docker images do not use it. | `https://get.onprem.ai` |
| `--outbound-proxy-url URL` | `install.sh`, `onprem-ai-node install`, `onprem-ai-ctl install` | The forward proxy for every outbound connection of the control plane or the inference node. Docker image pulls do not use it (Docker has its own proxy settings). Written as `HTTPS_PROXY`. | None |
| `--outbound-proxy-exceptions LIST` | `install.sh`, `onprem-ai-node install`, `onprem-ai-ctl install` | The destinations reached without the proxy, comma-separated: host names, `.domain` suffixes, IP addresses, CIDR ranges. Written as `NO_PROXY`. | None |
| (none) | `onprem-ai-node run` | The node's local health and status endpoints need no address: they are served on the Unix socket `diagnostics.sock` in the node's data directory, which only root and the service account can open. `--node-diagnostics-address` is refused with that fact. | `/var/lib/onprem-ai/inference-node/diagnostics.sock` |

`install.sh` without a word installs both planes on one machine and takes
`--control-plane-gateway-address` once for both. The port inference nodes dial is the
port this machine listens on, so a router in front must forward it unchanged; the help
text says so.

## onprem-ai-node

| Command | Flags and arguments |
|---|---|
| `install` | `--control-plane-gateway-address`, `--join-token TOKEN`, `--control-plane-root-certificate-sha256 HEX`, `--join-token-file PATH`, `--release X.Y.Z`, `--release-manifest-sha256 DIGEST`, `--software-release-url`, `--outbound-proxy-url`, `--outbound-proxy-exceptions`, `--if-installed update\|restart\|reinstall\|reset`, `--yes` |
| `run` | `--replace-running`, `--join-token-file` |
| `update` | `--release`, `--release-manifest-sha256`, `--software-release-url`, `--rollback`, `--no-restart`, `--ignore-control-plane-pin` |
| `connect` | the join flags of `install`, `--control-plane-gateway-address`, `--remove-data`, `--reset-identity`, `--dry-run`, `--yes` |
| `disconnect` | `--remove-data`, `--reset-identity`, `--dry-run`, `--yes` |
| `remove-data` | `--reset-identity`, `--keep-model-weights`, `--keep-model-images`, `--dry-run`, `--yes` |
| `stop`, `start` | |
| `uninstall` | `--remove-data`, `--dry-run`, `--yes`, `--json` |
| `doctor` | `--verify-containers`, `--json` |
| `error-reports list`, `error-reports export ID [DESTINATION]` | `--limit N` |
| `audit-log` | `--filter-action ACTION`, `--since TIME`, `--limit N` |
| `model-dir get`, `model-dir set PATH` | |
| `version` | |

What changes, and why:

- **`--ca-sha256` becomes `--control-plane-root-certificate-sha256`.** Readers knew it
  pins a certificate but not which one or in what format; the help text states the
  format (hexadecimal, colons optional).
- **`--join-token-file`:** the help text says the file is deleted when read, before the
  join, so a failed join needs a new command from the control plane.
- **`--version` becomes `--release`**, read first as "print the version".
  **`--manifest-sha256` becomes `--release-manifest-sha256`**, and its help text says
  the value is checked and the install stops when it differs (it was read as a way to
  skip verification).
- **`install --takeover` and `--action` merge into `--if-installed`**: what to do when a
  node is already installed here. `reset` names what it removes (the same as
  `remove-data`).
- **`run --takeover` becomes `--replace-running`**: it stops another running node
  process on this machine.
- **`update --rollback`:** the help text says "go back to the version that ran before
  the last update" and that it works also after the update finished: the node keeps
  that one earlier version installed beside the running one. With no earlier version
  kept, it refuses and names `--release` (the reader had read "pending switch" as
  unusable after the restart).
  **`--ignore-control-plane-pin`:** the help text says the pin is the version the
  control plane chose for this node, and that the node switches back to it when it
  reconnects. **`--install-root`** is removed: no operator needs it.
- **Removing state has one word, `remove-data`.** `reset` becomes `remove-data`;
  `connect --wipe` and `disconnect --wipe` become `--remove-data`. Its help text says
  the software stays, the service stays stopped, and the control plane keeps listing
  the node. `--reset-identity` says "keeps the identity unless this flag is set" (it
  read as a contradiction beside "keeping its identity"). `--keep-model-weights` is
  refused, with the reason, when the weights live inside the data directory, where it
  cannot keep them. `connect` gets `--dry-run`.
- **`stop` and `start`** (new): `stop` stops everything the node runs (the service, the
  model containers, the engines started as processes, the GPU health monitoring
  container), frees the GPUs, and keeps the node stopped after a reboot until `start`.
  The Servers page shows it disconnected. Stopping only the service is not offered: it
  leaves the models holding the GPUs without traffic.
- **`doctor --json`** and **`uninstall --json`** (new); `doctor --verify-containers`
  says whether it pulls an image.
- **`error-reports`** takes the same shape as in `onprem-ai-ctl`: `list` and `export`.
- **`audit-log --action` becomes `--filter-action`**, its values listed in the help
  text; "ledger" is dropped as a second name for the audit log. `--since` states its
  time zone (UTC unless the value names one).
- **`model-dir show` becomes `get`.** The `set` help text says it never moves or
  deletes model weights and refuses while the current directory holds any or a
  download runs.

## onprem-ai-ctl

| Command | Flags and arguments |
|---|---|
| `install` | `--control-plane-gateway-address`, `--control-plane-admin-address`, `--software-release-url`, `--release`, `--release-manifest-sha256`, `--tls-certificate-file PATH`, `--tls-private-key-file PATH` |
| `update` | `--release`, `--release-manifest-sha256`, `--software-release-url` |
| `uninstall` | `--remove-data`, `--dry-run`, `--yes`, `--json` |
| `doctor` | `--json` |
| `join-token` | |
| `login CONTROL_PLANE_ADMIN_ADDRESS` | `--control-plane-ca-file PATH` |
| `logout` | |
| `api METHOD PATH` | `--data JSON\|@FILE\|-` |
| `api-key create --bypass-sign-in` | `--username NAME \| --create-administrator NAME`, `--name KEY_NAME`, `--lifetime-days N \| --never-expires` |
| `catalog pull @CATALOG DIRECTORY` | `--revision R`, `--delete-local-extras`, `--yes` |
| `catalog push DIRECTORY` | `--catalog @CATALOG`, `--create`, `--dry-run`, `--fail-on-error`, `--fail-on-warning`, `--allow-unreadable-profiles`, `--yes` |
| `recovery show-sign-in` | |
| `recovery sign-in-link` | `--username NAME \| --create-administrator NAME`, `--control-plane-admin-address` |
| `error-reports list`, `error-reports export ID [DESTINATION]` | |
| `version` | |

What changes, and why:

- **`install --release` on an installed control plane with another release is
  refused.** Today it installs that release over the running one, without the database
  update and the automatic rollback `update` gives. The refusal names two paths and no
  other: `onprem-ai-ctl update --release X` to move to another release, or
  `onprem-ai-ctl uninstall --remove-data` then `onprem-ai-ctl install --release X` for a
  specific release with no data, saying that this deletes all of the control plane's
  data. An older release on a database a newer one updated is not offered: it can
  misread records it does not know and bring back fixed vulnerabilities, and
  established products refuse it the same way.
- **`install`'s help text** says the certificate files serve both ports, and replaces
  "release record", "repair" and "provisioner" with "release manifest", "running
  install again" and the words of the task.
- **`uninstall --remove-data`** lists what it removes: the database, the object storage,
  the secrets and the certificates.
- **`login`** names the admin address and the API key in its usage line. The certificate
  authority file becomes the flag `--control-plane-ca-file`, stored with the sign-in and
  read on every command (it was the variable `CONTROL_PLANE_CA_FILE`).
- **`api`'s usage line** says PATH starts with `/api/`.
- **`recovery api-key` becomes `api-key create --bypass-sign-in`.** Making a key is not
  a recovery; the flag says why the command needs root on this machine: it skips
  signing in. The help text says that the key is an ordinary control plane API key with
  the account's rights, usable from anywhere that reaches the admin address, and that
  an account made with `--create-administrator` has no password until one is set.
- **`recovery status` becomes `show-sign-in`**; **`sign-in-link --base-url`** becomes
  `--control-plane-admin-address` (it was read as where the link is sent). The help
  text says `--create-administrator` refuses a name that exists and names
  `--username` instead.
- **`catalog pull` makes the directory match the pulled revision for the
  revision's files.** A file of the revision that you changed is replaced by the
  revision's version, and the pull prints each file it replaced; a file you deleted
  comes back. A file the revision does not hold (a file you added) is kept unless
  `--delete-local-extras` (`--delete` read as deleting the catalog); that deletion is
  the one question a pull asks. `--overwrite` and `--overwrite-local-changes` are
  refused with that reason. `--yes` means "confirm without asking" in both `pull` and
  `push`.
- **`catalog push`:** its help text says at the top that a push removes files on the
  control plane that the directory does not hold. `--allow-invalid` becomes
  `--allow-unreadable-profiles`: a profile that cannot be read and a checker error are
  two concepts and keep two words. "Unreadable" is the checker's own term
  (`readable_profile`, `UnreadableProfileError`), and the help text defines it: a
  profile file that does not parse, two profile files in one directory, a profile file
  at the catalog root, or two directories with one profile id. The help text names the catalog used without
  `--catalog`.
- **`error-reports`** keeps its name; its usage line says these are this program's own
  reports, not the control plane's.

## install.sh

`node | control-plane | uninstall` (no word: both), `--release`,
`--software-release-url`, `--control-plane-gateway-address`,
`--control-plane-admin-address`, `--join-token`,
`--control-plane-root-certificate-sha256`, `--outbound-proxy-url`,
`--outbound-proxy-exceptions`, `--if-installed`, `--yes`; with `uninstall`:
`--remove-data`, `--dry-run`, `--yes`.

## Removed, without aliases

`--control-plane-address`, `-cp`, `--inference-port`, `--control-plane-port`,
`--api-gateway-public-base-url`, `--base-url`, `-v`, `--version` (as an option), `--manifest-sha256`,
`--ca-sha256`, `--https-proxy`, `--no-proxy`, `--host`, `--port`, `--takeover`,
`--action`, `--wipe`, `--install-root`, `--delete`, `--overwrite`,
`--overwrite-local-changes`, `--allow-invalid`,
`--base-url` of `recovery`, the commands `reset`, `recovery status`,
`recovery api-key`, `model-dir show`, and the variable `CONTROL_PLANE_CA_FILE`.

## Decisions

| Ref | Decision |
|---|---|
| G1 | The release URL's default stays `https://license.api.onprem.ai`; the help text says what does not use it. A default that does not read as the license server is decided separately. |
| G2 | The node's observed public address check keeps asking the release URL. With a mirror the Servers page shows the address as not observed, with the reason. |
| L1 | `onprem-ai-ctl install` refuses another release on an installed control plane and names exactly `update`, or `uninstall --remove-data` then `install --release`. |
| M2 | `recovery` keeps `sign-in-link` and `show-sign-in`; the key is `api-key create --bypass-sign-in`. |
| O2 | `onprem-ai-ctl error-reports` keeps its name; the usage line says whose reports. |
| K4 | `--allow-unreadable-profiles`. |
| H4 | Nothing is built: removing a node's model weights stays the control plane's (its `model-weights/remove` route, one weight at a time, reachable with `onprem-ai-ctl api`). The control plane decides which weights a node keeps, so a weight the node removed on its own would come back with the next desired state. |
| H5 | `stop` and `start` stop and start everything the node runs and free the GPUs; the node stays stopped after a restart of the machine until `start`. No maintenance mode. |
| H6 | `update --rollback` goes back to the one older version the node keeps, also after a healthy update. The version directories in the install root are the record: no new file or table. |
| D1 | The inference node listens on no TCP port of its own for its health and status endpoints: a Unix socket in its data directory. vmagent's own listener is off. The metrics relay stays on TCP 127.0.0.1:8430, because the pinned vmagent sends its metrics over TCP only. `onprem-ai-ctl login` therefore always takes the admin address. |
| D2 | The settings keep their names (`api_gateway_public_base_url`, `api_gateway_lan_base_url` in `settings.env`, the database, the API and the Configuration page). They hold URLs with an optional path, which API clients put into their SDK; the installer's `--control-plane-gateway-address HOST[:PORT]` writes the public one as `https://HOST[:PORT]`. |
| D3 | Moving either port after the install is decided separately. |
| D4 | `catalog pull` replaces your changed copies of the catalog's files by default (the catalog is the source); files you added stay unless `--delete-local-extras`. |
| D5 | The stored sign-in keeps its field names, so nobody signs in again after an update. |
| D6 | `stop` disables the service on macOS too, so it stays stopped after a restart; every path that starts it enables it again. |
| D7 | `dev/run-dev.sh` takes `--control-plane-gateway-address` and `--node-replace-running`. |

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

Every final help text is read cold again before the change that ships it; the readings
go into that change's description.

## Phases

One change, one minor release. The account server's install command and the install
command the control plane shows (Servers, Add Inference Node) change in the same
release. The release notes list every renamed and removed flag and command. Before the
release candidate is cut, the install script asks for root only for the steps that need
it.
