"""Every inference API tunnel session end is counted, at the moment it happens.

The open-sessions gauge is sampled once per push interval, so a session that drops and
reconnects between two samples never shows in it: that is how a connection that was cut
every ten minutes for a whole day stayed invisible. These tests pin the counters that
cannot miss an end, the reason each end carries, and that the gateway's own shutdown and
a node's replacement session never count as disruptions.
"""

import asyncio

from prometheus_client import CollectorRegistry
from tunnel_support import (
    ENGINE_UPSTREAM,
    TestRoot,
    TunnelNode,
    connect_inference,
    hello,
    node_channel,
    serve_tunnel,
    tunnel_security,
)

from api_gateway import tunnel
from api_gateway.gateway_metrics import GatewayMetrics, TunnelSessionEndReason
from api_gateway.tunnel import (
    ConnectedInferenceNode,
    GatewayRoute,
    InferenceTunnelRegistry,
)


def _registry() -> tuple[InferenceTunnelRegistry, GatewayMetrics]:
    metrics = GatewayMetrics(registry=CollectorRegistry())
    return InferenceTunnelRegistry(metrics=metrics), metrics


def _value(metrics: GatewayMetrics, series: str) -> float | None:
    for line in metrics.render().splitlines():
        if line.split(" ")[0] == series:
            return float(line.rsplit(" ", 1)[1])
    return None


async def test_a_lost_session_is_counted_with_its_duration_and_interrupted_requests() -> None:
    registry, metrics = _registry()
    node = TunnelNode()
    await node.serve()
    connection = node.connection()
    await registry.register(connection)
    route = GatewayRoute(
        inference_node_id="node-a",
        inference_gateway_session_id="session-a",
        inference_service_id="service-a",
        inference_service_replica_id="replica-a",
        routing_model_id="llama-3.1-8b",
        api_family_upstreams=(("API_PROTOCOL_OPENAI", ENGINE_UPSTREAM),),
    )
    try:
        client_request = asyncio.create_task(
            registry.forward(route, connection, method="POST", path="/v1/chat/completions",
                             headers=[], body=b"{}")
        )
        own_read = asyncio.create_task(
            registry.forward(route, connection, method="GET", path="/metrics", headers=[],
                             body=b"", client_request=False)
        )
        # Both requests reached the node and wait for its answer.
        await node.next_request()
        await node.next_request()

        await registry.unregister(connection, TunnelSessionEndReason.CONNECTION_LOST, "reset")

        assert _value(
            metrics, 'onprem_ai_api_gateway_inference_api_tunnel_sessions_started_total{inference_node_id="node-a"}'
        ) == 1.0
        assert _value(
            metrics,
            'onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total{inference_node_id="node-a",'
            'reason="connection_lost"}',
        ) == 1.0
        assert _value(
            metrics,
            'onprem_ai_api_gateway_inference_api_tunnel_session_duration_seconds_count{inference_node_id="node-a"}',
        ) == 1.0
        # The client's request failed for its client; the gateway's own read is not a
        # client's.
        assert _value(
            metrics,
            'onprem_ai_api_gateway_inference_api_tunnel_requests_interrupted_total{inference_node_id="node-a",'
            'routing_model_id="llama-3.1-8b"}',
        ) == 1.0
        for task in (client_request, own_read):
            assert isinstance((await asyncio.gather(task, return_exceptions=True))[0], RuntimeError)
        # Both streams were closed: the node stopped both engine requests.
        async with asyncio.timeout(5):
            await node.wait_for(lambda: len(node.cancelled) == 2)
    finally:
        await node.aclose()
        await registry.aclose()


async def test_a_replaced_session_is_not_counted_as_a_disruption() -> None:
    registry, metrics = _registry()
    first = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    second = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-b")
    await registry.register(first)
    await registry.register(second)

    # The first session's stream ends because the second replaced it; whatever its
    # handler saw, the end is the replacement.
    await registry.unregister(first, TunnelSessionEndReason.CONNECTION_LOST)

    exposition = metrics.render()
    assert 'reason="replaced_by_new_session"} 1.0' in exposition
    assert 'reason="connection_lost"' not in exposition


async def test_the_in_flight_gauge_reports_each_connected_session() -> None:
    registry, metrics = _registry()
    connection = ConnectedInferenceNode(inference_node_id="node-a", session_id="session-a")
    await registry.register(connection)
    registry.apply_metrics_snapshot()
    assert _value(
        metrics, 'onprem_ai_api_gateway_inference_api_tunnel_requests_in_flight{inference_node_id="node-a"}'
    ) == 0.0
    # Every session is bounded below the node's stream limit (issue 95): its slot count
    # is the bound.
    assert _value(
        metrics, 'onprem_ai_api_gateway_inference_api_tunnel_request_slots{inference_node_id="node-a"}'
    ) == float(tunnel.MAX_CONCURRENT_REQUESTS)

    await registry.unregister(connection, TunnelSessionEndReason.INFERENCE_NODE_CLOSED)
    registry.apply_metrics_snapshot()
    # A session that ended stops reporting rather than freezing its last value.
    assert "onprem_ai_api_gateway_inference_api_tunnel_requests_in_flight{" not in metrics.render()


_ROOT = TestRoot()
_NODE = _ROOT.inference_node_identity()


async def _serve(registry: InferenceTunnelRegistry, **server_options: int):
    return await serve_tunnel(
        registry, tunnel_security(_NODE), tuple(server_options.items())
    )


async def _open_session(port: int, channel_options: list[tuple[str, int]]):
    channel = node_channel(port, channel_options)
    call = connect_inference(channel, _NODE)
    await call.write(hello(_NODE))
    await call.read()
    return channel, call


async def _wait_for_end(metrics: GatewayMetrics, reason: str) -> None:
    series = (
        "onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total"
        f'{{inference_node_id="{_NODE.inference_node_id}",reason="{reason}"}}'
    )
    async with asyncio.timeout(15):
        while _value(metrics, series) != 1.0:
            await asyncio.sleep(0.05)


async def test_a_transport_that_cuts_the_session_is_counted_as_connection_lost() -> None:
    """A real gRPC transport end, not a simulated one: a server configured to enforce a
    ping rate (the production options never do) refuses a client that pings more often,
    answering with GOAWAY ``too_many_pings`` -- the kind of disruption the counters exist
    to make visible."""
    registry, metrics = _registry()
    server, port = await _serve(
        registry,
        **{
            "grpc.http2.min_ping_interval_without_data_ms": 300_000,
            "grpc.keepalive_permit_without_calls": 0,
        },
    )
    channel, call = await _open_session(
        port,
        [
            ("grpc.keepalive_time_ms", 1000),
            ("grpc.keepalive_timeout_ms", 1000),
            ("grpc.keepalive_permit_without_calls", 1),
            ("grpc.http2.max_pings_without_data", 0),
        ],
    )
    try:
        await _wait_for_end(metrics, "connection_lost")
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_node_that_closes_its_stream_is_counted_as_a_clean_close() -> None:
    registry, metrics = _registry()
    server, port = await _serve(registry)
    channel, call = await _open_session(port, [])
    try:
        await call.done_writing()
        await _wait_for_end(metrics, "inference_node_closed")
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_the_gateways_own_shutdown_is_not_counted_as_a_disruption() -> None:
    registry, metrics = _registry()
    server, port = await _serve(registry)
    channel, call = await _open_session(port, [])
    try:
        registry.shutting_down = True
        await server.stop(grace=0)
        await _wait_for_end(metrics, "gateway_shutdown")
        assert 'reason="connection_lost"' not in metrics.render()
    finally:
        call.cancel()
        await channel.close()
