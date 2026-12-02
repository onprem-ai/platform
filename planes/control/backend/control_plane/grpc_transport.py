"""The management gRPC server's transport policy, spelled out in full.

Every value here is written down on purpose, including the ones that match a gRPC
default today. A default that changes with a library upgrade changes the connection's
behavior with it; a value written here only changes when someone edits this file.

These are code, not configuration: nobody tunes them per deployment, and a value an
operator could set wrong is a way to cut healthy connections.

This server carries the management stream and the ByteStream file transfers, in
plaintext HTTP/2 behind the control plane's edge proxy, which terminates the inference
node's TLS connection. Liveness is not the transport's business: HTTP/2 PING frames end
at the edge, so the management stream carries its own heartbeat
(``management.HEARTBEAT_INTERVAL_SECONDS``) and this server sets no keepalive of its
own. The ping limits below stay permissive so that a ping the edge or a client sends
never closes a connection.
"""

#: The largest message either side may send, in bytes: the management contract's
#: bound, which the node's channel carries too.
MAX_MESSAGE_BYTES = 4 * 1024 * 1024

#: A client may ping as often as it likes: 0 turns gRPC core's ping-rate enforcement
#: off. A ping is a few bytes, and refusing a client for pinging is how a healthy
#: connection gets cut (gRPC core's unwritten default answers two early pings with
#: GOAWAY ``too_many_pings``).
MIN_PING_INTERVAL_WITHOUT_DATA_MS = 0

#: No limit on "bad" pings, a second guard beside the interval above.
MAX_PING_STRIKES = 0

#: Pings are allowed while no RPC is active on the connection (a file transfer channel
#: between two attempts, a node between two streams).
KEEPALIVE_PERMIT_WITHOUT_CALLS = 1

#: No connection age limit and no idle limit: the management stream is meant to stay
#: open for as long as the node runs. gRPC core's default is the same (INT_MAX); it is
#: written here so that stays true.
MAX_CONNECTION_AGE_MS = 2_147_483_647
MAX_CONNECTION_IDLE_MS = 2_147_483_647

#: Concurrent streams per connection: the management stream plus parallel file
#: transfer attempts, with room to spare.
MAX_CONCURRENT_STREAMS = 100

#: Retries are the node's reconnect loop's business, not the transport's.
ENABLE_RETRIES = 0


#: The enrollment port's own limits. It serves only the join calls, each a single short
#: unary RPC, and it is the one port the edge forwards calls to without a certificate: an idle or
#: lingering connection there is never a node at work, and closing it frees the event
#: loop the management streams share with it.
ENROLLMENT_MAX_CONNECTION_IDLE_MS = 30_000
ENROLLMENT_MAX_CONNECTION_AGE_MS = 60_000
ENROLLMENT_MAX_CONNECTION_AGE_GRACE_MS = 10_000
ENROLLMENT_MAX_CONCURRENT_STREAMS = 4


def enrollment_server_options() -> list[tuple[str, int]]:
    """The enrollment port's channel arguments: the management set, with the connection
    idle, age and stream limits of a port that serves only short join calls."""
    limits = {
        "grpc.max_connection_idle_ms": ENROLLMENT_MAX_CONNECTION_IDLE_MS,
        "grpc.max_connection_age_ms": ENROLLMENT_MAX_CONNECTION_AGE_MS,
        "grpc.max_concurrent_streams": ENROLLMENT_MAX_CONCURRENT_STREAMS,
    }
    options = [(name, limits.get(name, value)) for name, value in management_server_options()]
    options.append(("grpc.max_connection_age_grace_ms", ENROLLMENT_MAX_CONNECTION_AGE_GRACE_MS))
    return options


def management_server_options() -> list[tuple[str, int]]:
    """The complete channel-argument set the management gRPC server runs with."""
    return [
        ("grpc.max_receive_message_length", MAX_MESSAGE_BYTES),
        ("grpc.max_send_message_length", MAX_MESSAGE_BYTES),
        ("grpc.http2.min_ping_interval_without_data_ms", MIN_PING_INTERVAL_WITHOUT_DATA_MS),
        ("grpc.http2.max_ping_strikes", MAX_PING_STRIKES),
        ("grpc.keepalive_permit_without_calls", KEEPALIVE_PERMIT_WITHOUT_CALLS),
        ("grpc.max_connection_age_ms", MAX_CONNECTION_AGE_MS),
        ("grpc.max_connection_idle_ms", MAX_CONNECTION_IDLE_MS),
        ("grpc.max_concurrent_streams", MAX_CONCURRENT_STREAMS),
        ("grpc.enable_retries", ENABLE_RETRIES),
    ]
