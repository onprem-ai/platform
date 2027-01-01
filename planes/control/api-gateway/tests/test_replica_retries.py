"""A request a replica provably never took goes to another replica of the same model;
nothing else is retried, and the administrator's setting bounds it."""

from unittest.mock import AsyncMock

import pytest
from tunnel_support import TunnelNode, TunnelReply, openai_upstreams

from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.inference_node_authentication import PostgresInferenceApiTunnelSecurity
from api_gateway.replica_retries import (
    MAXIMUM_BACKOFF_MILLISECONDS,
    MAXIMUM_MAX_ATTEMPTS,
    GatewaySettings,
    ReplicaRetrySettings,
)
from api_gateway.tunnel import (
    ConnectedInferenceNode,
    InferenceTunnelRegistry,
    ReplicaRequestFailed,
)
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb

REPLICAS = ("replica-a", "replica-b", "replica-c")


async def _registry_with_replicas(
    node: TunnelNode, settings: ReplicaRetrySettings, replicas: tuple[str, ...] = REPLICAS[:2]
) -> tuple[InferenceTunnelRegistry, ConnectedInferenceNode, GatewayMetrics]:
    source = GatewaySettings()
    source.retries = settings
    metrics = GatewayMetrics()
    registry = InferenceTunnelRegistry(metrics=metrics, gateway_settings=source)
    connection = node.connection()
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a",
                    inference_service_replica_id=replica,
                    routing_model_id="qwen",
                    api_family_upstreams=openai_upstreams(),
                )
                for replica in replicas
            ],
        ),
    )
    return registry, connection, metrics


def _replica_of(reply: TunnelReply) -> str:
    return reply.path.split("/replicas/", 1)[1].split("/", 1)[0]


async def _request(registry: InferenceTunnelRegistry):
    return await registry.request_for_routing_model_id(
        routing_model_id="qwen", method="POST", path="/v1/chat/completions",
        headers=[], body=b'{"model":"qwen"}', api_protocol="API_PROTOCOL_OPENAI",
    )


@pytest.mark.parametrize(
    "refusal", ["inference-service-request-not-delivered", "inference-service-replica-not-routable"]
)
async def test_a_request_the_replica_never_took_goes_to_the_other_replica(refusal: str) -> None:
    node = TunnelNode()
    await node.serve()
    first: list[str] = []

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        if not first:
            first.append(_replica_of(reply))
            reply.refuse(refusal, 'Post "http://127.0.0.1:32779/v1/chat/completions": write: broken pipe', 502)
            return
        reply.respond_start(200)
        await reply.respond_body(b'{"answer":42}')
        await reply.respond_end()

    node.script = script
    registry, _connection, metrics = await _registry_with_replicas(node, ReplicaRetrySettings())
    try:
        selected, head, body = await _request(registry)
        assert head.status_code == 200
        assert b"".join([chunk async for chunk in body]) == b'{"answer":42}'
        assert selected.route.inference_service_replica_id != first[0]
        assert [(a.inference_service_replica_id, a.outcome) for a in selected.attempts] == [(first[0], refusal)]
        assert metrics.replica_retries_total.labels(refusal)._value.get() == 1
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_failure_after_the_replica_answered_is_never_retried() -> None:
    """An engine that answered an error took the request: its answer is the client's."""
    node = TunnelNode()
    await node.serve()

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        reply.respond_start(500)
        await reply.respond_body(b'{"error":"engine"}')
        await reply.respond_end()

    node.script = script
    registry, _connection, _metrics = await _registry_with_replicas(node, ReplicaRetrySettings())
    try:
        _selected, head, body = await _request(registry)
        assert head.status_code == 500
        assert [chunk async for chunk in body]
        assert len(node.received) == 1
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_failure_that_does_not_prove_the_request_untaken_is_not_retried() -> None:
    node = TunnelNode()
    await node.serve()

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        reply.refuse("inference-service-request-failed", "the engine broke mid-answer", 502)

    node.script = script
    registry, _connection, _metrics = await _registry_with_replicas(node, ReplicaRetrySettings())
    try:
        with pytest.raises(ReplicaRequestFailed) as failed:
            await _request(registry)
        assert failed.value.refusal_code == "inference-service-request-failed"
        assert len(node.received) == 1
    finally:
        await node.aclose()
        await registry.aclose()


async def test_retries_switched_off_answer_the_first_failure() -> None:
    node = TunnelNode()
    await node.serve()

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        reply.refuse("inference-service-request-not-delivered", "connection refused", 502)

    node.script = script
    registry, _connection, _metrics = await _registry_with_replicas(node, ReplicaRetrySettings(enabled=False))
    try:
        with pytest.raises(ReplicaRequestFailed):
            await _request(registry)
        assert len(node.received) == 1
    finally:
        await node.aclose()
        await registry.aclose()


async def test_the_attempts_are_bounded_and_the_error_names_each_one() -> None:
    node = TunnelNode()
    await node.serve()

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        reply.refuse("inference-service-request-not-delivered", "connection refused", 502)

    node.script = script
    registry, _connection, _metrics = await _registry_with_replicas(
        node, ReplicaRetrySettings(max_attempts=2), replicas=REPLICAS
    )
    try:
        with pytest.raises(ReplicaRequestFailed) as failed:
            await _request(registry)
        assert len(node.received) == 2
        tried = [_replica_of(reply) for reply in node.received]
        assert len(set(tried)) == 2, "a replica was tried twice"
        assert [a.inference_service_replica_id for a in failed.value.attempts] == tried
        assert "attempts: replica" in str(failed.value)
        assert failed.value.routing_context()["attempts"].count("inference-service-request-not-delivered") == 2
    finally:
        await node.aclose()
        await registry.aclose()


async def test_with_no_other_replica_the_first_failure_is_answered() -> None:
    node = TunnelNode()
    await node.serve()

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        reply.refuse("inference-service-replica-not-routable", "being removed", 503)

    node.script = script
    registry, _connection, _metrics = await _registry_with_replicas(
        node, ReplicaRetrySettings(max_attempts=5), replicas=("replica-a",)
    )
    try:
        with pytest.raises(ReplicaRequestFailed) as failed:
            await _request(registry)
        assert failed.value.refusal_code == "inference-service-replica-not-routable"
        assert len(node.received) == 1
    finally:
        await node.aclose()
        await registry.aclose()


def test_settings_from_the_row_are_defaulted_and_bounded() -> None:
    assert ReplicaRetrySettings.from_columns(None, None, None) == ReplicaRetrySettings()
    bounded = ReplicaRetrySettings.from_columns(False, 99, 999_999)
    assert bounded == ReplicaRetrySettings(
        enabled=False, max_attempts=MAXIMUM_MAX_ATTEMPTS, backoff_milliseconds=MAXIMUM_BACKOFF_MILLISECONDS
    )
    assert ReplicaRetrySettings.from_columns(True, 0, -5).max_attempts == 1


async def test_the_backoff_is_waited_before_each_further_attempt() -> None:
    node = TunnelNode()
    await node.serve()
    refused: list[str] = []

    async def script(_node: TunnelNode, reply: TunnelReply) -> None:
        if not refused:
            refused.append(_replica_of(reply))
            reply.refuse("inference-service-request-not-delivered", "connection refused", 502)
            return
        reply.respond_start(200)
        await reply.respond_end()

    node.script = script
    source = GatewaySettings()
    source.retries = ReplicaRetrySettings(backoff_milliseconds=250)
    waits: list[float] = []

    async def record_wait(seconds: float) -> None:
        waits.append(seconds)

    registry = InferenceTunnelRegistry(gateway_settings=source, retry_wait=record_wait)
    connection = node.connection()
    await registry.register(connection)
    await registry.replace_routes(
        connection,
        pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a", inference_service_replica_id=replica,
                    routing_model_id="qwen", api_family_upstreams=openai_upstreams(),
                )
                for replica in REPLICAS[:2]
            ],
        ),
    )
    try:
        _selected, head, body = await _request(registry)
        assert head.status_code == 200
        _ = [chunk async for chunk in body]
        assert waits == [0.25]
    finally:
        await node.aclose()
        await registry.aclose()


async def test_engine_streaming_uses_the_gateway_refresh_and_keeps_the_last_success():
    settings = GatewaySettings()
    membership = PostgresInferenceApiTunnelSecurity(database_url="unused", gateway_settings=settings)
    pool = AsyncMock()
    assert not settings.stream_for_non_streaming_clients
    pool.fetchrow.return_value = {
        "api_gateway_retries_enabled": False,
        "api_gateway_retry_max_attempts": 3,
        "api_gateway_retry_backoff_milliseconds": 10,
        "api_gateway_stream_for_non_streaming_clients": True,
    }
    await membership._refresh_gateway_settings(pool)
    assert settings.stream_for_non_streaming_clients
    assert not settings.retries.enabled
    pool.fetchrow.side_effect = RuntimeError("___probe___database unavailable")
    await membership._refresh_gateway_settings(pool)
    assert settings.stream_for_non_streaming_clients and not settings.retries.enabled
    pool.fetchrow.side_effect = None
    pool.fetchrow.return_value = None
    await membership._refresh_gateway_settings(pool)
    assert not settings.stream_for_non_streaming_clients and settings.retries.enabled
