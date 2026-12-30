---
title: Keera Gateway
order: 24
description: Offer the platform's models through your own Keera Gateway: an API gateway key of its own, the inference API's address with /v1, the root CA in the gateway's container, the time limit for long answers, one self-hosted model per deployed model, and the errors Keera shows.
---

Keera Gateway is an LLM gateway: your tools call one address, and Keera decides who may use which model and records it. It reads the platform as a self-hosted model server with the OpenAI API and sends requests to the platform's inference API with an API gateway key, the same way as every other API client (see [API Overview](../inference-api/api-overview.md)).

This page is for a Keera Gateway that you run yourself; it must reach the platform's inference API, by default on port 443. The hosted Keera Gateway can use the platform only when the inference API is reachable from the internet with a certificate from a public certificate authority, because step 3 is not possible there.

No setting is needed in the platform. You need four values from it: a key, the address, the model names, and each model's context length.

## 1. Create an API gateway key for Keera

Open the **APIs** page. Under **API Gateway Keys**, choose **Add key**.

- **Name**: `keera`, or the name of your Keera Gateway. Lowercase letters, digits and hyphens. Give each Keera Gateway a key of its own.
- The platform makes the key and shows it one time. Copy it then. It starts with `onprem-gw-`.

The **Usage** page counts requests and tokens for each API gateway key, so a key of its own shows what Keera used. The platform sees Keera as one client: which person, project or Keera key sent a request is in Keera's request log, not in the platform's.

When the key is revoked, Keera's requests are refused in about one second.

## 2. Get the address, the model names and the context length

- **The address**: the URL under **API address** in the **API Endpoints** table on the **APIs** page, for example `https://10.0.4.10`. When there is none, take one under **LAN addresses**. Keera needs it with `/v1` at the end: `https://10.0.4.10/v1`. An IP address works; no DNS name is needed.
- **The model names**: the **API Paths** table on the same page shows each deployed model with a **Copy model name** button. `GET /v1/models` answers the same names (see [List Models](../inference-api/list-models.md)).
- **The context length**: open the model's deploy profile from the **Models** page. **Max context** shows the number of tokens.

## 3. Let Keera trust the certificate

The inference API answers over HTTPS, with a certificate from the control plane's own root CA. Keera does not know that root CA, so it refuses the connection until you give it the certificate. Keera has no setting for this; it trusts every certificate file in the folder `/etc/ssl/certs/` of its container.

1. Open **[Configuration → Security → Certificates](/config/security#certificates)** and choose **Download Root CA**. The file is `onprem-ai-root-ca.crt`. Check its fingerprint as [Trusting the control plane in your browser](../certificates-and-network/browser-certificate-trust.md) says.
2. Put the file next to Keera's `compose.yaml`, and make it readable for the user in the container: `chmod 644 onprem-ai-root-ca.crt`.
3. Mount it into the container of `keera-gateway`, together with the volumes that are already there:

```yaml
services:
  keera-gateway:
    volumes:
      - ./onprem-ai-root-ca.crt:/etc/ssl/certs/onprem-ai-root-ca.crt:ro,z
```

Mount the one file, not a folder: a folder mounted over `/etc/ssl/certs` hides the public certificate authorities, and Keera then refuses its hosted providers. In Kubernetes, mount the file from a ConfigMap at the same path, with `subPath`.

You can skip this step only when the platform presents a certificate from a public certificate authority.

## 4. Allow long answers

Keera waits 2 minutes for a model to start its answer. A streamed answer from the platform starts within 2 seconds, so streaming works without a change. An answer that is not streamed starts only when it is complete, and the platform lets that take up to 10 minutes (see [Long Requests and Timeouts](../../concepts/long-requests-and-timeouts.md)).

Set the same limit in Keera's environment, which is the file `.env` for compose:

```sh
KEERA_UPSTREAM_HEADER_TIMEOUT=10m
```

Then create the container again, so that it takes the certificate and the setting:

```sh
podman compose up -d
```

## 5. Add the models to Keera

In Keera's control panel, open **Models** and choose **Add self-hosted model**. Add one entry for each model:

| Field | Value |
|---|---|
| **Alias** | Your choice. Keera's clients send this name. It cannot change later. |
| **Backend URL** | The address with `/v1` at the end, and nothing after it. Keera adds `/chat/completions` and the other paths itself. |
| **Backend model** | The model name, exactly as the **APIs** page shows it. |
| **Context window** | The **Max context** from step 2, in tokens. Keera refuses a request that cannot fit. |
| **Requests at once** | Leave it empty. The platform itself refuses a request it has no room for. |
| **Provider key** | The API gateway key from step 1. Keera stores it encrypted. |
| **Advanced options → Location** | Where the platform runs, for example `ch`. For an address inside your network, Keera sets `onprem` itself. |
| **Advanced options → Tool calling**, **Vision** | On when the model calls tools or reads images. Coding agents need tool calling. |

The same with the `keera` command. It reads the key from the file `onprem-ai-key`, so the key is not in the shell's history:

```sh
keera model add my-model --backend https://10.0.4.10/v1 \
  --backend-model my-model-id --max-context-tokens 262144 \
  --capabilities tools --api-key @onprem-ai-key
```

In Keera, every key may call a new model until a guardrail limits its models.

A model that you deploy later needs an entry of its own. A model that you undeploy answers `404` until you remove its entry.

## 6. Check the model

Open the model in Keera and choose **Check**, or run:

```sh
keera model check my-model
```

Keera sends real requests to the platform. A working model shows `reachable yes`, `streamed yes`, `tool calls yes`, and the platform's model name as `served model`. A model that cannot call tools fails that line; it still answers chat requests.

Then send a request with a Keera key:

```sh
curl https://<keera-address>/api/v1/chat/completions \
  -H "Authorization: Bearer <your Keera key>" \
  -H "Content-Type: application/json" \
  -d '{"model": "my-model", "max_tokens": 512, "messages": [{"role": "user", "content": "Hello"}]}'
```

On the platform, the **Usage** page shows the request under the key from step 1.

## What works through Keera

| Keera API | On the platform |
|---|---|
| Chat Completions, streamed or not | Works for every model with the OpenAI API. |
| Anthropic Messages and OpenAI Responses | Work for the same models. Keera translates them to Chat Completions. |
| Embeddings, rerank | Work when the deployed model serves that operation. Choose the matching **Kind** under **Advanced options**. The platform forwards the request to the model; the model decides. |
| Transcription | Does not work. The platform reads the model name from a JSON body under `/v1`, and a file upload has none. Call the model's own path on the platform directly (see [Passthrough APIs](../inference-api/passthrough-apis.md)). |

A model that answers only an API of its own (OCR and others) is not in `/v1/models` and cannot be added to Keera. Call it directly too.

## When Keera shows an error

Keera passes the platform's own errors on unchanged. For a connection problem, Keera's client sees only `upstream_unavailable`; `keera model check` and Keera's log show the reason.

| Keera shows | Cause | Next step |
|---|---|---|
| The check says `certificate signed by unknown authority` | Keera does not trust the platform's certificate. | Do step 3 again. Check that the file is mounted at the path in step 3, that it is readable (`chmod 644`), and that the container was created again. |
| `502`, code `upstream_unavailable`, always | Keera cannot reach the inference API, or does not trust its certificate. | Run `keera model check <alias>` for the reason. From Keera's machine, `curl --cacert onprem-ai-root-ca.crt https://<address>/healthz` answers `{"status":"ok"}`. If not, check the address, the port (443 by default) and the firewall between the two. |
| `502`, code `upstream_unavailable`, only for long answers that are not streamed | The answer took longer than Keera waits. Keera's log says `timeout awaiting response headers`. | Do step 4, or use streaming. |
| The check names `KEERA_UPSTREAM_DENY` | The backend URL is an address that Keera blocks, for example `127.0.0.1`. | Use the address from the **APIs** page, also when both run on the same machine. |
| The check names `KEERA_UPSTREAM_PRIVATE` | Your Keera Gateway limits the internal hosts that it may call. | Add the platform's address, without `https://` and port, to `KEERA_UPSTREAM_PRIVATE`. |
| `401`, `This API gateway requires an API gateway key` | The model in Keera has no provider key. | Set **Provider key**, or run `keera model set <alias> --api-key @onprem-ai-key`. |
| `401`, `This API gateway key is not accepted by this API gateway`, or `This API gateway key was revoked` | The provider key is wrong, or it was revoked. | Create a new key on the **APIs** page and store it in Keera. |
| `401` with another text | The problem is the client's own Keera key, not the key from step 1. | Check the client's key in Keera. |
| `404`, code `no_such_route` | No deployed model has the name in **Backend model**, or the **Backend URL** does not end in `/v1`. The text says which. | Copy the model name from the **APIs** page again, and check the URL. |
| `404`, code `model_not_found` | Keera has no model with this alias, or the client's key may not use it. | Check the alias and the guardrails in Keera. |
| `503`, code `model_not_available` | The model is deployed, but no replica of it can answer now: it is starting, restarting, or its inference node is not connected. | Open the **Status** page for the model's state, and retry after the time `Retry-After` names. |
| `503`, code `model_busy` | Keera's own limit, **Requests at once**, is reached. | Raise it or set it to 0 in Keera. |
| `503` with another code and `Retry-After` | The model has no room for the request now. | Retry after the time the header names. If it happens often, see [How the Gateway Refuses Work](../../concepts/concurrency-and-overload.md). |
