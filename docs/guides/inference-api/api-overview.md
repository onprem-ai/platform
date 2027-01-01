---
title: API Overview
order: 20
description: The gateway surface: /v1 endpoints with one path per schema, passthrough APIs, auth, and the error envelope.
---

Every deployed model is served through the API gateway. You call the gateway, not the engines. The examples in these API pages use the placeholder base URL `https://<platform-address>` and a placeholder key. The API gateway answers over HTTPS, by default on port 443, with a certificate from the control plane's root CA (see [Trusting the control plane in your browser](../certificates-and-network/browser-certificate-trust.md)). For clients that cannot use HTTPS, an administrator can also allow plain HTTP, which is not encrypted (see **Plain HTTP for API clients that cannot use HTTPS** in [Changing addresses and ports](../certificates-and-network/changing-addresses-and-ports.md)). Your platform's real endpoint, your API gateway keys, and per-model curl examples are shown on the **APIs** page (`/apis`) in this app. For interactive use, the **Playground** page (`/playground`) sends real requests through this same gateway.

## Generate traffic in Playground

Choose a deployed chat model, gateway endpoint and key in **Playground → Load generator**. Set **Parallel requests** and switch the generator on. This browser tab sends two short requests to estimate the token count of random words. It then sends streaming chat completions directly to the gateway until you switch it off. The live totals exclude the two calibration requests.

Each request draws its prefill (prompt) and decode (answer) lengths independently. Prefill lengths are approximate. **Request full decode length** asks the engine to ignore its end token. Turn it off if the engine rejects `ignore_eos` or should finish naturally.

With **Time between requests** off, each worker starts a new request as soon as its response ends. Switch it on to set a delay in milliseconds for each worker. For example, **From** 250 **To** 1000 makes each worker wait between a quarter of a second and one second. Workers can still send requests at the same time. Changes to the range apply to current waits and count time already spent waiting. Switching off the delay releases waiting workers immediately.

For all three ranges, **Uniform** gives each integer the same chance. **Log-uniform** gives equal weight to each doubling and requires a positive minimum. Set both bounds to the same number for a fixed value.

You can edit the settings while the generator runs. Increasing parallelism starts more workers immediately. Decreasing it lets active requests finish. Invalid values pause new requests until you correct them. Switching the generator off, leaving it, or changing the model, endpoint or key cancels outstanding requests in the browser. A request error also stops the generator and shows the reason.

**Open Traffic** shows the gateway's live window in another tab. Open **All deployments** and hover over a service or replica, or use the arrow keys, to preview its gauges, median lines and request counts. Other traffic stays visible at lower contrast. Click or press Enter to keep the selection. Move away or press Escape to restore the previous view. Select **All deployments** to clear the selection.

## Endpoints

| Method | Path | What it does |
|---|---|---|
| POST | `/v1/chat/completions` | Chat completions, OpenAI schema |
| POST | `/v1/messages` | Chat messages, Anthropic schema |
| GET | `/v1/models` | List models callable through the OpenAI-schema route |
| ANY | `/<prefix>/...` | Passthrough APIs of non-LLM services (OCR etc.), routed by path prefix, see Passthrough APIs |

GET requests to other paths under `/v1/` return 404. POST requests to other `/v1/` paths are forwarded to the engine unchanged -- the `model` name in the body selects the route, so an engine operation the table does not name (for example `/v1/embeddings`) is reachable when the engine serves it.

## Which replica answers

A model deployed with several replicas answers through all of them. For chat requests (`/v1/chat/completions`, `/v1/completions`, `/v1/messages`) the API gateway prefers the replica that recently served the same beginning of a prompt -- a shared system prompt, the earlier turns of a conversation, the steps of an agent -- because that replica can reuse the work it already did, and it avoids replicas with a long queue. Other requests go to any replica of the model.

On these paths you do not choose the replica, and usually you do not need to: send the same system prompt and conversation history the same way each time, and repeated prompts get faster. This only helps models whose deploy profile has prefix caching on. If the API gateway cannot make this choice for a while, it spreads requests across the replicas instead: models keep answering, repeated prompts are slower, and the `ApiGatewayReplicaSelectionFallback` alert names an error report with the cause. How the choice works, and how to write prompts that benefit: [How the Gateway Chooses a Replica](../../concepts/replica-routing.md).

To send a request to one inference service or one replica yourself, for example to compare two services that serve the same model name, use the debug paths: [Requests to One Service or Replica](one-service-or-replica.md).

## One path, one schema

`/v1/chat/completions` is always parsed as an OpenAI chat completion. `/v1/messages` is always parsed as an Anthropic Messages request. The path selects the schema. No header changes it.

## Authentication

All endpoints (except health) require an API gateway key. A key starts with `onprem-gw-`. Send it in one of two headers:

```
Authorization: Bearer onprem-gw-your-key
```

```
x-api-key: onprem-gw-your-key
```

OpenAI clients send the first header and Anthropic clients send the second. Both work on every path. When a request has both, the gateway reads `Authorization`.

A missing, unknown, or revoked key returns HTTP 401. An unreachable key database returns 503. Keys are created and shown on the APIs page (`/apis`).

The `anthropic-version` header is optional. If it is present and not `2023-06-01`, the gateway logs a server-side warning and processes the request anyway. It never rejects on the version.

## Error envelope

Errors from the gateway itself use one JSON envelope. OpenAI-schema paths:

```json
{"error": {"message": "...", "type": "...", "code": "..."}}
```

Anthropic-schema paths (`/v1/messages`) use the Anthropic error shape instead. The `code` field names the refusal:

| `code` | When |
|---|---|
| `no_such_route` | The API gateway has no route for the request: no deployed model has that name, the path is not one of the gateway's paths, or a [debug path](one-service-or-replica.md) names a port the model does not answer on (HTTP 404). The answer comes from the API gateway, not from a model. |
| `model_not_available` | The model is deployed, but no running replica of it can take the request now (HTTP 503, `Retry-After: 5`) |
| `invalid_request_error` | The body is not valid for the route |
| `request_too_large` | The request body is above the limit (HTTP 413) |
| `ttft_deadline_exceeded` | A streamed request produced no first token within the deadline (HTTP 503, `Retry-After: 2`) |
| `concurrency_budget_exceeded` | The inference node already carries 2000 requests through the gateway (HTTP 503, `Retry-After: 2`) |
| `kv_cache_utilization_exceeded` | Defined in the gateway's error vocabulary; not enforced today |
| `upstream_failure` | The engine returned an error, or was unreachable |
| `missing_api_key`, `invalid_api_key`, `revoked_api_key` | The key is missing, unknown, or revoked (HTTP 401) |
| `auth_unavailable` | The key database could not be reached (HTTP 503) |

Overload refusals are **503**, not 429. They carry a `Retry-After` header -- back off instead of hot-retrying.

Passthrough API responses are the exception: the backend service's status code and body are returned verbatim (see Passthrough APIs).

For the full refusal behavior and client guidance, see [How the Gateway Refuses Work](../../concepts/concurrency-and-overload.md).

## How many requests it refused, and why

The API gateway counts every request it refuses in the series
`onprem_ai_api_gateway_rejections_total`. Its `reason` label is the `code` above, spelled
without `_exceeded` and `_error` (`concurrency_budget`, `ttft_deadline`,
`kv_cache_utilization`, `invalid_request`), plus `client_disconnected` for a client that
closed its connection before the answer started. The labels `routing_model_id` and
`api_gateway_key_name` name the model and the key when the gateway knew them. The refusals
of the last hour, by reason:

```promql
sum by (reason) (increase_pure(onprem_ai_api_gateway_rejections_total[1h]))
```

Run it in Grafana or through the control plane's time series query (MCP: `time_series_read`,
operation `query`). An empty answer means the gateway refused nothing in that hour.

## Every request without a usable answer

A request can also fail after a model took it. The **Usage** page shows both kinds in its
"unsuccessful" lanes, by reason, by model and by API gateway key (MCP: `usage_read`, operation
`gateway_unsuccessful_requests`, also with the times; HTTP:
`GET /api/v1/usage/gateway/unsuccessful-requests-timeline`):

| Reason | What happened | Who acts |
|---|---|---|
| `missing_api_key`, `invalid_api_key`, `revoked_api_key` | The request carried no valid key | The client |
| `no_such_route` | Nobody deployed a model with that name, or the path does not exist | The client |
| `invalid_request`, `request_too_large` | The request's body is not valid, or is above the limit | The client |
| `engine_answered_4xx` | The engine refused the request, for example because the prompt is too long | The client |
| `client_disconnected` | The client left before the answer started, often because of its own time limit | The client. When it happens often, check how long the model takes to its first token |
| `client_disconnected_during_answer` | The client left during the answer. Normal when a person stops a chat | Nobody, or the client |
| `concurrency_budget`, `ttft_deadline` | Too many requests at once, or no first token in time | The operator: the model is at its capacity, or its engine hangs |
| `model_not_available` | The model is deployed, but no replica could take the request | The operator |
| `upstream_failure` | The API gateway could not reach the engine, or the engine failed before the answer started | The operator: read the error report of that time |
| `engine_answered_5xx`, `answer_broke_off` | The engine failed, or the answer ended early | The operator: read the replica's log at that time |
| `auth_unavailable` | The API gateway could not check the key | The operator |

A request that never reached the API gateway (a wrong address, a client that does not trust
the platform's certificate) is counted nowhere on the platform: ask the client for its own
error.
