"""The inference API tunnel's heartbeat, on the gateway's side.

The node's TLS connection ends at the control plane's edge proxy, so HTTP/2 PING frames
never reach the node: liveness is carried by messages. The gateway sends a
``TunnelHeartbeat`` every interval after the welcome, and ends a session as a lost
connection when nothing at all arrived from the node for
``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals. A heartbeat the node sends is never treated
as an unknown payload.

The heartbeat's time is the test's: ``wait`` blocks until the test releases one
interval, and ``clock`` reads the time the test set, so every interval is exact and no
test sleeps.
"""

from __future__ import annotations

import asyncio
from typing import Any

import grpc
import pytest
from prometheus_client import CollectorRegistry
from tunnel_support import (
    TEST_NODE_ADDRESS,
    TestRoot,
    connect_inference,
    desired_replica,
    hello,
    node_channel,
    openai_upstreams,
    serve_tunnel,
    tunnel_security,
)

from api_gateway import tunnel
from api_gateway.gateway_metrics import GatewayMetrics
from api_gateway.tunnel import InferenceTunnelRegistry, InferenceTunnelService
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb

_INTERVAL = 3.0


class _HeartbeatTime:
    """The heartbeat's clock and its interval wait, both driven by the test."""

    def __init__(self) -> None:
        self.now = 1000.0
        self._waiting: asyncio.Queue[asyncio.Event] = asyncio.Queue()

    def clock(self) -> float:
        return self.now

    async def wait(self, seconds: float) -> None:
        assert seconds == _INTERVAL
        release = asyncio.Event()
        await self._waiting.put(release)
        await release.wait()

    async def elapse_one_interval(self) -> None:
        """Let the heartbeat's next interval pass: once its task is waiting, move the
        clock one interval on and release the wait."""
        release = await asyncio.wait_for(self._waiting.get(), 10)
        self.now += _INTERVAL
        release.set()


def _value(metrics: GatewayMetrics, series: str) -> float | None:
    for line in metrics.render().splitlines():
        if line.split(" ")[0] == series:
            return float(line.rsplit(" ", 1)[1])
    return None


_ROOT = TestRoot()
_NODE = _ROOT.inference_node_identity()


async def _session(
    time_source: _HeartbeatTime,
) -> tuple[Any, Any, Any, InferenceTunnelRegistry, GatewayMetrics]:
    metrics = GatewayMetrics(registry=CollectorRegistry())
    registry = InferenceTunnelRegistry(metrics=metrics)
    security = tunnel_security(
        _NODE, desired_replicas={"replica-a": desired_replica(_NODE, "service-a")}
    )
    service = InferenceTunnelService(
        registry,
        security,
        heartbeat_interval_seconds=_INTERVAL,
        clock=time_source.clock,
        wait=time_source.wait,
    )
    server, port = await serve_tunnel(registry, security, service=service)
    channel = node_channel(port)
    call = connect_inference(channel, _NODE)
    await call.write(hello(_NODE))
    welcome = await asyncio.wait_for(call.read(), 10)
    assert welcome.WhichOneof("payload") == "welcome"
    return server, channel, call, registry, metrics


async def _next(call: Any) -> pb.GatewayTunnelMessage:
    return await asyncio.wait_for(call.read(), 10)


def _route_set() -> pb.NodeTunnelMessage:
    return pb.NodeTunnelMessage(
        route_set=pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id="service-a", api_family_upstreams=openai_upstreams(), inference_service_replica_id="replica-a"
                )
            ],
        )
    )


def test_the_heartbeat_constants_are_the_contracts() -> None:
    assert tunnel.HEARTBEAT_INTERVAL_SECONDS == 3
    assert tunnel.HEARTBEAT_MISSES_BEFORE_DEAD == 3


async def test_the_gateway_sends_a_numbered_heartbeat_every_interval_after_the_welcome() -> None:
    time_source = _HeartbeatTime()
    server, channel, call, _registry, _metrics = await _session(time_source)
    try:
        for expected_sequence in (1, 2):
            await time_source.elapse_one_interval()
            message = await _next(call)
            assert message.WhichOneof("payload") == "heartbeat"
            assert message.heartbeat.sequence == expected_sequence
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_heartbeat_from_the_node_is_ignored_by_the_dispatch_and_keeps_it_alive() -> None:
    time_source = _HeartbeatTime()
    server, channel, call, registry, _metrics = await _session(time_source)
    try:
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 1
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 2
        # The node's heartbeat, then a route set: the stream is read in order, so the
        # route set's result proves the heartbeat was taken and nothing answered it.
        await call.write(pb.NodeTunnelMessage(heartbeat=pb.TunnelHeartbeat(sequence=1)))
        await call.write(_route_set())
        result = await _next(call)
        assert result.WhichOneof("payload") == "route_set_result"
        assert (
            result.route_set_result.routes[0].phase
            == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
        )
        # Three intervals after the session opened, but only one since the node last
        # spoke: the session stays, and the heartbeats go on.
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 3
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 4
        assert registry.metrics_snapshot()[0] == 1
        assert not call.done()
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_node_silent_for_three_intervals_is_ended_as_connection_lost(
    caplog: pytest.LogCaptureFixture,
) -> None:
    time_source = _HeartbeatTime()
    server, channel, call, registry, metrics = await _session(time_source)
    try:
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 1
        await time_source.elapse_one_interval()
        assert (await _next(call)).heartbeat.sequence == 2
        await time_source.elapse_one_interval()
        with pytest.raises(grpc.aio.AioRpcError) as ended:
            await _next(call)
        assert ended.value.code() == grpc.StatusCode.UNAVAILABLE
        details = ended.value.details() or ""
        assert "received nothing from inference node" in details
        assert str(_NODE.inference_node_id) in details
        assert "for 9 seconds" in details
        # The status arrives after the handler finished, its unregistering included:
        # the session is gone and its end counted as the lost connection it is.
        assert registry.metrics_snapshot()[0] == 0
        assert _value(
            metrics,
            "onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total"
            f'{{inference_node_id="{_NODE.inference_node_id}",reason="connection_lost"}}',
        ) == 1.0
        ended_lines = [
            record.getMessage()
            for record in caplog.records
            if "ended (connection_lost)" in record.getMessage()
        ]
        assert ended_lines and "for 9 seconds" in ended_lines[0], ended_lines
        assert TEST_NODE_ADDRESS in ended_lines[0]
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)
