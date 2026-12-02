"""Real certificates and plaintext channels for tests of the inference API tunnel.

The tunnel listener serves plaintext HTTP/2 behind the control plane's edge proxy,
which verifies the inference node's certificate and forwards it with every call in the
``x-inference-node-certificate`` metadata (URL-escaped PEM, nginx's
``$ssl_client_escaped_cert``) and the node's address in ``x-forwarded-for``. These
tests play the edge's part: a test root signs each inference node's certificate (naming
the node in a URI SAN, as joining issues it), and a call carries that certificate the way
the edge forwards it.
"""

from __future__ import annotations

import asyncio
import hashlib
import socket
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta
from urllib.parse import quote

import uvicorn
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
from grpc import aio
from pydantic import BaseModel, ConfigDict

from api_gateway.grpc_transport import inference_api_tunnel_server_options
from api_gateway.inference_node_authentication import (
    FORWARDED_FOR_METADATA_KEY,
    INFERENCE_NODE_CERTIFICATE_METADATA_KEY,
    INFERENCE_NODE_URI_PREFIX,
    DesiredReplicaRecord,
    InferenceApiTunnelSecurity,
    InferenceNodeCertificateRecord,
    InferenceNodeMembershipSnapshot,
)
from api_gateway.tunnel import (
    TUNNEL_ENDPOINT_METADATA_KEY,
    TUNNEL_REFUSAL_HEADER,
    ConnectedInferenceNode,
    GatewayUpstream,
    InferenceTunnelRegistry,
    InferenceTunnelService,
)
from onprem_ai.platform.v1 import inference_api_tunnel_pb2 as pb
from onprem_ai.platform.v1 import inference_api_tunnel_pb2_grpc as pb_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as management_pb

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The address the tests' edge forwards for every node: TEST-NET-3, never a real host.
TEST_NODE_ADDRESS = "203.0.113.7"

#: The engine container's OpenAI port: where a test route's requests go unless the test
#: is about another port. A route advertised with no upstream cannot be forwarded to.
ENGINE_UPSTREAM = GatewayUpstream(container="engine", port=8080)

#: The tunnel request path segment of ``ENGINE_UPSTREAM`` (``<container>/<port>``).
ENGINE_PATH_SEGMENT = "engine/8080"


def openai_upstreams() -> list[management_pb.ApiFamilyUpstream]:
    """The engine's OpenAI port, as a node advertises it with a route."""
    return [
        management_pb.ApiFamilyUpstream(
            api_protocol=management_pb.API_PROTOCOL_OPENAI,
            gateway_upstream=management_pb.GatewayUpstream(
                container=ENGINE_UPSTREAM.container, port=ENGINE_UPSTREAM.port
            ),
        )
    ]


#: The heartbeat interval of a tunnel served for a test that is not about heartbeats:
#: longer than any test runs.
QUIET_HEARTBEAT_INTERVAL_SECONDS = 3600.0


class TestInferenceNodeIdentity(BaseModel):
    """One inference node's certificate, as the edge forwards it."""

    __test__ = False
    model_config = _STRICT

    inference_node_id: uuid.UUID
    certificate_pem: str
    sha256_fingerprint: str


class TestRoot:
    """A throwaway root (ECDSA P-256, as the control plane's) that signs inference node
    certificates."""

    __test__ = False

    def __init__(self, common_name: str = "___probe___ inference API tunnel test root") -> None:
        self._key = ec.generate_private_key(ec.SECP256R1())
        self._name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, common_name)])
        now = datetime.now(UTC)
        self.certificate = (
            x509.CertificateBuilder()
            .subject_name(self._name)
            .issuer_name(self._name)
            .public_key(self._key.public_key())
            .serial_number(x509.random_serial_number())
            .not_valid_before(now - timedelta(minutes=1))
            .not_valid_after(now + timedelta(days=2))
            .add_extension(x509.BasicConstraints(ca=True, path_length=0), critical=True)
            .sign(self._key, hashes.SHA256())
        )

    def inference_node_identity(
        self, inference_node_id: uuid.UUID | None = None, *, uri: str | None = None
    ) -> TestInferenceNodeIdentity:
        """An inference node certificate naming the node in its URI SAN (or naming
        ``uri`` instead, for a certificate that names no inference node)."""
        node_id = inference_node_id or uuid.uuid4()
        key = ec.generate_private_key(ec.SECP256R1())
        now = datetime.now(UTC)
        certificate = (
            x509.CertificateBuilder()
            .subject_name(
                x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, f"inference node {node_id}")])
            )
            .issuer_name(self._name)
            .public_key(key.public_key())
            .serial_number(x509.random_serial_number())
            .not_valid_before(now - timedelta(minutes=1))
            .not_valid_after(now + timedelta(days=2))
            .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
            .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]), critical=False)
            .add_extension(
                x509.SubjectAlternativeName(
                    [x509.UniformResourceIdentifier(uri or f"{INFERENCE_NODE_URI_PREFIX}{node_id}")]
                ),
                critical=False,
            )
            .sign(self._key, hashes.SHA256())
        )
        der = certificate.public_bytes(serialization.Encoding.DER)
        return TestInferenceNodeIdentity(
            inference_node_id=node_id,
            certificate_pem=certificate.public_bytes(serialization.Encoding.PEM).decode("ascii"),
            sha256_fingerprint=hashlib.sha256(der).hexdigest(),
        )


def escaped_certificate(identity: TestInferenceNodeIdentity) -> str:
    """The certificate as the edge forwards it: its PEM, URL-escaped the way nginx's
    ``$ssl_client_escaped_cert`` escapes it (every byte outside unreserved characters)."""
    return quote(identity.certificate_pem, safe="")


def identity_metadata(
    identity: TestInferenceNodeIdentity | None,
    *,
    forwarded_for: str | None = TEST_NODE_ADDRESS,
    transport_endpoint: str | None = None,
) -> tuple[tuple[str, str], ...]:
    """The metadata the transport endpoint adds to a node's tunnel call: its verified
    certificate (none when ``identity`` is None, as for a connection that presented none),
    its address, and the endpoint's request listener."""
    metadata: list[tuple[str, str]] = []
    if transport_endpoint is not None:
        metadata.append((TUNNEL_ENDPOINT_METADATA_KEY, transport_endpoint))
    if identity is not None:
        metadata.append((INFERENCE_NODE_CERTIFICATE_METADATA_KEY, escaped_certificate(identity)))
    if forwarded_for is not None:
        metadata.append((FORWARDED_FOR_METADATA_KEY, forwarded_for))
    return tuple(metadata)


def issued(
    identity: TestInferenceNodeIdentity, *, revoked: bool = False
) -> InferenceNodeCertificateRecord:
    """The control plane's record of having issued an identity's certificate."""
    return InferenceNodeCertificateRecord(
        inference_node_id=identity.inference_node_id,
        sha256_fingerprint=identity.sha256_fingerprint,
        revoked_at=datetime.now(UTC) if revoked else None,
    )


def membership(
    *records: InferenceNodeCertificateRecord,
    removed: frozenset[uuid.UUID] = frozenset(),
    adopted: dict[uuid.UUID, uuid.UUID] | None = None,
    desired_replicas: dict[str, DesiredReplicaRecord] | None = None,
) -> InferenceNodeMembershipSnapshot:
    return InferenceNodeMembershipSnapshot(
        certificates=records,
        removed_inference_node_ids=removed,
        adopted_identities=adopted or {},
        desired_replicas=desired_replicas or {},
    )


def desired_replica(
    identity: TestInferenceNodeIdentity,
    inference_service_id: str,
    routing_model_id: str | None = None,
) -> DesiredReplicaRecord:
    """The control plane's record of wanting a replica of a service on a node."""
    return DesiredReplicaRecord(
        inference_node_id=identity.inference_node_id,
        inference_service_id=inference_service_id,
        routing_model_id=routing_model_id,
    )


def tunnel_security(
    *identities: TestInferenceNodeIdentity,
    desired_replicas: dict[str, DesiredReplicaRecord] | None = None,
) -> InferenceApiTunnelSecurity:
    """The tunnel's security with every given identity issued and valid, and the given
    replicas desired."""
    security = InferenceApiTunnelSecurity()
    security.replace(
        membership(*(issued(i) for i in identities), desired_replicas=desired_replicas)
    )
    return security


async def serve_tunnel(
    registry: InferenceTunnelRegistry,
    security: InferenceApiTunnelSecurity,
    options: tuple[tuple[str, int], ...] | None = None,
    service: InferenceTunnelService | None = None,
) -> tuple[aio.Server, int]:
    """The tunnel's gRPC server as the API gateway runs it: plaintext HTTP/2 on
    loopback, as behind the edge."""
    server = aio.server(
        options=options if options is not None else inference_api_tunnel_server_options()
    )
    if service is None:
        # The heartbeat's own tests set its timing; everywhere else a heartbeat landing
        # between two reads would only make a test read something it did not ask for.
        service = InferenceTunnelService(
            registry, security, heartbeat_interval_seconds=QUIET_HEARTBEAT_INTERVAL_SECONDS
        )
    pb_grpc.add_InferenceTunnelServiceServicer_to_server(service, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    return server, port


def node_channel(port: int, options: list[tuple[str, int]] | None = None) -> aio.Channel:
    """The edge's upstream channel to the tunnel listener: plaintext HTTP/2."""
    return aio.insecure_channel(f"127.0.0.1:{port}", options=options)


def connect_inference(
    channel: aio.Channel,
    identity: TestInferenceNodeIdentity | None,
    *,
    forwarded_for: str | None = TEST_NODE_ADDRESS,
    transport_endpoint: str | None = None,
) -> aio.StreamStreamCall[pb.NodeTunnelMessage, pb.GatewayTunnelMessage]:
    """One ``ConnectInference`` call carrying the metadata the transport endpoint adds."""
    return pb_grpc.InferenceTunnelServiceStub(channel).ConnectInference(
        metadata=identity_metadata(
            identity, forwarded_for=forwarded_for, transport_endpoint=transport_endpoint
        )
    )


def hello(identity: TestInferenceNodeIdentity | str) -> pb.NodeTunnelMessage:
    claimed = identity if isinstance(identity, str) else str(identity.inference_node_id)
    return pb.NodeTunnelMessage(
        hello=pb.TunnelHello(inference_node_id=claimed, lifecycle_manager_version="test")
    )


class TunnelReply:
    """One request's answer, scripted by a test: the status, the headers, and the body
    chunks as they come; ``refusal`` answers as the node refuses a request instead."""

    def __init__(self, request_id: str, method: str, path: str, headers: dict[str, str],
                 body: bytes) -> None:
        self.request_id = request_id
        self.method = method
        self.path = path
        self.headers = headers
        self.body = body
        self._start: asyncio.Future[tuple[int, list[tuple[bytes, bytes]]]] = (
            asyncio.get_running_loop().create_future()
        )
        self._chunks: asyncio.Queue[bytes | None] = asyncio.Queue()

    def respond_start(self, status: int, content_type: str = "application/json",
                      headers: list[tuple[str, str]] | None = None) -> None:
        if not self._start.done():
            raw = [(b"content-type", content_type.encode())]
            raw += [(name.encode(), value.encode()) for name, value in headers or []]
            self._start.set_result((status, raw))

    async def respond_body(self, data: bytes) -> None:
        await self._chunks.put(data)

    async def respond_end(self) -> None:
        await self._chunks.put(None)

    def refuse(self, code: str, message: str, status: int = 503) -> None:
        self.respond_start(status, "text/plain", [(TUNNEL_REFUSAL_HEADER, code)])
        self._chunks.put_nowait(message.encode())
        self._chunks.put_nowait(None)


class TunnelNode:
    """The transport endpoint and the inference node behind it, as the API gateway meets
    them: an ASGI app the gateway's tunnel client is pointed at. Every request it receives
    is a ``TunnelReply`` the test script answers; a request whose caller went away before
    its answer ended is recorded in ``cancelled``, the way the node sees its stream
    reset and stops the engine."""

    def __init__(self) -> None:
        self.started: list[str] = []
        self.cancelled: list[str] = []
        self.received: list[TunnelReply] = []
        self.script: Callable[[TunnelNode, TunnelReply], Awaitable[None]] | None = None
        self._arrived = asyncio.Event()
        self._changed = asyncio.Condition()

    async def wait_for(self, fact: Callable[[], bool]) -> None:
        """Return once ``fact`` holds; it is checked after every request that arrives or
        is cancelled, so nothing is polled."""
        async with self._changed:
            await self._changed.wait_for(fact)

    async def _note_change(self) -> None:
        async with self._changed:
            self._changed.notify_all()

    async def serve(self) -> str:
        """Serve on a free loopback port, as the transport endpoint's request listener
        does on the compose network; answers its address (host:port)."""
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
        self._server = uvicorn.Server(
            uvicorn.Config(self, host="127.0.0.1", port=port, lifespan="off", log_level="warning")
        )
        self._serving = asyncio.ensure_future(self._server.serve())
        while not self._server.started:
            await asyncio.sleep(0.01)
        self.address = f"127.0.0.1:{port}"
        return self.address

    async def aclose(self) -> None:
        self._server.should_exit = True
        await self._serving

    def connection(self, node: str = "node-a", session: str = "session-a") -> ConnectedInferenceNode:
        """A session whose requests come here."""
        return ConnectedInferenceNode(
            inference_node_id=node, session_id=session, transport_endpoint=self.address
        )

    async def next_request(self) -> TunnelReply:
        """The next request that arrives (or arrived), in order."""
        while len(self.received) <= self._handed:
            self._arrived.clear()
            await self._arrived.wait()
        reply = self.received[self._handed]
        self._handed += 1
        return reply

    _handed = 0

    async def __call__(self, scope, receive, send) -> None:
        if scope["type"] != "http":
            return
        body = b""
        while True:
            message = await receive()
            body += message.get("body", b"")
            if not message.get("more_body"):
                break
        headers = {name.decode(): value.decode() for name, value in scope["headers"]}
        # The disconnect the client's going away sends, watched while the answer is
        # awaited: a request the node never answered is still cancelled by its caller.
        disconnected = asyncio.ensure_future(_wait_disconnect(receive))
        request_id = str(uuid.uuid4())
        reply = TunnelReply(request_id, scope["method"], scope["path"], headers, body)
        self.received.append(reply)
        self.started.append(request_id)
        self._arrived.set()
        await self._note_change()
        if self.script is not None:
            scripted = asyncio.ensure_future(self.script(self, reply))
        else:
            scripted = None
        finished = False
        try:
            status, raw = await _or_disconnect(reply._start, disconnected)
            await send({"type": "http.response.start", "status": status, "headers": raw})
            while (chunk := await _or_disconnect(reply._chunks.get(), disconnected)) is not None:
                await send({"type": "http.response.body", "body": chunk, "more_body": True})
            await send({"type": "http.response.body", "body": b"", "more_body": False})
            finished = True
        except _Disconnected:
            pass
        finally:
            disconnected.cancel()
            if not finished:
                self.cancelled.append(request_id)
                await self._note_change()
            if scripted is not None and not scripted.done():
                scripted.cancel()


class _Disconnected(Exception):
    """The gateway closed the request's connection before its answer ended."""


async def _wait_disconnect(receive) -> None:
    while (await receive())["type"] != "http.disconnect":
        pass


async def _or_disconnect(work, disconnected: asyncio.Future) -> object:
    task = asyncio.ensure_future(work)
    await asyncio.wait({task, disconnected}, return_when=asyncio.FIRST_COMPLETED)
    if task.done():
        return task.result()
    task.cancel()
    raise _Disconnected
