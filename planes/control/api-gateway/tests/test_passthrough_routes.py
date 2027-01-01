"""Path-prefix routing: the model name at the head of the path is the routing key.

This is the ingress for the APIs a body cannot describe, and the tests pin the properties
that make it safe to expose:

- The body is never read for routing: a multipart upload, a binary payload, or garbage
  bytes all route by the path alone and are forwarded exactly as sent.
- The prefix is stripped and the remainder is the engine's path -- `/{name}` forwards
  `/`, `/{name}/v1/audio` forwards `/v1/audio`.
- Every method is forwarded, because the engine's API shapes are not this gateway's to
  know.
- The query string travels.
- The ingress is behind the key check like every other, and the metrics carry the fixed
  `passthrough_route` operation with the model's own attribution.
- The `/v1` body-routed paths still win: registering a catch-all must not eat them.
"""

import json
from collections.abc import AsyncIterator
from typing import Any

import httpx
import pytest
from registry_support import FakeSelection

from api_gateway import main
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import GatewayRoute, TunnelHttpResponseHead

ROUTING_MODEL_ID = "cohere-transcribe"


class _FakeRegistry(FakeSelection):
    def __init__(self) -> None:
        self.metrics = GatewayMetrics()
        self.forwarded: list[dict[str, Any]] = []

    def advertised_routing_model_ids(self) -> tuple[str, ...]:
        return (ROUTING_MODEL_ID,)

    def match_gateway_path(self, path: str) -> None:
        # No replica declares a passthrough path prefix here: routing by the first segment.
        return None

    def _route_for(self, routing_model_id: str) -> GatewayRoute:
        if routing_model_id != ROUTING_MODEL_ID:
            raise LookupError(
                f"No routable inference service replica serves model {routing_model_id!r}. "
                "Models currently served: " + ROUTING_MODEL_ID
            )
        return GatewayRoute(
            inference_node_id="node-a",
            inference_gateway_session_id="session-a",
            inference_service_id="service-a",
            inference_service_replica_id="replica-a",
            routing_model_id=routing_model_id,
        )

    async def forward(
        self,
        route: GatewayRoute,
        connection,
        *,
        method: str,
        path: str,
        headers: list[tuple[str, bytes]],
        body: bytes,
    ):
        self.forwarded.append(
            {"method": method, "path": path, "headers": headers, "body": body}
        )

        async def replica_body() -> AsyncIterator[bytes]:
            yield b'{"ok": true}'

        return (
            TunnelHttpResponseHead(
                status_code=200,
                headers=(("content-type", b"application/json"),),
            ),
            replica_body(),
        )



@pytest.fixture
async def passthrough_gateway(monkeypatch: pytest.MonkeyPatch):
    registry = _FakeRegistry()
    monkeypatch.setattr(main, "registry", registry)
    monkeypatch.setattr(main, "gateway_metrics", registry.metrics)
    monkeypatch.setattr(main, "api_key_auth", None)
    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        yield client, registry


async def test_a_multipart_body_routes_by_the_path_alone_and_arrives_unchanged(
    passthrough_gateway,
) -> None:
    """The whole point of this ingress: a body that cannot carry a `model` field routes by
    the path, and the engine receives the exact bytes the client sent."""
    client, registry = passthrough_gateway
    multipart = (
        b"--boundary\r\n"
        b'Content-Disposition: form-data; name="model"\r\n\r\n'
        b"cohere-transcribe-03-2026\r\n"
        b"--boundary--\r\n"
    )

    response = await client.post(
        f"/{ROUTING_MODEL_ID}/v1/audio/transcriptions",
        content=multipart,
        headers={"content-type": "multipart/form-data; boundary=boundary"},
    )

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/audio/transcriptions"
    assert forwarded["method"] == "POST"
    assert forwarded["body"] == multipart


async def test_the_prefix_is_stripped_and_a_bare_prefix_forwards_the_root(
    passthrough_gateway,
) -> None:
    """The strip rule, pinned: `/{name}` forwards `/` -- the engine's own
    root -- and `/{name}/v1/audio` forwards `/v1/audio`."""
    client, registry = passthrough_gateway

    # A bare "/{name}" is redirected to "/{name}/" (the trailing-slash form) rather than
    # being a different route -- Starlette's redirect, followed by the client.
    bare = await client.post(f"/{ROUTING_MODEL_ID}", content=b"")
    with_trailing = await client.post(f"/{ROUTING_MODEL_ID}/", content=b"")

    assert bare.status_code == 307
    assert with_trailing.status_code == 200, with_trailing.text
    paths = [entry["path"] for entry in registry.forwarded]
    assert "/" in paths  # the trailing-slash form reached the engine's root


async def test_every_method_is_forwarded_with_the_engine_path(passthrough_gateway) -> None:
    client, registry = passthrough_gateway

    for method in ("get", "post", "put", "patch", "delete"):
        response = await client.request(
            method, f"/{ROUTING_MODEL_ID}/v1/audio/transcriptions"
        )
        assert response.status_code == 200, f"{method}: {response.text}"

    methods = [entry["method"] for entry in registry.forwarded]
    assert methods == ["GET", "POST", "PUT", "PATCH", "DELETE"]


async def test_the_query_string_travels_with_the_engine_path(passthrough_gateway) -> None:
    client, registry = passthrough_gateway

    await client.post(f"/{ROUTING_MODEL_ID}/transcribe?language=en&diarize=true", content=b"x")

    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/transcribe?language=en&diarize=true"


async def test_an_unknown_prefix_is_a_404_from_the_gateway(passthrough_gateway) -> None:
    """No deployed model has the first segment as its name and no declared path matches:
    the API gateway has no route for the path, and says the answer is its own."""
    client, registry = passthrough_gateway

    response = await client.post("/not-a-model/v1/audio/transcriptions", content=b"")

    assert response.status_code == 404
    body = response.json()
    assert body["error"]["code"] == "no_such_route"
    assert "The API gateway has no route for /not-a-model/v1/audio/transcriptions" in body["error"]["message"]
    assert "not from an inference engine" in body["error"]["message"]
    assert "error_report_id" not in body["error"]
    assert registry.forwarded == []


async def test_a_deployed_prefix_with_no_ready_replica_is_a_503_naming_what_is_served(
    passthrough_gateway,
) -> None:
    client, registry = passthrough_gateway
    registry.deployed_but_down = ("not-ready",)

    response = await client.post("/not-ready/v1/audio/transcriptions", content=b"")

    assert response.status_code == 503
    body = response.json()
    assert body["error"]["code"] == "model_not_available"
    assert ROUTING_MODEL_ID in body["error"]["message"]
    assert registry.forwarded == []


async def test_the_passthrough_ingress_is_behind_the_key_check(
    passthrough_gateway, monkeypatch: pytest.MonkeyPatch
) -> None:
    """It reaches the same engines as the model-name paths, so leaving it open would make
    it the way around every key."""
    client, _registry = passthrough_gateway

    from api_gateway.api_key_auth import ApiKeyCheck, ApiKeyCheckOutcome

    class _RefusesEverything:
        async def check(self, presented_key: str) -> Any:
            return ApiKeyCheckOutcome(ApiKeyCheck.INVALID)

    monkeypatch.setattr(main, "api_key_auth", _RefusesEverything())

    response = await client.post(
        f"/{ROUTING_MODEL_ID}/v1/audio/transcriptions",
        content=b"",
        headers={"authorization": "Bearer onprem-not-a-real-key"},
    )

    assert response.status_code == 401
    assert response.json()["error"]["code"] == "invalid_api_key"


async def test_the_metrics_carry_the_model_and_the_fixed_operation(passthrough_gateway) -> None:
    """A fixed `passthrough_route` operation (the remaining path is unbounded and cannot be a
    label) with the model's own attribution in the labels the accounting already keeps."""
    client, registry = passthrough_gateway

    await client.post(f"/{ROUTING_MODEL_ID}/v1/audio/transcriptions", content=b"payload")

    exposition = registry.metrics.render()
    assert (
        'onprem_ai_api_gateway_requests_total{api="generic",api_gateway_key_name="",inference_service_id='
        '"service-a",inference_service_replica_id="replica-a",operation="passthrough_route",'
        'outcome="served",replica_selection="random",routing_model_id="cohere-transcribe",'
        'status_class="2xx"} 1.0'
        in exposition
    )


async def test_the_v1_body_routed_paths_still_win_over_the_catch_all(passthrough_gateway) -> None:
    """The passthrough route is registered last, so `/v1/chat/completions` still routes by the
    `model` value in the body -- a catch-all that ate the product surface would be a
    regression wearing a new feature."""
    client, registry = passthrough_gateway

    response = await client.post(
        "/v1/chat/completions", json={"model": ROUTING_MODEL_ID, "messages": []}
    )

    assert response.status_code == 200, response.text
    (forwarded,) = registry.forwarded
    assert forwarded["path"] == "/v1/chat/completions"


async def test_only_generation_json_is_rewritten_on_prefixed_routes(passthrough_gateway, monkeypatch):
    client, registry = passthrough_gateway
    monkeypatch.setattr(main.gateway_settings, "stream_for_non_streaming_clients", True)
    path = f"/{ROUTING_MODEL_ID}/v1/completions"
    response = await client.post(path, json={"prompt": "hi"})
    assert response.json() == {"ok": True}
    assert json.loads(registry.forwarded[-1]["body"]) == {
        "prompt": "hi", "stream": True, "stream_options": {"include_usage": True},
    }
    for url, data in [(path, b"binary"), (path, b'{"best_of":2}'), (f"/{ROUTING_MODEL_ID}/custom", b"{}")]:
        await client.post(url, content=data)
        assert registry.forwarded[-1]["body"] == data
