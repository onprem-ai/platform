"""Who may open an inference API tunnel, by the certificate the edge forwarded.

The tunnel listener serves plaintext HTTP/2 behind the control plane's edge proxy, which
verifies the inference node's certificate against the trust bundle and forwards it with
every call in the ``x-inference-node-certificate`` metadata. Every test runs a real gRPC
server with the production transport options and real certificates from a test root,
sent the way the edge sends them. The properties pinned:

- A call without the certificate metadata is refused with
  ``inference-node-certificate-missing`` (``UNAUTHENTICATED``); metadata that is not one
  readable PEM certificate is not recognized, with what is wrong with it preserved.
- A certificate this control plane did not issue, or revoked, is refused with
  ``inference-node-certificate-not-recognized``; a removed node with
  ``inference-node-removed``; a hello claiming another node with
  ``inference-node-identity-mismatch``; all ``PERMISSION_DENIED``, the management
  endpoint's codes, and none of them registers a session.
- The registration an operator adopted the certificate's node as is accepted.
- A snapshot too stale to vouch for refuses new tunnels rather than guessing.
- Authorization is continuous: a refresh that finds an open tunnel's certificate
  revoked or its node removed ends the tunnel with the refusal's code, and a route is
  accepted only for a replica the control plane wants on that node, with that service
  and routing model id.
- The node's address in log lines is the one the edge forwarded in ``x-forwarded-for``.
"""

from __future__ import annotations

import asyncio
import logging
import re
import uuid
from datetime import UTC, datetime
from typing import Any
from urllib.parse import quote

import grpc
import pytest
from google.rpc import error_details_pb2
from grpc_status import rpc_status
from tunnel_support import (
    QUIET_HEARTBEAT_INTERVAL_SECONDS,
    TEST_NODE_ADDRESS,
    TestInferenceNodeIdentity,
    TestRoot,
    connect_inference,
    escaped_certificate,
    hello,
    identity_metadata,
    issued,
    membership,
    node_channel,
    openai_upstreams,
    serve_tunnel,
    tunnel_security,
)

from api_gateway import inference_node_authentication as authentication_module
from api_gateway.inference_node_authentication import (
    INFERENCE_NODE_CERTIFICATE_METADATA_KEY,
    REFUSAL_DOMAIN,
    DesiredReplicaRecord,
    InferenceApiTunnelSecurity,
    PostgresInferenceApiTunnelSecurity,
    TunnelRefusal,
    forwarded_client_address,
    presented_certificate,
)
from api_gateway.tunnel import InferenceTunnelRegistry, InferenceTunnelService
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_api_tunnel_pb2_grpc as pb_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb


async def _open(
    port: int, identity: TestInferenceNodeIdentity, claimed: str
) -> tuple[Any, Any]:
    channel = node_channel(port)
    call = connect_inference(channel, identity)
    await call.write(hello(claimed))
    return channel, call


def assert_refusal(
    error: grpc.aio.AioRpcError,
    reason: str,
    metadata: dict[str, str] | None = None,
) -> str:
    """A tunnel refusal as contracts/management.md ("Refusals") specifies it: one
    ``google.rpc.ErrorInfo`` in the status details, of the refusal domain, carrying this
    reason (and, when given, exactly this metadata); a message that is the operator's
    alone, with no code in front of it. Returns the message."""
    details = error.details() or ""
    rich_status = rpc_status.from_call(error)
    assert rich_status is not None, f"the refusal carries no status details: {details}"
    assert rich_status.code == error.code().value[0]
    assert rich_status.message == details
    infos = []
    for detail in rich_status.details:
        info = error_details_pb2.ErrorInfo()
        if detail.Unpack(info):
            infos.append(info)
    assert len(infos) == 1, rich_status
    assert infos[0].domain == REFUSAL_DOMAIN
    assert infos[0].reason == reason, (infos[0].reason, details)
    if metadata is not None:
        assert dict(infos[0].metadata) == metadata, dict(infos[0].metadata)
    assert reason.lower().replace("_", "-") not in details, details
    assert not re.match(r"^[a-z]+(-[a-z]+)+: ", details), details
    return details


async def _refusal(
    security: InferenceApiTunnelSecurity,
    metadata: tuple[tuple[str, str], ...],
    claimed: str,
) -> tuple[grpc.StatusCode, grpc.aio.AioRpcError, InferenceTunnelRegistry]:
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, security)
    channel = node_channel(port)
    call = pb_grpc.InferenceTunnelServiceStub(channel).ConnectInference(metadata=metadata)
    try:
        with pytest.raises(grpc.aio.AioRpcError) as refused:
            await asyncio.wait_for(call.write(hello(claimed)), 10)
            await asyncio.wait_for(call.read(), 10)
        return refused.value.code(), refused.value, registry
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_node_with_its_issued_certificate_opens_its_tunnel() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, tunnel_security(node))
    channel, call = await _open(port, node, str(node.inference_node_id))
    try:
        welcome = await asyncio.wait_for(call.read(), 10)
        assert welcome.welcome.inference_gateway_session_id
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_call_without_the_certificate_metadata_is_refused_as_missing() -> None:
    """What the edge sends for a connection that presented no certificate it verified:
    no ``x-inference-node-certificate`` at all."""
    root = TestRoot()
    node = root.inference_node_identity()
    code, refused, registry = await _refusal(
        tunnel_security(node), identity_metadata(None), str(node.inference_node_id)
    )
    assert code == grpc.StatusCode.UNAUTHENTICATED
    details = assert_refusal(refused, "INFERENCE_NODE_CERTIFICATE_MISSING", {})
    assert "Servers → Add Inference Node" in details
    assert registry.metrics_snapshot()[0] == 0


async def test_malformed_certificate_metadata_is_refused_with_what_is_wrong() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    code, refused, registry = await _refusal(
        tunnel_security(node),
        (
            (
                INFERENCE_NODE_CERTIFICATE_METADATA_KEY,
                quote(
                    "-----BEGIN CERTIFICATE-----\nnot base64\n-----END CERTIFICATE-----\n",
                    safe="",
                ),
            ),
        ),
        str(node.inference_node_id),
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(refused, "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED", {})
    assert "cannot be read" in details and "ValueError" in details
    assert "Servers → Add Inference Node" in details
    assert registry.metrics_snapshot()[0] == 0


async def test_a_certificate_this_control_plane_never_issued_is_not_recognized() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = InferenceApiTunnelSecurity()
    security.replace(membership())
    code, refused, registry = await _refusal(
        security, identity_metadata(node), str(node.inference_node_id)
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(
        refused,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
        {"inference_node_id": str(node.inference_node_id)},
    )
    assert "Servers → Add Inference Node" in details
    assert registry.metrics_snapshot()[0] == 0


async def test_a_certificate_naming_no_inference_node_is_not_recognized() -> None:
    root = TestRoot()
    stranger = root.inference_node_identity(uri="urn:onprem-ai:something-else:___probe___")
    code, refused, _registry = await _refusal(
        tunnel_security(stranger), identity_metadata(stranger), str(stranger.inference_node_id)
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(refused, "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED", {})
    assert "naming no inference node" in details


async def test_a_revoked_certificate_is_refused() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = InferenceApiTunnelSecurity()
    security.replace(membership(issued(node, revoked=True)))
    code, refused, registry = await _refusal(
        security, identity_metadata(node), str(node.inference_node_id)
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(
        refused,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
        {"inference_node_id": str(node.inference_node_id)},
    )
    assert str(node.inference_node_id) in details
    assert registry.metrics_snapshot()[0] == 0


async def test_a_removed_node_is_refused_with_inference_node_removed() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = InferenceApiTunnelSecurity()
    security.replace(
        membership(issued(node, revoked=True), removed=frozenset({node.inference_node_id}))
    )
    code, refused, _registry = await _refusal(
        security, identity_metadata(node), str(node.inference_node_id)
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(
        refused, "INFERENCE_NODE_REMOVED", {"inference_node_id": str(node.inference_node_id)}
    )
    assert "Add back..." in details


async def test_a_hello_claiming_another_node_is_an_identity_mismatch() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    other = uuid.uuid4()
    code, refused, registry = await _refusal(
        tunnel_security(node), identity_metadata(node), str(other)
    )
    assert code == grpc.StatusCode.PERMISSION_DENIED
    details = assert_refusal(
        refused,
        "INFERENCE_NODE_IDENTITY_MISMATCH",
        {"inference_node_id": str(node.inference_node_id), "claimed_inference_node_id": str(other)},
    )
    assert str(node.inference_node_id) in details and str(other) in details
    assert registry.metrics_snapshot()[0] == 0


_API_GATEWAY_MACHINE = uuid.UUID("00000000-0000-4000-8000-00000000a001")


def _hello_dialing(
    identity: TestInferenceNodeIdentity, dialed_control_plane_node_id: str
) -> pb.NodeTunnelMessage:
    message = hello(identity)
    message.hello.dialed_control_plane_node_id = dialed_control_plane_node_id
    return message


async def _serve_on_machine(
    registry: InferenceTunnelRegistry, security: InferenceApiTunnelSecurity
) -> tuple[Any, int]:
    """The tunnel served by an API gateway that knows the machine it runs on."""
    return await serve_tunnel(
        registry,
        security,
        service=InferenceTunnelService(
            registry,
            security,
            api_gateway_control_plane_node_id=_API_GATEWAY_MACHINE,
            heartbeat_interval_seconds=QUIET_HEARTBEAT_INTERVAL_SECONDS,
        ),
    )


async def test_the_welcome_names_the_machine_the_api_gateway_runs_on() -> None:
    """The welcome identifies the API gateway by its machine, so the inference node can
    keep one tunnel per API gateway."""
    root = TestRoot()
    node = root.inference_node_identity()
    registry = InferenceTunnelRegistry()
    server, port = await _serve_on_machine(registry, tunnel_security(node))
    channel = node_channel(port)
    call = connect_inference(channel, node)
    try:
        await call.write(_hello_dialing(node, str(_API_GATEWAY_MACHINE)))
        welcome = await asyncio.wait_for(call.read(), 10)
        assert welcome.welcome.api_gateway_control_plane_node_id == str(_API_GATEWAY_MACHINE)
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_hello_that_dialled_no_known_machine_is_accepted() -> None:
    """A node that dialled an install address it knows no machine for sends no machine;
    nothing is checked, the tunnel opens."""
    root = TestRoot()
    node = root.inference_node_identity()
    registry = InferenceTunnelRegistry()
    server, port = await _serve_on_machine(registry, tunnel_security(node))
    channel = node_channel(port)
    call = connect_inference(channel, node)
    try:
        await call.write(hello(node))
        welcome = await asyncio.wait_for(call.read(), 10)
        assert welcome.welcome.inference_gateway_session_id
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_hello_meant_for_another_machine_is_refused_and_not_registered() -> None:
    """The address the node dialled was announced for another machine but led here: the
    refusal names both machines and the next step, and no route is registered."""
    root = TestRoot()
    node = root.inference_node_identity()
    other_machine = "00000000-0000-4000-8000-00000000b002"
    registry = InferenceTunnelRegistry()
    server, port = await _serve_on_machine(registry, tunnel_security(node))
    channel = node_channel(port)
    call = connect_inference(channel, node)
    try:
        with pytest.raises(grpc.aio.AioRpcError) as refused:
            await asyncio.wait_for(call.write(_hello_dialing(node, other_machine)), 10)
            await asyncio.wait_for(call.read(), 10)
        assert refused.value.code() == grpc.StatusCode.FAILED_PRECONDITION
        details = assert_refusal(
            refused.value,
            "INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY",
            {
                "api_gateway_control_plane_node_id": str(_API_GATEWAY_MACHINE),
                "dialed_control_plane_node_id": other_machine,
            },
        )
        assert other_machine in details and str(_API_GATEWAY_MACHINE) in details
        assert "Configuration, Network, Inference node endpoints" in details
        assert registry.metrics_snapshot()[0] == 0
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_the_registration_an_operator_adopted_is_accepted() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    adopted = uuid.uuid4()
    security = InferenceApiTunnelSecurity()
    security.replace(membership(issued(node), adopted={node.inference_node_id: adopted}))
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, security)
    channel, call = await _open(port, node, str(adopted))
    try:
        await asyncio.wait_for(call.read(), 10)
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_stale_snapshot_refuses_new_tunnels_rather_than_guessing() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = InferenceApiTunnelSecurity(max_stale_seconds=0.0)
    security.replace(membership(issued(node)))
    code, refused, _registry = await _refusal(
        security, identity_metadata(node), str(node.inference_node_id)
    )
    assert code == grpc.StatusCode.UNAVAILABLE
    details = assert_refusal(refused, "INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE", {})
    assert "control plane's database" in details


async def test_the_refusal_log_names_the_address_the_edge_forwarded(
    caplog: pytest.LogCaptureFixture,
) -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        await _refusal(InferenceApiTunnelSecurity(), identity_metadata(node), "___probe___")
    refused = [
        record.getMessage()
        for record in caplog.records
        if "Refused an inference API tunnel" in record.getMessage()
    ]
    assert refused and TEST_NODE_ADDRESS in refused[0], refused
    assert "127.0.0.1" not in refused[0]


# -- reading the edge's metadata --------------------------------------------------------


def test_the_forwarded_certificate_is_read_like_the_presented_one() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    presented = presented_certificate(
        [(INFERENCE_NODE_CERTIFICATE_METADATA_KEY, escaped_certificate(node))]
    )
    assert presented is not None
    assert presented.inference_node_id == node.inference_node_id
    assert presented.sha256_fingerprint == node.sha256_fingerprint


def test_no_or_empty_certificate_metadata_is_no_certificate() -> None:
    assert presented_certificate([]) is None
    assert presented_certificate(None) is None
    assert presented_certificate([(INFERENCE_NODE_CERTIFICATE_METADATA_KEY, "")]) is None


def test_two_certificates_in_one_call_are_refused() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    value = escaped_certificate(node)
    with pytest.raises(TunnelRefusal) as refused:
        presented_certificate(
            [
                (INFERENCE_NODE_CERTIFICATE_METADATA_KEY, value),
                (INFERENCE_NODE_CERTIFICATE_METADATA_KEY, value),
            ]
        )
    assert refused.value.status_code == grpc.StatusCode.PERMISSION_DENIED
    assert "carried 2 inference node certificates" in refused.value.message


def test_the_client_address_is_the_first_forwarded_address() -> None:
    assert forwarded_client_address([("x-forwarded-for", "198.51.100.4, 10.0.0.1")]) == (
        "198.51.100.4"
    )
    assert forwarded_client_address(
        [("x-forwarded-for", "198.51.100.4"), ("x-forwarded-for", "10.0.0.1")]
    ) == "198.51.100.4"
    assert forwarded_client_address([]) is None
    assert forwarded_client_address([("x-forwarded-for", " ")]) is None


# -- the refresh: membership from PostgreSQL --------------------------------------------


class _FakePool:
    """Stands in for the asyncpg pool, answering each query by its table."""

    def __init__(self) -> None:
        self.certificate_rows: list[dict[str, Any]] = []
        self.removed_rows: list[dict[str, Any]] = []
        self.adopted_rows: list[dict[str, Any]] = []
        self.replica_rows: list[dict[str, Any]] = []
        self.failure: Exception | None = None

    async def fetch(self, query: str, *args: Any) -> Any:
        if self.failure is not None:
            raise self.failure
        if "FROM issued_certificates" in query:
            return self.certificate_rows
        if "FROM inference_nodes" in query:
            return self.removed_rows
        if "FROM inference_node_hardware_identity" in query:
            return self.adopted_rows
        if "FROM desired_inference_service_replicas" in query:
            return self.replica_rows
        raise AssertionError(f"unexpected query {query}")

    async def close(self) -> None:
        return None


def _use_pool(monkeypatch: pytest.MonkeyPatch, pool: _FakePool) -> None:
    async def fake_create_pool(*args: Any, **kwargs: Any) -> _FakePool:
        return pool

    monkeypatch.setattr(authentication_module.asyncpg, "create_pool", fake_create_pool)


def _certificate_row(identity: TestInferenceNodeIdentity, *, revoked: bool = False) -> dict[str, Any]:
    return {
        "inference_node_id": identity.inference_node_id,
        "sha256_fingerprint": identity.sha256_fingerprint,
        "revoked_at": datetime.now(UTC) if revoked else None,
    }


async def test_the_refresh_reads_the_membership_and_ends_a_revoked_nodes_open_tunnel(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The tunnel is admitted, then the control plane revokes the node's certificate:
    the next refresh ends the open tunnel with the refusal's code, without waiting for
    the node to disconnect."""
    root = TestRoot()
    node = root.inference_node_identity()
    removed = root.inference_node_identity()
    pool = _FakePool()
    pool.certificate_rows = [_certificate_row(node), _certificate_row(removed, revoked=True)]
    pool.removed_rows = [{"inference_node_id": removed.inference_node_id}]
    _use_pool(monkeypatch, pool)
    security = PostgresInferenceApiTunnelSecurity(
        database_url="postgresql://onprem_ai:___probe___@postgres:5432/onprem_ai",
        refresh_interval_seconds=3600.0,
    )
    await security.start()
    try:
        assert security.snapshot is not None
        assert len(security.snapshot.certificates) == 2

        registry = InferenceTunnelRegistry()
        server, port = await serve_tunnel(registry, security)
        try:
            channel, call = await _open(port, removed, str(removed.inference_node_id))
            try:
                with pytest.raises(grpc.aio.AioRpcError) as refused:
                    await asyncio.wait_for(call.read(), 10)
                assert_refusal(
                    refused.value,
                    "INFERENCE_NODE_REMOVED",
                    {"inference_node_id": str(removed.inference_node_id)},
                )
            finally:
                call.cancel()
                await channel.close()

            channel, call = await _open(port, node, str(node.inference_node_id))
            try:
                await asyncio.wait_for(call.read(), 10)
                assert registry.metrics_snapshot()[0] == 1
                pool.certificate_rows = [_certificate_row(node, revoked=True)]
                await security.refresh_once()
                with pytest.raises(grpc.aio.AioRpcError) as ended:
                    await asyncio.wait_for(call.read(), 10)
                assert ended.value.code() == grpc.StatusCode.PERMISSION_DENIED
                assert_refusal(
                    ended.value,
                    "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
                    {"inference_node_id": str(node.inference_node_id)},
                )
            finally:
                call.cancel()
                await channel.close()
        finally:
            await server.stop(grace=0)
    finally:
        await security.aclose()


async def test_a_refresh_that_finds_the_node_removed_ends_its_tunnel() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = tunnel_security(node)
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, security)
    channel, call = await _open(port, node, str(node.inference_node_id))
    try:
        await asyncio.wait_for(call.read(), 10)
        await security.apply(
            membership(issued(node), removed=frozenset({node.inference_node_id}))
        )
        with pytest.raises(grpc.aio.AioRpcError) as ended:
            await asyncio.wait_for(call.read(), 10)
        assert_refusal(
            ended.value, "INFERENCE_NODE_REMOVED", {"inference_node_id": str(node.inference_node_id)}
        )
        assert registry.metrics_snapshot()[0] == 0
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_refresh_that_still_authenticates_the_tunnel_keeps_it_open() -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    security = tunnel_security(node)
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, security)
    channel, call = await _open(port, node, str(node.inference_node_id))
    try:
        await asyncio.wait_for(call.read(), 10)
        await security.apply(membership(issued(node)))
        assert await registry.end_sessions_no_longer_authenticated(security) == []
        assert registry.metrics_snapshot()[0] == 1
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


def _route_set(service: str, replica: str, model: str) -> pb.NodeTunnelMessage:
    return pb.NodeTunnelMessage(
        route_set=pb.InferenceGatewayRouteSet(
            route_set_revision=1,
            routes=[
                pb.InferenceGatewayRoute(
                    inference_service_id=service,
                    api_family_upstreams=openai_upstreams(),
                    inference_service_replica_id=replica,
                    routing_model_id=model,
                )
            ],
        )
    )


@pytest.mark.parametrize(
    ("service", "replica", "model", "accepted"),
    [
        ("service-a", "replica-a", "model-a", True),
        # Another node's replica, an unknown replica, a different service or model name.
        ("service-a", "replica-of-another-node", "model-a", False),
        ("service-a", "replica-unknown", "model-a", False),
        ("service-b", "replica-a", "model-a", False),
        ("service-a", "replica-a", "model-of-someone-else", False),
    ],
)
async def test_a_route_is_accepted_only_for_a_replica_desired_on_that_node(
    service: str, replica: str, model: str, accepted: bool
) -> None:
    root = TestRoot()
    node = root.inference_node_identity()
    other = uuid.uuid4()
    security = InferenceApiTunnelSecurity()
    snapshot = membership(issued(node)).model_copy(
        update={
            "desired_replicas": {
                "replica-a": DesiredReplicaRecord(
                    inference_node_id=node.inference_node_id,
                    inference_service_id="service-a",
                    routing_model_id="model-a",
                ),
                "replica-of-another-node": DesiredReplicaRecord(
                    inference_node_id=other,
                    inference_service_id="service-a",
                    routing_model_id="model-a",
                ),
            }
        }
    )
    security.replace(snapshot)
    registry = InferenceTunnelRegistry()
    server, port = await serve_tunnel(registry, security)
    channel, call = await _open(port, node, str(node.inference_node_id))
    try:
        await asyncio.wait_for(call.read(), 10)
        await call.write(_route_set(service, replica, model))
        result = await asyncio.wait_for(call.read(), 10)
        route = result.route_set_result.routes[0]
        if accepted:
            assert route.phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
            assert registry.advertised_routing_model_ids() == ("model-a",)
        else:
            assert route.phase == management_pb.INFERENCE_GATEWAY_ROUTE_PHASE_FAILED
            assert route.error.code == "inference-gateway-route-not-desired"
            assert "not deployed on inference node" in route.error.message
            assert registry.advertised_routing_model_ids() == ()
    finally:
        call.cancel()
        await channel.close()
        await server.stop(grace=0)


async def test_a_gateway_that_cannot_read_the_membership_once_does_not_start(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    pool = _FakePool()
    pool.failure = ConnectionError("the database at postgres:5432 refused the connection")
    _use_pool(monkeypatch, pool)
    security = PostgresInferenceApiTunnelSecurity(
        database_url="postgresql://onprem_ai:___probe___@postgres:5432/onprem_ai",
    )
    with pytest.raises(RuntimeError) as failed:
        await security.start()
    message = str(failed.value)
    assert "inference node certificates" in message
    assert "ConnectionError" in message and "refused the connection" in message
    assert "___probe___" not in message


def test_a_replica_an_operator_removed_is_never_an_allowed_route() -> None:
    """An undeployed replica keeps its control plane record until its inference node
    confirms the stop; the API gateway reads only the wanted ones, so it sends the
    removed replica no request from the moment of the undeploy."""
    query = " ".join(authentication_module._DESIRED_REPLICAS_QUERY.split())
    assert "WHERE replicas.removal_requested_at IS NULL" in query
