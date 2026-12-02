# Control plane configuration: one config file per machine

Status: decided (2026-11-22, revised 2026-11-23), ready for review as
a proposal. Nothing is implemented. Seven rounds of cold reads shaped the design (see
"The cold reads"). The revision of 2026-11-23 adds the file layout by the Filesystem
Hierarchy Standard, the config schema (JSON Schema), permanent redirects for old
names, the `.generated` naming rule, warnings for unknown names, the complete inventory
of today's variables, and the step plan ("Step 1"). This document owns where an administrator sets the control plane's settings
on a machine, how a change is applied, and what an update does to them. The inference
node's config file is described only where the two must line up.

The file layout as built (paths, owners, modes, and what each folder promises across
releases) is in
[../architecture/control-plane-file-layout.md](../architecture/control-plane-file-layout.md);
where "The file layout" below differs from it, that page describes the current state.

## Why

An administrator who sets up a control plane today meets four files in
`/opt/onprem-ai/control-plane/` and five ways to set a value:

| Value | Lives in | Set by | Changed by |
|---|---|---|---|
| `HTTPS_PROXY`, `NO_PROXY` | `.env` | `install --outbound-proxy-url`, `--outbound-proxy-exceptions` | running the install again |
| `CONTROL_PLANE_PORT` | `.env` | `install --control-plane-admin-address` | running the install again |
| `INFERENCE_PORT` | `.env` | `install --control-plane-gateway-address`, first install | nothing: "no command moves the port" |
| `DISTRIBUTION_BASE_URL` | `.env` | `install --software-release-url` | running the install again |
| TLS certificate files | copied to `tls/`, paths in `tls/source-paths.env` | `install --tls-certificate-file`, `--tls-private-key-file`, or the variables `TLS_CERTIFICATE_FILE`, `TLS_PRIVATE_KEY_FILE` | running the install again, or writing into `tls/` as uid 1000 |
| container engine | `.env` (`CONTAINER_ENGINE`) | `install --container-engine`, first install | nothing |
| `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT`, `_CONTROL_PLANE_PORT` | `.env` | a hand edit | the edit, then `docker compose up -d` |
| `UPDATE_JOB_EXTRA_HOSTS` | `.env` | a hand edit | the edit; the services' own host entries go into `compose.override.yaml` |
| `MINIMUM_TLS_VERSION_*`, `LOGIN_METHODS`, `OIDC_*`, `PROVISIONED_CONTROL_PLANE_API_KEY_*` | `settings.env` | a hand edit | the edit, then running the install again |
| `API_GATEWAY_PUBLIC_BASE_URL`, `CONTROL_PLANE_ADDRESS` | `settings.env`, read once | `install --control-plane-gateway-address`, first install | the Configuration page; the file's line stays and is never read again |
| `DATABASE_URL` (with the generated password, which is also `secrets/postgres_password`) | `settings.env` | the platform | never |
| `CONTROL_PLANE_NODE_ID` | `fixed-at-install.env` | the platform | never |
| install directory, engine socket, trust store paths | `.env` | the platform, every run | never |

What goes wrong, from the code and from cold reads of the file layout:

- **No file has one owner.** `.env` is rewritten by every install run and also holds
  three hand-edited values the run carries over (`KeepMachineValues`). `settings.env`
  holds a generated password and is also where the guides tell an administrator to add
  single sign-on settings. Readers called the names back to front: the hidden file holds
  the administrator's choices, the file named "settings" holds a generated secret.
- **Docker habit leads to the wrong file.** Readers put their changes into
  `compose.override.yaml`. The installer writes that file with a notice that says not to.
- **The only apply path is the install command.** The guides document it as restarting
  the control plane. Configuration management that runs it on every pass cannot tell
  "nothing changed" from "changed".
- **Two values are seeds.** A line in `settings.env` that was read once and is ignored
  from then on looks like the value in effect and is not.
- **The inference port and the container engine cannot be changed**, and the inference
  port's name does not say that inference nodes dial it: readers could not choose
  between `INFERENCE_PORT` and `CONTROL_PLANE_PORT`.
- **Two facts are stored twice**: the database password (`settings.env` and `secrets/`),
  and the certificate files' paths (`tls/source-paths.env`, and the administrator's own
  tooling).
- **The inference node already does it the usual way**: `/etc/onprem-ai/inference-node.env`,
  a systemd `EnvironmentFile`, "change a value, then restart the service".

## Decisions

1. **One config file per machine and part: `/etc/onprem-ai/control-plane/config.env`**
   (the inference node: `/etc/onprem-ai/inference-node/config.env`; macOS: see "The
   file layout"). It holds every choice an administrator makes for the control plane on
   that machine, and nothing else. `KEY=value` lines, root, mode 0600. The folder also
   holds the files those lines name (a single sign-on client secret, an API key
   digest).
2. **The administrator is its only writer.** Only `onprem-ai-ctl install` ever creates
   the file, and only when none exists. Nothing changes one that exists: no update, no
   `apply`, no install flag, no page.
3. **The file layout follows the Filesystem Hierarchy Standard** (see "The file
   layout"): `/etc/onprem-ai/` holds only what the administrator writes,
   `/opt/onprem-ai/` holds the programs and the release, `/var/lib/onprem-ai/` holds
   the platform's data. Every env file the platform generates has `.generated` in its
   name: the applied settings are `/var/lib/onprem-ai/control-plane/config.generated.env`.
   In `/opt/onprem-ai/control-plane/`, `.env` and `compose.override.yaml` stay as files
   that hold only a comment pointing to the config file, because Docker Compose reads
   both by itself when someone runs it by hand in that folder.
4. **One command applies the file: `sudo onprem-ai-ctl apply`.** It checks the whole
   file first; a file with a mistake changes nothing. An unchanged file restarts
   nothing. A changed setting restarts only the services that use it. Settings that
   failed are remembered: while one is still in the file, apply refuses and names
   it. `--dry-run`
   previews; `--json` and the exit code say what happened. Only `apply`, `restart` and
   `install` read the file: a reboot and `onprem-ai-ctl start` keep the settings in
   effect, so no setting changes at a time nobody chose (D12, decided).
5. **One precedence rule, no seeds.** A setting set in the file is fixed by the file:
   the Configuration page shows it read-only and names the file. A setting that is not
   in the file is chosen on the Configuration page (or has its default). No line is read
   once and then ignored.
6. **Names say who dials what: four port settings on two listeners.**
   `INFERENCE_NODES_PORT` and `INFERENCE_API_PORT` (today one, `INFERENCE_PORT`),
   `ADMIN_UI_PORT` and `ADMIN_API_PORT` (today one, `CONTROL_PLANE_PORT`). Either
   line of a pair may be set alone and the other follows it; both set to different
   values is refused, because each pair is one listener. Settings that exist per port carry the same four
   prefixes and the same rule. Both listeners can be moved at any time, each with one
   line. (Decided after round three.)
7. **The container engine is not a setting.** It is chosen by the first install and
   recorded with the machine's identity in `machine-identity.generated.env` (today
   `machine.env`), because the data lives in that engine's volumes. The file is written
   once and never again, and it must be backed up. It is in `/var/lib` (D27).
8. **Two files on a machine that runs both parts**, `control-plane/settings.env` and
   `inference-node/settings.env`, with the same names for the same things. No shared
   third file. The inference node's file moves from `/etc/onprem-ai/inference-node.env`;
   the old path keeps working through a redirect.
9. **The install flags stay for the first install.** The install writes the settings
   file last, once the control plane is healthy, so a failed first install leaves no
   file and can be run again with corrected flags. On a machine that has the file, a
   flag that names another value is refused.
10. **A renewed certificate needs no command.** The control plane follows the two files
    the settings name.
11. **An installed machine moves its values once**, at its next update.
12. **Old names are redirects, for good.** A name of an earlier release keeps working
    in the config file, read as its new name, with a warning that names the new
    name, like an old URL that redirects. There is no end release. (An exception
    to the no-alias rule of `CLAUDE.md`, for this file only.)
13. **Two words for two proxies.** "Outbound proxy" is the proxy the control plane's
    own connections leave through (`HTTPS_PROXY`). "Inbound proxy" is a proxy in front
    that clients arrive through (`*_PROXY_PROTOCOL_FROM`). "Load balancer" is not used
    for it: the platform balances load across a model's replicas itself, and the word
    is taken.
14. **One config schema of every setting, in JSON Schema** (see "The config schema").
    The loaders of every component, the commented config file, the compose variable
    list and the guide's settings table are generated from it; a test refuses reading a
    variable anywhere else. Every setting a guide documents is in the config schema and in
    the file.
15. **An unknown name warns and does not fail.** `apply` and `doctor` name the line and
    the closest known name ("did you mean `HTTPS_PROXY`?"), and the rest of the file is
    applied.
16. **The proxy variables in every usual spelling**: `HTTPS_PROXY`, `HTTP_PROXY`,
    `NO_PROXY`, `ALL_PROXY`, upper and lower case, passed on to the containers.
17. **Step 1 ships first** (see "Step 1"): the new files and folders, the current
    variable names unchanged in the new file, the proxy variables, the config schema, a
    simple `apply`, `doctor`, and the guide "Files and folders on the machine". The
    renames and the rest follow.

## The config file

The file as the first install writes it. A setting an install option gave is a line;
every other setting is a commented example with its default, so the file is also the
list of what can be set. With no option, every line is a comment, the four port lines
included: an active `INFERENCE_NODES_PORT=443` would make "set only
`INFERENCE_API_PORT`" a refused pair, which the last cold reads walked into. This is
excerpt E1 of the cold reads.

```sh
# /etc/onprem-ai/control-plane/config.env
#
# The settings of the onprem.ai control plane on this machine.
#
# This file is yours. The platform reads it and never changes it: no update, no
# command, no page of the control plane writes here. This folder is the only
# place you write for the control plane on this machine: nothing in
# /opt/onprem-ai/control-plane (the programs) or /var/lib/onprem-ai/control-plane
# (the platform's data) is yours to edit. Settings that are not in this file are
# chosen on the control plane's Configuration page. The settings in effect are in
# /var/lib/onprem-ai/control-plane/config.generated.env.
#
# To change a setting, edit this file, then run:
#     sudo onprem-ai-ctl apply
# (not systemctl reload: applying a setting restarts the services that use it)
# It checks the whole file first. A file with a mistake changes nothing: the
# control plane keeps running with the settings it had, and the command names
# the line and the fix. A file without changes restarts nothing. A changed
# setting restarts only the services that use it, and the command names them.
# An edit takes effect only when you run apply (or onprem-ai-ctl restart,
# which stops and starts every service). A reboot, onprem-ai-ctl start, an
# update and systemctl restart onprem-ai-control-plane do not read this file:
# they keep the settings in effect. doctor shows edits that wait.
#
# To see every setting in effect, where it comes from, and every mistake in
# this file:
#     sudo onprem-ai-ctl doctor
#
# Format: the same syntax as a systemd EnvironmentFile (man systemd.exec).
# NAME=value, one per line; spaces around "=" are allowed and dropped; a
# value may stand in double or single quotes; a line that starts with "#" or
# ";" is a comment; $VARIABLES are not expanded; there are no comments after
# a value (everything after "=" is the value).
# Only the syntax is systemd's. This file is not an EnvironmentFile of the
# systemd unit: systemd never reads it. onprem-ai-ctl reads it, at apply,
# restart and install.
# Two differences:
#   - systemd skips a line it cannot use (a line without "=", a name it does
#     not accept) without a word. Here such a line is skipped too, but apply
#     and doctor warn and name the line; a name this release does not know
#     gets the closest known name ("did you mean HTTPS_PROXY?"). The rest of
#     the file is applied.
#   - systemd takes the last of a name that is set twice. Here a name set
#     twice is refused, because nothing says which value you mean.
# Names of earlier releases keep working, for good, like a redirect: apply and
# doctor warn and name the new name. An old name and its new name with
# different values are refused.
#   Old name                                    Read as
#   INFERENCE_PORT                              INFERENCE_NODES_PORT
#   CONTROL_PLANE_PORT                          ADMIN_UI_PORT
#   CONTROL_PLANE_ADDRESS                       ADVERTISED_ADDRESS_FOR_INFERENCE_NODES
#   API_GATEWAY_PUBLIC_BASE_URL                 INFERENCE_API_PUBLIC_BASE_URL
#   DISTRIBUTION_BASE_URL                       SOFTWARE_RELEASE_URL
#   UPDATE_JOB_EXTRA_HOSTS                      EXTRA_HOSTS
#   TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT      INFERENCE_NODES_PROXY_PROTOCOL_FROM
#   TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT  ADMIN_UI_PROXY_PROTOCOL_FROM
#   MINIMUM_TLS_VERSION_INFERENCE_PORT          INFERENCE_NODES_MINIMUM_TLS_VERSION
#   MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT      ADMIN_UI_MINIMUM_TLS_VERSION
# A setting that is commented out or missing has its default. Where the
# default is "chosen under Configuration": set here, the Configuration page
# shows the value and cannot change it; commented out again, the value last
# chosen on the page is back in effect.
# Owner root, mode 0600: the proxy address can hold a password.
#
# This file is not a backup of the control plane. Settings chosen on the
# Configuration page, the accounts and the control plane's root certificate
# are in its database (guide: Backing up and restoring).
# Not in this file: the container engine (Docker or Podman) is chosen once, by
# onprem-ai-ctl install --container-engine. An inference node on this machine
# has its own file, /etc/onprem-ai/inference-node/config.env.

# ---- The ports of this machine -----------------------------------------------
# The control plane listens on two ports: one for inference (inference nodes
# and API clients), one for administration (the web UI and the control plane's
# API). Each has two settings, one per kind of client, so that every client
# finds its own line. The two settings of a pair are one port today: the
# machine has one listener for each pair, and two names for it. Set either
# line of a pair, and the other follows it. Both set to the same value is
# accepted. Both set to different values is refused (separate ports are not
# supported yet). All four lines below are commented out, with their
# defaults: to move a port, uncomment one line of its pair and change it.
# Every pair of settings in this file works this way.
# Each is the port other machines dial: a firewall or NAT in front must
# forward it to the same port number.
# The firewall of this machine: a port change does not touch it. apply prints
# the firewalld commands for the new and the old port, and doctor reports a
# port the firewall does not let through. To have apply run those firewalld
# commands itself: sudo onprem-ai-ctl apply --open-firewall.

# The port inference nodes (the GPU machines) connect to. Default: 443.
# When you change it, connected inference nodes are told the new port first and
# move by themselves. apply names each inference node that was not connected,
# with the command to run on it. An inference node that cannot reach the new
# port (a firewall on the way) keeps trying and shows as not connected; its
# models keep running; put the old number back and apply to get it back.
#INFERENCE_NODES_PORT=443
# The port API clients (OpenAI- and Anthropic-compatible) send their requests
# to. One port with INFERENCE_NODES_PORT: set either, the other follows.
# After a change of the port, API clients need the new port in their base URL.
# When INFERENCE_API_PUBLIC_BASE_URL below names this machine with the old
# port, apply refuses the file until you change that line too.
#INFERENCE_API_PORT=443

# The port of the web UI: the control plane's pages in a browser.
# Default: 3443. Inference nodes and API clients of the models never use it;
# you may firewall it to your administrators' network.
# After a change, apply prints the new address. Open it from your own
# computer: apply cannot see a firewall between you and this machine. If it
# does not answer, put the old number back here and run apply again.
#ADMIN_UI_PORT=3443
# The port of the control plane's API and MCP, for scripts and agents
# (onprem-ai-ctl login, Ansible, an MCP client). One port with
# ADMIN_UI_PORT: set either, the other follows.
#ADMIN_API_PORT=3443

# ---- The addresses other machines use ---------------------------------------
# The address this machine tells inference nodes to dial to reach it: one IP
# address or one DNS name, without a port (the port is
# INFERENCE_NODES_PORT). Write the address the inference
# nodes' connections arrive through: this machine's own address, or the address
# of an inbound proxy or NAT in front that forwards to this machine. Never a
# network's default gateway. It does not change what this machine listens on
# (it listens on all its addresses). It is the HOST of
# --control-plane-gateway-address in each inference node's install command.
# Not set: chosen under Configuration -> Network -> Inference node endpoints
# (by default this machine's own network address, detected).
#ADVERTISED_ADDRESS_FOR_INFERENCE_NODES=10.0.4.10

# The base URL API clients (not inference nodes) put into their SDK, with the
# port when it is not 443. It may be the same host as the line above, or a
# different one (one name for several machines).
# This and every other setting marked "one value for the whole control plane":
# give every machine of the control plane the same line. While the machines'
# lines differ (a rollout machine by machine), each machine acts on its own
# line, and doctor and the Configuration page name the machines that differ.
# Not set: chosen under Configuration -> Network -> API Gateway endpoints.
#INFERENCE_API_PUBLIC_BASE_URL=https://ai.example.com

# ---- Outbound proxy ----------------------------------------------------------
# The proxy the control plane's own connections to the internet go through:
# the license check,
# the release check and updates, model storage, single sign-on, git catalogs,
# and onprem-ai-ctl's own downloads.
# http://HOST:PORT or http://USER:PASSWORD@HOST:PORT. Percent-encode special
# characters in the user name and password (@ is %40, : is %3A, # is %23,
# % is %25). The password is shown as [REDACTED] in every output, log and
# error report.
# Paste your usual block: HTTPS_PROXY, HTTP_PROXY, NO_PROXY and ALL_PROXY are
# read in upper and lower case (https_proxy, ...), and the control plane's
# services get each one in both spellings. Two spellings of one name with
# different values are refused, with both lines.
# The control plane's own connections are HTTPS, so HTTPS_PROXY is the one
# that matters. HTTP_PROXY is used only for plain http:// destinations (a
# release mirror without TLS); ALL_PROXY only by a tool that reads nothing
# else. An ALL_PROXY with a socks:// address is refused, with the reason: the
# control plane's services cannot use a SOCKS proxy.
# Connections between the control plane's own services, and to localhost,
# never use the proxy and need no entry in NO_PROXY.
# A proxy that inspects TLS: put its certificate authority (PEM) into
# /etc/onprem-ai/trusted-certificate-authorities/, unless this machine's own
# trust store has it already.
# Not covered by this setting: image downloads (set the proxy of Docker or
# Podman itself), and an inference node (its own file, see the top).
# A new or changed proxy is tested with one request before it is applied.
#HTTPS_PROXY=http://proxy.example.com:3128
#HTTP_PROXY=http://proxy.example.com:3128
# Destinations reached without the proxy, comma-separated: host names, .domain
# suffixes, IP addresses, CIDR ranges.
#NO_PROXY=10.0.0.0/8,.corp.example.com

# Where onprem-ai-ctl and the control plane download the control plane's
# release manifests and onprem-ai-ctl itself, now and for later updates. Set
# it only for a mirror of https://get.onprem.ai (the default).
# Nothing else comes from it: container images come from the registry through
# Docker or Podman, model weights from model storage, and an inference node
# downloads its software from the URL in its own file.
#SOFTWARE_RELEASE_URL=https://mirror.corp.example.com/onprem-ai

# Names this machine's DNS does not resolve, for the control plane's services
# and its updates: NAME:IP_ADDRESS, comma-separated.
#EXTRA_HOSTS=mirror.corp.example.com:10.0.9.20

# ---- Inbound proxy: a proxy in front that sends the PROXY protocol ----------
# An inbound proxy stands in front of this machine and passes clients'
# connections on to it (HAProxy, nginx, a cloud provider's TCP proxy). It is
# not the outbound proxy above. There are two kinds (guide: Inbound proxy):
#   - It passes the connection on still encrypted (HAProxy "mode tcp", nginx
#     "stream") and announces each client's address in a PROXY protocol
#     header, version 1 or 2 (HAProxy "send-proxy" or "send-proxy-v2", nginx
#     "proxy_protocol on"). Then set the lines below.
#   - It decrypts and connects to this machine with TLS again (HAProxy "mode
#     http", nginx "http"). Browsers and API clients need nothing more.
#     Inference nodes connect through it when:
#       its certificate names the address the inference nodes dial;
#       the certificate authority of that certificate is trusted on every
#       inference node's machine (its trust store, or the folder
#       /etc/onprem-ai/trusted-certificate-authorities/ there);
#       it accepts TLS 1.3 and passes WebSocket upgrades on
#       /inference-node/v1/connect/.
#     Such a proxy sends no PROXY protocol header by itself, and every client
#     then shows with the proxy's address. To keep the clients' addresses,
#     make it send the header too (HAProxy and nginx can) and set the lines
#     below.
# The value is a list of addresses, never a port: the inbound proxy's own IP
# addresses or CIDR ranges, comma-separated. One pair of settings per port,
# with the rule of the ports: set either line, the other follows.
#
# Once set, that port accepts ONLY connections that start with a PROXY
# protocol header. A connection without the header is refused, whoever sends
# it; an address that is not listed does not get in as a plain connection.
# A connection with the header from an address that is not listed is served:
# the header's address is ignored, and the sender's own address is taken as
# the client's. The list says whose word about the client's address is
# believed, not who may connect: use a firewall for that.
# So everything that reaches the port directly is refused:
#   - inference nodes that do not go through the inbound proxy, also one on
#     this machine (it must dial the inbound proxy's address like the others);
#   - API clients that use this machine's own address (apply cannot see them
#     and cannot warn you about them: change their base URL first);
#   - a health check of the inbound proxy that does not send the header. With
#     HAProxy's "send-proxy" on the server line its checks send it too
#     ("check-send-proxy" forces it when the check uses another port).
# Not set: clients connect directly, and a connection with the header is
# refused.
#
# The inference nodes' port, step by step:
#   1. Set ADVERTISED_ADDRESS_FOR_INFERENCE_NODES to the inbound proxy's
#      address and run apply. Every connected inference node learns the
#      address and keeps its direct connection. A node that tries the inbound
#      proxy now is refused there and goes back to the direct address by
#      itself.
#   2. Set the line below and run apply --disconnect-inference-nodes.
#      (Plain apply refuses here and names the inference nodes that are
#      still connected directly: that is every node, until this step.) The
#      nodes lose their direct connection and come back through the inbound
#      proxy by themselves, within about a minute.
#INFERENCE_NODES_PROXY_PROTOCOL_FROM=192.0.2.5,198.51.100.0/24
#INFERENCE_API_PROXY_PROTOCOL_FROM=192.0.2.5,198.51.100.0/24
#
# The web UI and the control plane's API. Locked out of the pages after
# setting it: comment it out here (over SSH) and run apply.
#ADMIN_UI_PROXY_PROTOCOL_FROM=192.0.2.5
#ADMIN_API_PROXY_PROTOCOL_FROM=192.0.2.5

# ---- Your own TLS certificate -----------------------------------------------
# The paths of two files on this machine that your tooling writes and renews:
# the server certificate followed by its chain (PEM), and its private key (PEM,
# no passphrase). Set both or neither. The control plane serves the certificate
# on both ports.
# Renewal needs no command: the control plane looks at the two files every 30
# seconds, checks a changed pair and serves it within a minute. The check: the
# key belongs to the certificate, it has not expired, and it names the address
# inference nodes dial (ADVERTISED_ADDRESS_FOR_INFERENCE_NODES, or the one
# chosen on the Configuration page) and the host of
# INFERENCE_API_PUBLIC_BASE_URL. A pair that fails the check is not taken: the
# certificate in service stays, and doctor says why.
# Not set: the control plane makes its own certificate from its root
# certificate, or serves the one uploaded under Configuration -> Security ->
# Certificates.
#TLS_CERTIFICATE_FILE=/etc/pki/onprem-ai/fullchain.pem
#TLS_PRIVATE_KEY_FILE=/etc/pki/onprem-ai/privkey.pem

# The lowest TLS version accepted from each kind of client: 1.2 or 1.3.
# One pair per port, with the rule of the ports: set either line, the other
# follows, because a pair is one listener. INFERENCE_API_MINIMUM_TLS_VERSION=1.3
# (or the nodes' line) sets the minimum of the whole inference port. That
# costs inference nodes nothing: they always use TLS 1.3 themselves.
# Not set: chosen under Configuration -> Security -> Certificates (1.2).
#INFERENCE_NODES_MINIMUM_TLS_VERSION=1.3
#INFERENCE_API_MINIMUM_TLS_VERSION=1.3
#ADMIN_UI_MINIMUM_TLS_VERSION=1.3
#ADMIN_API_MINIMUM_TLS_VERSION=1.3

# ---- Single sign-on (OpenID Connect) ----------------------------------------
# One value for the whole control plane (see INFERENCE_API_PUBLIC_BASE_URL
# for what happens while the machines' lines differ).
# Not set: chosen in the control plane's pages (guide: Single sign-on).
#LOGIN_METHODS=oidc
#OIDC_ISSUER_URL=https://login.example.com/realms/company
#OIDC_CLIENT_ID=onprem-ai
# The path of a file on this machine that holds the client secret and nothing
# else, readable by root only. The control plane follows it like the
# certificate files.
#OIDC_CLIENT_SECRET_FILE=/etc/onprem-ai/control-plane/oidc-client-secret
#OIDC_ADMINISTRATOR_GROUP=onprem-ai-admins
#OIDC_OPERATOR_GROUP=onprem-ai-operators
#OIDC_VIEWER_GROUP=onprem-ai-viewers
#OIDC_DISPLAY_NAME=Company login
# Only people in this group of the identity provider may sign in at all.
#OIDC_ALLOWED_GROUP=onprem-ai-users
# The claims that carry a person's groups and user name. Not set: the provider's
# usual claims (groups, preferred_username).
#OIDC_GROUPS_CLAIM=groups
#OIDC_USERNAME_CLAIM=preferred_username
# Where a person manages their own account at the identity provider. Set, it shows
# as Account in the user menu.
#OIDC_ACCOUNT_URL=https://login.example.com/realms/company/account
# The recovery override: password sign-in for every local account again, whatever
# LOGIN_METHODS says. Default: false.
#AUTH_FORCE_LOCAL_LOGIN=true
# Sessions. SECURE_COOKIES=true marks the session cookie Secure (browsers send it
# over HTTPS only). Default: false.
#SECURE_COOKIES=true
# How long a browser session lasts after its sign-in, in seconds (300 to 2592000).
# Not set: chosen under Configuration (24 hours).
#SESSION_MAX_AGE=86400

# ---- A control plane API key for your provisioning system -------------------
# Lets automation use the control plane's API from the first start, with nobody
# signing in. The file holds the key's SHA-256 digest, never the key (guide:
# Secrets).
#PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE=/etc/onprem-ai/control-plane/api-key-digest
#PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME=provisioning
#PROVISIONED_CONTROL_PLANE_API_KEY_NAME=ansible
# The key's scopes, comma-separated. Not set: all-of-account, which reaches no
# privileged permission; a privileged one is reached only when named here.
#PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES=all-of-account
# true: the key's user is created as an administrator when it does not exist.
#PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR=true

# ---- Catalogs ---------------------------------------------------------------
# How long one git call of a catalog may run, and how often every catalog's
# source is asked for its newest revision. Defaults: 300 and 3600 seconds.
#CATALOG_GIT_TIMEOUT_SECONDS=300
#CATALOG_UPDATE_CHECK_INTERVAL_SECONDS=3600

# ---- Object storage ---------------------------------------------------------
# An S3-compatible store of your own, in place of the one the control plane runs
# (guide: Data directories). The access keys go into files this file names.
#OBJECT_STORAGE_ENDPOINT_URL=https://s3.example.com
#OBJECT_STORAGE_BUCKET=onprem-ai-control-plane
#OBJECT_STORAGE_REGION=us-east-1
```

The remaining sign-in names of the guides (`OIDC_GROUPS_CLAIM`, `OIDC_USERNAME_CLAIM`,
`OIDC_ALLOWED_GROUP`, `OIDC_ACCOUNT_URL`, `OIDC_ALLOW_INSECURE_HTTP`,
`AUTH_FORCE_LOCAL_LOGIN`, `PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR`,
`PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES`) move with their names unchanged and are
listed in the file the same way.

### Every setting

"Restarts" names what a change interrupts, from the services that carry the setting in
`planes/control/deploy/compose.template.yaml`. An unchanged value never restarts
anything.

| Setting | Was | Default | A change restarts |
|---|---|---|---|
| `INFERENCE_NODES_PORT`, `INFERENCE_API_PORT` | `INFERENCE_PORT` in `.env`, first install only | 443; either follows the other | the edge proxy and the control plane's services: every connection ends; inference nodes move as described below |
| `ADMIN_UI_PORT`, `ADMIN_API_PORT` | `CONTROL_PLANE_PORT` in `.env` | 3443; either follows the other | the same services: the pages, the API and MCP answer on the new port |
| `ADVERTISED_ADDRESS_FOR_INFERENCE_NODES` | `CONTROL_PLANE_ADDRESS` in `settings.env`, read once | not set (Configuration page; detected) | the control plane's service; the address change itself follows `docs/architecture/control-plane-address.md` |
| `INFERENCE_API_PUBLIC_BASE_URL` | `API_GATEWAY_PUBLIC_BASE_URL` in `settings.env`, read once | not set (Configuration page) | the control plane's service |
| `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, `ALL_PROXY`, each in upper or lower case | `HTTPS_PROXY`, `NO_PROXY` in `.env`, written by the install flags | not set (direct) | the control plane's service, the API gateway, the update services: pages, API and inference API pause for the seconds they take to start; models stay loaded, inference nodes reconnect |
| `SOFTWARE_RELEASE_URL` | `DISTRIBUTION_BASE_URL` in `.env` | `https://get.onprem.ai` | the control plane's services and the update services |
| `EXTRA_HOSTS` | `UPDATE_JOB_EXTRA_HOSTS` in `.env` (the update job only) and hand-written `extra_hosts` in `compose.override.yaml` | not set | every service that connects outside the machine (see D6) |
| `INFERENCE_NODES_PROXY_PROTOCOL_FROM`, `INFERENCE_API_...`; `ADMIN_UI_PROXY_PROTOCOL_FROM`, `ADMIN_API_...` | `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT`; `TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT`, in `.env` | not set (direct clients); either follows the other | the edge proxy: every connection ends |
| `TLS_CERTIFICATE_FILE`, `TLS_PRIVATE_KEY_FILE` | install flags and variables of the same names; paths in `tls/source-paths.env` | not set (built-in or uploaded certificate) | nothing; a renewed pair at the same paths is followed without a command |
| `INFERENCE_NODES_MINIMUM_TLS_VERSION`, `INFERENCE_API_...`; `ADMIN_UI_MINIMUM_TLS_VERSION`, `ADMIN_API_...` | `MINIMUM_TLS_VERSION_INFERENCE_PORT`; `MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT`, in `settings.env` | not set (Configuration page; 1.2); either follows the other | the control plane's service |
| `LOGIN_METHODS`, `OIDC_*`, `AUTH_FORCE_LOCAL_LOGIN` | the same names in `settings.env` | not set (the control plane's pages) | the control plane's service |
| `OIDC_CLIENT_SECRET_FILE` | a container path, `/run/secrets/oidc_client_secret`, written "exactly as shown" | not set | the control plane's service, when the path changes |
| `PROVISIONED_CONTROL_PLANE_API_KEY_*` | the same names in `settings.env`; the digest file a container path | not set | the control plane's service |

The names, and what three rounds of cold reads did to them:

- **One setting per kind of client.** `INFERENCE_PORT` was read as the API's port alone
  ("60% sure nodes use it"), `CONTROL_PLANE_PORT` drew the inference nodes, "admin
  port" was vague. Names that listed both diallers
  (`INFERENCE_NODES_AND_INFERENCE_API_PORT`) were read right, and found too long once
  the per-port settings carried them (70 to 80 characters that differ only in the
  middle). Four short names answer both: every client finds a line with its own name.
- **A pair is one listener.** Today the edge proxy has one listener for inference nodes
  and API clients and one for the web UI, the control plane's API, MCP and Socket.IO
  (R2). So either setting of a pair may be set alone and the other follows it, and a
  pair with two different values is refused with Cause and Fix, never let through with a warning:
  a file that says 443 and 8443 while both are served on 443 would be a setting that
  lies.
- **The admin pair, should it ever split.** The web UI calls `/api/...` and
  `/socket.io/` on its own origin. Two ports are two origins: a split needs
  cross-origin handling in the control plane (allowed origins, the session cookie, the
  Socket.IO handshake) and a UI that learns the API's origin from the control plane.
  That is a design of its own; the setting only reserves the name.
- **The per-port settings** carry the same prefixes: `INFERENCE_NODES_`,
  `INFERENCE_API_`, `ADMIN_UI_`, `ADMIN_API_`, then `MINIMUM_TLS_VERSION` or
  `PROXY_PROTOCOL_FROM`. The name no longer ends in `_PORT`, which readers took for a
  port number. `_FROM` and `_SENDERS` both read right; `_LOAD_BALANCER_ADDRESSES`
  did not, and "load balancer" is the platform's word for something else. Both
  readers of the passing names assumed an address that is not listed still gets in
  as a plain connection; the file's comment says in so many words that it does not.
- "Gateway" is gone from the settings. It read as a network's default gateway and meant
  two things. `INFERENCE_API_PUBLIC_BASE_URL` was read right without it; the setting is
  renamed in the database, the API and the Configuration page in the same change
  (D13, which replaces `cli-names.md` D2). The install flags
  keep `--control-plane-gateway-address`, which read correctly in its own cold reads.
- `ADVERTISED_` says what the address is for (told to others) and what it is not (an
  address to bind), in the word Kubernetes, Kafka and etcd use.
- `SOFTWARE_RELEASE_URL` keeps the flag's name. Both candidates were read as possibly
  covering model weights, images and the nodes' downloads, so the scope is closed in
  the comment, which names each of the three and where it comes from.

### Names of earlier releases

Accepted in the config file for good, like an old URL that redirects. The table is the
whole list. Each entry is in the config schema as `renamed_from` of its setting, so the
generated loaders read the old name as the new one. A name that is neither a setting
nor in the table is an unknown name: a warning, and the rest of the file is applied.

| Old name | Read as |
|---|---|
| `INFERENCE_PORT` | `INFERENCE_NODES_PORT` |
| `CONTROL_PLANE_PORT` | `ADMIN_UI_PORT` |
| `CONTROL_PLANE_ADDRESS` | `ADVERTISED_ADDRESS_FOR_INFERENCE_NODES` |
| `API_GATEWAY_PUBLIC_BASE_URL` | `INFERENCE_API_PUBLIC_BASE_URL` |
| `DISTRIBUTION_BASE_URL` | `SOFTWARE_RELEASE_URL` |
| `UPDATE_JOB_EXTRA_HOSTS` | `EXTRA_HOSTS` |
| `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT` | `INFERENCE_NODES_PROXY_PROTOCOL_FROM` |
| `TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT` | `ADMIN_UI_PROXY_PROTOCOL_FROM` |
| `MINIMUM_TLS_VERSION_INFERENCE_PORT` | `INFERENCE_NODES_MINIMUM_TLS_VERSION` |
| `MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT` | `ADMIN_UI_MINIMUM_TLS_VERSION` |

- An old name maps to one setting of a pair, and the other follows it: a template
  that writes only `CONTROL_PLANE_PORT=8443` moves the web UI and the API, as it did.
- The same table is in the config file's format block and in the install's help.
- Every run of `apply`, `restart`, `install` and `doctor` warns once per old name:
  the line, the old name and the new name. A warning never changes the exit code.
- An old name and its new name both set: the same value is accepted with the warning;
  different values are refused, with both lines, because nothing says which one the
  administrator means.
- An old name is a name of the config file only. The generated settings, the compose
  file, the database and the API use the new names, and the one move at an update
  writes new names.
- The inference node's old file path is a redirect of the same kind:
  `/etc/onprem-ai/inference-node.env` is read when
  `/etc/onprem-ai/inference-node/config.env` does not exist, with a warning.
- `OIDC_CLIENT_SECRET_FILE` and `PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE` keep
  their names and change their meaning to a path on the machine. The old value
  (`/run/secrets/oidc_client_secret`, `/run/secrets/control_plane_api_key_digest`: a
  path inside a container, which `account-server` writes today) is a redirect too: it
  is read as the secret file the platform already holds, with a warning that names the
  path to write instead.

Three names take a path on the machine: `OIDC_CLIENT_SECRET_FILE`,
`PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE` and the two TLS files. They follow one
shape: the administrator names a file their tooling owns, anywhere on the machine; the
platform checks it and copies it to its existing home in the install directory
(`secrets/oidc_client_secret`, `secrets/control_plane_api_key_digest`, `tls/`) with the
owner and mode its reader needs, at `apply` and whenever the named file changes. An
administrator never writes into the install directory or sets a uid.

### What is not in the file

| Fact | Home | Why not a setting |
|---|---|---|
| container engine (Docker or Podman) | `machine-identity.generated.env`, written by the first install from `--container-engine` | The database, the object storage and the metrics live in that engine's volumes. Changing the engine is a move of the data: back up, uninstall, install with the other engine, restore (the Backing up and restoring guide). A line in a file that is "editable at any time" would promise what an edit cannot do. `doctor` and `status` show the engine; the config file's header says where it is chosen. |
| `CONTROL_PLANE_NODE_ID` | `machine-identity.generated.env` | The machine's identity; inference nodes and records name the machine by it. |
| the database password | `secrets/postgres_password` only | The control plane reads it from the secret file (`DATABASE_PASSWORD_FILE`), the way the API gateway reads its own (`API_GATEWAY_DATABASE_PASSWORD_FILE`). `DATABASE_URL` without a password is a constant of the compose file. The second copy in `settings.env`, with its "change both together, or neither", is gone. |
| install directory, engine socket, trust store paths | `config.generated.env`, computed at every apply | Facts of the machine, not choices. |
| the administrator's certificate authorities | `/etc/onprem-ai/trusted-certificate-authorities/`, unchanged | Already one folder per machine for both parts; the proxy section of the file points to it. |
| deployment-wide settings with no line in the file (license key, alert rules, ...) | the database, through the Configuration page, the API and MCP | They are not per machine and need nothing before the database runs. The file's header says it is not the whole configuration and names the backup guide. |

## Applying a change: `onprem-ai-ctl apply`

Excerpt E3 of the cold reads. Round one read `apply` and `apply` with the same result
and the same gaps; `apply` stays (D2).

```text
Usage: onprem-ai-ctl apply [--dry-run [--settings-file PATH]] [--json] [--again]
                           [--open-firewall [--firewall-zone ZONE]...]
                           [--disconnect-inference-nodes]

  Read the config file /etc/onprem-ai/control-plane/config.env and apply what
  changed to the control plane on this machine, as root. It only reads the
  file. It downloads nothing and changes no data.

  1. It checks the whole file before it changes anything. A file with a
     mistake changes nothing: the control plane keeps running with the
     settings it had, and the command names each line with its cause and fix.
     A file that does not exist is a mistake too: onprem-ai-ctl install
     writes it again from the settings in effect.
     A name of an earlier release (INFERENCE_PORT, CONTROL_PLANE_PORT, ...)
     is not a mistake: it is read as its new name, and the command warns
     with the line and the new name. A name this release does not know is
     not a mistake either: the command warns, names the closest known name,
     and applies the rest of the file.
  2. A file without changes restarts nothing.
  3. The file is applied as a whole or not at all. A changed setting restarts
     only the services that use it. The command names the settings that
     changed and the services it restarted, and waits until all are healthy,
     up to 10 minutes in total.
  4. When a service does not become healthy, the command puts all settings in
     effect before back and starts the services again. It remembers the
     values it tried to change (the failed values). While one of them is
     still in the file, apply and restart refuse the file and name it, with
     the service that failed, and keep the settings in effect: a timer, a
     configuration management run or another edit never tries a failed value
     again, with its minutes of interruption. A failed value is forgotten
     when its line has another value, when it is put back to the value in
     effect, or by apply --again. Then the next apply applies the whole
     file, with every other edit that waited. apply --again tries the whole
     file as it is, failed values and waiting edits together, after you fixed
     the cause outside the file; when it fails again, everything is put back
     and the values are remembered again. The refusal, --dry-run and
     onprem-ai-ctl doctor list the failed values and every other edit that
     waits with them.
     A reboot or a kill during the wait counts as failed: the next start puts
     the settings in effect before back.

  Exit code and the last line of output (--json: one object with "result",
  "changed_settings", "restarted_services", "error_report_id"):
    0  unchanged     nothing differed, nothing restarted
    0  applied       the settings are in effect
    0  would-apply   with --dry-run only: the file is valid and differs from
                     the settings in effect
    1  refused       a mistake in the file, or settings that failed before;
                     nothing was changed
    3  put-back      a service did not become healthy; the settings in effect
                     before are in effect again
    4  busy          another onprem-ai-ctl command (an update, a start, a
                     second apply) still held the control plane after 25
                     minutes; nothing was changed; run apply again
  Exit code 0 is every result with a valid file; to tell unchanged, applied
  and would-apply apart, read the last line or --json.
  Only one onprem-ai-ctl command changes the control plane at a time; a second
  one waits for the first, longer than an apply with its put-back can take.
  A failure writes an error report on this machine (sudo onprem-ai-ctl
  error-reports list). It leaves the machine only when you export it, or when
  root is signed in with onprem-ai-ctl login: then it is also sent to that
  control plane.

  What a change interrupts:
    The proxy settings, SOFTWARE_RELEASE_URL, EXTRA_HOSTS, the sign-in and
    TLS version settings, the two addresses
        The pages, the API and the inference API pause for the seconds their
        services take to start again. Models stay loaded; inference nodes
        reconnect by themselves.
    ADMIN_UI_PORT or ADMIN_API_PORT (one port: set either, the other follows;
    two different values are refused)
        The pages, the API and MCP answer on the new port; open connections
        end. The command prints the new address to open.
    INFERENCE_NODES_PORT or INFERENCE_API_PORT (one port, the same rule)
        Connected inference nodes are told the new port first and move by
        themselves. The command names every inference node that was not
        connected, with the command to run on it. API clients need the new
        port in their base URL: that is yours to change.
    ..._PROXY_PROTOCOL_FROM (either port)
        Every connection on that port ends. From then on the port accepts only
        connections through the inbound proxy. On the inference nodes' port
        the file is refused while connected inference nodes do not come
        through the listed addresses, and the command names them
        (see --disconnect-inference-nodes). It cannot see API clients: those
        that use this machine's own address are refused from then on.
    TLS_CERTIFICATE_FILE, TLS_PRIVATE_KEY_FILE
        Nothing restarts. A renewed certificate at the same paths needs no
        apply at all: the control plane follows the files.

  Healthy is what this machine can see: every service runs and answers here.
  It cannot see a firewall or an inbound proxy between you and this machine.
  Without --open-firewall it does not change this machine's firewall: after
  a port change it prints the firewalld commands to run, and doctor reports a
  port that firewalld does not let through. It never changes the SELinux
  policy.
  After a change to a port or to a PROXY protocol setting the command prints
  the addresses to try from another computer. If one does not answer, put the
  old value back in the file and run apply again: SSH to this machine is
  never affected by these settings.

  apply or restart: both read the config file with the same check. apply
  restarts only the services a change needs. onprem-ai-ctl restart stops and
  starts every service. Use apply for a settings change.
  systemctl restart onprem-ai-control-plane is neither: it restarts only the
  program that keeps the services running, restarts no service and does not
  read the file.
  A reboot and onprem-ai-ctl start do not read the file: they start the
  control plane with the settings in effect. An edit waits until apply or
  restart.
  systemctl reload onprem-ai-control-plane does not apply the file: the unit
  has no reload, and systemd answers "Job type reload is not applicable". On
  Linux a reload promises no interruption, and applying a setting here
  restarts services. Run onprem-ai-ctl apply.

Options:
  --dry-run
      Check the file, and print what apply would change and which services it
      would restart. Changes nothing. Exit code 0 for a file that can be
      applied, whether or not anything would change (last line and --json:
      unchanged or would-apply); 1 for a file that is refused (a mistake, or
      a failed value still in it).
  --settings-file PATH
      With --dry-run only: check PATH in place of
      /etc/onprem-ai/control-plane/config.env, for a file that is not in place yet
      (Ansible: validate: onprem-ai-ctl apply --dry-run --settings-file %s).
  --json
      Print the result as one JSON object, for scripts. Standard output then
      holds this object and nothing else; warnings (old names), the firewalld
      commands and the error text go to standard error
      (Ansible: changed_when: (result.stdout | from_json).result == "applied").
  --again
      Try the whole file once more although it holds failed values: those
      values and every other waiting edit together (after you fixed the cause
      outside the file, for example a firewall).
  --open-firewall
      After a port change, open the new port and close the old one in
      firewalld on this machine, where firewalld runs. Zones: every active
      zone that has one of this machine's network interfaces (not a container
      bridge); the default zone when none has. The command prints the zones
      first. It closes only a port this program opened before. Without the
      option the firewall is not touched and the commands are printed.
  --firewall-zone ZONE
      With --open-firewall: change only this zone (give the option again for
      more zones), for a machine with several interfaces where a port must
      not be opened on all of them.
  --disconnect-inference-nodes
      Apply a PROXY protocol setting on the inference nodes' port although
      connected inference nodes do not come through the inbound proxy. They
      are disconnected. Each one that knows the inbound proxy's address
      (ADVERTISED_ADDRESS_FOR_INFERENCE_NODES) comes back through it by
      itself; the command names the others. API clients are not asked about:
      the command warns that it cannot see them.
```

How it works, with what exists:

- **Applied settings.** `apply` writes `/var/lib/onprem-ai/control-plane/config.generated.env` from the
  config file and the machine's facts, copies changed certificate and secret files,
  and runs the start the install and the keeper already run
  (`Stack.StartAndWaitHealthy`: `compose up --detach --wait`, `HealthTimeout`, 10
  minutes). The engine recreates only the services whose definition changed; that is
  what makes an unchanged file a no-op. The implementation asserts it with a test: a
  second `apply` records no recreated service. Today's guide says an install run
  "restarts the control plane"; whether a long-running service really restarts on an
  unchanged run was not measured for this draft and is measured before the claim ships.
- **The proxy names as administrators write them.** The file takes `HTTPS_PROXY`,
  `HTTP_PROXY`, `NO_PROXY` and `ALL_PROXY` in upper and lower case, so the block an
  administrator already has in `/etc/environment` or a Docker drop-in can be pasted.
  The compose file's `x-outbound-proxy-environment` block, which today hands
  `HTTPS_PROXY`, `https_proxy`, `NO_PROXY` and `no_proxy` to the services that connect
  outside, gains `HTTP_PROXY`, `http_proxy`, `ALL_PROXY` and `all_proxy`; `NO_PROXY`
  keeps the loopback addresses and the stack's own services appended. The check
  refuses only what cannot be meant: two spellings of one name with different values
  (both lines named), and an `ALL_PROXY` with a SOCKS address, which no library in the
  images speaks. `ALL_PROXY` is accepted, not refused, because a pasted block often
  has it and the libraries that read it (httpx among them) take `HTTPS_PROXY` first.
  An earlier draft refused every spelling but two; that was a mistake against what was
  agreed and against what administrators expect.
- **Why `config.generated.env` stays, as the applied settings.** It is a different fact from the
  config file: what runs now, against what the administrator wants. The keeper's
  repairs and an update (whose job mounts only the install directory and cannot read
  `/etc`) run with `config.generated.env`, so an edit that was not checked never reaches a service by
  the side door of a repair. Its first lines say so (excerpt E6).
- **Failed values** are remembered as comment lines at the top of `config.generated.env`: for each
  setting the failed apply tried to change, its name and the SHA-256 of the value
  (never the value: one may be the proxy password), with the time and the service that
  did not become healthy. An apply or a restart that finds one of these names in the
  file with that value refuses the file with exit code 1 and names it. Round four
  showed why the unit is the value and not the file: with "any changed value retries
  the whole file", every unrelated edit bought another failed attempt and another
  interruption of up to 10 minutes. A value that is back at the one in effect, or at
  a new one, is forgotten; `--again` forgets all. No new file: `config.generated.env` is where "what
  runs and why" already is.
- **An interrupted apply.** Before it starts the services, `apply` keeps the `config.generated.env`
  in effect as `settings.previous.generated.env` and marks the new one "being tried". A start that finds
  the mark (a reboot or a kill during the wait) puts `settings.previous.generated.env` back and remembers
  the values as failed, the way `RecoverInterruptedUpdate` closes an update.
- **One check.** `apply`, `apply --dry-run`, `restart`, `install` and `doctor` call the same
  function and print the same findings in the same words. `doctor` shows every mistake
  `apply` would refuse.
- **A start does not read the file.** A reboot (the keeper's start), `onprem-ai-ctl
  start` and an update run the applied settings in `config.generated.env`. So a mistake in the file,
  a failed value or a half-finished edit is never a reason for the control plane to
  stay down or to change after a reboot, and nothing changes at a time nobody chose.
  `restart` and `install` read the file with the same check as `apply`. What a
  forgotten `apply` costs is covered by `doctor` and the Configuration page, which
  list the edits that wait.
- **The lock and the waits.** `apply` takes the control plane's one lock (`Lock`), as
  install, update, start and stop do, and waits up to 25 minutes for another command
  (`KeeperLockWait`, the wait of the start at boot): longer than one run holds it (10
  minutes for the wait in total, 10 more for a put-back).
- **Certificate and secret files are followed.** The keeper, which runs as root on the
  machine, compares the files the applied settings name with their copies every 30
  seconds, and copies a changed pair after the check an upload gets. The control plane
  already takes a changed `tls/` into use within a minute. A renewal therefore never
  applies other pending edits of the config file, and needs no hook in certbot.
- **Healthy but unreachable.** A web UI port behind a closed firewall and a PROXY
  protocol setting without an inbound proxy pass every check the machine can make. The
  pattern of `netplan try` (apply, then go back unless confirmed) was considered and not
  taken: the file is the one truth, and a timed return would leave the file and the
  machine saying different things, with nobody to confirm in a configuration management
  run. What the interface does instead: the file's comments say how to get back, and
  `apply` prints the addresses to try. A PROXY protocol setting on the inference
  nodes' port is different, because there the machine can see the damage before it
  happens: the control plane knows each node connection's source, so `apply` refuses
  the file while connected nodes do not come through the listed addresses, names them,
  and applies only with `--disconnect-inference-nodes`. D9.
- **`INFERENCE_API_PUBLIC_BASE_URL` and the inference port.** The check compares them:
  when the URL's host is one of this machine's addresses and its port is not the
  inference port, the file is refused with both lines named. With another host (a load
  balancer, a virtual IP) the port is the administrator's and is not checked.
- **The inference port** moves inside `docs/architecture/network-requirements.md` R2 (two
  published ports, never a third): `apply` first has the control plane announce the new
  endpoint beside the current one, the mechanism of
  `docs/architecture/control-plane-address.md` (`control_plane_endpoint` is already
  `host:port`), waits a bounded time for connected inference nodes to hold it, then
  switches the port. Each node finds the new port by rotating through its addresses
  (R6). A node that was not connected holds only the old port: `apply`, `doctor` and
  the Servers page name it with
  `sudo onprem-ai-node connect --control-plane-gateway-address HOST:PORT`. With no
  inference node registered the port switches at once. This reuse of the address change
  for an endpoint that is not reachable yet is verified against that document before it
  is built (D4).
- **Several machines.** A setting that is one value for the whole control plane
  (`INFERENCE_API_PUBLIC_BASE_URL`, the sign-in settings, the TLS versions) is read by
  each machine from its own file. During a rolling change the machines differ: each acts
  on its own line, and `doctor` on any machine and the Configuration page name the
  machines whose lines differ and the values (secrets redacted), until they agree.
- **The host firewall.** `install` keeps what it does today (`OpenPublishedPorts`,
  `firewall.go`): on a Podman machine with a running firewalld it opens the two ports
  permanently, reloads firewalld and records what it opened in `state/firewall-ports`,
  because Podman publishes ports behind firewalld and the control plane would
  otherwise be unreachable from any other machine. `--no-firewall` skips it and prints
  the commands. On Docker the install does nothing, as today: Docker writes its own
  rules past firewalld. `apply` never changes the firewall unless `--open-firewall` is
  given: without it, a port change prints the exact firewalld commands (open the new
  port, close the old one when this program opened it, reload) and says that any other
  firewall is the administrator's. With it, `apply` runs them and updates the record.
  `doctor` reports a published port that firewalld does not let through. `uninstall`
  closes what is recorded, as today.
- **Which zones.** Exactly today's rule (`firewallZones`): every active firewalld zone
  that has at least one of the machine's network interfaces bound to it, container
  bridges (`docker0`, `podman*`) left out; when no zone has an interface, the default
  zone. Zones bound only to source ranges are never touched. The edge proxy publishes
  on all of the machine's addresses, so there is no smaller set of "interfaces that
  carry the ports" to derive. On a machine with several interfaces that is too broad
  when one of them faces a network the admin port must not be open to, and the program
  cannot know which. So `--firewall-zone ZONE` (repeatable, on `install` and with
  `apply --open-firewall`) names the zones in place of the rule, and both commands
  print the zones before they change them. Opening one port in one zone and the other
  port in another stays the administrator's own `firewall-cmd`, with `--no-firewall`.
- **SELinux.** The platform never changes SELinux policy or port labels. On an
  enforcing machine a published port is bound by the container engine, not by a
  confined web server, so a port label such as `http_port_t` is not what decides.
  Observed on the development machine (Rocky Linux 10, enforcing, Docker): `dockerd`
  and `docker-proxy` run as `container_runtime_t` and listen on 3443, which no
  `semanage port` rule of ours labels. Not observed: Podman, and other policies. So
  nothing is printed by default. When the edge proxy's port cannot be published and
  the engine's answer is "permission denied" on an enforcing machine, the refusal says
  that SELinux refused the port, names `sudo ausearch -m avc -ts recent` to read the
  denial and `sudo semanage port -a -t http_port_t -p tcp PORT` as the usual way to
  allow a port, and `doctor` repeats it. The exact type in that command is confirmed
  on Podman before the message ships.
- **Why the verb is `apply`, and no `systemctl reload`.** Rounds one to five read
  `reload` and `apply` equally well. `apply` is chosen for what an experienced
  Linux administrator expects of the other word: `systemctl reload` and SIGHUP mean
  "take the new configuration without dropping a connection", and this command
  recreates containers and ends connections. The keeper's unit therefore gets no
  `ExecReload=`; `systemctl reload onprem-ai-control-plane` fails with systemd's own
  "Job type reload is not applicable for unit", and the file's header and the help
  say which command to run. `apply` is also the word of the tools administrators
  converge machines with (`kubectl apply`, `terraform apply`, `netplan apply`,
  `sysctl --system`): make the running state match the file, do nothing when it does.
- **macOS** has no systemd; `onprem-ai-ctl apply` is the same command there.

`onprem-ai-ctl restart` keeps its meaning (stop, then start, every service) and reads
the config file as `apply` does; its help gains the "apply or restart" paragraph
above, word for word.

## A file with a mistake

A mistake in the file is an expected error: the administrator fixes it. The message has
the project's layout and names every mistake at once, not the first. The run also
leaves an error report, as every failure of `onprem-ai-ctl` on the machine does, so
support has the file's findings (values redacted) when the customer writes. Excerpt E8:

```text
$ sudo onprem-ai-ctl apply

Warning: line 40: INFERENCE_PORT is the name of an earlier release. It is read as INFERENCE_NODES_PORT. It keeps working.

Error: The settings in /etc/onprem-ai/control-plane/config.env were not applied. Nothing was changed: the control plane keeps running with the settings it had.
Cause:  line 44: ADMIN_UI_PORT=84430 is not a port (1 to 65535)
        line 78: https_proxy=http://proxy-old.example.com:3128 differs from HTTPS_PROXY on line 77 (two spellings of one setting; line 77 is the proxy in effect)
        line 121: TLS_PRIVATE_KEY_FILE is set, TLS_CERTIFICATE_FILE is not (line 120 is commented out)
Fix:    1. Line 44: write a port, for example ADMIN_UI_PORT=8443
        2. Remove line 78 to keep the proxy in effect (line 77), or give both lines the same value
        3. Line 120: remove the "#" to keep your certificate in service (removing line 121 instead goes back to the built-in certificate)
        4. Run sudo onprem-ai-ctl apply
        Warning (not a mistake): line 40 uses INFERENCE_PORT, an old name, read as INFERENCE_NODES_PORT.
Report: 0193a4f2-7c1e-7b3a-9d2e-5f6a1c0b8e77 (sudo onprem-ai-ctl error-reports list)
refused (exit code 1)
```

| Case | Found by | What happens | Exit |
|---|---|---|---|
| a line that is not `NAME=value`, an unknown name (with the closest known name), a name of an earlier release (with its new name) | the check | a warning with the line; the rest of the file is applied | 0 |
| a quoted value that is not closed, a name set twice | the check | nothing changes; Cause names the line and the fix | 1 |
| a value of the wrong kind: a port, a URL, an IP or CIDR list, `1.2`/`1.3` | the check | the same | 1 |
| the inference port equal to the admin port; a port another program on the machine holds; the public base URL naming this machine with another port | the check | the same; Cause names the program when the machine tells | 1 |
| the two settings of a pair with different values (`INFERENCE_NODES_PORT=443`, `INFERENCE_API_PORT=8443`) | the check | the same. Cause: "inference nodes and API clients share one port in this release; separate ports are not supported yet". Fix: "to move both, set INFERENCE_NODES_PORT and remove line N" | 1 |
| a name set twice; an old name and its new name with different values; two spellings of a proxy name with different values; a line without `=`; a line that starts with `export` | the check | the same; Cause names the lines; Fix says which to remove. A comment written after a value becomes part of the value and fails that value's own check, and the Cause adds "there are no comments after a value" | 1 |
| a name of an earlier release, alone or with the same value as its new name | the check | a warning, not a mistake: read as the new name; exit code unchanged | 0 |
| a certificate or secret file that is missing, unreadable, mismatched, expired, or does not name this machine's addresses | the check, the way an upload is checked | the same; the certificate in service stays | 1 |
| a new or changed proxy that fails its one request | the check (today's `OutboundProxy.Check`) | the same; today's proxy messages, with "edit the file" as the fix in place of "give the flag again" | 1 |
| the config file does not exist | the check | nothing changes; Fix: `sudo onprem-ai-ctl install` writes it from the settings in effect | 1 |
| a service that does not become healthy with the new settings | the wait | the settings in effect before are put back and the services start again; the message names the service and its log command; the failed settings are remembered | 3 |
| a failed value still in the file, with or without other edits | the check | refused: Cause names the value, when it failed and which service, and lists the edits that wait with it; Fix: put that line back to the value in effect (named), or `apply --again` | 1 |
| another command holds the control plane for 5 minutes | the lock | nothing changes; the message names the command | 4 |
| a defect (the render fails, the previous settings do not come back) | anywhere | an unexpected error: the message says it is a defect and names the error report | 1 |
| a mistake or a failed value in the file at a reboot or `start` | nothing: a start does not read the file | the control plane starts with the applied settings; `doctor` shows what waits | - |

Values never appear in a message when they can hold a secret: the proxy URL is
redacted as today, a secret file is named by its path only.

## What `doctor` and the Configuration page show

`onprem-ai-ctl doctor` gains a settings section: every setting, its value in effect,
where it comes from, and the result of the one check `apply` runs. `--json` carries
the same as fields. Excerpts E7 and E8 show one machine at one moment: the same file
with the same three mistakes, first as `doctor` shows it, then as `apply` refuses it.
The line numbers are the file's. Excerpt E7:

```text
Settings in effect (applied 2026-11-20 09:14:02 UTC from /etc/onprem-ai/control-plane/config.env)
  INFERENCE_NODES_PORT           443                             the file (as applied; written there as INFERENCE_PORT)
  INFERENCE_API_PORT             443                             follows INFERENCE_NODES_PORT
  ADMIN_UI_PORT                  8443                            the file (as applied)
  ADMIN_API_PORT                 8443                            follows ADMIN_UI_PORT
  ADVERTISED_ADDRESS_FOR_INFERENCE_NODES
                                 10.0.4.10                       the file (as applied)
  INFERENCE_API_PUBLIC_BASE_URL  https://ai.example.com          Configuration page
  HTTPS_PROXY                    http://svc:[REDACTED]@proxy.example.com:3128
                                                                 the file (as applied)
  NO_PROXY                       10.0.0.0/8,.corp.example.com    the file (as applied)
      always direct, without an entry: localhost, 127.0.0.1, ::1, the control plane's own services
  SOFTWARE_RELEASE_URL           https://get.onprem.ai           default
  TLS_CERTIFICATE_FILE           /etc/pki/onprem-ai/fullchain.pem  the file (as applied)
  TLS_PRIVATE_KEY_FILE           /etc/pki/onprem-ai/privkey.pem    the file (as applied)
      in service: CN=ai.example.com, expires 2027-02-11, taken 2026-11-20 09:14:02 UTC
  ADMIN_UI_MINIMUM_TLS_VERSION   1.2                             Configuration page
  ADMIN_API_MINIMUM_TLS_VERSION  1.2                             follows ADMIN_UI_MINIMUM_TLS_VERSION
  (14 more settings are not set)
  container engine               Docker (chosen at the first install; not a setting)

The config file now (the same check as sudo onprem-ai-ctl apply)
ok    owner root, mode 0600
warn  line 40: INFERENCE_PORT is the name of an earlier release, read as INFERENCE_NODES_PORT
      It keeps working. The new name is INFERENCE_NODES_PORT.
FAIL  the file differs from the settings in effect, and apply would refuse it
      Waiting in the file (not in effect):
              ADMIN_UI_PORT         8443 -> 84430                                   line 44
              https_proxy           differs from HTTPS_PROXY (line 77)              line 78
              NO_PROXY              10.0.0.0/8,.corp.example.com -> 10.0.0.0/8      line 81
              TLS_CERTIFICATE_FILE  /etc/pki/onprem-ai/fullchain.pem -> (not set)   line 120 is commented out
      Cause:  line 44: ADMIN_UI_PORT=84430 is not a port (1 to 65535)
              line 78: https_proxy=http://proxy-old.example.com:3128 differs from HTTPS_PROXY on line 77 (two spellings of one setting; line 77 is the proxy in effect)
              line 121: TLS_PRIVATE_KEY_FILE is set, TLS_CERTIFICATE_FILE is not (line 120 is commented out)
      Fix:    1. Line 44: write a port, for example ADMIN_UI_PORT=8443
              2. Remove line 78 to keep the proxy in effect (line 77), or give both lines the same value
              3. Line 120: remove the "#" to keep your certificate in service (removing line 121 instead goes back to the built-in certificate)
              4. Run sudo onprem-ai-ctl apply
              Warning (not a mistake): line 40 uses INFERENCE_PORT, an old name, read as INFERENCE_NODES_PORT.
      A reboot or start now: the control plane starts with the settings in effect above. A start never reads this file; it waits for apply.
ok    no failed values are remembered (one is forgotten when its line changes, is put back, or by apply --again)
ok    outbound proxy: one request to https://get.onprem.ai through the proxy answered 200
```

The other findings: a file that others can read (mode), a file that differs and would
be applied ("run apply", with what it would restart), settings remembered as failed,
a `compose.override.yaml` with content (it is not read; see below), a renewed
certificate that was not taken (with the reason), an inference node still on the
previous inference port, machines of the control plane whose lines differ.

The Configuration page shows a setting fixed by the file read-only, with the file's
path and, on a control plane of several machines, the machine. This is the page's
existing behavior for `MINIMUM_TLS_VERSION_*` ("shows that port's value read-only, with
the variable that sets it") applied to every such setting. A line removed from the file
hands the setting back to the page with the value the page last held. The Outbound
proxy card keeps showing the proxy in effect. The same facts are in the API and MCP, so
an agent investigating a deployment reads them without the machine.

## Pending edits (D12, decided: only apply and restart apply the file)

An edit that was saved and not applied waits in the file. Two variants were read cold
in rounds three and four, each with its own lines; readers called the first "a hidden
time bomb". The second is chosen.

| | Not taken: every start applies the file | Taken: only `apply`, `restart` and `install` apply the file |
|---|---|---|
| A reboot, `onprem-ai-ctl start`, the keeper's start | check the file, apply it when it is valid | run the settings in effect; never read the file |
| What an administrator used to Linux services expects | matches: a service reads its configuration when it starts | differs: a reboot does not pick up the file; the file's header says so in its first paragraph |
| An edit saved for later, or half done | goes live at the next reboot, possibly at night, with the restarts it needs | waits until someone runs `apply` |
| A crash loop of the machine | each boot may apply a waiting edit once | boots never change settings |
| Configuration management that writes the file and forgets the handler | converges at the next reboot | never converges; `doctor` and the Configuration page list the edits that wait |

We do not apply the config file at a start, because a setting must never change at a
time nobody chose.

## The file layout

The layout follows the Filesystem Hierarchy Standard (FHS 3.0): `/etc` holds a
machine's configuration, `/opt/<package>` the installed software, which an update
replaces whole, and `/var/lib/<package>` the data the software changes while it runs.
GitLab (`/etc/gitlab`, `/opt/gitlab`, `/var/opt/gitlab`) and k3s (`/etc/rancher/k3s`)
work the same way. Three cold reads of the FHS layout, the Docker Compose layout and
today's layout all preferred FHS, two of them without being asked; two named
`/var/lib/onprem-ai/control-plane/` as the data folder, because the inference node
already uses `/var/lib/onprem-ai/inference-node/` (one data root for both parts).

Rules:

- `/etc/onprem-ai/<part>/` holds only what the administrator writes: the settings
  file and the files it names.
- `/opt/onprem-ai/<part>/` holds the programs and the release definition. An update
  replaces it; nothing in it is edited by hand.
- `/var/lib/onprem-ai/<part>/` holds what the platform writes while it runs.
- Every env file the platform generates has `.generated` in its name. No generated
  file is called `.env`.
- `/opt/onprem-ai/control-plane/.env` and `compose.override.yaml` exist and hold only
  a comment. Docker Compose reads both by itself when someone runs `docker compose` by
  hand in that folder; the comment tells them where the settings are, and an empty
  file changes nothing.

Excerpt for the cold reads (E5):

```text
/etc/onprem-ai/                                 the administrator's
  control-plane/
    settings.env                                the control plane's settings (root, 0600)
    oidc-client-secret, api-key-digest, ...     files that settings.env names (root, 0600)
  inference-node/
    settings.env                                the inference node's settings
  trusted-certificate-authorities/              certificate authorities, read by both parts

/opt/onprem-ai/                                 the programs, replaced by each update
  control-plane/
    bin/onprem-ai-ctl                           linked as /usr/local/bin/ and /usr/bin/onprem-ai-ctl
    compose.yaml                                the installed release
    compose.previous.yaml                       the release before, for the automatic rollback
    .env                                        comment only: "Do not modify. Not read. Settings:
                                                /etc/onprem-ai/control-plane/config.env"
    compose.override.yaml                       comment only, the same text
    README.txt
  inference-node/<version>/, current -> <version>

/var/lib/onprem-ai/                             the platform's data
  control-plane/
    config.generated.env                      the settings in effect, written at each apply
    settings.previous.generated.env             the settings before the last apply, while it is tried
    secrets/                                    generated passwords and keys, and copies of the
                                                secret files settings.env names
    tls/                                        certificates in service (root 0700; served/ for uid 1000)
    state/                                      installed release, update logs, error-reports/ (root only)
  inference-node/                               as today
```

What each file and folder is:

- **`config.generated.env`** opens with (excerpt E6):

  ```sh
  # /var/lib/onprem-ai/control-plane/config.generated.env
  # Generated by onprem-ai-ctl. Do not edit: the next apply, restart, install or
  # update replaces this file.
  # The settings the control plane runs with now, applied 2026-11-20 09:14:02 UTC
  # from /etc/onprem-ai/control-plane/config.env, plus this machine's own facts.
  # To change a setting, edit /etc/onprem-ai/control-plane/config.env and run:
  #     sudo onprem-ai-ctl apply
  # Root only (0600), like the config file: it holds the same proxy password.
  ```

  `onprem-ai-ctl` passes it to Docker Compose with `--env-file`.
- **`machine-identity.generated.env`** holds `CONTROL_PLANE_NODE_ID` and
  `CONTAINER_ENGINE` (today `machine.env`). The first install writes it; nothing
  writes it again. It cannot be made again, so it must be in every backup. Its header
  says so. It lives in `/var/lib/onprem-ai/control-plane/`, with the other files the
  platform writes (D27): `/etc` holds only what the administrator writes.
- **The proxy password** is in the config file, in `config.generated.env` and in
  the environment of the services that connect outside, as `HTTPS_PROXY` is used
  everywhere (D14). All three are root's: the files are 0600, and a container's
  environment is read through the engine's socket, which is root's. `doctor` reports
  a `docker` group with members, because its members read every container's
  environment.
- **`tls/` is root's, 0700.** The copies the control plane's user (uid 1000) reads sit
  in `tls/served/`, which the containers mount. Today's `tls/` (uid 1000, 0700) lets the
  machine's first person account read the private key.
- **`state/` stays 0755**: the update-sidecar runs unprivileged and reads the installed
  release and the update's status there. `state/error-reports/` becomes root's, 0700.
- **`compose.override.yaml` is not read** by `onprem-ai-ctl`, which names its compose
  file explicitly. What administrators used it for gets a setting (`EXTRA_HOSTS`); a
  need without one is a request for a setting.
- **`settings.env` and `tls/source-paths.env` in the install folder are gone**: every
  line they held has one home above.

On macOS the three roles map to the platform's existing places: the control plane
stays under `/Users/Shared/onprem-ai/` (Docker Desktop shares `/Users` with its
containers by default, and not `/opt`), with `control-plane/settings.env` as the
administrator's file and the generated files in a `var/` folder beside it; the
inference node keeps its `/Library/Application Support/onprem.ai/` folders. Whether
Docker Desktop can mount `/etc` and `/var` (through `/private`) is not verified; until
it is, macOS keeps everything under `/Users/Shared/onprem-ai/`.

## The install flags

The flags that write settings stay, because the one-line installer needs them
(`curl ... | sh -s -- --outbound-proxy-url ...`) and they passed their own cold reads
(`cli-names.md`). Excerpt E4 is the help text:

```text
Usage: onprem-ai-ctl install [--release X.Y.Z] [--release-manifest-sha256 DIGEST]
                             [--container-engine docker|podman]
                             [--no-firewall | --firewall-zone ZONE ...]
                             [--software-release-url URL]
                             [--outbound-proxy-url URL] [--outbound-proxy-exceptions LIST]
                             [--control-plane-gateway-address HOST[:PORT] | :PORT]
                             [--control-plane-admin-address :PORT]
                             [--tls-certificate-file PATH --tls-private-key-file PATH]

  This help describes the release of this program (onprem-ai-ctl version).

  Install the control plane on this machine, as root, or put the installed
  release back and start it. It runs in Docker or Podman, as one release, from
  /opt/onprem-ai/control-plane. The first time, it creates the secrets and the
  control plane's root certificate. It starts the control plane, waits until
  every service is healthy, and prints the address to open.

  Settings. Every setting of this machine is in one file,
  /etc/onprem-ai/control-plane/config.env.
  "Installed" below means: an install on this machine finished once, with the
  control plane healthy. An install that failed before that wrote no settings
  file, and its next run is a first install again: it takes its settings from
  the config file when one is there (yours), else from the options of that
  run. What the failed run already made stays and is used again, never made
  twice: the secrets, the control plane's root certificate, the downloaded
  images, the data volumes, and the choice of the container engine.
    - Not installed, no file (a first install): the install takes the settings
      from the settings options below and the defaults. It writes the file
      last, once the control plane is healthy: a setting an option gave as a
      line, every other setting as a commented example with its default and
      its explanation (with no option: no active line at all). An install
      that fails writes no file: correct the option and run the install
      again.
    - A file is there (your configuration management wrote it, or an earlier
      install did): the install uses it as it is and never changes it. A
      setting the file does not name has its default. A file with a mistake
      (a wrong value, a name set twice) stops the install before anything is
      written. A name this release does not know (for example HTTPS_PROXI)
      warns, with the closest known name, and the install goes on. A name of
      an earlier release is read as its new name, with a warning, for good.
      An old name and its new name in one file: the same value is accepted
      with the warning, different values are refused.
        Old name                                    Read as
        INFERENCE_PORT                              INFERENCE_NODES_PORT
        CONTROL_PLANE_PORT                          ADMIN_UI_PORT
        CONTROL_PLANE_ADDRESS                       ADVERTISED_ADDRESS_FOR_INFERENCE_NODES
        API_GATEWAY_PUBLIC_BASE_URL                 INFERENCE_API_PUBLIC_BASE_URL
        DISTRIBUTION_BASE_URL                       SOFTWARE_RELEASE_URL
        UPDATE_JOB_EXTRA_HOSTS                      EXTRA_HOSTS
        TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT      INFERENCE_NODES_PROXY_PROTOCOL_FROM
        TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT  ADMIN_UI_PROXY_PROTOCOL_FROM
        MINIMUM_TLS_VERSION_INFERENCE_PORT          INFERENCE_NODES_MINIMUM_TLS_VERSION
        MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT      ADMIN_UI_MINIMUM_TLS_VERSION
    - A file is there and a settings option names another value: refused, with
      the file's line, and nothing is changed. Edit the file. An option with
      the value the file already has is accepted, so the same command can run
      twice.
    - Installed, and the file is gone: the install writes it again from the
      settings in effect, and restarts nothing for it.
  On an installed, healthy machine with nothing to change, the install
  restarts nothing.
  After the install, change a setting by editing the file and running
  sudo onprem-ai-ctl apply. You do not run the install again for it.

Options:
  --release X.Y.Z
      The release to install. Left out: the latest stable release on a first
      install, the installed release otherwise. Another release than the
      installed one is refused: use onprem-ai-ctl update.
  --release-manifest-sha256 DIGEST
      The SHA-256 the release manifest must have.
  --container-engine docker|podman
      The container engine the control plane runs on. Chosen and recorded by
      the first run of the install, also when that run fails later: a second
      run keeps it and refuses another one. Recorded in
      /opt/onprem-ai/control-plane/machine-identity.generated.env; sudo onprem-ai-ctl
      doctor shows it. Not a setting: the data lives in that engine's volumes.
      To change it later: back up, uninstall, install with the other engine,
      restore. Default: Podman when its socket is here and Docker's daemon
      does not run; Docker otherwise.

  --no-firewall
      Do not touch the firewall. Without this option the install does what
      a Podman machine needs: when the engine is Podman and firewalld runs,
      it opens the two ports in firewalld (Podman publishes ports behind
      firewalld, so no other machine could reach the control plane), prints
      what it opened, and records it so that uninstall closes exactly that.
      Zones: every active zone that has one of this machine's network
      interfaces (not a container bridge); the default zone when none has.
      On Docker the install never touches the firewall: Docker writes its
      own rules past firewalld. With --no-firewall the install prints the
      commands, and sudo onprem-ai-ctl doctor reports a port that is closed.
  --firewall-zone ZONE
      Open the ports only in this zone (give the option again for more
      zones), for a machine with several interfaces.

Settings options, and the lines of the config file each one sets:
  --software-release-url URL
      SOFTWARE_RELEASE_URL
  --outbound-proxy-url URL
      HTTPS_PROXY (for HTTP_PROXY or ALL_PROXY, write the file)
  --outbound-proxy-exceptions LIST
      NO_PROXY
  --control-plane-gateway-address HOST[:PORT] | :PORT
      The address inference nodes and API clients dial.
      HOST:PORT sets three lines: INFERENCE_NODES_PORT=PORT (INFERENCE_API_PORT
      is the same port and follows it),
      ADVERTISED_ADDRESS_FOR_INFERENCE_NODES=HOST and
      INFERENCE_API_PUBLIC_BASE_URL=https://HOST:PORT.
      HOST alone sets the two address lines and leaves the port at 443.
      :PORT alone sets only INFERENCE_NODES_PORT.
      The option left out: INFERENCE_NODES_PORT=443, and
      the two address lines stay commented examples (not set).
  --control-plane-admin-address :PORT
      ADMIN_UI_PORT=PORT: the port of the pages. ADMIN_API_PORT (the API and
      MCP) is the same port and follows it. The option left out: 3443.
  --tls-certificate-file PATH and --tls-private-key-file PATH (both or neither)
      TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE
  The config file explains each setting.

  The install checks the settings and every option before it writes anything:
  a refused setting or option changes nothing.
```

Changes against today's flags:

- `--control-plane-admin-address` takes `:PORT` only. Its HOST was "only the address
  the install prints", saved nowhere and checked against nothing; the install prints
  this machine's address. `recovery sign-in-link` keeps its own form of the flag.
- The variables `TLS_CERTIFICATE_FILE` and `TLS_PRIVATE_KEY_FILE` in the install's own
  environment are no longer read: the names now mean the lines of the file, and one name
  with two places would be read wrongly.
- `--container-engine` is no setting and is recorded in `machine-identity.generated.env`.

The configuration management path is the second case: write the file, run the install
with no settings option; later, write the file and run `apply`.

`onprem-ai-ctl uninstall` keeps `/etc/onprem-ai/control-plane/config.env`, also with
`--remove-data`, as it keeps the trusted-certificate-authorities folder, and says so
with the path to delete.

## What an update does to an installed machine

The move happens once, at the first update to a release with this design. The installs
that exist today are the ones `account-server` makes, so the move carries exactly what
it and the installer wrote (`account-server`, `be/src/apps/platform/files.py`):

| Today | Written by | Goes to |
|---|---|---|
| `INFERENCE_PORT`, `CONTROL_PLANE_PORT`, `HTTPS_PROXY`, `NO_PROXY`, `DISTRIBUTION_BASE_URL` in `/opt/.../.env` | the installer | lines of `/etc/onprem-ai/control-plane/config.env`, current names in step 1 |
| `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT`, `TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT`, `UPDATE_JOB_EXTRA_HOSTS` in `/opt/.../.env` | `account-server` (the router's address, PROXY protocol v2), or a hand edit | lines of the config file |
| the marked block in `settings.env`: `LOGIN_METHODS`, `OIDC_ISSUER_URL`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET_FILE=/run/secrets/oidc_client_secret`, `OIDC_ALLOWED_GROUP`, `OIDC_ADMINISTRATOR_GROUP`, `OIDC_ADMIN_GROUP`, `OIDC_DISPLAY_NAME`, `SECURE_COOKIES` | `account-server` | lines of the config file. `OIDC_CLIENT_SECRET_FILE` is written as the machine path of the secret; `OIDC_ADMIN_GROUP` is not moved: no release reads it (it was renamed to `OIDC_ADMINISTRATOR_GROUP` after 4.4.1) |
| other hand-edited lines of `settings.env` (`MINIMUM_TLS_VERSION_*`, `PROVISIONED_CONTROL_PLANE_API_KEY_*`, `SESSION_MAX_AGE`, ...) | the administrator | lines of the config file |
| `DATABASE_URL`, `CONTROL_PLANE_NODE_ID` in `settings.env` / `machine.env` | the platform | `DATABASE_URL` is dropped (its password is `secrets/postgres_password`); the node id goes to `machine-identity.generated.env` with `CONTAINER_ENGINE` |
| `API_GATEWAY_PUBLIC_BASE_URL`, `CONTROL_PLANE_ADDRESS` in `settings.env` | the installer, read once | not moved: the database holds them since the first start, and a line would fix them against the page |
| the certificate in `tls/` | `account-server` or the installer | `/var/lib/onprem-ai/control-plane/tls/`, root's, with `served/` |

1. **The files the platform writes** (every update, also one started from the control
   plane's pages): the update writes `config.generated.env` and
   `machine-identity.generated.env` in their new places, with the same values. The
   control plane runs on with them. The old `/opt` files are kept beside
   `compose.previous.yaml` until the following update, so going back to the previous
   release works; then `.env` and `compose.override.yaml` become comment-only files.
2. **The config file** is written by `sudo onprem-ai-ctl update` when the update runs
   on the machine, and otherwise by the next `sudo onprem-ai-ctl install` ("installed
   and the file is missing: written from the settings in effect"). The update job
   started from the pages runs in a container that cannot write `/etc`; until the file
   exists, `doctor`, the keeper's journal and the Configuration page say so and name
   the command.
3. **What the written file holds**: every moved value as a line, and every other
   setting as a commented example from the config schema.
4. **`account-server` changes in step**: it writes
   `/etc/onprem-ai/control-plane/config.env` (its block between the same markers,
   with the machine path of the client secret) instead of `.env` and `settings.env` in
   `/opt`, and the certificate files under `/etc/onprem-ai/control-plane/` named by
   `TLS_CERTIFICATE_FILE` and `TLS_PRIVATE_KEY_FILE`. Until both ship, the old paths
   are read through the redirects.
5. **Inference nodes** see no change: the ports and addresses keep their values. A
   node's own file moves from `/etc/onprem-ai/inference-node.env` to
   `/etc/onprem-ai/inference-node/config.env` at the node's next update; the old path
   is a redirect.

An update after that never touches the config file. A setting a later release adds
has its default until the administrator writes a line; the release notes and the
guide's settings table name it.

## One machine with both parts, and the inference node's file

Two files, one per part. Each service reads its own file, a machine may run only one
part, and the two can differ on purpose (a node that reaches its control plane on
`127.0.0.1` needs no proxy for it). A shared third file would bring back the question
the first cold reads asked of every two-file layout: which one wins. Each file's header
and the install folder's `README.txt` name the other file and say when it exists.

| | `/etc/onprem-ai/control-plane/config.env` | `/etc/onprem-ai/inference-node/config.env` (today `/etc/onprem-ai/inference-node.env`, a redirect) |
|---|---|---|
| Owner, mode | root, 0600 | root, 0600 (as the installer writes it) |
| Read by | `onprem-ai-ctl`, which writes `/var/lib/onprem-ai/control-plane/config.generated.env` for the containers | systemd, as the node's `EnvironmentFile`, and `onprem-ai-node` |
| Apply | `sudo onprem-ai-ctl apply` (restarts only what changed) | `sudo systemctl restart onprem-ai-inference-node` (one process) |
| Outbound proxy | `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, `ALL_PROXY`, upper and lower case | the same |
| Release mirror | `SOFTWARE_RELEASE_URL` | `DISTRIBUTION_BASE_URL` today; renamed to `SOFTWARE_RELEASE_URL` in the same change |
| Where the node connects | `ADVERTISED_ADDRESS_FOR_INFERENCE_NODES`, `INFERENCE_NODES_PORT` (what this machine offers) | `BOOTSTRAP_CONTROL_PLANE_ADDRESSES` (what the node dials) |
| Certificate authorities | `/etc/onprem-ai/trusted-certificate-authorities/`, shared | the same folder |

The one-line installer for both parts writes both files from its one set of flags.
Ansible manages the machine as two templates and two handlers.

Not in this change, named so the gap is known: the inference node's file also holds
lines the platform computes (`INFERENCE_NODE_DATA_DIRECTORY`, `VMAGENT_EXECUTABLE`,
`CONTAINER_ADMISSION_CONTROL_SOCKET_PATH`, `MACHINE_IDENTITY_FILE`, `CONTAINER_ENGINE`),
and its installer replaces a line when a flag is given. Bringing it to the same rules
(the administrator is the only writer, unknown names warned about, two spellings of a proxy
name checked against each other) is its own proposal.

## Network requirements

Checked against `docs/architecture/network-requirements.md`:

- R1: every address setting takes a plain IP address; no setting needs a DNS name.
  `EXTRA_HOSTS` is optional.
- R2: the two published listeners do not change, and nothing else is published. No
  third port is published at any moment of a port change, and the render gate keeps
  refusing any other published port. What changes is the names and that the inference
  listener can move after the first install. Proposed text for R2's table and its
  first sentence:

  > Two published ports, each changeable at any time. Each has two settings, one per
  > kind of client; either may be set alone and the other follows it, and two different
  > values are refused while the pair shares a listener.
  >
  > | Settings | Default | Carries | The edge proxy (nginx) |
  > |---|---|---|---|
  > | `INFERENCE_NODES_PORT`, `INFERENCE_API_PORT` (the inference port) | 443 | Every inference node connection; the LLM inference API | Decrypts the outer TLS and routes by path (R5) |
  > | `ADMIN_UI_PORT`, `ADMIN_API_PORT` (the admin port) | 3443 | Admin UI and Socket.IO; the control-plane API and MCP | Decrypts (HTTPS) |

  "Inference port" stays R2's word for the first listener. "Control plane port"
  becomes "admin port" (the UI is the admin UI in R2's own table, and the flag is
  `--control-plane-admin-address`). The lines that name `INFERENCE_PORT`,
  `CONTROL_PLANE_PORT`, `MINIMUM_TLS_VERSION_*_PORT` and
  `TRUSTED_PROXY_ADDRESSES_*_PORT` (R2, R8, R12, "Where each requirement stands") take
  the new names. R3 (no path on both ports) is what keeps a later split of the
  inference pair possible: nodes and API clients are already told apart by path.
- R4: unchanged for the node. R6: one address per machine stays a per-machine setting,
  now in a per-machine file or on the page. R11: a certificate named in the file is
  checked against the addresses before it is taken.
- R12: one setting per port, IP addresses and CIDR ranges only, no keyword for "any",
  ports unchanged; only the names and the file change. `apply` adds a refusal R12
  does not have (connected nodes outside the list). R12's own rule is kept word for
  word in the file: every connection must open with the header, and the address in it
  is believed only from the listed addresses. R12 calls the thing in front a
  "shared router"; this proposal says "inbound proxy", and R12's text takes that word
  in the same change.
- The document itself names `.env`, the old variable names and the flags as where
  things are set; it is rewritten in the same change.

## The two proxy guides

Two guides, named by the two words of this proposal. Both are under
`planes/control/backend/docs_content/guides/`.

### Outbound proxy (`outbound-proxy.md`, today `behind-a-proxy-server.md`)

Covers what the existing guide covers, with the config file in place of the install
flags as where the proxy is changed: every outbound connection with its proxy setting
and its trust, the certificate authority of a proxy that inspects TLS, the engine's
own proxy, both install commands, changing the proxy (edit `HTTPS_PROXY` and
`NO_PROXY`, `sudo onprem-ai-ctl apply`; on a node edit its file and
`sudo systemctl restart onprem-ai-inference-node`), the checks, and the symptom table.

First paragraph:

> You need this guide when a machine of the platform reaches the internet only through
> a proxy server: an outbound proxy. It covers a proxy that only passes connections on,
> and a proxy that decrypts and inspects TLS. For a proxy that stands in front of the
> control plane and that clients come in through, read **Inbound proxy**. When the
> machines reach the internet directly, you need neither.

### Inbound proxy (`inbound-proxy.md`, new)

It takes over "Behind a shared router" from `control-plane-installation.md` and the
router paragraph of `inference-node-installation.md`.

First paragraph:

> You need this guide when clients do not connect to the control plane's machine
> directly, but to a proxy in front of it: nginx, HAProxy or a cloud provider's proxy
> service that takes the connections of browsers, API clients and inference nodes and
> passes them on. There are two kinds, and they are set up differently: a proxy that
> passes the encrypted connection on untouched, and a proxy that decrypts it. For the
> proxy the control plane itself goes out through, read **Outbound proxy**.

What it covers, per kind:

1. **The proxy passes TLS on** (HAProxy `mode tcp`, nginx `stream`, optionally routing
   several control planes by server name, R12). The control plane's own certificate
   reaches the client, so nothing about certificates changes. To see each client's
   address, the proxy sends the PROXY protocol header and the administrator sets
   `*_PROXY_PROTOCOL_FROM`; without the header and the setting everything works and
   every client appears with the proxy's address. The guide has an HAProxy and an nginx
   example, the health check, the two steps for inference nodes from the config file,
   and the lock-out and the way back.
2. **The proxy decrypts TLS** (HAProxy `mode http`, nginx `http`) and connects to the
   control plane's port with TLS again. What the code says (read for this proposal):
   - **Browsers and API clients work.** They see the proxy's certificate. The proxy
     must speak TLS to the control plane's port (TLS 1.2 or 1.3, the port's minimum),
     pass the `Host` header through, and for the admin port pass WebSocket upgrades
     (`/socket.io/`).
   - **Inference nodes work under three conditions.** The node's check of the outer
     certificate accepts a certificate that names the address the node dialled and
     chains either to the root its install command pins or to a certificate authority
     the node's machine trusts (`nodeidentity.VerifyServerCertificate`,
     `internal/nodeidentity/serververification.go` lines 112-150: it tries the machine's
     roots and the control plane's own roots in turn). So the proxy's certificate must
     (a) name the address in the node's install command and (b) come from an authority
     in the node machine's trust store or in
     `/etc/onprem-ai/trusted-certificate-authorities/`. The install's line "Checking
     that every control plane address presents the root certificate this command pins"
     runs the same rule (`CheckControlPlaneAgainstPinnedRoot`, `internal/grpctransport/tls.go`
     lines 135-148), so it passes too; its wording says less than it accepts and is
     corrected with this change. (c) The proxy must accept TLS 1.3 from the node (the
     node's outer TLS has `MinVersion: tls.VersionTLS13`, `tls.go` lines 37 and 111) and
     pass WebSocket upgrades on `/inference-node/v1/connect/`. The node's identity and
     its traffic stay unreadable to the proxy: they travel in the inner TLS, which
     accepts only the control plane's own roots (R8).
   - **The client's address is the proxy's.** The edge proxy replaces
     `X-Forwarded-For` with the address the connection came from (`nginx.conf` lines
     45-48, 122 and 260), and the only source of a real client address it knows is the
     PROXY protocol header (`edge-entrypoint.sh` lines 130-134: `listen ... proxy_protocol`,
     `set_real_ip_from`, `real_ip_header proxy_protocol`). A decrypting proxy sends no
     such header by default, so the audit log and the Servers page show the proxy's
     address for every client. Two ways out, D16: the proxy also sends the PROXY
     protocol header on its connection to the control plane (HAProxy and nginx can, in
     `http` mode too), which today's settings already cover; or a new pair of settings
     `*_FORWARDED_FOR_FROM` that makes the edge believe `X-Forwarded-For` from the
     listed addresses.

## The config schema

One config schema lists every variable the platform reads, in JSON Schema. It is not
built yet; its planned files are `contracts/config/control-plane.schema.json` and
`inference-node.schema.json`, beside the Protobuf and deployment plan contracts. Each setting is one entry:

| Field | Holds |
|---|---|
| name | the variable's name |
| domain | ports, addresses, outbound proxy, inbound proxy, TLS, sign-in, provisioning, catalogs, object storage, ... (the file's sections) |
| set by | `administrator`, `platform` (computed or fixed at install) or `secret` |
| type | port, URL, host list, CIDR list, bool, duration, path, enum, string, with JSON Schema's own constraints |
| default | the value without a line, or "chosen on the Configuration page" |
| pair | the other name of the same listener, for the follow rule |
| read by | the components and containers that read it (backend, api-gateway, edge, onprem-ai-ctl, inference node, ...) |
| renamed_from | the names of earlier releases, read as this one for good |
| text | the operator text, used in the file's comment and the guide |

Generated from it, by standard generators where they exist:

- the settings classes of the backend and the API gateway (pydantic, by
  `datamodel-code-generator`), and the settings structs of `onprem-ai-ctl` and the
  inference node (Go, by `go-jsonschema`); each component reads its variables only
  through them;
- the commented config file, the compose file's variable list (each container gets
  only the variables its entry names, and only the secrets it reads), and the settings
  table of the guide (by a small generator of our own).

Gates: a generated file that is not current fails; a test refuses `os.environ`,
`os.getenv` and `os.Getenv` outside the generated loaders (the way
`test_permissions.py` refuses a route that skips `require_permission`); a test fails
when a guide names a variable the config schema does not have, or when an administrator
setting has no line in the config file. No framework covers this whole set: Pkl
generates no Python, CUE generates no Go yet, Varlock's `@env-spec` is still in
development. JSON Schema has mature generators for both languages, and Helm validates
a chart's values against JSON Schema too, which carries the config schema to Kubernetes.

## Step 1

What ships first (release 5.7.0), for a complete outbound proxy and certificate
authority experience on both parts, without the renames and without moving data:

1. **The config files.** `/etc/onprem-ai/control-plane/config.env` and
   `/etc/onprem-ai/inference-node/config.env`, with today's names unchanged: every
   administrator setting of the inventory, each with its explanation.
2. **Old places are redirects, nothing is moved.** When
   `/etc/onprem-ai/control-plane/config.env` does not exist, `onprem-ai-ctl` reads the
   administrator's values from today's `/opt/onprem-ai/control-plane/.env` and
   `settings.env`, with a warning that names the new file. `account-server` keeps
   writing where it writes today; it switches to the new file in step 2. The inference
   node's unit reads `/etc/onprem-ai/inference-node.env` and then
   `/etc/onprem-ai/inference-node/config.env` (systemd `EnvironmentFile=-`, the
   second wins), so the old file keeps working.
3. **Generated files carry `.generated`, and stay in the install folder for now.**
   `onprem-ai-ctl` writes `config.generated.env` (the compose file's variables,
   passed with `--env-file`) and `backend.generated.env` (what the control plane's
   services read, today `settings.env`) in `/opt/onprem-ai/control-plane/`, because the
   update job runs in a container that mounts only that folder. They move to
   `/var/lib/onprem-ai/control-plane/` in step 2, with `secrets/`, `tls/` and `state/`.
   The machine identity is `machine-identity.generated.env`, with the other generated
   files (D27).
4. **Placeholders.** `/opt/onprem-ai/control-plane/.env` and `compose.override.yaml`
   hold only a comment pointing to the config file.
5. **The proxy variables in every usual spelling** (D16) on both parts, passed on to
   the containers.
6. **A simple `onprem-ai-ctl apply`**: the whole file is checked, the generated files
   are written, `compose up --wait` runs, the previous files are put back on failure;
   `--dry-run`, `--json`, the exit codes; unknown names warn (D26).
7. **`install`** writes the config file when it is missing.
8. **`doctor`**: the proxy and the certificate authorities in effect, the edits that
   wait, and Docker's own proxy compared with the platform's.
9. **The findings of the proxy test** (G1 to G7): the guide's check, the package
   manager's proxy, the trust store named as the fix, both proxies named on a failed
   image download, `kernel-modules-extra` on EL10 cloud images, every step of the
   Docker Hub message, the inference node's unit name.
10. **The guides** "Files and folders on the machine" (new) and "Outbound proxy"
    (today "Behind a proxy server").
11. **The config schema as data** (`contracts/config/`, current names) with one test: every
    administrator setting is in the config file and every variable a guide names is
    in the config schema.

Step 2 and later: the renames with their redirects, the inbound proxy settings
(`*_PROXY_PROTOCOL_FROM`) and guide, moving the generated files, `secrets/`, `tls/`
and `state/` to `/var/lib`, writing the new file from the old places once and the
`account-server` change, generated loaders and the test against direct environment
reads, the failure memory, the inference port move, read-only page settings, the
firewall options, SELinux reporting, following the certificate files, and one folder
per release for the control plane (D31).

### One folder per release (step 2, D31)

Once the generated files, `secrets/`, `tls/` and `state/` are in `/var/lib`
(D29), `/opt/onprem-ai/control-plane/` holds only the programs, and it takes the
inference node's layout: one folder per installed release, and `current` pointing to
the one that runs.

```
/opt/onprem-ai/control-plane/
├── 5.7.0/
│   ├── bin/onprem-ai-ctl
│   └── compose.yaml
├── 5.8.0/
│   ├── bin/onprem-ai-ctl
│   └── compose.yaml
└── current -> 5.8.0
```

- `/usr/local/bin/onprem-ai-ctl` and `/usr/bin/onprem-ai-ctl` point to
  `current/bin/onprem-ai-ctl`.
- An update writes the new release's folder, then switches `current`. Going back
  switches it to the previous folder. This replaces today's `compose.yaml`,
  `compose.previous.yaml`, `compose.next.yaml` and `bin/onprem-ai-ctl.previous`.
- Each release runs with its own `onprem-ai-ctl` and its own compose file, always
  together.
- The switch moves only the files. A database the newer release already migrated
  still needs the copy the update takes before it migrates, so going back stays a
  step of `onprem-ai-ctl`, not a symlink change alone. The images need no folder:
  the engine keeps them by digest.
- An update keeps the folders of the running and the previous release, and removes
  older ones, as it removes the images no release on the machine uses.

## The guide "Files and folders on the machine"

A new guide, linked from both installation guides and from "Backing up and restoring",
in place of the paths each guide repeats today. One table for each part:

| Folder | Holds | Written by | Back up |
|---|---|---|---|
| `/etc/onprem-ai/control-plane/` | `settings.env` and the files it names; `machine-identity.generated.env` | you; the identity file by the first install | yes |
| `/etc/onprem-ai/inference-node/` | `settings.env` | you | yes |
| `/etc/onprem-ai/trusted-certificate-authorities/` | your certificate authorities | you | yes |
| `/opt/onprem-ai/control-plane/` | the program and the release (`compose.yaml`) | each install and update | no: the install puts it back |
| `/opt/onprem-ai/inference-node/` | the node's installed versions | each install and update | no |
| `/var/lib/onprem-ai/control-plane/` | the settings in effect, secrets, certificates in service, update logs, error reports | the platform | `secrets/` yes; the rest is written again |
| `/var/lib/onprem-ai/inference-node/` | the node's data | the platform | as the node's guide says |
| the engine's volumes | the database, the object storage, the metrics | the platform | through "Backing up and restoring" |

The guide also says which file to edit for what, that a file named `*.generated.env`
is never edited, and that `.env` and `compose.override.yaml` in `/opt` are placeholders.

## Data structures: extend before adding

| Fact | Decision | Existing homes considered |
|---|---|---|
| The administrator's choices for the control plane on a machine | **New file `/etc/onprem-ai/control-plane/config.env`, approved (D7).** It replaces `settings.env`, `tls/source-paths.env` and the administrator's part of `.env`: three homes become one. | `.env`: rewritten by every run and by the update job, compose's own variables file, in a directory whose rule becomes "nothing here is yours". `settings.env`: only the control plane's service reads it; the proxy and the ports are needed by compose and by `onprem-ai-ctl` before any service runs. `machine.env`: written once, never changed. `compose.override.yaml`: merged by compose into every release, can break one. `/etc/onprem-ai/inference-node.env`: the node's unit reads all of it; a machine may have no node. The database: cannot hold what is needed before the database runs (ports, proxy for the downloads) and is not per machine. |
| The settings a machine runs with now | Today's `.env`, moved to `/var/lib/onprem-ai/control-plane/config.generated.env` and generated only; `onprem-ai-ctl` passes it to compose with `--env-file`. No new fact, a new place and name (FHS, the `.generated` rule). | A hash or timestamp record in `state/`: not needed; the applied time is a comment in `config.generated.env`, and "changed since applied" is a fresh render compared with it. |
| The settings that failed their health check | Two comment lines at the top of `config.generated.env`. | `state/keeper.json`: the keeper's repairs and its view of the services, rewritten every round by the keeper alone. An error report: it is history for support, not a record a command reads back to decide. |
| The container engine of an installation | Extend `machine.env` (renamed `machine-identity.generated.env`, in `/var/lib`: D27) with `CONTAINER_ENGINE`. | `config.generated.env`: generated at every apply, so it cannot be a source. `state/installed-release/release.json`: belongs to a release and is replaced and rolled back with it. |
| The database password | Read `secrets/postgres_password`; remove the copy in `DATABASE_URL`. | - |
| The certificate files' and secret files' paths | Lines of the config file; `tls/source-paths.env` removed. | - |
| The copies of those files | Their existing homes: `tls/` (one level down, `tls/served/`), `secrets/oidc_client_secret`, `secrets/control_plane_api_key_digest`. | - |
| A machine's address for inference nodes | Its row in `control_plane_nodes`, as today. A machine with the line writes its row whenever its settings are applied (today: once) and the page shows it read-only. | A second home in the file alone: other machines and the topology read the row. |
| A setting fixed by the file | No storage: the control plane's service receives it in its environment, as `MINIMUM_TLS_VERSION_*` today. The page's own value stays in the database untouched, which is why removing the line brings it back. | A "fixed" column per setting: the environment already says it. |
| `EXTRA_HOSTS` for the services | Needs a generated compose fragment, because compose cannot expand one variable into a list. Approved (D6). | `compose.override.yaml` by hand: the pattern this proposal ends. |
| Every variable the platform reads: its type, default, owner, readers and old names | **New config schema in JSON Schema, `contracts/config/` (D25), a new data structure.** | `config.py`: the backend's alone, Python only, and the API gateway, `onprem-ai-ctl`, the edge and the inference node read their variables elsewhere. The compose template's header: prose, the wiring only. The guides: prose, and they missed variables. The inventory of this proposal: a snapshot, not a source the code is checked against. |
| The inference node's settings | Its existing file, moved to `/etc/onprem-ai/inference-node/config.env`; the old path is a redirect. | - |
| `.env` and `compose.override.yaml` in `/opt` | Kept as comment-only files; they store nothing. | Removing them: Compose would still read a `.env` or an override someone writes there by hand. |

## Documents rewritten in the same change

`docs/architecture/network-requirements.md`, `control-plane-address.md`,
`certificate-management.md`, `container-engine-seam.md`, `authentication.md`,
`docs/proposals/cli-names.md` and `docs/architecture/installation.md`; the
compose template's header; the guides `control-plane-installation.md`,
`behind-a-proxy-server.md`, `provisioned-certificates.md`, `single-sign-on.md` and the
identity provider guides, `secrets.md`, `backup-and-restore.md`. Each describes the new
layout as the current state, with no mention of the old one. A back-up of a machine's
configuration becomes: `/etc/onprem-ai/` and the files its lines name, `secrets/` and
`machine-identity.generated.env`, beside the database's own backup; `.env` and `tls/` are written
again by `apply`.

New: the guide "Files and folders on the machine" (`files-and-folders.md`), linked from both installation guides and from `backup-and-restore.md`. Outside this repository: `account-server` (`be/src/apps/platform/files.py`) writes the new config file instead of `.env` and `settings.env` in `/opt`.

Two findings on the way. The inference node's unit is `onprem-ai-inference-node.service`
(`installer.go`), and several guides write `sudo systemctl restart onprem-ai-node`,
which names no unit: `trusting-your-own-certificate-authority.md` (five places),
`inference-node-container-detection.md` (one of its two), `behind-a-proxy-server.md`
and `inference-node-installation.md`. They are corrected with this change.
`docs/architecture/inference-node-file-layout.md` lists
`/etc/onprem-ai/inference-node.env` as 0644, and the installer writes it 0600
(`writeConfigurationFile`). The document is corrected with this change.

## The cold reads

Run per [`CLAUDE.md`](../../CLAUDE.md) ("the cold-read test for every interface"), each
by a fresh agent shown only the excerpt. Each round's excerpts are quoted by the names
of that round.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| Today's install directory: `.env`, `settings.env`, `machine.env`, `compose.override.yaml` with their headers | No file has a stated owner; the names read back to front; changes went into `compose.override.yaml`; nobody could say which port inference nodes use; running the install again read as a restart on every run; saved values invisible | Fails. This proposal. |
| `/etc/onprem-ai/control-plane.env` holding only `HTTPS_PROXY` and `NO_PROXY`, the rest unchanged | The proxy found at once; a port change then had no home in `/etc`; asked which file wins | Fails. Every choice moves, not one. |
| All choices in `/etc/onprem-ai/control-plane.env` ("yours to edit, updates never change it, apply with systemctl restart"), `/opt/.../.env` marked generated | Correct on ownership and on what survives an update; asked which port is which, why the machine's address is in three places, whether `TRUSTED_PROXY_ADDRESSES` is the proxy of `HTTPS_PROXY`, whether loopback and the platform's own services skip the proxy, whether `HTTP_PROXY` and lower-case names work, and wanted mode 0600 | Passes with gaps, closed in round one's file. |
| Round one, E2b: twelve setting lines with today's names, no comments | Chose 3443 (`CONTROL_PLANE_PORT`) as the inference nodes' port and 443 as the web UI: both wrong. `DISTRIBUTION_BASE_URL` read as an operating system or model distribution | Fails. Renamed. |
| Round one, E2a: `CONTROL_PLANE_GATEWAY_PORT`, `CONTROL_PLANE_ADMIN_PORT`, `CONTROL_PLANE_GATEWAY_ADDRESS`, `PROXY_PROTOCOL_ROUTER_ADDRESSES_*_PORT` | The nodes' port right, as a guess; the web UI's port not found; the gateway address set to the router's IP; "gateway" meant two things; the router addresses mixed up with `HTTPS_PROXY`; names ending in `_PORT` read as port numbers | Fails in part. Renamed for round two. |
| Round one, E1 (config file), E3a/E3b (`reload`, `apply`), E4 (`install`), E5-E8 (disk, `doctor`, refusal) | Every task done in the right file with the right command; nobody edited `/opt`. Gaps: the retry loop of failed settings, "never writes" against "writes when missing", exit codes, the lock, healthy but unreachable, renewal applying other edits, `restart`, a failed first install blocking its rerun, `tls/` readable by uid 1000, the password in `.env`, `doctor` and `reload` disagreeing, and nine questions on the file's text | Passes with gaps. Closed for round two: failed values remembered; `reload` only reads; exit codes 0, 1, 3, 4 and `--json`; the lock; followed certificate files; one "reload or restart" paragraph; the file written last by the install; `tls/` root's; `fixed-at-install.env`; `README.txt`; one check for `doctor` and `reload`; the file's text. |
| Round two, E2c: `INFERENCE_PORT`, `WEB_UI_PORT`, `ADVERTISED_ADDRESS_FOR_INFERENCE_NODES`, `API_GATEWAY_PUBLIC_BASE_URL`, `SOFTWARE_RELEASE_URL`, `PROXY_PROTOCOL_LOAD_BALANCER_ADDRESSES_ON_..._PORT`, `MINIMUM_TLS_VERSION_ON_..._PORT` | `WEB_UI_PORT` right; `INFERENCE_PORT` "60% sure nodes use it", read as the API's port alone; the advertised address right (advertise, not bind), asked whether a host name or a port is allowed; the load balancer setting right, with the "PROXY" double meaning and "the value is a port" still noted; the release URL possibly covering model weights and images, unsure about nodes; the address and the base URL could get the same value by mistake | Passes with gaps. The long port names from E2d; the address comment says "one IP address or one DNS name, without a port"; the base URL comment says who uses it and that the two may or may not be the same host; the release URL's comment names each excluded download and where it comes from. |
| Round two, E2d: `INFERENCE_NODES_AND_INFERENCE_API_PORT`, `WEB_UI_AND_CONTROL_PLANE_API_PORT`, `ADDRESS_INFERENCE_NODES_DIAL`, `INFERENCE_API_PUBLIC_BASE_URL`, `ONPREM_AI_SOFTWARE_MIRROR_URL`, `INBOUND_PROXY_PROTOCOL_ACCEPTED_FROM_ON_PORT_FOR_*` | Both ports right, with confidence; the base URL right without "gateway"; the address right; the inbound name "the hardest name in the file"; `PORT_FOR_INFERENCE` in later names never used by the port's own name; the mirror URL with the same doubt as E2c | Passes with gaps. Taken: the two port names and `INFERENCE_API_PUBLIC_BASE_URL`. Not taken: the inbound name, the address name, the mirror name. Per-port settings now end in the port's whole name. |
| Round two, E1: the config file | Every task right (percent-encoding, the certificate authority folder, renewal without a command, backup). Gaps: "this machine, not a router" against a load balancer the nodes must dial; whether reload stops or goes on when nodes would bypass the load balancer, and what to do with a local node; the base URL refusal after a port change not in the text; "every setting ... nowhere else" against page-chosen settings; a node that cannot reach the new port; differing sign-in lines; which addresses the certificate must name; the firewall; an edit that waits going live at a reboot | Passes with gaps. Each is in the file's text now; `reload` refuses the PROXY protocol line while connected nodes are outside the list, with the order of steps in the comment and `--disconnect-inference-nodes`. The waiting edit is D12. |
| Round two, E3: `reload --help` | Every task right (the cron hour, the Ansible handler, concurrent runs, reboot after a failure, `restart`, never writing the file). Gaps: "skip" against "refuse" with a new valid change beside failed settings; a 5 minute lock wait against a 10 minute run; what "the file changes" means; systemd's reload timeout; the wait per service or in total; `--dry-run` and remembered failures; `--again` failing again; whether the report leaves the machine; a reboot during the wait | Passes with gaps. The file is applied whole or not at all; remembered are the values, not the bytes; 25 minute lock wait, 10 minutes in total, the unit's timeout raised; `--dry-run` and `--again` say what they do; the report's path off the machine is stated; an interrupted reload counts as failed. |
| Round two, E4: `install --help` | Right on the failed first install and the refusals. Gaps: whether the rerun is a first install or "installed, file missing"; the web UI port's default; a misspelled key; "every setting" against "no address line"; whether an unchanged run restarts anything | Passes with gaps. "Installed" is defined; the default is named; a misspelled key stops the install; set lines against commented examples; "restarts nothing" is stated and is a requirement the implementation tests (not measured in today's code). |
| Round two, E5 and E6: the disk | Right on ownership, `tls/`, the override file. Gaps: `state/` 0755 with error reports; the proxy password as a file; how to go back to the previous release; whether `reload` reads `inference-node.env`; how `onprem-ai-ctl` gets on the PATH; the waiting edit | Passes with gaps. `state/error-reports/` root's; `README.txt` says what `compose.previous.yaml` is for, the node's command and the links; the listing shows the link. The password file is not taken (D14). |
| Round two, E7 and E8: `doctor`, the refusal | Right. Gaps: the two examples showed different mistakes; neither said what a reboot does now; the exit code not visible | Passes with gaps. One machine at one moment in both; `doctor` says what a start does now (per D12); the last line carries the exit code. |
| Round three, E2e (`..._ON_INFERENCE_NODES_AND_INFERENCE_API_PORT` endings) and E2f (`..._FOR_INFERENCE_NODES_AND_INFERENCE_API` endings) | Every question right in both. Both readers found the per-port names too long: 70 to 80 characters that differ only in the middle | Passes with a gap. The human's decision: four port settings by kind of client (`INFERENCE_NODES_PORT`, `INFERENCE_API_PORT`, `ADMIN_UI_PORT`, `ADMIN_API_PORT`), per-port settings with the same four prefixes. |
| Round three, E1 and E1b: the config file, variants (a) and (b) | Every task right. Gaps: the PROXY protocol's version; the load balancer's health checks; a node that reconnects through the load balancer between the two steps; the node on this machine; API clients cut off without a word; "#" in a value | Passes with gaps. The load balancer section names versions 1 and 2, the health check, each of the three steps with what a node does in between, the local node, and API clients; the format block has no trailing comments and refuses " #" in a value. |
| Round three, E3 and E3b: `reload --help` | Every task right. Gap: a valid change waits behind remembered failed values, and nothing said which values those are | Passes with a gap. The refusal, `--dry-run` and `doctor` list the waiting values and the failed service; the help says the rest of the file waits with them. |
| Round three, E4: `install --help` | Every task right. Gap: "left nothing installed" against the secrets, the root certificate and the volumes a failed run made | Passes with a gap. The help says what stays and that the next run uses it again. |
| Round three, E5 and E6: the disk | Every task right. The README's `systemctl restart onprem-ai-node` names no unit | Passes with a gap. `onprem-ai-inference-node` everywhere in this document; the guides with the same defect are listed for the change. |
| Round three, E7 with E8, and E7b with E8 | Every task right. Gaps: `doctor` said the file differs, not which values wait; its example showed the certificate file in effect without the key file; "write HTTPS_PROXY=..." where it was already set | Passes with gaps. `doctor` lists the waiting values, old and new; the example shows both files; the fix says "remove line 78"; a name set twice is refused. |
| Round four, E2g: the four port names and the per-port settings, names only | Every line found by its client; a split of a pair expected to be possible, as predicted for a names-only cut | Passes. The refusal carries the rule. |
| Round four, E1: the config file | One-line port move, the refused split, typos, old names and duplicates all right. Gaps: "for TLS 1.3 on API clients set the nodes' line" read as nonsense; the old-to-new names only "listed by doctor"; the load balancer steps contradicted each other (step 2 is refused until step 3); HAProxy's health check keyword | Passes with gaps. Either line of a pair may be set alone; the mapping is a table in the file; the procedure has two steps, the second with `--disconnect-inference-nodes`; the HAProxy wording follows its manual (`send-proxy` covers the checks, `check-send-proxy` forces it). |
| Round four, E3: `reload --help` | Right. Gaps: only `ADMIN_UI_PORT` named for "pages, API and MCP"; any new edit retried a remembered failed value, another interruption each time | Passes with gaps. All four port names with the pair rule; a failed value still in the file refuses the file and is named, until it is put back or `--again`. |
| Round four, E4: `install --help` | Right. Gaps: which new name each old name maps to; the container engine could flip on a rerun after a failed first install; "takes its settings from the options" untrue with a file written beforehand | Passes with gaps. The mapping is in the help; the engine is recorded by the first run; the sentence names the file first. |
| Round four, E7 with E8 | Right. Gap: "set both files, or neither" offered a fix that drops the working certificate without a word | Passes with a gap. The fix names the line to restore and says what the other choice does. |
| Round four, names: `..._PROXY_PROTOCOL_FROM`, `..._PROXY_PROTOCOL_SENDERS`, `..._PROXY_PROTOCOL_LOAD_BALANCER_ADDRESSES` | `_FROM` and `_SENDERS` passed, `_LOAD_BALANCER_ADDRESSES` failed. Both passing readers assumed an address that is not listed still connects as a plain connection | Passes with a gap; `_FROM` chosen by the human, with "inbound proxy" and "outbound proxy" as the two words. The comment says a connection without the header is refused whoever sends it. |
| Final read: the inbound proxy section, the ports and the name mapping of E1, step 4 of E3, E4, E7 with E8 (four readers) | Every task right. Found on the way: the file's two active port lines made "set only the other line of a pair" a refused pair; an unlisted address that sends a header; where the engine choice is kept; `--dry-run` not telling "nothing" from "something" to apply; whether `--again` applies the other waiting edits | Passes. Closed after it, without a further read: all four port lines are comments; the unlisted sender is described as the edge treats it; the install help names `fixed-at-install.env` and `doctor`; `--dry-run` exits 0 or 2; `--again` tries the whole file. Also after it, by the human's correction: the proxy names in every usual spelling, and pending edits by variant (b). Then the verb `apply`, the firewall rule, the systemd file syntax and the SELinux note. |
| Last read: the config file's header, format block, ports and outbound proxy block, `apply --help`, `install --help`, `doctor` with the refusal, the disk (five readers) | Every task right. Found: `--dry-run` exiting 2 for "something to apply" broke the help's own Ansible `validate:` line; with `--json`, where warnings go; "systemd syntax" read as "systemd reads it", so `start` not reading the file surprised; which firewalld zones `--open-firewall` changes; the old-name item's wording; which of two differing proxy lines is in effect; `.env` not naming its own path, and README and header disagreeing on when it is rewritten; a malformed line and an unlabelled table in the install help | Passes. Closed after it: `--dry-run` exits 0 for a valid file and 1 for a refused one, `--json` tells unchanged from would-apply; standard output holds only the JSON; the file says systemd never reads it and what `systemctl restart` does; the zones are stated and `--firewall-zone` exists; the warning and the fix lines are reworded; `.env` names its path; both say apply, restart, install and update. The human then set the firewall rule of D20 (the install keeps today's opening on Podman, `--no-firewall` skips it). These last lines were not read cold again. |
| Layouts, 2026-11-23: FHS (`/etc`, `/opt`, `/var`), the Docker Compose convention (one project folder with `.env` and `compose.override.yaml`), and today's layout, one reader each, the same tasks (change the proxy, add a host entry, back up, what an update overwrites, what is yours, what Ansible templates) | FHS: every task in the right file; asked for one data root for both parts, no decoy override file, a setting for host entries, and a name that shows the identity file must be backed up. Compose: put host entries and changes into `compose.override.yaml` and `.env`, the habit users showed, and said it would rather follow FHS. Today: had to guess the control plane's file among three, called the two parts' different layouts surprising, and proposed `/etc/onprem-ai/control-plane/` and `/var/lib/onprem-ai/control-plane/` | FHS chosen (D23), data root `/var/lib` (D23), comment-only placeholders (D24), `EXTRA_HOSTS` kept as a setting, the identity file's name and folder (D27). |

## Decisions

Decided 2026-11-22 and 2026-11-23.

| Ref | Decision |
|---|---|
| D1 | Four port settings on two listeners: `INFERENCE_NODES_PORT`, `INFERENCE_API_PORT`, `ADMIN_UI_PORT`, `ADMIN_API_PORT`; either line of a pair follows the other, different values refused. R2's "control plane port" becomes "admin port"; "inference port" stays. |
| D2 | The verb is `apply` (it was `reload` through five rounds). The unit has no `ExecReload=`; `systemctl reload` does not apply the file. |
| D3 | One precedence rule: a setting in the file is fixed by the file. An address given at the install and a certificate named in the file are no longer changed from the page while their lines are there. |
| D4 | The inference port moves by announce, then switch, once verified against `control-plane-address.md`. Fallback: free while no inference node is registered; with nodes, `apply` names each node and its `connect` command first. |
| D5 | `compose.override.yaml` is no longer read. |
| D6 | `EXTRA_HOSTS` reaches every service that connects outside, through a compose fragment `onprem-ai-ctl` generates. |
| D7 | The new file `/etc/onprem-ai/control-plane/config.env`; `machine.env` becomes `machine-identity.generated.env` with `CONTAINER_ENGINE`; `settings.previous.generated.env` during an apply. |
| D8 | The inference node's file gets its own proposal; only `SOFTWARE_RELEASE_URL` is renamed there now. |
| D9 | No confirm window. The interface names the way back; `apply` refuses without `--disconnect-inference-nodes` where it can see the damage first. |
| D10 | The keeper follows the certificate and secret files the settings name. |
| D11 | `--control-plane-admin-address` takes `:PORT` only on `install`. |
| D12 | Pending edits: only `apply`, `restart` and `install` apply the file. A reboot and `start` keep the settings in effect; `doctor` and the Configuration page list the edits that wait. |
| D13 | `API_GATEWAY_PUBLIC_BASE_URL` becomes `INFERENCE_API_PUBLIC_BASE_URL` everywhere, replacing `cli-names.md` D2. |
| D14 | No `HTTPS_PROXY_PASSWORD_FILE`. |
| D15 | The names of earlier releases are redirects, for good: read as the new name, with a warning. No end release, no update stop. A container-path `OIDC_CLIENT_SECRET_FILE` (as `account-server` writes it) is read as the platform's secret file, with a warning. An explicit exception to the no-alias rule. (Revised 2026-11-23.) |
| D16 | Behind a decrypting inbound proxy, clients keep their addresses when the proxy also sends the PROXY protocol header; no `*_FORWARDED_FOR_FROM`. |
| D17 | The node install's check line is reworded to say what the rule accepts. |
| D18 | The words are "inbound proxy" and "outbound proxy"; the settings are `*_PROXY_PROTOCOL_FROM`; the guides are `inbound-proxy.md` (new) and `outbound-proxy.md`. |
| D19 | The proxy names are read as administrators write them: `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, `ALL_PROXY`, upper and lower case, passed on in both; only two spellings with different values, and a SOCKS `ALL_PROXY`, are refused. |

| D20 | The host firewall: `install` keeps today's behavior (on Podman with a running firewalld it opens both ports and records them; nothing on Docker), with `--no-firewall` to skip it. `apply` changes the firewall only with `--open-firewall`; otherwise it prints the commands. Zones by today's rule, or `--firewall-zone ZONE`. `doctor` reports a blocked port. |
| D21 | The config file has the syntax of a systemd EnvironmentFile; the two differences are that a line systemd skips silently is skipped with a warning, and a name set twice is refused. |
| D22 | SELinux policy and port labels are never changed; a refused port is reported with the commands to read and allow it. |
| D23 | The file layout follows FHS: `/etc/onprem-ai/<part>/` the administrator's, `/opt/onprem-ai/<part>/` the programs, `/var/lib/onprem-ai/<part>/` the platform's data. (2026-11-23) |
| D24 | Every env file the platform generates has `.generated` in its name; `.env` and `compose.override.yaml` in `/opt` hold only a comment pointing to the config file. (2026-11-23) |
| D25 | One config schema of every variable in JSON Schema, with generated loaders, file, compose list and guide table, and tests against the code and the guides. (2026-11-23; a new data structure) |
| D26 | An unknown name warns, with the closest known name, and the rest of the file is applied. (2026-11-23) |
| D27 | `machine-identity.generated.env` is in `/var/lib/onprem-ai/control-plane/`, with the other files the platform writes: `/etc` holds only what the administrator writes. It cannot be made again and must be backed up. (2026-11-23) |
| D28 | **Open:** which of the six candidates of the inventory become administrator settings. Recommendation: `LICENSE_SERVER_ENTITLEMENT_URL`, `MODEL_STORAGE_API_URL`, `CATALOG_GIT_URL`. |
| D29 | Step 2: the generated files, `secrets/`, `tls/` and `state/` move to `/var/lib` together. (2026-11-23) |
| D30 | Step 1 as listed in "Step 1": the new layout with today's names, the proxy spellings, the config schema, a simple `apply`, `doctor`, the move at update with the `account-server` change, the files guide. (2026-11-23) |
| D31 | Step 2: `/opt/onprem-ai/control-plane/` has one folder per release (`<version>/bin/onprem-ai-ctl`, `<version>/compose.yaml`) and `current`, as the inference node has; an update and going back switch `current`. (2026-11-23) |

## To verify when building

Stated in the text where each applies; none was measured or tested for this proposal.

- That an install or apply with nothing to change restarts no long-running service
  (`compose up --detach --wait` on unchanged definitions). The design requires it and
  a test asserts it.
- That the address change of `control-plane-address.md` can announce an endpoint
  before it answers (D4).
- `apply --open-firewall` and the firewalld query of `doctor` on Podman.
- The file syntax was checked against `man systemd.exec` and one run on the
  development machine (Rocky Linux 10): `B = 2` is read as `B=2`, quotes are removed,
  `export C=3` and a line without `=` are dropped, `F=v # tail` keeps the tail,
  `;` starts a comment, a trailing backslash continues the line. The parser must match
  the oldest systemd of the supported distributions too.
- SELinux and published ports on Podman, and the type in the `semanage port` command
  of the refusal; only Docker on Rocky Linux 10 was observed.
- That the edge's nginx reads PROXY protocol version 2 as well as 1.
- HAProxy's wording for health checks (`send-proxy` covering the checks,
  `check-send-proxy`): the keyword is in the 3.0 manual's index; its description was
  not re-read.
- A decrypting inbound proxy in front of inference nodes: the three conditions are read
  from `serververification.go` and `tls.go`, not tried against a real proxy.
- That every library in the images takes `HTTPS_PROXY` before `ALL_PROXY`, and that
  none needs SOCKS.

## Appendix: inventory of today's variables

Taken from the code on 2026-11-23, not from memory: every alias of the backend's `config.py`, the backend files that read the environment directly, the API gateway, `onprem-ai-ctl`, the edge scripts, every `${...}` and `environment:` key of the compose template, the guides, and what `account-server` writes. 151 names on the control plane; the inference node's names are for its own proposal.

| Class | Count |
|---|---|
| internal wiring | 67 |
| administrator | 39 |
| not a setting | 16 |
| secret | 13 |
| platform | 9 |
| open | 6 |
| retired | 1 |

Open (D28): `ANTHROPIC_REQUEST_TRANSLATION`, `API_GATEWAY_ALLOW_BROWSER_REQUESTS`, `CATALOG_GIT_URL`, `LICENSE_SERVER_ENTITLEMENT_URL`, `MODEL_STORAGE_API_URL`, `MODEL_STORAGE_VERIFY_SIGNATURES`. Recommendation: the three URLs become administrator settings (machines without internet); the others stay internal.

| Name | Class | Read by | In a guide |
|---|---|---|---|
| `ALERTMANAGER_CONFIG_DIRECTORY` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `ALERTMANAGER_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `AMTOOL_PROGRAM` | not a setting (shell, systemd, test or development) | backend_direct |  |
| `ANTHROPIC_REQUEST_TRANSLATION` | open: administrator setting? (not offered today) | gateway, compose_env_keys |  |
| `API_GATEWAY_ALLOW_BROWSER_REQUESTS` | open: administrator setting? (not offered today) | gateway, compose_env_keys |  |
| `API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE` | secret (platform) | backend_schema, compose_env_keys |  |
| `API_GATEWAY_CONTROL_PLANE_API_KEY_FILE` | secret (platform) | gateway, compose_env_keys |  |
| `API_GATEWAY_CONTROL_PLANE_URL` | internal wiring (fixed by the release) | gateway, compose_env_keys |  |
| `API_GATEWAY_DATABASE_PASSWORD_FILE` | secret (platform) | backend_schema, compose_env_keys | yes |
| `API_GATEWAY_DATABASE_URL` | secret (platform) | gateway, compose_env_keys | yes |
| `API_GATEWAY_ENDPOINT_PICKER_BINARY` | internal wiring (fixed by the release) | gateway |  |
| `API_GATEWAY_ENDPOINT_PICKER_DIRECTORY` | internal wiring (fixed by the release) | gateway |  |
| `API_GATEWAY_HTTP_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `API_GATEWAY_INSTANCE_ID` | internal wiring (fixed by the release) | gateway |  |
| `API_GATEWAY_PUBLIC_BASE_URL` | administrator: addresses (first start, then the page) | backend_schema |  |
| `AUTH_FORCE_LOCAL_LOGIN` | administrator: sign-in | backend_schema | yes |
| `BACKEND_DIRECTORY` | internal wiring (fixed by the release) | edge |  |
| `BASH_SOURCE` | not a setting (shell, systemd, test or development) | edge |  |
| `BUILT_IN_HARDWARE_CATALOG_DIR` | internal wiring (fixed by the release) | backend_schema |  |
| `CATALOG_GIT_CA_BUNDLE_FILE` | internal wiring (fixed by the release) | backend_schema |  |
| `CATALOG_GIT_TIMEOUT_SECONDS` | administrator: catalogs | backend_schema | yes |
| `CATALOG_GIT_URL` | open: administrator setting? (not offered today) | backend_schema |  |
| `CATALOG_UPDATE_CHECK_INTERVAL_SECONDS` | administrator: catalogs | backend_schema | yes |
| `CERTIFICATES` | not a setting (shell, systemd, test or development) | edge |  |
| `CERTIFICATE_DIRECTORY` | internal wiring (fixed by the release) | edge |  |
| `CONFIG_ENCRYPTION_KEY_FILE` | secret (platform) | backend_schema, compose_env_keys | yes |
| `CONSOLE_LOG_NOTIFICATIONS_CHANNEL` | internal wiring (fixed by the release) | backend_schema |  |
| `CONTAINER_ADMISSION_CONTROL_ADDRESS` | internal wiring (fixed by the release) | compose_env_keys |  |
| `CONTAINER_ENGINE_SOCKET` | platform (computed or fixed at install) | compose |  |
| `CONTROL_PLANE_ADDRESS` | administrator: addresses (first start, then the page) | backend_schema |  |
| `CONTROL_PLANE_DEVELOPMENT_CHECKOUT` | not a setting (shell, systemd, test or development) | backend_schema |  |
| `CONTROL_PLANE_DIRECTORY` | internal wiring (fixed by the release) | edge |  |
| `CONTROL_PLANE_INSTALL_DIRECTORY` | platform (computed or fixed at install) | compose |  |
| `CONTROL_PLANE_NODE_ID` | platform (computed or fixed at install) | backend_schema, gateway | yes |
| `CONTROL_PLANE_PORT` | administrator: ports | backend_schema, compose, compose_env_keys | yes |
| `CONTROL_PLANE_PORT_LISTEN` | internal wiring (fixed by the release) | edge |  |
| `CONTROL_PLANE_STATE_DIRECTORY` | internal wiring (fixed by the release) | compose_env_keys |  |
| `CP_BACKEND_INSTANCE_HEARTBEAT_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `CP_BACKEND_INSTANCE_ID` | internal wiring (fixed by the release) | backend_schema |  |
| `CP_BACKEND_INSTANCE_LEASE_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `DATABASE_URL` | secret (platform) | backend_schema |  |
| `DISTRIBUTION_BASE_URL` | administrator: outbound (release mirror) | backend_schema, compose, compose_env_keys |  |
| `EDGE_ADDRESS` | internal wiring (fixed by the release) | edge |  |
| `EDGE_CERTIFICATE_DIRECTORY` | internal wiring (fixed by the release) | backend_direct, compose_env_keys |  |
| `EDGE_DIRECTORY` | internal wiring (fixed by the release) | edge |  |
| `EDGE_IMAGE` | internal wiring (fixed by the release) | edge |  |
| `FORWARDED_ALLOW_IPS` | internal wiring (fixed by the release) | compose_env_keys |  |
| `FRONTEND_DIRECTORY` | internal wiring (fixed by the release) | edge |  |
| `GARAGE_RPC_SECRET_FILE` | secret (platform) | compose_env_keys |  |
| `GRPC_ENROLLMENT_PORT` | internal wiring (fixed by the release) | backend_schema |  |
| `GRPC_HOST` | internal wiring (fixed by the release) | backend_schema |  |
| `GRPC_PORT` | internal wiring (fixed by the release) | backend_schema |  |
| `GRPC_SHUTDOWN_GRACE_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `HOME` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `HTTPS_PROXY` | administrator: outbound proxy | compose, compose_env_keys | yes |
| `IFS` | not a setting (shell, systemd, test or development) | edge |  |
| `INFERENCE_NODE_INVENTORY_INTERVAL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_LOST_AFTER_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_NOTIFICATIONS_CHANNEL` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_RECONNECTING_AFTER_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_SESSION_LEASE_DURATION_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_SESSION_LEASE_RENEWAL_SECONDS_LEFT` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_TELEMETRY_TTL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_NODE_TRANSPORT_ENDPOINT_URL` | internal wiring (fixed by the release) | backend_schema |  |
| `INFERENCE_PORT` | administrator: ports | backend_schema, compose, compose_env_keys | yes |
| `INFERENCE_PORT_LISTEN` | internal wiring (fixed by the release) | edge |  |
| `INFERENCE_TUNNEL_HOST` | internal wiring (fixed by the release) | gateway |  |
| `INFERENCE_TUNNEL_PORT` | internal wiring (fixed by the release) | gateway |  |
| `INSTALLED_RELEASE_FILE` | platform (computed or fixed at install) | backend_schema, compose_env_keys |  |
| `INVOCATION_ID` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `LICENSE_SERVER_ENTITLEMENT_URL` | open: administrator setting? (not offered today) | backend_schema |  |
| `LICENSE_SERVER_TIMEOUT_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `LOGIN_METHODS` | administrator: sign-in | backend_schema | yes |
| `MACHINE_ADDRESSES_FILE` | platform (computed or fixed at install) | backend_direct, compose_env_keys |  |
| `MACHINE_TRUST_STORE_DIRECTORY` | platform (computed or fixed at install) | compose |  |
| `MACHINE_TRUST_STORE_FILE` | platform (computed or fixed at install) | backend_direct, compose, compose_env_keys |  |
| `MACHINE_TRUST_STORE_HOST_DIRECTORY` | internal wiring (fixed by the release) | backend_direct, compose_env_keys |  |
| `METRICS_PUSH_INTERVAL_SECONDS` | internal wiring (fixed by the release) | gateway, compose_env_keys |  |
| `MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT` | administrator: TLS | backend_schema | yes |
| `MINIMUM_TLS_VERSION_INFERENCE_PORT` | administrator: TLS | backend_schema | yes |
| `MODEL_ARTIFACT_INVENTORY_INTERVAL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `MODEL_STORAGE_API_URL` | open: administrator setting? (not offered today) | backend_schema |  |
| `MODEL_STORAGE_REQUEST_CONCURRENCY` | internal wiring (fixed by the release) | backend_schema |  |
| `MODEL_STORAGE_SIGSTORE_IDENTITY` | internal wiring (fixed by the release) | backend_schema |  |
| `MODEL_STORAGE_SIGSTORE_ISSUER` | internal wiring (fixed by the release) | backend_schema |  |
| `MODEL_STORAGE_VERIFY_SIGNATURES` | open: administrator setting? (not offered today) | backend_schema |  |
| `MOUNTED` | not a setting (shell, systemd, test or development) | edge |  |
| `NETWORK` | internal wiring (fixed by the release) | edge |  |
| `NETWORK_PREFIX` | internal wiring (fixed by the release) | edge |  |
| `NODE_LIVENESS_SERIES_INTERVAL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `NOTIFY_SOCKET` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `NO_COLOR` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `NO_PROXY` | administrator: outbound proxy | compose, compose_env_keys | yes |
| `OBJECT_STORAGE_ACCESS_KEY_FILE` | secret (platform) | backend_schema, compose_env_keys | yes |
| `OBJECT_STORAGE_BUCKET` | administrator: object storage (external store) | backend_schema, compose_env_keys | yes |
| `OBJECT_STORAGE_BUCKETS` | internal wiring (fixed by the release) | compose_env_keys |  |
| `OBJECT_STORAGE_ENDPOINT_URL` | administrator: object storage (external store) | backend_schema, compose_env_keys | yes |
| `OBJECT_STORAGE_REGION` | administrator: object storage (external store) | backend_schema, compose_env_keys | yes |
| `OBJECT_STORAGE_SECRET_KEY_FILE` | secret (platform) | backend_schema, compose_env_keys | yes |
| `OIDC_ACCOUNT_URL` | administrator: sign-in | backend_schema | yes |
| `OIDC_ADMINISTRATOR_GROUP` | administrator: sign-in | backend_schema | yes |
| `OIDC_ALLOWED_GROUP` | administrator: sign-in | backend_schema | yes |
| `OIDC_ALLOW_INSECURE_HTTP` | not a setting (development and CI only) | backend_schema |  |
| `OIDC_CA_BUNDLE_FILE` | retired (read only to say the file belongs in trusted-certificate-authorities/) | backend_schema |  |
| `OIDC_CLIENT_ID` | administrator: sign-in | backend_schema | yes |
| `OIDC_CLIENT_SECRET_FILE` | administrator: sign-in (names a secret file) | backend_schema | yes |
| `OIDC_DISPLAY_NAME` | administrator: sign-in | backend_schema | yes |
| `OIDC_GROUPS_CLAIM` | administrator: sign-in | backend_schema | yes |
| `OIDC_ISSUER_URL` | administrator: sign-in | backend_schema | yes |
| `OIDC_OPERATOR_GROUP` | administrator: sign-in | backend_schema | yes |
| `OIDC_USERNAME_CLAIM` | administrator: sign-in | backend_schema | yes |
| `OIDC_VIEWER_GROUP` | administrator: sign-in | backend_schema | yes |
| `ONPREMAI_ENGINE_TEST_NAME` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `ONPREMAI_ENGINE_TEST_SOCKET` | not a setting (shell, systemd, test or development) | ctl_reads |  |
| `PATH` | not a setting (shell, systemd, test or development) | backend_direct |  |
| `POSTGRES_DB` | internal wiring (fixed by the release) | compose_env_keys |  |
| `POSTGRES_PASSWORD_FILE` | secret (platform) | compose_env_keys |  |
| `POSTGRES_USER` | internal wiring (fixed by the release) | compose_env_keys |  |
| `PROVISIONED_CERTIFICATE_DIRECTORY` | platform (computed or fixed at install) | backend_schema, backend_direct, compose_env_keys |  |
| `PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR` | administrator: provisioning | backend_schema | yes |
| `PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE` | administrator: provisioning (names a secret file) | backend_schema | yes |
| `PROVISIONED_CONTROL_PLANE_API_KEY_NAME` | administrator: provisioning | backend_schema | yes |
| `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES` | administrator: provisioning | backend_schema |  |
| `PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME` | administrator: provisioning | backend_schema | yes |
| `REDIS_URL` | internal wiring (fixed by the release) | backend_schema, gateway, compose_env_keys |  |
| `RESOLVER_CONF` | internal wiring (fixed by the release) | edge |  |
| `RUN_ID` | not a setting (shell, systemd, test or development) | edge |  |
| `RUSTFS_ACCESS_KEY_FILE` | secret (platform) | compose_env_keys |  |
| `RUSTFS_OBS_LOG_DIRECTORY` | internal wiring (fixed by the release) | compose_env_keys |  |
| `RUSTFS_SECRET_KEY_FILE` | secret (platform) | compose_env_keys |  |
| `SCRATCH` | not a setting (shell, systemd, test or development) | edge |  |
| `SECURE_COOKIES` | administrator: sign-in (sessions) | backend_schema, compose_env_keys | yes |
| `SESSION_COOKIE_NAME` | internal wiring (fixed by the release) | backend_schema |  |
| `SESSION_MAX_AGE` | administrator: sign-in (sessions) | backend_schema | yes |
| `SESSION_SECRET_FILE` | secret (platform) | backend_schema, compose_env_keys | yes |
| `SMOKE_TEST_INTERVAL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `SNAPSHOT_REQUEST_INTERVAL_SECONDS` | internal wiring (fixed by the release) | backend_schema |  |
| `SOFTWARE_UPDATE_NOTIFICATIONS_CHANNEL` | internal wiring (fixed by the release) | backend_schema |  |
| `SUBNET` | internal wiring (fixed by the release) | edge |  |
| `TLS_CERTIFICATE_FILE` | administrator: TLS | ctl_reads |  |
| `TLS_POLICY_RENDERER` | internal wiring (fixed by the release) | edge |  |
| `TLS_PRIVATE_KEY_FILE` | administrator: TLS | ctl_reads |  |
| `TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY` | platform (computed or fixed at install) | backend_schema, compose, compose_env_keys |  |
| `TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT` | administrator: inbound proxy | edge, compose, compose_env_keys | yes |
| `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT` | administrator: inbound proxy | edge, compose, compose_env_keys | yes |
| `UPDATE_JOB_EXTRA_HOSTS` | administrator: outbound (host entries) | compose | yes |
| `UPDATE_SIDECAR_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `VICTORIA_METRICS_IMPORT_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `VICTORIA_METRICS_QUERY_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
| `VMALERT_URL` | internal wiring (fixed by the release) | backend_schema, compose_env_keys |  |
