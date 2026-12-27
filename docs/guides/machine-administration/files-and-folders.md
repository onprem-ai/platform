---
title: Files and folders on the machine
order: 34
description: Where the platform keeps its files on a Linux machine - your settings, the program, the data and the secrets - who writes each one, what each place promises across releases, and which file to edit for what.
---

## The three places

- `/etc/onprem-ai/` holds what you write: the config files and the certificate authorities. The platform changes them only when you ask for it: a change of an address or a port in the browser or through MCP is written into the control plane's `config.env`. Every release reads the control plane's `config.env`: a setting name of an earlier release keeps working, with a warning that names the new name, and a name the release does not know is skipped with a warning.
- `/opt/onprem-ai/` holds the program and the release. Each install and update replaces it. You edit nothing in it.
- `/var/lib/onprem-ai/` holds the data the platform writes while it runs. It belongs to the release that wrote it: an install takes it up only with that same release, and only an update takes it to another release.

On a Mac the control plane keeps the same three places under `/Users/Shared/onprem-ai/`, a folder Docker Desktop shares with its containers: `settings/control-plane/` for your settings, `control-plane/` for the program and `var/control-plane/` for the data.

What to back up from each place, and how, is in [Backing up and restoring](backup-and-restore.md).

## The control plane

| Folder | What it holds | Who writes it |
|---|---|---|
| `/etc/onprem-ai/control-plane/` | `config.env` and the files it names; `config-help.env` | A new install writes `config.env` when there is none; then only you, by hand or with **Configuration → Network → Network settings**. `onprem-ai-ctl` writes `config-help.env` and keeps it current: do not edit it |
| `/etc/onprem-ai/trusted-certificate-authorities/` | Your own certificate authorities | You |
| `/opt/onprem-ai/control-plane/` | The program `bin/onprem-ai-ctl` (linked as `/usr/local/bin/onprem-ai-ctl`, and `/usr/bin/onprem-ai-ctl` on Linux), the installed release `compose.yaml`, and the release before it, `compose.previous.yaml`, to go back to | Each install and update |
| `/var/lib/onprem-ai/control-plane/` | The generated config files, `machine-identity.generated.env`, `secrets/` (written at the first install and kept; an update adds a secret a newer release needs; see [Secrets](secrets.md)), `tls/` (the certificate files given to the install) and `state/` (the installed release in `state/installed-release/release.json`, each update's progress and log in `state/updates/`) | The install, each start, `config apply` and each update |
| The container engine's volumes | The database, the object storage, the metrics | The platform |

The volumes survive every update, a restart and `docker compose down`. Three of them hold nothing that is lost with them, because the control plane writes them again: `edge-certificates` (the certificates the control plane presents on its two ports), `machine-addresses` (this machine's network addresses, detected at start and every 30 seconds) and the trust bundle built from your certificate authorities at each start.

## The inference node

| Folder | What it holds | Who writes it |
|---|---|---|
| `/etc/onprem-ai/inference-node/` | `config.env` | You |
| `/etc/onprem-ai/trusted-certificate-authorities/` | Your own certificate authorities | You |
| `/opt/onprem-ai/inference-node/` | The installed versions of the node | Each install and update |
| `/var/lib/onprem-ai/inference-node/` | The node's data: its identity, its records, and by default its model weights | The platform |

What the node's data folder holds, its defaults on each system, and how to keep the model weights on another disk is in [Data directories](data-directories.md).

## Which file to edit for what

| You want to | Edit | Then |
|---|---|---|
| Change a setting of the control plane: addresses, ports, proxy, single sign-on, secure cookies, session time, minimum TLS version, catalogs, object storage | `/etc/onprem-ai/control-plane/config.env` (root, mode 0600) | `sudo onprem-ai-ctl config apply` |
| Change a setting of an inference node, for example its proxy | `/etc/onprem-ai/inference-node/config.env` | `sudo onprem-ai-node config apply` |
| Change only addresses and ports of the control plane | Nothing: **Configuration → Network → Network settings** writes the file | Nothing: the change is applied at once |
| Trust your own certificate authority | Add the file to `/etc/onprem-ai/trusted-certificate-authorities/` | As **Trusting your own certificate authority** shows |
| Set the control plane's proxy | `HTTPS_PROXY` and `NO_PROXY` in the control plane's `config.env` | `sudo onprem-ai-ctl config apply` |

Every start applies the control plane's `config.env` too, also after a reboot. A file with a mistake never keeps the control plane down: it starts with the last settings that worked, and `sudo onprem-ai-ctl start` and `sudo onprem-ai-ctl status` show the mistake. Both programs have the same three commands: `config apply` applies the file, `config check` shows what would change, and `config show` shows the settings in effect, where each one comes from, and the edits that are not applied yet.

A setting has one home. What the control plane needs to start and to be reached, and what differs between its machines, is in `config.env`: addresses, ports, the proxy, certificate files, single sign-on from the deployment. The pages change the addresses and ports in this file. Everything else is on the pages of the control plane and kept in its database, one value for all of its machines.

`config.env` holds only the settings you set. A setting that is not in the file has its default. `config-help.env` in the same folder lists every setting with its explanation and an example line: copy a line from there into `config.env`, give it your value, and run `sudo onprem-ai-ctl config apply`.

When `/etc/onprem-ai/control-plane/config.env` does not exist (a machine installed before release 5.7.0), the control plane runs with the settings in effect. When you write the file on such a machine, write every setting into it that is in effect and that you want to keep, because the file is the complete list: `sudo onprem-ai-ctl config show` shows the settings in effect. An update does not start on such a machine while a setting is in effect that the file does not name: the Updates page and `onprem-ai-ctl update` name each setting and the steps to write it into the file. The old path `/etc/onprem-ai/inference-node.env` of the node is still read too.

## Files you never edit

- A file with `.generated` in its name (`config.generated.env`, `backend.generated.env`, `machine-identity.generated.env`) is written by the platform. The next `config apply`, start, install or update replaces the first two. The first install writes `machine-identity.generated.env`, and nothing writes it again: inference nodes know the machine by it. Never edit any of them.
- `.env` and `compose.override.yaml` in `/opt/onprem-ai/control-plane/` are placeholders. Each holds only a comment that points to the config file. Nothing reads them, and anything you write there has no effect.

## Related guides

- [Installing and updating the control plane](../installation/control-plane-installation.md)
- [Installing, updating, moving and removing an inference node](../installation/inference-node-installation.md)
- [Backing up and restoring](backup-and-restore.md)
- [Outbound proxy](../certificates-and-network/outbound-proxy.md)
