---
title: How the Gateway Refuses Work
order: 2
description: The API gateway's fast rejection: the first-token deadline, size limits, missing models, auth refusals, the error codes, and how a client should react.
---

An LLM engine's real capacity limit is GPU memory for the KV cache, measured in **tokens**, not requests. One 100k-token request can cost more than fifty 2k-token requests. When too much work is admitted, everything degrades at once: time-to-first-token explodes for every client.

The API gateway therefore keeps no queue of its own and rejects fast at its limits; a model's engine queues what it cannot run at once. A rejected request costs the client one cheap retry. An over-admitted request costs every client seconds of latency.

## What the Gateway Enforces Today

| Refusal | What happened | Error code |
|---|---|---|
| First-token deadline | A streamed request produced no first token within the deadline. The gateway drops it and stops the engine generating for nobody. | `ttft_deadline_exceeded` |
| No such route | No deployed model has the name, the path is not one of the API gateway's paths, or a debug path names a port the model does not answer on. HTTP 404 from the API gateway; a retry does not help. | `no_such_route` |
| No routable replica | The model is deployed, but no running replica of it can take the request now. HTTP 503 with `Retry-After: 5`; retry. | `model_not_available` |
| Request too large | The request body is above the limit. | `request_too_large` |
| Response too large | The response is above the limit. The stream is cut. | (stream error) |
| Upstream failure | The engine returned an error, or was unreachable. | `upstream_failure` |
| Bad request | The body is not valid JSON for the route. | `invalid_request_error` |
| Auth refusal | The key is missing, unknown, revoked, or the auth check could not run. | `missing_api_key`, `invalid_api_key`, `revoked_api_key`, `auth_unavailable` |

The first-token deadline grows with the size of the request: at least 10 seconds, about 5 minutes for a half-megabyte prompt, and never more than 10 minutes. First-token refusals return HTTP `503` with a `Retry-After: 2` header, no-replica refusals with `Retry-After: 5`. A too-large request returns `413`. Back off instead of hot-retrying.

A model's engine decides how many requests it runs at once and queues the rest. The gateway itself carries at most 2000 requests at once to one inference node, far more than its engines run: a request beyond that is refused at once with HTTP `503`, the code `concurrency_budget_exceeded` and `Retry-After: 2`, so an overload ends in a refusal the client can act on and never in a lost connection to the inference node. The error vocabulary also defines `kv_cache_utilization_exceeded`; the gateway does not enforce it today, and a client must not design around it.

## Long Requests

A request may take up to 10 minutes, and the gateway keeps it alive while the model works. What a client sees on each limit, and what a proxy or load balancer in front of the gateway must allow, is in [Long Requests and Timeouts](long-requests-and-timeouts.md).

## How a Client Should React

1. Read the `code` field in the error body. It names the refusal.
2. Honor `Retry-After`. Retry with backoff and jitter.
3. On `model_not_available`, check that the model is deployed and ready before you retry.
4. On `request_too_large`, send less data. The request limit is 16 MiB.
5. Declare a small `max_tokens` on every request. A smaller declared value lets the model serve more requests in parallel.

## Where the Numbers Appear

The gateway counts every refusal in its metrics, one series per reason: `onprem_ai_api_gateway_rejections_total`. The **Usage** page and the APIs page show request and token usage per model and per API gateway key.

The **Usage** page also shows every request without a usable answer, in total, per model and per API gateway key. The bar has three colors:

- **Red, engine failure**: the engine or the connection to it failed, or the answer broke off.
- **Orange, limit reached**: the platform was over capacity, the first token came too late, or the request was too large.
- **Gray, other**: for example an unknown model name, a model that is not available, a wrong API gateway key, or a client that left.

Point at a bar to see each reason with its count. The percentage is the share of all requests. A request for an unknown model name, or without a valid key, counts in the total only.
