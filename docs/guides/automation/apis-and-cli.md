---
title: Automation via APIs and CLI
order: 28
description: Operate the control plane without the browser: control plane API keys and their scopes, the HTTP API and its OpenAPI document, the MCP endpoint for agents, and the command line.
---

Everything you can do in the control plane's pages, a program or an agent can do too, with a **control plane API key**. The key acts as the account that created it, within the scopes it was given, and every change it makes is recorded in the audit log under the key's name.

There are three ways in, all with the same key and the same operations:

| Way in | For | Address |
|---|---|---|
| HTTP API | your own programs, provisioning systems | `https://<control-plane-address>/api/...` |
| MCP endpoint | AI agents and MCP clients | `https://<control-plane-address>/mcp` |
| Command line | a shell | `onprem-ai-ctl api METHOD PATH` |

`<control-plane-address>` is the address you open these pages at, for example `10.0.4.10:3443`.

An agent that knows only the address can start at `https://<control-plane-address>/llms.txt`. It can be read without a key, and it says how to get one, the three ways in, how to work efficiently, the skills, and where the documentation of this exact release is.

**Trusting the certificate.** Unless you gave the control plane a certificate from your company's or a public certificate authority, it uses its own. Download its root CA under **[Configuration → Security → Certificates](/config/security#certificates)** and hand it to your client: `curl --cacert onprem-ai-root-ca.crt`, `verify="onprem-ai-root-ca.crt"` in Python, or `onprem-ai-ctl login --control-plane-ca-file onprem-ai-root-ca.crt` for the command line. Do not switch certificate checking off. See [Browser Certificate Trust](../certificates-and-network/browser-certificate-trust.md).

## Create a control plane API key

Open **Settings → MCP access** (the page for every control plane API key, whether a program, an agent or the command line uses it) and choose **Add key**.

- **Name**: name it after the program or agent that will use it.
- **Expires after**: 7, 30, 90 or 365 days, or never; 30 days is preselected. On that day the key stops working.
- **Allowed IPs**: the network addresses or ranges the key works from, one per line or separated by commas. **Use my IP** fills in the address the control plane sees your browser at, and **Allow any IP** empties the field. Empty: the key works from any address.
- **Permission scope**: *Same scope as you* (everything your roles allow, with the privileged permissions you hold: creating keys, showing stored secrets, managing accounts), *Same scope as you, without privileged permissions* (preselected), *Read only* (every permission that only reads) or *Custom scope*. The line beside **Show permissions** counts the permissions the key gets. **Show permissions** opens the two lists, ordinary and privileged, with the ticks of your choice; *Custom scope* opens them too. Change a tick and the choice becomes *Custom scope*, starting from the ticks you saw. **Filter permissions** narrows both lists, and each list has **Select all** and **Unselect all**, which tick or clear the permissions the filter shows. A key for a program that only reads is safer with only the reads it needs.
- **Privileged permissions** (the second list under **Show permissions**): permissions a key gets only with *Same scope as you*, or when you tick them here: managing control plane API keys, showing env file values, managing accounts, the single sign-on settings, and rotating the root certificate. A key that leaks with them can create more keys or change who may sign in, so give them only to a key that needs them.

The key is shown once, when it is created. Copy it then. The list on the page shows each key with its expiry, the addresses it works from (**Allowed IPs**; *any address* for a key without a limit) and its scopes. Revoke a key on the same page; it stops working on its next request. An expiry cannot be extended: create a new key before the old one expires.

A key acts as the account that created it, so it stops working when that account is deactivated or loses the role it relies on. For automation that should outlive a person, create the key with an account of its own.

A key that holds *control plane API keys: write* can create keys itself, never with more scopes, a longer life or a wider address limit than its own.

### A key for a few hours, or only from your addresses

A key that leaks is worth less when it ends soon and works only from your own network. Both are chosen when the key is created and cannot be changed afterwards.

- **Only from given addresses.** List the network addresses the key works from: up to 8 entries, each one address (`203.0.113.7`, `2001:db8::7`) or one range (`10.20.0.0/16`). A request with the key from any other address is refused with 401; the answer names the key and the address the request came from. Leave the limit out for a key that works from any address.
- **For hours.** Give the lifetime in hours, 1 to 168 (seven days), instead of days.

The create dialog offers the address limit as **Allowed IPs**. A lifetime in hours is given through the API, with a key that holds *control plane API keys: write*:

```bash
curl -X POST -H "Authorization: Bearer $CONTROL_PLANE_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name": "night-run", "lifetime_hours": 8, "allowed_source_ranges": ["203.0.113.7", "10.20.0.0/16"]}' \
  https://10.0.4.10:3443/api/v1/control-plane/api-keys/create
```

- Give `lifetime_hours` or `lifetime_days`, never both.
- Which address to give: `request_source_address` in the answer of `GET /api/v1/control-plane/api-keys/list` is the address your own request came from, as the control plane sees it. Behind a proxy or a NAT gateway that is the gateway's address, and it is the one to list.
- The key list shows each key's address limit as `allowed_source_ranges`; the page shows it in the column **Allowed IPs**.
- When an agent or a script is refused because of its address, create a new key from that address, or run it on a machine the key works from.
- A key that has an address limit creates only keys that work from the same addresses or fewer.

A deployment that is provisioned with nobody signing in can receive its first key from its configuration, or make one on the machine: see [Secrets](../machine-administration/secrets.md).

## Connect an AI agent by copying instructions

To connect your own AI agent, you do not create a key and you do not copy one. You give the agent a text, it answers with a link, and you allow the access on one page. The agent needs a shell with `openssl` and `curl` on macOS, Linux or Git Bash on Windows; an agent that cannot run commands gets a key from **Add key** instead.

1. Open **Settings → MCP access** and choose **Copy instructions for my AI agent**. The page copies the text and says until when the ticket in it is valid.
2. Paste the text to your agent. The text holds no key. It holds a ticket for your account that is valid for 15 minutes.
3. The agent answers with a link. Open it and sign in if the control plane asks; the link survives the sign-in.
4. Check the page, **Grant Access to AI Agent**. Continue only if your own AI agent sent you this link. Opening the page changes nothing.
   - **Access name**: the agent proposes `agent-` and the name of its machine. You can change it.
   - **Allowed IPs**: the address of your own browser. Keep it when the agent runs on your machine. When it runs on another machine, enter that machine's address or range. **Allow any IP** empties the field, and **Use my IP** puts your own address back.
   - **Expires in**: 1 hour, 8 hours, 1 day, 3 days or 7 days; 8 hours is preselected. Without a limit under **Allowed IPs** the longest time is 1 day.
   - **Permission scope**: *Same scope as you* (preselected; everything your roles allow, with the privileged permissions you hold: creating keys, showing stored secrets, managing accounts), *Same scope as you, without privileged permissions*, *Read only* (every permission that only reads) or *Custom scope*. **Show permissions** opens the lists, as in the create dialog.
5. Choose **Allow access**. When the access works from an address other than your browser's own, or from any address, the control plane asks you to confirm that it is you: the page then shows the field **Your password** with the reason. Enter it and choose **Allow access** again. An account that signs in with single sign-on has no password here: the page says to sign out, sign in again, and open the link again within 10 minutes. In place of the button, the page shows a short code, one time, with until when the access works and from which addresses.
6. Paste the code to your agent. The agent joins it with the part it made itself, tests the connection, and then calls the MCP endpoint directly. You restart nothing.

**The code.** The key has two halves. The agent makes the first half and keeps it on its machine. The control plane makes the second half: that is the code. Neither half works alone, and the control plane stores neither. Give the code only to your own agent. Never give it to anyone else, and never enter it on a web page.

- The access is listed under **Settings → MCP access** like every key. Revoke it there at any time; it also ends by itself after the time you chose.
- A link works one time. When the page says "This link has been used already", or that the link has expired or was copied by another account, copy the instructions again: the agent makes a new link. After any other refusal (a name that is taken, an address the control plane does not accept, a missing or wrong password) the page keeps what you entered: correct it and choose **Allow access** again.
- When the page says the link is incomplete, a chat program cut it or it was opened by hand. Copy the instructions again.
- A lost code cannot be shown again: leaving or reloading the page loses it. Revoke the access and copy the instructions again.
- When the agent says its requests are refused because of its address, it tells you the address the control plane sees. Copy the instructions again and enter that address under **Allowed IPs**.
- The instructions carry the control plane's root certificate, so the agent checks the control plane's certificate by itself and asks you for no file. The agent changes nothing on its machine outside its own folder `~/.config/onprem-ai/`. It does not add the endpoint to an MCP client either, because the access is temporary. For an MCP client that stays connected, create a key with **Add key** and configure the client yourself; when the control plane uses its own certificate authority, see **Trusting the certificate** above.

A program can do the same through the API: `GET /api/v1/control-plane/api-keys/agent-access-instructions/get` answers the instructions, and `POST /api/v1/control-plane/api-keys/create` with `agent_key_half_digest` and `agent_access_ticket` answers the code as `key_second_half`. Both need a key that holds *control plane API keys: write*.

## The HTTP API

Send the key as a bearer token:

```bash
curl -H "Authorization: Bearer $CONTROL_PLANE_API_KEY" \
  https://10.0.4.10:3443/api/v1/inference-nodes/list
```

The control plane's routes are commands: each path ends with what it does (`/api/v1/inference-services/deploy`, `/api/v1/inference-nodes/model-artifacts/request-download`). Requests and answers are JSON. A refusal carries the reason in `detail`, and an `error_report_id` when the control plane wrote an error report for it.

### Waiting for something that takes a while

Four reads wait for you, so a script or an agent needs no polling loop: `/api/v1/inference-services/replicas/wait-for-change` (a replica on its way to serving), `/api/v1/inference-services/replicas/benchmark/wait-for-change`, `/api/v1/inference-nodes/model-artifacts/wait-for-change` (downloads) and `/api/v1/model-catalog/catalogs/wait-for-change` (a catalog's import).

- Each answers as soon as the state is another than the `known_state` you send, or after `wait_seconds` (50 by default, at most 120) with the state as it still is. Send the answered `state` as the next `known_state`.
- `progress` says what to do: `running` (call again), `finished` (go on) or `failed` (it does not get there on its own; `detail` says why).

### The OpenAPI document

Every route, with its request and answer, is described in the control plane's OpenAPI document:

```bash
curl https://10.0.4.10:3443/api/v1/openapi.json
```

It is at `GET /api/v1/openapi.json` at the address of these pages, and it can be read without a key. Load it into an API client, or generate a client from it. It always matches the running control plane: it is built from the routes the control plane serves.

[API Reference](../../reference/control-plane-operations.md) lists the same operations with what each one does and where you can run it.

## The MCP endpoint

An AI agent connects to `https://<control-plane-address>/mcp` with the key as a bearer token. **Settings → MCP access** shows the exact address and, right after you create a key, a client configuration to copy. To connect your own agent without creating a key, see [Connect an AI agent by copying instructions](#connect-an-ai-agent-by-copying-instructions). The endpoint answers only a key that works: without a key, or with one that is unknown, revoked, expired or used from an address outside its limit, every request is refused with 401 and the reason, before any tool is listed.

- `/mcp` groups the operations by area: each area has one tool for operations that only read and one for operations that change something. `describe_operation` with only `area` lists the area's operations, one line each; with `operation` it answers one operation's exact arguments and the schema of its answer.
- A collection whose records are long has an `overview` operation beside `list`: one short row per record, and `total`. Agents start there and read one record in full with `get`: inference nodes and inference services. `list` still answers every record in full, as the pages read it.
- Deploy profiles and error reports have a `search` for agents: filters and short rows, paged with `limit` and `cursor`. The error reports' `overview` answers one row per failure, with how often it occurred.
- `/mcp/flat` offers one tool per operation, for clients that search their tools themselves. Use `/mcp` unless your client asks for one tool per operation.

Operations that take something away are marked destructive, so the agent can ask you before it runs them.

### Short first, detail one call away

Agents often read only the start of an answer. So the endpoint keeps what an agent reads first short, and puts the detail one call away:

- The instructions an agent receives when it connects fit into 1500 characters. They start with the rule that matters most: before a task that changes something, read the matching skill and follow it, with a list of tasks and their skills.
- Each tool's description is at most 100 characters: what the area is, its skill, and where its operations are listed.
- The skills stand where the agent acts. The `describe_operation` answer for an operation that has a skill (such as `deploy` of `inference_services_change`, skill `deploy-model`) starts with the skill. The area's read tool answers the skill as operation `how_to`. A successful change answers the skill's next step at its end: after a deploy with `dry_run`, to show you the plan and deploy only after you confirm.
- A skill, a document or a `describe_operation` answer longer than 1500 characters starts with its length and a table of contents. The agent reads one section with `section` and the section's number.

### What happens right now

`inference_nodes_read`, operation `live_use`, answers how busy each inference node, GPU and model container is. `usage_read`, operation `live_traffic`, answers which models clients use, in requests per minute and tokens per second.

### Improving the endpoint for agents

When the tools cost an agent calls it should not need (a missing filter or field, an answer that misled it, a step that needed a workaround), or when the platform named a wrong cause, the instructions ask it to tell you and to offer an issue at [github.com/onprem-ai/platform/issues](https://github.com/onprem-ai/platform/issues): what it tried, what came back, and the improvement. The repository is public: the issue holds no names, addresses or data of your installation. The agent opens it only when you agree.

An operation that only reads also takes `jmespath`: a [JMESPath](https://jmespath.org) expression that selects the part of the answer the agent needs, so a long list does not fill its context. `inference_nodes_read` with `{"operation": "overview", "jmespath": "inference_nodes[].{name: display_name, status: operator_connection_status.label}"}` answers only those two fields of every node. The HTTP API always answers in full. `describe_operation` answers an operation's output schema to write the expression against. An expression that does not fit the answer is refused with the answer's shape, never with the whole answer. A field that the answer does not have comes back as `null`; a second text beside the selection then names it and the fields that are there, so it is not mistaken for an empty value.

### Is a fix installed?

The platform's source is public at [github.com/onprem-ai/platform](https://github.com/onprem-ai/platform), with one Git tag per release, for example `v5.10.8`. A fix is installed when the tag of the running release contains the fix's commit: `git tag --contains <commit>` lists the tags that do.

The control plane and each inference node run a release of their own, and a node can be older. Compare the one the fix belongs to:

- Control plane: `control_plane_read`, operation `software_updates_status`, field `installed_version`.
- Inference node: `inference_nodes_read`, operation `overview`, field `lifecycle_manager_version`. When it was installed: `inference_nodes_software_updates_read`, operation `history`.

## The command line

The control plane's command line, `onprem-ai-ctl`, is installed with the control plane and runs from any machine that reaches it: copy it from the control plane's machine (`/usr/local/bin/onprem-ai-ctl`) to the machine you want to run it on.

```bash
onprem-ai-ctl login 10.0.4.10:3443
onprem-ai-ctl api GET /api/v1/inference-nodes/list
onprem-ai-ctl api POST /api/v1/inference-services/undeploy --data '{"inference_service_id": "..."}'
```

`login` asks for a control plane API key once and stores it in `~/.config/onprem-ai/control-plane.json`, readable only by you; in a script, pipe the key into it (`echo "$CONTROL_PLANE_API_KEY" | onprem-ai-ctl login 10.0.4.10:3443`). `api` sends any route of the HTTP API and prints the answer. Every command of the program is in [The command line (onprem-ai-ctl)](command-line.md).

## What a key cannot do

- A key never does more than its account's roles allow, whatever its scopes. When an administrator removes a role from the account, its keys lose it on their next request.
- A key of a deactivated account stops working.
- A key with an address limit works from no other address, on the HTTP API, the MCP endpoint and the command line alike.
- A refusal says which permission was missing, and whether the account lacks it or only the key's scopes leave it out.
