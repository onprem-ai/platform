"""The inference API tunnel's server transport: plaintext HTTP/2 behind the edge proxy,
liveness left to the tunnel's heartbeat, and no ping cadence that cuts a connection.

These run a real gRPC server with the production options. The server sends no keepalive
pings of its own (HTTP/2 PING frames do not cross the edge proxy; the heartbeat in
``tunnel`` carries liveness), but a client that pings -- the edge keeping its upstream
connection alive -- must never be refused for it: gRPC core's unwritten default once cut
every tunnel with GOAWAY ``too_many_pings`` about every ten minutes.
"""

import asyncio

from grpc import ChannelConnectivity, aio
from tunnel_support import (
    TestRoot,
    connect_inference,
    hello,
    node_channel,
    serve_tunnel,
    tunnel_security,
)

from api_gateway import grpc_transport
from api_gateway.grpc_transport import MAX_MESSAGE_BYTES, inference_api_tunnel_server_options
from api_gateway.tunnel import InferenceTunnelRegistry

#: 600 pings a minute, far more than any proxy sends.
_AGGRESSIVE_CLIENT_OPTIONS = [
    ("grpc.keepalive_time_ms", 100),
    ("grpc.keepalive_timeout_ms", 5_000),
    ("grpc.keepalive_permit_without_calls", 1),
    ("grpc.http2.max_pings_without_data", 0),
]

#: Enough pings that a two-strike policy would have cut the connection many times over,
#: observed as a deadline-bounded wait on the transport's own state.
_HOLD_SECONDS = 3.0


_ROOT = TestRoot()
_NODE = _ROOT.inference_node_identity()


async def _server() -> tuple[aio.Server, int, InferenceTunnelRegistry]:
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, tunnel_security(_NODE))
    return server, port, registry


async def _stays_ready(channel: aio.Channel) -> None:
    """Fail at the first state change away from READY within the hold window."""
    try:
        async with asyncio.timeout(_HOLD_SECONDS):
            await channel.wait_for_state_change(ChannelConnectivity.READY)
    except TimeoutError:
        return
    raise AssertionError(
        f"the connection left READY ({channel.get_state()}) under a 100 ms ping cadence"
    )


async def test_an_idle_connection_survives_pings_every_100_milliseconds() -> None:
    server, port, _registry = await _server()
    channel = node_channel(port, _AGGRESSIVE_CLIENT_OPTIONS)
    try:
        await asyncio.wait_for(channel.channel_ready(), 5)
        await _stays_ready(channel)
    finally:
        await channel.close()
        await server.stop(grace=0)


async def test_an_open_tunnel_session_survives_pings_every_100_milliseconds() -> None:
    """The session stays registered: the gateway never counted an end."""
    server, port, registry = await _server()
    channel = node_channel(port, _AGGRESSIVE_CLIENT_OPTIONS)
    call = connect_inference(channel, _NODE)
    try:
        await call.write(hello(_NODE))
        await call.read()
        await _stays_ready(channel)
        assert registry.metrics_snapshot()[0] == 1
        assert not call.done()
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_message_of_the_largest_written_size_crosses_the_tunnel() -> None:
    """The written-down message size is the one the server enforces: a hello padded to
    just under it is read, not refused as too large."""
    server, port, registry = await _server()
    channel = node_channel(port, [("grpc.max_send_message_length", MAX_MESSAGE_BYTES)])
    call = connect_inference(channel, _NODE)
    try:
        message = hello(_NODE)
        message.hello.lifecycle_manager_version = "v" * (
            MAX_MESSAGE_BYTES - message.ByteSize() - 16
        )
        await call.write(message)
        welcome = await asyncio.wait_for(call.read(), 10)
        assert welcome.welcome.max_message_bytes == MAX_MESSAGE_BYTES
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


def test_every_transport_value_is_written_down() -> None:
    """No limit is left to a library default that can change under an upgrade."""
    options = dict(inference_api_tunnel_server_options())
    assert options == {
        "grpc.max_send_message_length": MAX_MESSAGE_BYTES,
        "grpc.max_receive_message_length": MAX_MESSAGE_BYTES,
        "grpc.http2.min_ping_interval_without_data_ms": 0,
        "grpc.http2.max_ping_strikes": 0,
        "grpc.keepalive_permit_without_calls": 1,
        "grpc.max_connection_age_ms": 2_147_483_647,
        "grpc.max_connection_idle_ms": 2_147_483_647,
        "grpc.max_concurrent_streams": grpc_transport.MAX_CONCURRENT_STREAMS,
        "grpc.enable_retries": 0,
    }


def test_the_server_sends_no_keepalive_pings_of_its_own() -> None:
    """Liveness is the tunnel's heartbeat: HTTP/2 PING frames do not cross the edge
    proxy, so a server keepalive would only probe the edge, never the inference node."""
    options = dict(inference_api_tunnel_server_options())
    assert "grpc.keepalive_time_ms" not in options
    assert "grpc.keepalive_timeout_ms" not in options
    assert "grpc.http2.max_pings_without_data" not in options


def test_a_tunnel_connection_has_no_age_or_idle_limit() -> None:
    """A tunnel stays open for as long as the node runs; authentication is checked again
    after every refresh, not by cutting old connections."""
    options = dict(inference_api_tunnel_server_options())
    assert options["grpc.max_connection_age_ms"] == 2_147_483_647
    assert options["grpc.max_connection_idle_ms"] == 2_147_483_647
    assert "grpc.max_connection_age_grace_ms" not in options
