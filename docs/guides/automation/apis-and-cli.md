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
- **May do**: *Everything your roles allow, except the privileged permissions*, or only the permissions you tick. A key for a program that only reads is safer with only the reads it needs.
- **Also allow (privileged)**: permissions a key never gets unless you tick them here: managing control plane API keys, showing env file values, managing accounts, the single sign-on settings, and rotating the root certificate. A key that leaks with them can create more keys or change who may sign in, so give them only to a key that needs them.

The key is shown once, when it is created. Copy it then. Revoke a key on the same page; it stops working on its next request. An expiry cannot be extended: create a new key before the old one expires.

A key acts as the account that created it, so it stops working when that account is deactivated or loses the role it relies on. For automation that should outlive a person, create the key with an account of its own.

A key that holds *control plane API keys: write* can create keys itself, never with more scopes or a longer life than its own.

A deployment that is provisioned with nobody signing in can receive its first key from its configuration, or make one on the machine: see [Secrets](../machine-administration/secrets.md).

## API access for an agent

**An agent needs a control plane API key before it can do anything.** This section is for an agent that works on the platform, and for the person who starts it. There are two ways to get the key.

**An administrator makes the key.** The steps are in "Create a control plane API key" above. Tick the privileged permissions that the work needs. For example, changing a catalog needs *model catalog: write*.

**The agent makes its own key.** An agent that has root access to the machine that runs the control plane has administrator access already: that access can make a key for any account. So the agent does not wait for a person. It makes a key for itself on that machine:

```bash
sudo onprem-ai-ctl recovery show-sign-in
sudo onprem-ai-ctl api-key create --bypass-sign-in --username NAME --name KEY_NAME \
  --scope all-of-account --scope model-catalog:write --lifetime-days 1
```

- `recovery show-sign-in` lists the administrators. `NAME` is the administrator the agent works for.
- `KEY_NAME` names the agent and its task, in lowercase letters, digits and hyphens. The audit log records every action of the key under this name.
- `--scope all-of-account` gives everything the account may do, except the privileged permissions. Add one `--scope` for each privileged permission that the work needs, and no more. `model-catalog:write` is the one that the model guides need.
- `--lifetime-days 1` makes the key stop after one day. Use the shortest life that covers the work.
- The command prints the key one time. Keep it out of files that other people read, and out of the conversation.

The agent tells the operator that it made a key, and its name.

**The agent removes the key at the end of its work.** `onprem-ai-ctl` has no command that removes a key. A key is revoked in one of these ways:

- On the page **Settings → MCP access**, by the account that owns the key or by an administrator.
- With `POST /api/v1/control-plane/api-keys/revoke` (`control_plane_change`, operation `api_keys_revoke`) and the key's `control_plane_api_key_id`, which `GET /api/v1/control-plane/api-keys/list` (`control_plane_read`, operation `api_keys_list`) answers. Both calls need the privileged permission `control-plane-api-keys:write`. A key can revoke itself this way only when it was made with `--scope control-plane-api-keys:write`. Such a key can also make keys, so name this scope only when the agent must remove its key without a person.

When the agent cannot revoke its key, it tells the operator the key's name and asks the operator to revoke it. The short lifetime ends the key in any case.

**A key for the model's own API.** A control plane API key does not reach the models. To send a deployed model a request the way a client does, for example to check the answers of a new model, the agent makes an API gateway key: `POST /api/v1/api-gateway/keys/create` (`api_gateway_change`, operation `keys_create`) with a `name`. The answer shows the key one time. At the end of the work, the agent revokes it: `POST /api/v1/api-gateway/keys/revoke` (`api_gateway_change`, operation `keys_revoke`) with its `api_gateway_key_id`. Both need the permission `api-gateway-keys:write`, which the default scope of an administrator's key includes.

## The HTTP API

Send the key as a bearer token:

```bash
curl -H "Authorization: Bearer $CONTROL_PLANE_API_KEY" \
  https://10.0.4.10:3443/api/v1/inference-nodes/list
```

The control plane's routes are commands: each path ends with what it does (`/api/v1/inference-services/deploy`, `/api/v1/inference-nodes/model-artifacts/request-download`). Requests and answers are JSON. A refusal carries the reason in `detail`, and an `error_report_id` when the control plane wrote an error report for it.

### The OpenAPI document

Every route, with its request and answer, is described in the control plane's OpenAPI document:

```bash
curl https://10.0.4.10:3443/api/v1/openapi.json
```

It is at `GET /api/v1/openapi.json` at the address of these pages, and it can be read without a key. Load it into an API client, or generate a client from it. It always matches the running control plane: it is built from the routes the control plane serves.

[API Reference](../../reference/control-plane-operations.md) lists the same operations with what each one does and where you can run it.

## The MCP endpoint

An AI agent connects to `https://<control-plane-address>/mcp` with the key as a bearer token. **Settings → MCP access** shows the exact address and, right after you create a key, a client configuration to copy.

- `/mcp` groups the operations by area: each area has one tool for operations that only read and one for operations that change something, and `describe_operation` answers an operation's exact arguments.
- A list answers one short row for each record where the records are long, so it does not fill an agent's context. Inference nodes, inference services and error reports have an `overview` operation beside `list` for this: one short row per record, and `total`. Agents start there and read one record in full with `get`; their `list` answers every record in full, as the pages read it. The error report overview is paged with `limit` and `cursor`. For deploy profiles, `model_catalog_read`, operation `deploy_profiles_list`, answers the short rows itself (paged when `limit` is given), and `deploy_profiles_get` answers one profile in full.
- `/mcp/flat` offers one tool per operation, for clients that search their tools themselves. Use `/mcp` unless your client asks for one tool per operation.

Operations that take something away are marked destructive in the tool's description, so the agent can ask you before it runs them.

An operation that only reads also takes `jmespath`: a [JMESPath](https://jmespath.org) expression that selects the part of the answer the agent needs, so a long list does not fill its context. `inference_nodes_read` with `{"operation": "list", "jmespath": "inference_nodes[].{name: display_name, status: operator_connection_status.label}"}` answers only those two fields of every node. The HTTP API always answers in full. `describe_operation` answers an operation's output schema to write the expression against. An expression that does not fit the answer is refused with the answer's shape, never with the whole answer.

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
- A refusal says which permission was missing, and whether the account lacks it or only the key's scopes leave it out.
