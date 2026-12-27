---
title: Installing and updating the control plane
order: 2
description: The one-line install of the control plane, its command line onprem-ai-ctl, what it leaves on the machine, how it updates itself, and how it is removed.
---

## Installing

The control plane needs no GPU and runs in Docker or Podman: on Linux with Docker Engine and its compose plugin (on Rocky Linux and RHEL 10, and on the EL10 cloud images, Docker 29 needs `kernel-modules-extra` for the running kernel: run `dnf install kernel-modules-extra-$(uname -r)`, then `modprobe xt_addrtype`; without it the Docker daemon does not start and its log says "failed to add jump rules to ipv4 NAT table"), on Linux with Podman, or on a Mac with Docker Desktop. On a Podman machine, install the docker command line and Docker's compose program first; they are only clients, run no Docker daemon, and drive Podman through its socket. As root, on Rocky Linux and RHEL:

```sh
dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo
dnf install -y docker-ce-cli docker-compose-plugin
```

The install chooses Podman when Docker does not run and Podman is installed. It starts Podman's API socket itself and opens the control plane's ports in firewalld. Then, as your own user:

```sh
curl -fsSL https://get.onprem.ai/platform | sh                       # the control plane and an inference node
curl -fsSL https://get.onprem.ai/control-plane | sh              # the control plane only
```

For a machine that is an inference node only, copy the command from **Servers**, **Add Inference Node** ([Installing an inference node](inference-node-installation.md)).

The installer runs as your user for the checks and the downloads. Before the steps that need root (installing the control plane, and the inference node with its service account and service definition), it prints what it installs as root and why, and asks for `sudo` once; type your password there. Run as root, it asks for nothing, so `| sudo sh` also works, for scripts that run as root (cloud-init, CI). With no terminal and no root, it stops and asks you to run it as root; with no `sudo` on the machine, it stops and says so.

The control plane runs on x86-64 and on ARM64 machines (an Apple silicon Mac included). The first install downloads about 450 MB and needs about 1 GB of disk, plus room for the database and metrics as they grow; an update downloads only what changed.

Give the control plane at least 4 CPU cores and 8 GB of RAM. When the same machine is also an inference node (the install without a word), add the inference node's RAM: 4 GB for its software, plus the host RAM of the models it runs ([Installing an inference node](inference-node-installation.md), What the machine needs).

On a new machine, the installer installs the release the release server names for a new machine; `--release 5.7.1` installs one exact release instead. `--release` chooses the release of a new installation only. Without a word, the same machine gets the control plane and becomes an inference node connected to it.

### Through a proxy server (optional)

Where the machine reaches the internet only through a proxy server, set it in the usual variables first. `curl`, which downloads the installer, and the installer itself both take it from the shell:

```sh
export HTTPS_PROXY=http://proxy.example.com:3128
export NO_PROXY=10.0.0.0/8,.corp.example.com
curl -fsSL https://get.onprem.ai/control-plane | sh
```

`NO_PROXY` lists the destinations the machine reaches without the proxy.

The install writes the proxy into `/etc/onprem-ai/control-plane/config.env`, and every later run and update reads it there. To change it later, edit `HTTPS_PROXY` and `NO_PROXY` in that file and run `sudo onprem-ai-ctl config apply`. Docker or Podman needs its own proxy setting for the image downloads, and a proxy that inspects TLS needs its certificate authority on the machine before the install. The guide [Outbound proxy](../certificates-and-network/outbound-proxy.md) shows every step in order, who does what, the checks, and what to do when a connection fails.

### Settings at the install (optional)

The addresses, the ports and your own certificate files are options of the install. For example, the web pages on another port:

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --admin-https-port 8443
```

| Option | Setting | What it is | Default |
|---|---|---|---|
| `--api-address HOST` | `API_ADDRESS` | The address API clients use: a host name or an IP address, without `https://` and without a port | This machine's own addresses, which are detected |
| `--api-https-port PORT` | `API_HTTPS_PORT` | The port for API clients and inference nodes | 443 |
| `--api-tls-mode allow-http` | `API_TLS_MODE` | The API answers over plain HTTP too, without encryption (see **Plain HTTP for API clients that cannot use HTTPS**) | `https-only` |
| `--api-http-port PORT` | `API_HTTP_PORT` | The port for plain HTTP. It opens only with `--api-tls-mode allow-http` | 80 |
| `--node-connect-address HOST` | `NODE_CONNECT_ADDRESS` | The address inference nodes connect to | This machine's own address, which is detected |
| `--node-connect-https-port PORT` | `NODE_CONNECT_HTTPS_PORT` | A port of its own for inference nodes, for example to open it to another network than the API | The same port as the API |
| `--admin-address HOST` | `ADMIN_ADDRESS` | The address of the user interface, the control plane's API and MCP, in every link the control plane makes | The API address, else this machine's own |
| `--admin-https-port PORT` | `ADMIN_HTTPS_PORT` | The port of the user interface, the control plane's API and MCP | 3443 |
| `--tls-certificate-file PATH`, `--tls-private-key-file PATH` | `TLS_CERTIFICATE_FILE`, `TLS_PRIVATE_KEY_FILE` | Your own certificate (see **Your own certificate from files on the machine**) | A certificate the control plane makes itself |

A new install writes them into `/etc/onprem-ai/control-plane/config.env`, the only place where the settings of this machine are. A file that exists is read and never changed by an install, and an option that differs from it is refused.

For an unattended install, write that file first, with every setting you want, and then run the install without options. `/etc/onprem-ai/control-plane/config-help.env`, which every install writes, lists every setting with its explanation and an example.

### Changing a setting later

The addresses and ports can be changed in the browser: open **Configuration → Network → Network settings** and choose **Change**. An agent does the same through MCP. See **Changing addresses and ports in the browser** below.

Every setting can be changed on the machine. Edit `/etc/onprem-ai/control-plane/config.env`, then run:

```sh
sudo onprem-ai-ctl config apply
```

It checks the whole file first and names the line and the fix of a mistake. It then starts the services whose settings changed again and waits until they are healthy. When the control plane does not become healthy with the new settings, it runs again with the previous ones, and the command says why. `sudo onprem-ai-ctl config check` shows what would change and changes nothing; `sudo onprem-ai-ctl config show` shows every setting in effect, where it comes from, and the edits that are not applied yet.

Every start of the control plane applies the file too: `sudo onprem-ai-ctl start`, `restart`, and the start after a reboot. A file with a mistake never keeps the control plane down: it starts with the last settings that worked, and `start` and `sudo onprem-ai-ctl status` show the mistake.

### Changing addresses and ports in the browser

**Configuration → Network → Network settings** shows the addresses and ports of each control plane machine. **Change** opens them for editing. The new values are saved in `/etc/onprem-ai/control-plane/config.env` on that machine, the same file you edit by hand, and applied at once.

- **The control plane restarts** and is away for about a minute. The page waits and shows how the change ended.
- **A change that does not work is taken back.** When the control plane does not become healthy with the new settings, it runs again with the ones before, and the page says why. A port that another program uses is refused before anything restarts.
- **Inference nodes move to a new port by themselves** (see **Changing the port that inference nodes use**). API clients do not: give their users the new URL.
- **After a change of the web UI's port, the previous port stays open** until somebody has signed in on the new one. So a firewall that blocks the new port does not lock you out. Give agents and scripts the new port before that.
- **Edits of the file that nobody applied yet** are shown on the card. A change applies them too, so the page asks you first.
- **With several machines,** choose which ones to change. They change one after the other. When one fails, the ones after it stay as they are.

When a tool such as Ansible writes `config.env`, change the settings there: the tool writes over a change made in the browser. A Mac has no service that makes the change: edit the file and run `sudo onprem-ai-ctl config apply`.

### What the installer does

The installer downloads the release's command line, `onprem-ai-ctl`, checks it against the release's published record, and hands over to it: `onprem-ai-ctl install` checks every file it downloads the same way, generates the secrets on the first install (see **Secrets**), starts the control plane, waits until every part of it reports healthy, and places itself on the machine, linked as `onprem-ai-ctl`. It ends with the address to open; the first visit creates the first administrator.

Running it again on an installed machine repairs the installation: it puts the installed release back and starts it, keeping every setting, secret and piece of data. On the machine, `sudo onprem-ai-ctl install` does the same. The same holds where an uninstall kept the data: the install puts back the release that wrote it. It refuses another release there: to move on, update the control plane (see **Updating from the Updates page**), one step at a time.

## The command line on the machine

The control plane's machine has its command line, `onprem-ai-ctl`, installed and updated with it. It starts, stops, checks, updates and removes the control plane, also when the pages cannot be reached. Every command is in [The command line (onprem-ai-ctl)](../automation/command-line.md).

## How the control plane is kept running

The systemd unit `onprem-ai-control-plane.service` keeps the installed release running; `install` and `start` enable it. At every boot it starts the control plane, every part after the ones it needs. Every 30 seconds it checks each part:

- a part that stopped, or whose container was removed, is started again; when several parts are down (after the container engine restarted, for example), the whole control plane is started once, in order;
- a part that stays unhealthy for 3 minutes is restarted when it keeps no data (the web pages, the API, the API gateway, the edge proxy), but not while a part it needs is unhealthy;
- the database, the object storage, the metrics store and Redis are not restarted for their health, because a restart in the middle of a write can lose the newest data: they are reported, and they become healthy when the cause is fixed (free disk space, for example);
- a part that crashes again and again is reported.

The first failed start of a part writes an error report. The report keeps what every part said at that moment: the list of the parts and each part's last log lines, with passwords and keys removed. `sudo onprem-ai-ctl start` and the install write the same report when the control plane does not become healthy. The first 5 reports of a part that keeps failing hold the logs; the later ones repeat the message without them. Only the newest 5 error reports on the machine keep their log files: an older report keeps its message, and its `files-left-out.txt` names each file it no longer holds. After 3 starts in 15 minutes, the part is started again only after 15 minutes, then once every hour, until it stays healthy. An update that stopped half way (the machine lost power, for example) is closed as failed, and the release that ran before it is put back before anything starts.

It downloads nothing. When nothing of the control plane runs, as at a boot, it applies the config file, as every start does. When it repairs a part of a running control plane, it does not take your edits. It waits while an update, `install`, `start` or `stop` runs. After `sudo onprem-ai-ctl stop` it starts nothing until `sudo onprem-ai-ctl start`, also after a reboot. A part stopped by hand with `docker stop` is started again at the next check: stop the whole control plane with `onprem-ai-ctl stop` instead. At shutdown, the database gets its full shutdown time (60 seconds) to finish writing, on Docker and on Podman. On Docker a second unit, `onprem-ai-control-plane-shutdown.service`, also stops the parts in order, those that use the database first. On Podman, the system stops all parts at the same moment, each with its own shutdown time.

Each part's log is limited to 150 MB on Docker (three files of 50 MB) and 50 MB on Podman, so no part fills the disk; `docker compose logs` shows it, not the system journal.

`sudo onprem-ai-ctl status` shows the last automatic actions, `journalctl -u onprem-ai-control-plane` every one of them, and `sudo onprem-ai-ctl error-reports list` their error reports. A Mac has no systemd: run `sudo onprem-ai-ctl start` after each restart of the Mac or of Docker Desktop.

## What is on the machine

Your settings are in `/etc/onprem-ai/control-plane/config.env`: edit it, then run `sudo onprem-ai-ctl config apply`. Every other folder the control plane uses, who writes it and what it promises across releases is in [Files and folders on the machine](../machine-administration/files-and-folders.md), and what to back up is in [Backing up and restoring](../machine-administration/backup-and-restore.md). The control plane's certificates name this machine's network addresses and follow them when they change, so a new address needs no reinstall.

A machine that was installed before `config.env` existed has no such file, and its settings are in the generated files. From the moment `config.env` exists, it is the only source of the settings: a setting that it does not name gets its default. So when you create the file on such a machine, write into it every setting in effect that you want to keep. `sudo onprem-ai-ctl config show` lists them.

## What is reachable from the network

Two ports, both HTTPS, and nothing else unless you open another one below (TLS 1.2 and 1.3 by default; see **Minimum TLS version** below):

| Port | What answers |
|---|---|
| 443 (`API_HTTPS_PORT`, the inference port) | The models' OpenAI- and Anthropic-compatible API at `https://<this machine>/v1/...`, and every inference node connection: joining, the connection to the control plane, model traffic and metrics. With `NODE_CONNECT_HTTPS_PORT` set, inference nodes use that port instead, and this one refuses them |
| 3443 (`ADMIN_HTTPS_PORT`, the control plane port) | The user interface, the control plane's API and MCP, at `https://<this machine>:3443` |

Inference nodes need to reach port 443 only (or the port in `NODE_CONNECT_HTTPS_PORT`). The control plane port can be limited to the networks your administrators use. To use other port numbers, for example when another program uses 443 or 3443, change them under **Configuration → Network → Network settings**, or name them in `/etc/onprem-ai/control-plane/config.env` (for example `API_HTTPS_PORT=8443` and `ADMIN_HTTPS_PORT=9443`) and run `sudo onprem-ai-ctl config apply`. At a new install, give them as options (see **Settings at the install**). Inference nodes and API clients use this machine's own network address unless you name another one (see **The address inference nodes and API clients use**). This machine listens on these ports, so a router in front of it must forward each port unchanged.

### Changing the port that inference nodes use

Inference nodes use `API_HTTPS_PORT`, or `NODE_CONNECT_HTTPS_PORT` when it is set. Change either under **Configuration → Network → Network settings**, or in `config.env` with `sudo onprem-ai-ctl config apply`:

- **Connected inference nodes move to the new port by themselves.** The previous port stays open until every inference node uses the new one, and then closes. Allow both ports in your firewall during that time.
- **An inference node that is offline is waited for.** The command, `onprem-ai-ctl status` and **Configuration → Network → Inference node endpoints** name each one and why it has not moved. When one does not come back, remove it on the **Servers** page, or choose **Finish without them** on the Configuration page.
- **An inference node that was left behind** needs the new address and port once, on its own machine: `sudo onprem-ai-node connect --control-plane-addresses <address>:<port>`. It keeps its models and its data. See **When the control plane has another address** in [Installing an inference node](inference-node-installation.md).
- **API clients do not move by themselves.** When you change `API_HTTPS_PORT`, give their users the new URL.

The same happens when you edit the file while the control plane is stopped and then start it.

How long it takes when every inference node is connected:

| Step | Time |
|---|---|
| The control plane restarts with the new port. Both ports are open then. | about a minute |
| Every connected inference node checks the new port and moves to it. | about a minute |
| The previous port closes. | 2 to 4 minutes after the last inference node moved |

**Configuration → Network → Network settings** shows these steps under **In transition**: where each one is, its target, what it waits for, and what you must do, if anything. An agent reads the same over MCP: `config_read`, operation `network_settings`, field `transition`. When it is empty, the change is complete.

So keep both ports open in your firewall for about 6 minutes. While an inference node is offline there is no limit: the previous port stays open until that inference node has moved, you remove it, or you choose **Finish without them**. The previous port then closes 2 to 4 minutes later.

### Changing the IP address of the control plane's machine

Inference nodes learn a new address from the control plane, so they must still reach it on the old one. Keep both addresses on the machine for a few minutes:

1. Give the machine the new address and keep the old one.
2. Set the address for inference nodes to the new one: `NODE_CONNECT_ADDRESS`, under **Configuration → Network → Network settings** or in `config.env`. The control plane is away for some seconds.
3. Wait until **In transition** under **Configuration → Network → Network settings** says **Nothing**. That takes about a minute when every inference node is connected. An offline inference node is waited for.
4. Remove the old address from the machine.
5. Give the users of the API and of the web UI the new address. When `API_ADDRESS` or `ADMIN_ADDRESS` names the old one, change it too.

**When the old address is gone at once,** the inference nodes lose the control plane and cannot learn the new address. The control plane finds its new address and names it in its certificates within about a minute. Then run this once on each inference node: `sudo onprem-ai-node connect --control-plane-addresses <new address>`. It keeps its models and its data.

**With a DNS name** in `NODE_CONNECT_ADDRESS`, point the name to the new address. The inference nodes then connect again by themselves, within about a minute.

Both ports present certificates from the control plane's own root certificate, naming every IP address of this machine and the addresses its config file names, so everything works with plain IP addresses. Inference nodes check that the certificate names the address in their install command: a DNS name, or an address the machine does not have itself, is in the certificate when `NODE_CONNECT_ADDRESS` names it, or when you add it under Configuration → Security → Certificates, **Edit names**. Your browser warns about the certificate until you install the root certificate (Configuration → Security → Certificates, Download Root CA; see the guide **Trusting the control plane in your browser**). The database, the object storage and the metrics store are not reachable from outside the machine.

The user interface and the inference API can present your own certificate instead, from your company's or a public certificate authority: upload it under Configuration → Security → Certificates, or hand it to the installer as files (next section). Inference nodes connect to the inference port too, so the certificate there must name the address in every inference node's install command, and come from a certificate authority the inference node's machine trusts.

### Plain HTTP for API clients that cannot use HTTPS

Some API clients cannot use HTTPS, or cannot be told to trust the control plane's certificate. For them, the models' API can also answer over plain HTTP, on a port of its own. It is off by default.

**Nothing on this port is encrypted.** Everyone on the network between the client and this machine can read the API keys, the prompts and the answers. Use it only in a network you trust. When the client can use HTTPS, install the root certificate on it instead (see [Trusting the control plane in your browser](../certificates-and-network/browser-certificate-trust.md)).

1. In `/etc/onprem-ai/control-plane/config.env`, set `API_TLS_MODE=allow-http`. The port is 80. For another one, add it: `API_HTTP_PORT=8080`. The port alone opens nothing.
2. Run `sudo onprem-ai-ctl config apply`.
3. Give the API clients the address, for example `http://192.0.2.10:8080/v1`. The **APIs** page shows it under **Plain HTTP (not encrypted)**. The API keys are the same.

The same two settings are under **Configuration → Network → Network settings**.

HTTPS stays on, and nothing is redirected to it. The port serves the models' API only: no user interface, no control plane API, no MCP, and no inference node connects through it. When another program uses the port, the command names that program and changes nothing. To switch plain HTTP off, set `API_TLS_MODE=https-only` or remove the line, and run the command again. Switching it on or off, or changing its port, stops no model and disconnects no inference node.

### Minimum TLS version

Each port accepts TLS 1.2 and TLS 1.3 by default. Every client that can speak TLS 1.3 (browsers, curl, current SDKs) uses it; TLS 1.2 is there for reverse proxies, older SDKs and corporate middleboxes that cannot, and it is limited to modern encryption (no older cipher suites). Inference nodes always use TLS 1.3, whatever this says.

To refuse TLS 1.2 on a port, choose **TLS 1.3 only** under Configuration → Security → Certificates, **Minimum TLS version**, separately for the inference port and the control plane port. It takes effect within 30 seconds, without a restart. A reverse proxy in front of this control plane that answers its clients with `502 Bad Gateway` while the control plane runs is often one that cannot speak TLS 1.3 to it: keep that port at TLS 1.2.

To fix the value from the deployment instead, set `API_MINIMUM_TLS_VERSION` or `ADMIN_MINIMUM_TLS_VERSION` to `1.2` or `1.3` in `/etc/onprem-ai/control-plane/config.env` and run `sudo onprem-ai-ctl config apply`. The page then shows that port's value read-only, with the variable that sets it. Any other value is refused, and nothing changes.

### Behind a shared router

Several control planes can share one public address behind a router that forwards each connection, still encrypted, by the name it was dialled with: each control plane has its own DNS name (add it under **Edit names**), and the router sends that name's connections to that control plane's ports. The control plane works behind such a router as it is. To see each client's and inference node's own address instead of the router's (in the audit log and on the **Servers** page), set the router to send the PROXY protocol header and name its addresses in `/etc/onprem-ai/control-plane/config.env`:

```sh
API_TRUSTED_PROXY_ADDRESSES=192.0.2.5,198.51.100.0/24
ADMIN_TRUSTED_PROXY_ADDRESSES=192.0.2.5,198.51.100.0/24
```

`API_TRUSTED_PROXY_ADDRESSES` is for every port of the API and of inference nodes: `API_HTTPS_PORT`, `NODE_CONNECT_HTTPS_PORT` and the plain HTTP port. Set only the ports the router sends the header to. A router may front one port and not the other: for example the inference API public through the router, and the user interface reached directly from your administrators' network. A port cannot take both: once its setting is set, every connection to it must come through the router.

IP addresses or ranges, separated by commas or spaces; empty by default. To trust any address, write `0.0.0.0/0,::/0`: then any machine that can reach that port directly can claim any client address, so use it only when nothing but the router can reach that port (a firewall that lets only the router in). Then run `sudo onprem-ai-ctl config apply`. Once set, that port accepts connections only through the router (each must start with the PROXY protocol header), and the address in that header is believed only from the addresses you named. A value that is not an IP address or a range is refused, and nothing changes. The port numbers stay the same.

## Your own certificate from files on the machine

A machine set up by a provisioner (Ansible, cloud-init, Terraform, a Vault agent, cert-manager on the host) often has its certificate as files already. Name them when you install:

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh -s -- \
  --tls-certificate-file /etc/pki/onprem-ai/fullchain.pem --tls-private-key-file /etc/pki/onprem-ai/privkey.pem
```

On a machine where the control plane is installed, set `TLS_CERTIFICATE_FILE` and `TLS_PRIVATE_KEY_FILE` in `/etc/onprem-ai/control-plane/config.env`, then run `sudo onprem-ai-ctl config apply`. The guide **Certificates from files on the machine** says what the files must hold, how the control plane follows renewals, and how to take over from the Configuration page.

## Your own certificate authorities

The control plane trusts the public certificate authorities and the machine's own trust store: when your company's certificate authority is in the machine's trust store, which is usual, it needs no step. For a certificate authority that only the platform should trust, or on a Mac, the machine's folder `/etc/onprem-ai/trusted-certificate-authorities/` (on a Mac: `/Users/Shared/onprem-ai/trusted-certificate-authorities/`) adds to them. The control plane reads both at each start: after a change, run `sudo onprem-ai-ctl restart`.

The guide [Trusting your own certificate authority](../certificates-and-network/trusting-your-own-certificate-authority.md) shows how to check the trust store, how to add a certificate authority to it or to the folder, the rules for the folder's files, the checks, and every other place a certificate authority goes: each inference node machine, the image downloads and the browsers.

## The address inference nodes and API clients use

Without a choice, the control plane detects this machine's own network addresses and gives them to inference nodes and API clients, on port 443. A machine reached through a router or a DNS name names that address when it installs:

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh -s -- \
  --api-address platform.example.com --node-connect-address platform.example.com
```

The settings are in `/etc/onprem-ai/control-plane/config.env` on that machine, and belong to that machine only: a control plane on several machines has them on each. To change one later, use **Configuration → Network → Network settings**, or edit the file and run `sudo onprem-ai-ctl config apply`.

- `API_ADDRESS` is the address API clients use. Every example the control plane shows, on the **APIs** page and beside each model, uses `https://` and this address. Without it, they use this machine's own network address. The machine's own addresses are always shown too. API clients write an IPv6 address in brackets: `https://[fd00::10]/v1`.
- `NODE_CONNECT_ADDRESS` is the address inference nodes connect to on this machine. Every connected inference node learns a changed address by itself. Changing the API clients' address moves no inference node.
- `ADMIN_ADDRESS` is the address of the user interface, the control plane's API and MCP, on port 3443 (`ADMIN_HTTPS_PORT` names another). Sign-in links and other links to the pages use it. Without it, they use `API_ADDRESS`.

**Configuration → Network** shows the addresses of every control plane machine, and changes them.

## Updating from the Updates page

The **Control plane software** section of the Updates page shows the version running and the release offered. The release server names it: the control plane's next step, stable or, when you chose release candidates on the Configuration page, a candidate. A control plane never skips a minor release, so reaching the newest release can take several updates: after each one, the page offers the next step. When an inference node is too far behind for the next step (more than 3 minor releases behind the control plane after it), no release is offered, and the reason names the inference nodes to update first. The page asks the release server each time it opens; when the release server cannot be reached, no update is offered and the page says why.

**Update to** starts the update. The control plane:

1. downloads the new release while it keeps serving;
2. saves the database into `state/database-dumps/` on the machine (the newest three saves are kept), then updates the database, still serving;
3. switches over: the page and the API are unavailable for about a minute, while inference nodes and the models they serve keep running;
4. checks the new version reports healthy.

The page follows the update and shows the new version when it is done. If the new version does not become healthy, the control plane **goes back to the previous version on its own**, with the database put back to how it was before the update, and says so in **Recent updates**: the previous version cannot run on a database the new version updated. The whole database is put back, so a later update that brings the same database change again starts from a clean state. An update that failed in a way you cannot fix carries an error report; send its id to support. Before the control plane goes back, it keeps what every part of the new version said, in `state/updates/<update id>/failed-start/` on the machine: `services.txt` lists the parts and names the ones that were not healthy, and `service-<name>.log` holds one part's last log lines, with passwords and keys removed. The update's log names the folder. The newest 5 of these folders are kept, and the update's log names each one it removes.

An update that stops before it saves the database (a download the network broke, for example) changes nothing: start it again.

An update that does not finish at all, because the machine restarted or the update was ended, is closed the next time the control plane starts on the machine, or when you start the next update. The previous version is put back when the update had switched, and the database is put back from the update's save when its database update had started. **Recent updates** says what happened; start the update again.

If the database cannot be put back (the save is missing or the database refuses it), the control plane stays stopped rather than start the previous version on a database it cannot use, and the message names the save. Restore it as **Backing up and restoring** says, then run `sudo onprem-ai-ctl start`.

On the machine, `sudo onprem-ai-ctl update` runs the same update, for when the page cannot be reached: it asks the release server and takes the one step it names. Run it again for the next step. No command updates the control plane to a release you choose. Every update replaces `onprem-ai-ctl` with the release's, and a rollback puts the previous one back.

### When the page says it cannot update itself

A control plane that was not installed with the one-line installer (a development machine, or one you run with your own compose file) cannot update itself from the page, and the section says so. Update it the way it was installed.

### When the control plane does not come back

If neither the new nor the previous version comes back, run `sudo onprem-ai-ctl doctor` on the machine to see which part does not, then `sudo onprem-ai-ctl start` to start the installed release, `sudo onprem-ai-ctl install` to put it back and start it, or `sudo onprem-ai-ctl update` to take the step the release server names. All three keep the settings and the data.

## Removing the control plane

```sh
sudo onprem-ai-ctl uninstall
```

It shows what it is going to remove and asks you to type the machine's name. It stops the control plane and removes its containers and its release files. It keeps the data: the database, the object storage and the metrics, the secrets, the settings, the certificate files, the container images, the record of the installed release (`state/installed-release/release.json`) and `onprem-ai-ctl` itself. `sudo onprem-ai-ctl install` later comes back as the same control plane, at the release that wrote the data, with its accounts, inference nodes and history.

`--remove-data` removes all of it as well, `onprem-ai-ctl` included. It cannot be undone: an install afterwards is a new control plane with a new root certificate, so the inference nodes that joined this control plane can no longer connect, and each one must be connected to another control plane (`sudo onprem-ai-node connect`, see **Installing an inference node**) or removed. `--dry-run` shows what would be removed and changes nothing; `--yes` does not ask, for scripts. An inference node on the same machine is removed with its own command, `sudo onprem-ai-node uninstall`.
