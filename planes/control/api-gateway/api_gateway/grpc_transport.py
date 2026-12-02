"""The inference API tunnel's gRPC server transport policy, spelled out in full.

The listener serves plaintext HTTP/2 on the compose network: the inference node's TLS
connection ends at the control plane's edge proxy on the inference port, and the edge
forwards each call here. Its only peer is therefore the edge, never an inference node.

Every value here is written down on purpose, including the ones that match a gRPC
default today. gRPC core's unwritten ping default -- a client may ping at most once per
5 minutes on a connection with no active call, and two early pings close the connection
with GOAWAY ``too_many_pings`` -- once cut every tunnel about every ten minutes, and
nobody could see why by reading this code. A default that changes with a library
upgrade changes the connection's behavior with it; a value written here only changes
when someone edits this file.

These are code, not configuration: nobody tunes them per deployment, and a value an
operator could set wrong is a way to reintroduce the same outage.

Liveness is not the transport's business. HTTP/2 PING frames do not cross the edge
proxy, so the server sends no keepalive pings of its own: the tunnel's own heartbeat
(``tunnel.HEARTBEAT_INTERVAL_SECONDS``) carries liveness in both directions, and a node
silent for ``tunnel.HEARTBEAT_MISSES_BEFORE_DEAD`` intervals ends its session. A client
that pings anyway (the edge may keep its upstream connection alive) is never refused for
it. ``tests/test_grpc_transport.py`` holds a real connection under a fast ping cadence
to prove it.
"""

from __future__ import annotations

#: The largest message either side may send, in bytes. The tunnel chunks request and
#: response bodies well below this.
MAX_MESSAGE_BYTES = 1024 * 1024

#: A client may ping as often as it likes. 0 turns gRPC core's ping-rate enforcement
#: off: a ping is a few bytes, and refusing a client for pinging is how a healthy
#: connection gets cut.
MIN_PING_INTERVAL_WITHOUT_DATA_MS = 0

#: How many "bad" pings the server tolerates before GOAWAY ``too_many_pings``. With
#: the interval above at 0 no ping is ever bad; 0 here means "no limit" as a second,
#: independent guard in case a future gRPC counts pings some other way.
MAX_PING_STRIKES = 0

#: Pings are allowed while no RPC is active on the connection: the edge's upstream
#: connection between two tunnels still may ping.
KEEPALIVE_PERMIT_WITHOUT_CALLS = 1

#: No connection age limit and no idle limit: a tunnel is meant to stay open for as long
#: as the node runs, an idle tunnel is a node with nothing to serve right now, and
#: closing it would only delay the next request. Authentication does not depend on the
#: connection's age either: the gateway checks every open tunnel against the control
#: plane's records again after every refresh
#: (``InferenceTunnelRegistry.end_sessions_no_longer_authenticated``). gRPC core's own
#: default is the same (INT_MAX); it is written here so that stays true.
MAX_CONNECTION_AGE_MS = 2_147_483_647
MAX_CONNECTION_IDLE_MS = 2_147_483_647

#: Concurrent streams per connection. The tunnel multiplexes requests inside one
#: stream, so it needs one; the bound is generous so a reconnect that briefly overlaps
#: its predecessor is never refused.
MAX_CONCURRENT_STREAMS = 100

#: Retries are the node's run loop's business, not the transport's.
ENABLE_RETRIES = 0


def inference_api_tunnel_server_options() -> tuple[tuple[str, int], ...]:
    """The complete channel-argument set the inference API tunnel's server runs with."""
    return (
        ("grpc.max_send_message_length", MAX_MESSAGE_BYTES),
        ("grpc.max_receive_message_length", MAX_MESSAGE_BYTES),
        ("grpc.http2.min_ping_interval_without_data_ms", MIN_PING_INTERVAL_WITHOUT_DATA_MS),
        ("grpc.http2.max_ping_strikes", MAX_PING_STRIKES),
        ("grpc.keepalive_permit_without_calls", KEEPALIVE_PERMIT_WITHOUT_CALLS),
        ("grpc.max_connection_age_ms", MAX_CONNECTION_AGE_MS),
        ("grpc.max_connection_idle_ms", MAX_CONNECTION_IDLE_MS),
        ("grpc.max_concurrent_streams", MAX_CONCURRENT_STREAMS),
        ("grpc.enable_retries", ENABLE_RETRIES),
    )


__all__ = ["MAX_MESSAGE_BYTES", "inference_api_tunnel_server_options"]
