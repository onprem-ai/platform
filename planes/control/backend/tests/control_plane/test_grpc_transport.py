"""The management gRPC server's written-down transport policy, and a plaintext listener
that serves with it.

The server sits behind the control plane's edge proxy, which terminates TLS and speaks
plaintext HTTP/2 to it; liveness is the management stream's own heartbeat, so the server
sets no keepalive of its own.
"""

import pytest
from grpc import aio

from control_plane.grpc_transport import enrollment_server_options, management_server_options
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2_grpc as pb_grpc


class _AnswersEveryJoin(pb_grpc.InferenceNodeEnrollmentServiceServicer):
    async def EnrollInferenceNode(self, request, context):  # noqa: N802 - gRPC method name
        return pb.EnrollInferenceNodeResponse(inference_node_id="___probe___")


@pytest.mark.asyncio
@pytest.mark.parametrize("options", [management_server_options(), enrollment_server_options()])
async def test_a_plaintext_server_with_the_written_down_options_serves_a_call(options) -> None:
    server = aio.server(options=options)
    pb_grpc.add_InferenceNodeEnrollmentServiceServicer_to_server(_AnswersEveryJoin(), server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    try:
        async with aio.insecure_channel(f"127.0.0.1:{port}") as channel:
            response = await pb_grpc.InferenceNodeEnrollmentServiceStub(
                channel
            ).EnrollInferenceNode(pb.EnrollInferenceNodeRequest(), timeout=10)
        assert response.inference_node_id == "___probe___"
    finally:
        await server.stop(grace=0)


def test_every_transport_value_is_written_down() -> None:
    options = dict(management_server_options())
    assert options["grpc.http2.min_ping_interval_without_data_ms"] == 0
    assert options["grpc.http2.max_ping_strikes"] == 0
    assert options["grpc.keepalive_permit_without_calls"] == 1
    assert options["grpc.max_receive_message_length"] == 4 * 1024 * 1024
    assert options["grpc.max_send_message_length"] == 4 * 1024 * 1024
    for written in (
        "grpc.max_connection_age_ms",
        "grpc.max_connection_idle_ms",
        "grpc.max_concurrent_streams",
        "grpc.enable_retries",
    ):
        assert written in options, written


def test_the_server_sets_no_keepalive_of_its_own() -> None:
    """Liveness is the management stream's heartbeat: PING frames end at the edge."""
    for options in (management_server_options(), enrollment_server_options()):
        names = dict(options)
        assert "grpc.keepalive_time_ms" not in names
        assert "grpc.keepalive_timeout_ms" not in names


def test_the_enrollment_port_closes_idle_and_old_connections() -> None:
    """The one port the edge forwards calls to without a certificate serves only short
    join calls: an idle or lingering connection there is closed, and few calls share one
    connection."""
    options = dict(enrollment_server_options())
    assert options["grpc.max_connection_idle_ms"] == 30_000
    assert options["grpc.max_connection_age_ms"] == 60_000
    assert options["grpc.max_concurrent_streams"] == 4
    assert options["grpc.max_connection_age_grace_ms"] == 10_000
    # Everything else is the management port's written-down policy.
    management = dict(management_server_options())
    for name in ("grpc.http2.max_ping_strikes", "grpc.max_receive_message_length"):
        assert options[name] == management[name]
