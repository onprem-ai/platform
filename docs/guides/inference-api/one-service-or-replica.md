---
title: Requests to One Service or Replica
order: 25
description: Send a request to one inference service or one replica through the API gateway, for example to compare two services that serve the same model name.
---

The normal paths (`/v1/...` and the passthrough path prefixes) route by model name, and the API gateway chooses the replica (see [API Overview](api-overview.md)). When you must choose yourself, use the debug paths. They reach one inference service, or one replica, by its id:

```
ANY https://<platform-address>/_debug/services/<inference_service_id>/<container>/<port>/<path>
ANY https://<platform-address>/_debug/replicas/<inference_service_replica_id>/<container>/<port>/<path>
```

- `/_debug/services/...`: the API gateway chooses one routable replica of that service only.
- `/_debug/replicas/...`: exactly that replica, with no choice.

Use them when:

- two inference services serve the same model name, for example the running revision of a model and a candidate revision deployed next to it, and you want to benchmark or compare each one separately. On `/v1` the gateway chooses by the prompt's prefix, so a client cannot choose the service;
- an inference service has no model name, so only its id reaches it;
- you look at one replica that answers differently from the others.

## What the path holds

| Part | Where it comes from |
|---|---|
| `<inference_service_id>`, `<inference_service_replica_id>` | `inference_services_read`, operation `overview` (MCP), or `GET /api/v1/inference-services/overview`: one row per service, with one row per replica. |
| `<container>`, `<port>` | The `container` and `port` of the API in the model's deploy profile (its `api` section, for example `api.openai`). `inference_services_read`, operation `get`, gives each replica's `debug_service_path`: the service path of its main API, with container and port already filled in. |
| `<path>` | The path the container receives, unchanged, with the query string. For an OpenAI-schema engine: `v1/chat/completions`. |

## How the request is handled

- Authentication is the same as on every other path: an API gateway key in `Authorization: Bearer` or `x-api-key`.
- Any method. The method, headers, body and response pass through unchanged. Headers that start with `X-Onprem-Ai-` are the gateway's own and are removed before the request reaches the model.
- The gateway does not read the body. The `model` field in a chat request goes to the engine as it is, so send the name the engine serves.
- The response header `X-Onprem-Ai-Inference-Service-Replica-Id` names the replica that answered. On a services path, it tells you which replica the gateway chose.

## Example

A chat completion from one inference service whose OpenAI API runs in container `inference` on port `8080`:

```bash
curl -i https://<platform-address>/_debug/services/<inference_service_id>/inference/8080/v1/chat/completions \
  -H "Authorization: Bearer onprem-gw-your-key" \
  -H "Content-Type: application/json" \
  -d '{"model": "<model-name>", "messages": [{"role": "user", "content": "Hello"}]}'
```

To compare two services that serve the same model name, point a benchmark client at each service's path in turn, with the same requests.

## Errors

The refusals use the [error envelope](api-overview.md) of the API gateway:

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request_error` | `<port>` is not a number from 1 to 65535. |
| 404 | `no_such_route` | The container and port are not an API of the model's deploy profile. |
| 503 | `model_not_available` | The service has no routable replica now, or the replica is not running and serving, or its inference node is not connected. The message says which. |
| 401 | `missing_api_key`, `invalid_api_key`, `revoked_api_key` | The key is missing, unknown, or revoked. |

Every other answer is the model's own.
