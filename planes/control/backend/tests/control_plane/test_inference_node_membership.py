"""An inference node's membership, end to end over the real management endpoint.

Join tokens (single use, 15 minutes, unknown), joining (a certificate naming the node,
adding a removed node back), the certificate every connection must present (none,
revoked, another node's, a removed node's), leaving (removes, revokes, audits, is
idempotent, and removes only the caller), renewal over the management stream, and the
trust bundle in the desired state. Every call travels a real gRPC connection to a real
``ManagementServer`` with certificates issued from a test root, the way the control
plane's edge proxy forwards it: plaintext HTTP/2 with the node's certificate in the
``x-inference-node-certificate`` metadata and its address in ``x-forwarded-for``
(``inference_node_tls_support.edge_channel``). docs/architecture/certificate-management.md,
"Joining" and "Runtime".
"""

import asyncio
import hashlib
import re
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import grpc
import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
from google.rpc import error_details_pb2
from grpc import aio
from grpc_status import rpc_status
from pydantic import SecretStr
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTrigger, SystemActor
from control_plane.certificate_authority import (
    inference_node_id_of_certificate,
    sha256_fingerprint_of,
)
from control_plane.desired_state import DesiredStateBuilder
from control_plane.deployment_plan_transfers import DeploymentPlanTransfers
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.file_transfers.bytestream_server import ByteStreamServicer
from control_plane.file_transfers.registry import FileTransferRegistry
from control_plane.inference_node_membership import (
    REFUSAL_DOMAIN,
    CreatedJoinToken,
    InferenceNodeMembership,
    create_join_token,
    join_token_digest,
    rejoin_proof_message,
)
from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.join_token_local import create_local_join_token, write_join_token
from control_plane.management import InferenceManagementService, ManagementServer
from control_plane.config import settings
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    InferenceNodeHardwareIdentityRow,
    InferenceNodeJoinTokenRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    IssuedCertificateRow,
)
from onprem_ai.platform.v1 import bytestream_pb2 as bs
from onprem_ai.platform.v1 import bytestream_pb2_grpc as bs_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2_grpc as pb_grpc
from tests.control_plane.inference_node_tls_support import (
    TestInferenceNodeIdentity,
    EDGE_FORWARDED_FOR,
    certificate_signing_request,
    edge_channel,
    edge_metadata as _edge_metadata,
    root_certificate_pem,
    use_test_configuration_encryption_key,
)
from tests.control_plane.model_weight_test_support import inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


def rejoin_proof(
    identity: TestInferenceNodeIdentity, join_token: str, signing_request_pem: str
) -> bytes:
    """The signature an inference node makes with its previous key to come back as it."""
    key = serialization.load_pem_private_key(identity.private_key_pem.encode("ascii"), None)
    assert isinstance(key, ec.EllipticCurvePrivateKey)
    new_key = x509.load_pem_x509_csr(signing_request_pem.encode("ascii")).public_key()
    assert isinstance(new_key, ec.EllipticCurvePublicKey)
    return key.sign(rejoin_proof_message(join_token, new_key), ec.ECDSA(hashes.SHA256()))


def foreign_identity(inference_node_id: uuid.UUID) -> TestInferenceNodeIdentity:
    """A key and a self-signed certificate naming the node: a certificate this control
    plane never issued."""
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "___probe___-foreign")])
    now = datetime.now(UTC)
    certificate = (
        x509.CertificateBuilder()
        .subject_name(name)
        .issuer_name(name)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - timedelta(minutes=1))
        .not_valid_after(now + timedelta(days=1))
        .add_extension(
            x509.SubjectAlternativeName(
                [x509.UniformResourceIdentifier(f"urn:onprem-ai:inference-node:{inference_node_id}")]
            ),
            critical=False,
        )
        .sign(key, hashes.SHA256())
    )
    return TestInferenceNodeIdentity(
        inference_node_id=inference_node_id,
        private_key_pem=key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        ).decode("ascii"),
        certificate_pem=certificate.public_bytes(serialization.Encoding.PEM).decode("ascii"),
    )


class _NoFailures:
    async def __call__(self, file_transfer_id: uuid.UUID, reason: str) -> None:
        raise AssertionError(f"no transfer fails in this test: {file_transfer_id} {reason}")


class Endpoint:
    """A running management endpoint over a test database, and how a node dials it."""

    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        server: ManagementServer,
        trust_bundle_pem: str,
    ) -> None:
        self.sessions = sessions
        self.server = server
        self.trust_bundle_pem = trust_bundle_pem
        self.removed_callbacks: list[uuid.UUID] = []

    def channel(
        self,
        identity: TestInferenceNodeIdentity | None,
        *,
        enrollment: bool = False,
        metadata: list[tuple[str, str]] | None = None,
    ) -> aio.Channel:
        """A call the edge forwards: to the enrollment or the management listener, with
        the node's certificate when it has one, or exactly ``metadata``."""
        port = self.server.enrollment_port if enrollment else self.server.port
        return edge_channel(port, identity, metadata=metadata)

    async def join_token(self, *, now: datetime | None = None) -> str:
        async with self.sessions() as database_session:
            created = await create_join_token(
                database_session,
                created_by_user_id=None,
                trigger=AuditTrigger(kind="internal", context={"function": "test"}),
                actor=SystemActor(),
                now=now,
            )
            await database_session.commit()
        return created.join_token.get_secret_value()

    async def enroll(
        self,
        join_token: str,
        previous_inference_node_id: str = "",
        *,
        previous_identity: TestInferenceNodeIdentity | None = None,
        signed_join_token: str | None = None,
        signed_signing_request_pem: str | None = None,
    ) -> TestInferenceNodeIdentity:
        """Join; with ``previous_identity``, prove possession of its key the way an
        inference node does. ``signed_join_token`` and ``signed_signing_request_pem``
        sign a different token or request than the one sent (a replayed proof)."""
        csr_pem, key_pem = certificate_signing_request()
        certificate_pem = ""
        proof = b""
        if previous_identity is not None:
            certificate_pem = previous_identity.certificate_pem
            proof = rejoin_proof(
                previous_identity,
                signed_join_token if signed_join_token is not None else join_token,
                signed_signing_request_pem or csr_pem,
            )
        async with self.channel(None, enrollment=True) as channel:
            response = await pb_grpc.InferenceNodeEnrollmentServiceStub(
                channel
            ).EnrollInferenceNode(
                pb.EnrollInferenceNodeRequest(
                    join_token=join_token,
                    certificate_signing_request_pem=csr_pem,
                    previous_inference_node_id=previous_inference_node_id,
                    previous_inference_node_certificate_pem=certificate_pem,
                    previous_inference_node_proof=proof,
                ),
                timeout=10,
            )
        return TestInferenceNodeIdentity(
            inference_node_id=uuid.UUID(response.inference_node_id),
            private_key_pem=key_pem,
            certificate_pem=response.inference_node_certificate_pem,
        )

    async def joined_node(self) -> TestInferenceNodeIdentity:
        """A node that joined and whose first hello created its record."""
        identity = await self.enroll(await self.join_token())
        async with self.sessions() as database_session:
            database_session.add(inference_node_row(identity.inference_node_id))
            await database_session.commit()
        return identity

    async def leave(self, identity: TestInferenceNodeIdentity | None) -> None:
        async with self.channel(identity) as channel:
            await pb_grpc.InferenceNodeEnrollmentServiceStub(channel).LeaveInferenceNode(
                pb.LeaveInferenceNodeRequest(), timeout=10
            )


@pytest.fixture
async def endpoint(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[Endpoint]:
    use_test_configuration_encryption_key(tmp_path, monkeypatch)
    engine, sessions = await create_sqlite_sessions(tmp_path / "membership.sqlite")
    root_pem = await root_certificate_pem(sessions)
    # The rows a session names: this control-plane node and backend instance.
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=settings.control_plane_node_id,
                hostname="___probe___-control-plane",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await database_session.flush()
        database_session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=settings.cp_backend_instance_id,
                control_plane_node_id=settings.control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(hours=1),
                process_ended_at=None,
            )
        )
        await database_session.commit()
    removed: list[uuid.UUID] = []

    async def _on_removed(inference_node_id: uuid.UUID) -> None:
        removed.append(inference_node_id)

    membership = InferenceNodeMembership(sessions, on_inference_node_removed=_on_removed)
    service = InferenceManagementService(
        inference_node_registry=InferenceNodeRegistry(sessions),
        desired_state_builder=DesiredStateBuilder(sessions),
        inference_node_membership=membership,
    )
    byte_stream_servicer = ByteStreamServicer(
        FileTransferRegistry(),
        inference_node_is_connected=service.has_connected_stream,
        fail_transfer=_NoFailures(),
        deployment_plan_transfers=DeploymentPlanTransfers(),
        document_object_store=MemoryDocumentObjectStore(),
        inference_node_membership=membership,
    )
    server = ManagementServer(
        service=service,
        host="127.0.0.1",
        port=0,
        enrollment_port=0,
        byte_stream_servicer=byte_stream_servicer,
    )
    await server.start()
    running = Endpoint(sessions, server, root_pem)
    running.removed_callbacks = removed
    try:
        yield running
    finally:
        await server.stop()
        await engine.dispose()


async def _connect_and_read_hello(
    endpoint: Endpoint,
    identity: TestInferenceNodeIdentity | None,
    hello_inference_node_id: uuid.UUID,
    *,
    metadata: list[tuple[str, str]] | None = None,
) -> pb.ControlPlaneMessage:
    """Open a management stream, send the hello, and read the first answer."""
    outbound: asyncio.Queue[pb.InferenceNodeMessage | None] = asyncio.Queue()
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            hello=pb.NodeHello(
                inference_node_id=str(hello_inference_node_id),
                boot_id="___probe___-boot",
                lifecycle_manager_version="0.0.0-test",
                capabilities=pb.NodeCapabilities(hostname="___probe___-node"),
            ),
        )
    )

    async def requests() -> AsyncIterator[pb.InferenceNodeMessage]:
        while (message := await outbound.get()) is not None:
            yield message

    # Bounded: a refused handshake must answer, and a connection that never does fails
    # this test loudly instead of holding the whole suite.
    async with asyncio.timeout(30), endpoint.channel(identity, metadata=metadata) as channel:
        call = pb_grpc.InferenceManagementServiceStub(channel).Connect(requests(), timeout=20)
        try:
            async for message in call:
                return message
        finally:
            outbound.put_nowait(None)
            call.cancel()
    raise AssertionError("the management stream closed without an answer")


def refusal_error_info(refused: grpc.aio.AioRpcError) -> error_details_pb2.ErrorInfo:
    """The one ``google.rpc.ErrorInfo`` a refusal's status details carry, read from
    the trailing ``grpc-status-details-bin`` the way a client reads it; the status in
    the details agrees with the call's code and message."""
    rich_status = rpc_status.from_call(refused)
    assert rich_status is not None, "the refusal carries no status details"
    assert rich_status.code == refused.code().value[0]
    assert rich_status.message == refused.details()
    infos = []
    for detail in rich_status.details:
        info = error_details_pb2.ErrorInfo()
        if detail.Unpack(info):
            infos.append(info)
    assert len(infos) == 1, rich_status
    return infos[0]


async def _expect_refused(
    awaitable,
    code: grpc.StatusCode,
    reason: str,
    metadata: dict[str, str] | None = None,
) -> str:
    """Await a call the control plane must refuse: the status code is the class, the
    ErrorInfo carries the reason in the refusal domain (and, when given, exactly this
    metadata), and the message is the operator's alone, with no code in front of it."""
    with pytest.raises(grpc.aio.AioRpcError) as refused:
        await awaitable
    assert refused.value.code() == code, refused.value.details()
    details = refused.value.details() or ""
    info = refusal_error_info(refused.value)
    assert info.domain == REFUSAL_DOMAIN
    assert info.reason == reason, (info.reason, details)
    if metadata is not None:
        assert dict(info.metadata) == metadata, dict(info.metadata)
    lowercase_code = reason.lower().replace("_", "-")
    assert lowercase_code not in details, details
    assert not re.match(r"^[a-z]+(-[a-z]+)+: ", details), details
    return details


async def _expect_plain_status(awaitable, code: grpc.StatusCode, details_prefix: str) -> str:
    """Await a call answered with a plain status, not a refusal: a wrong endpoint for
    the RPC. It carries no ErrorInfo; the client names it by code and message."""
    with pytest.raises(grpc.aio.AioRpcError) as refused:
        await awaitable
    assert refused.value.code() == code, refused.value.details()
    details = refused.value.details() or ""
    assert details.startswith(details_prefix), details
    return details


# -- join tokens -----------------------------------------------------------------------


async def test_joining_issues_a_certificate_naming_the_new_node(endpoint: Endpoint) -> None:
    identity = await endpoint.enroll(await endpoint.join_token())

    certificate = x509.load_pem_x509_certificate(identity.certificate_pem.encode())
    der = certificate.public_bytes(serialization.Encoding.DER)
    assert inference_node_id_of_certificate(der) == identity.inference_node_id
    async with endpoint.sessions() as database_session:
        token = (await database_session.scalars(select(InferenceNodeJoinTokenRow))).one()
    assert token.used_at is not None
    assert token.used_by_inference_node_id == identity.inference_node_id


async def test_the_answer_carries_the_trust_bundle(endpoint: Endpoint) -> None:
    csr_pem, _key = certificate_signing_request()
    async with endpoint.channel(None, enrollment=True) as channel:
        response = await pb_grpc.InferenceNodeEnrollmentServiceStub(channel).EnrollInferenceNode(
            pb.EnrollInferenceNodeRequest(
                join_token=await endpoint.join_token(), certificate_signing_request_pem=csr_pem
            ),
            timeout=10,
        )
    assert list(response.trust_bundle_pem) == [endpoint.trust_bundle_pem]


async def test_a_join_token_works_once(endpoint: Endpoint) -> None:
    join_token = await endpoint.join_token()
    await endpoint.enroll(join_token)

    details = await _expect_refused(
        endpoint.enroll(join_token), grpc.StatusCode.FAILED_PRECONDITION, "JOIN_TOKEN_USED"
    )
    assert "Servers → Add Inference Node" in details


async def test_an_unknown_join_token_is_refused_by_name(endpoint: Endpoint) -> None:
    details = await _expect_refused(
        endpoint.enroll("___probe___-not-a-token"),
        grpc.StatusCode.INVALID_ARGUMENT,
        "JOIN_TOKEN_UNKNOWN",
    )
    assert "Servers → Add Inference Node" in details
    assert "___probe___-not-a-token" not in details


async def test_a_join_token_expires_at_exactly_15_minutes(endpoint: Endpoint) -> None:
    created_at = datetime.now(UTC) - timedelta(minutes=15)
    join_token = await endpoint.join_token(now=created_at)

    details = await _expect_refused(
        endpoint.enroll(join_token), grpc.StatusCode.FAILED_PRECONDITION, "JOIN_TOKEN_EXPIRED"
    )
    assert "15 minutes" in details
    assert join_token not in details


async def test_a_join_token_just_inside_its_15_minutes_is_accepted(endpoint: Endpoint) -> None:
    join_token = await endpoint.join_token(
        now=datetime.now(UTC) - timedelta(minutes=14, seconds=50)
    )
    await endpoint.enroll(join_token)


async def test_only_the_digest_is_stored(endpoint: Endpoint) -> None:
    join_token = await endpoint.join_token()
    async with endpoint.sessions() as database_session:
        row = (await database_session.scalars(select(InferenceNodeJoinTokenRow))).one()
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.create-join-token"
                )
            )
        ).one()
    assert row.join_token_sha256 == hashlib.sha256(join_token.encode()).hexdigest()
    assert row.join_token_sha256 == join_token_digest(join_token)
    assert join_token not in str(audit.parameters)


async def test_a_signing_request_the_control_plane_cannot_sign_is_refused(
    endpoint: Endpoint,
) -> None:
    join_token = await endpoint.join_token()
    async with endpoint.channel(None, enrollment=True) as channel:
        await _expect_refused(
            pb_grpc.InferenceNodeEnrollmentServiceStub(channel).EnrollInferenceNode(
                pb.EnrollInferenceNodeRequest(
                    join_token=join_token, certificate_signing_request_pem="___probe___"
                ),
                timeout=10,
            ),
            grpc.StatusCode.INVALID_ARGUMENT,
            "CERTIFICATE_SIGNING_REQUEST_INVALID",
        )
    # The refusal rolled back: the token is still unused.
    await endpoint.enroll(join_token)


# -- adding a removed node back ----------------------------------------------------------


async def test_a_removed_node_comes_back_under_its_previous_id(endpoint: Endpoint) -> None:
    first = await endpoint.joined_node()
    await endpoint.leave(first)

    # The proof uses the certificate the removal revoked: it proves past membership.
    again = await endpoint.enroll(
        await endpoint.join_token(),
        previous_inference_node_id=str(first.inference_node_id),
        previous_identity=first,
    )

    assert again.inference_node_id == first.inference_node_id
    async with endpoint.sessions() as database_session:
        node = await database_session.get(InferenceNodeRow, first.inference_node_id)
        assert node is not None and node.administrative_state == "active"
        old = await database_session.scalar(
            select(IssuedCertificateRow).where(
                IssuedCertificateRow.certificate_pem == first.certificate_pem
            )
        )
        assert old is not None and old.revoked_at is not None
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.set-administrative-state",
                    ControlPlaneAuditLogRow.inference_node_id == first.inference_node_id,
                )
            )
        ).all()
        rejoin = [row for row in audit if (row.parameters or {}).get("administrative_state") == "active"]
        assert len(rejoin) == 1
        assert rejoin[0].parameters["requested_by"] == "inference node connect"
        assert rejoin[0].parameters["proof_method"] == "previous-key"
    # The old certificate stays refused; the new one connects.
    await _expect_refused(
        _connect_and_read_hello(endpoint, first, first.inference_node_id),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
    )
    answer = await _connect_and_read_hello(endpoint, again, again.inference_node_id)
    assert answer.WhichOneof("payload") == "hello"


async def _removed_node(endpoint: Endpoint) -> TestInferenceNodeIdentity:
    node = await endpoint.joined_node()
    await endpoint.leave(node)
    return node


async def _assert_still_removed_and_token_unused(
    endpoint: Endpoint, node: TestInferenceNodeIdentity, join_token: str
) -> None:
    async with endpoint.sessions() as database_session:
        row = await database_session.get(InferenceNodeRow, node.inference_node_id)
        assert row is not None and row.administrative_state == "removed"
        token = await database_session.get(InferenceNodeJoinTokenRow, join_token_digest(join_token))
        assert token is not None and token.used_at is None


async def test_a_previous_id_without_proof_is_refused(endpoint: Endpoint) -> None:
    removed = await _removed_node(endpoint)
    join_token = await endpoint.join_token()

    details = await _expect_refused(
        endpoint.enroll(join_token, previous_inference_node_id=str(removed.inference_node_id)),
        grpc.StatusCode.PERMISSION_DENIED,
        "PREVIOUS_INFERENCE_NODE_PROOF_INVALID",
    )

    assert "add it as a new inference node" in details.lower()
    assert "Servers" in details and "confirm the match" in details
    await _assert_still_removed_and_token_unused(endpoint, removed, join_token)


async def test_a_proof_by_another_key_is_refused(endpoint: Endpoint) -> None:
    removed = await _removed_node(endpoint)
    other = await endpoint.joined_node()
    # The removed node's certificate, signed with another node's key.
    forged = TestInferenceNodeIdentity(
        inference_node_id=removed.inference_node_id,
        private_key_pem=other.private_key_pem,
        certificate_pem=removed.certificate_pem,
    )
    join_token = await endpoint.join_token()

    await _expect_refused(
        endpoint.enroll(
            join_token,
            previous_inference_node_id=str(removed.inference_node_id),
            previous_identity=forged,
        ),
        grpc.StatusCode.PERMISSION_DENIED,
        "PREVIOUS_INFERENCE_NODE_PROOF_INVALID",
    )
    await _assert_still_removed_and_token_unused(endpoint, removed, join_token)


async def test_another_nodes_certificate_is_refused_as_proof(endpoint: Endpoint) -> None:
    removed = await _removed_node(endpoint)
    other = await endpoint.joined_node()
    join_token = await endpoint.join_token()

    details = await _expect_refused(
        endpoint.enroll(
            join_token,
            previous_inference_node_id=str(removed.inference_node_id),
            previous_identity=other,
        ),
        grpc.StatusCode.PERMISSION_DENIED,
        "PREVIOUS_INFERENCE_NODE_PROOF_INVALID",
    )
    assert str(other.inference_node_id) in details
    await _assert_still_removed_and_token_unused(endpoint, removed, join_token)


async def test_a_certificate_this_control_plane_never_issued_is_refused(
    endpoint: Endpoint,
) -> None:
    removed = await _removed_node(endpoint)
    join_token = await endpoint.join_token()

    details = await _expect_refused(
        endpoint.enroll(
            join_token,
            previous_inference_node_id=str(removed.inference_node_id),
            previous_identity=foreign_identity(removed.inference_node_id),
        ),
        grpc.StatusCode.PERMISSION_DENIED,
        "PREVIOUS_INFERENCE_NODE_PROOF_INVALID",
    )
    assert "not issued by this control plane" in details
    await _assert_still_removed_and_token_unused(endpoint, removed, join_token)


async def test_a_replayed_proof_for_another_token_or_request_is_refused(
    endpoint: Endpoint,
) -> None:
    removed = await _removed_node(endpoint)
    join_token = await endpoint.join_token()
    other_request_pem, _ = certificate_signing_request()

    for replay in (
        {"signed_join_token": "___probe___another-join-token"},
        {"signed_signing_request_pem": other_request_pem},
    ):
        await _expect_refused(
            endpoint.enroll(
                join_token,
                previous_inference_node_id=str(removed.inference_node_id),
                previous_identity=removed,
                **replay,
            ),
            grpc.StatusCode.PERMISSION_DENIED,
            "PREVIOUS_INFERENCE_NODE_PROOF_INVALID",
        )
    await _assert_still_removed_and_token_unused(endpoint, removed, join_token)


async def test_an_active_nodes_id_cannot_be_taken_over(endpoint: Endpoint) -> None:
    active = await endpoint.joined_node()

    # Even with a valid proof: only a removed node comes back.
    details = await _expect_refused(
        endpoint.enroll(
            await endpoint.join_token(),
            previous_inference_node_id=str(active.inference_node_id),
            previous_identity=active,
        ),
        grpc.StatusCode.FAILED_PRECONDITION,
        "PREVIOUS_INFERENCE_NODE_NOT_REMOVED",
        {"inference_node_id": str(active.inference_node_id), "administrative_state": "active"},
    )
    # The next step keeps the machine's data.
    assert "--control-plane-addresses" in details
    assert "remove" not in details.split("When only")[1]
    # The machine that asks can run a release that connects only with a join token.
    assert "BOOTSTRAP_CONTROL_PLANE_ADDRESSES" in details
    assert len(details) < 1000


async def test_an_unknown_previous_id_is_refused(endpoint: Endpoint) -> None:
    unknown = uuid.uuid4()
    await _expect_refused(
        endpoint.enroll(
            await endpoint.join_token(),
            previous_inference_node_id=str(unknown),
            previous_identity=foreign_identity(unknown),
        ),
        grpc.StatusCode.FAILED_PRECONDITION,
        "PREVIOUS_INFERENCE_NODE_NOT_REMOVED",
        {"inference_node_id": str(unknown)},
    )


def test_a_created_join_token_never_shows_in_its_repr() -> None:
    created = CreatedJoinToken(
        join_token=SecretStr("___probe___SeCrEtJoInToKeN"),
        expires_at=datetime.now(UTC),
        ca_sha256="ab" * 32,
    )
    assert "___probe___SeCrEtJoInToKeN" not in repr(created)
    assert "___probe___SeCrEtJoInToKeN" not in str(created)


# -- the certificate every connection presents -------------------------------------------


async def test_a_node_with_its_certificate_opens_its_stream(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    answer = await _connect_and_read_hello(endpoint, identity, identity.inference_node_id)
    assert answer.WhichOneof("payload") == "hello"


async def test_a_connection_without_a_certificate_gets_no_service(endpoint: Endpoint) -> None:
    """The edge forwards no certificate for a connection that presented none: the call
    is refused before anything is read."""
    details = await _expect_refused(
        _connect_and_read_hello(endpoint, None, uuid.uuid4()),
        grpc.StatusCode.UNAUTHENTICATED,
        "INFERENCE_NODE_CERTIFICATE_MISSING",
    )
    assert "Add Inference Node" in details


async def test_a_certificate_this_control_plane_never_issued_gets_no_service(
    endpoint: Endpoint,
) -> None:
    """A forged identity header (a certificate naming a real node, but not one this
    control plane issued) is refused: the header is checked against PostgreSQL."""
    identity = await endpoint.joined_node()
    await _expect_refused(
        _connect_and_read_hello(
            endpoint, foreign_identity(identity.inference_node_id), identity.inference_node_id
        ),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
        {"inference_node_id": str(identity.inference_node_id)},
    )


@pytest.mark.parametrize(
    ("header_values", "detail"),
    [
        (["___probe___-not-a-certificate"], "cannot be read"),
        (["%2D%2D%2D%2D%2DBEGIN%20CERTIFICATE%2D%2D%2D%2D%2D%0Agarbage"], "cannot be read"),
    ],
)
async def test_an_unreadable_certificate_header_is_refused_with_its_reason(
    endpoint: Endpoint, header_values: list[str], detail: str
) -> None:
    details = await _expect_refused(
        _connect_and_read_hello(
            endpoint,
            None,
            uuid.uuid4(),
            metadata=[("x-inference-node-certificate", value) for value in header_values],
        ),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
    )
    assert detail in details
    assert "Add Inference Node" in details


async def test_two_certificate_headers_are_refused(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    other = await endpoint.joined_node()
    forwarded = [
        *[(key, value) for key, value in _edge_metadata(identity) if key != "x-forwarded-for"],
        *_edge_metadata(other),
    ]
    details = await _expect_refused(
        _connect_and_read_hello(endpoint, None, identity.inference_node_id, metadata=forwarded),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
    )
    assert "2 inference node certificates" in details


async def test_the_streams_address_is_the_one_the_edge_forwarded(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    await _connect_and_read_hello(endpoint, identity, identity.inference_node_id)
    async with endpoint.sessions() as database_session:
        observed = await database_session.scalar(
            select(InferenceNodeSessionRow.observed_lan_address).where(
                InferenceNodeSessionRow.inference_node_id == identity.inference_node_id
            )
        )
    assert observed == EDGE_FORWARDED_FOR


async def test_a_revoked_certificate_is_refused(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    async with endpoint.sessions() as database_session:
        row = await database_session.scalar(
            select(IssuedCertificateRow).where(
                IssuedCertificateRow.inference_node_id == identity.inference_node_id
            )
        )
        assert row is not None
        row.revoked_at = datetime.now(UTC)
        await database_session.commit()

    await _expect_refused(
        _connect_and_read_hello(endpoint, identity, identity.inference_node_id),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED",
        {"inference_node_id": str(identity.inference_node_id)},
    )


async def test_a_hello_naming_another_node_is_refused(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    other = await endpoint.joined_node()

    await _expect_refused(
        _connect_and_read_hello(endpoint, identity, other.inference_node_id),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_IDENTITY_MISMATCH",
        {
            "inference_node_id": str(identity.inference_node_id),
            "claimed_inference_node_id": str(other.inference_node_id),
        },
    )


async def test_a_hello_naming_the_registration_an_operator_adopted_is_accepted(
    endpoint: Endpoint,
) -> None:
    """After a confirmed hardware fingerprint adoption the machine reconnects as its
    previous registration with the certificate of its new one; that pair, and only it,
    is accepted."""
    previous = await endpoint.joined_node()
    current = await endpoint.joined_node()
    async with endpoint.sessions() as database_session:
        database_session.add(
            InferenceNodeHardwareIdentityRow(
                inference_node_id=current.inference_node_id,
                signals={},
                answered_at=datetime.now(UTC),
                match_status="single_candidate",
                candidate_inference_node_ids=[str(previous.inference_node_id)],
                resolution="confirmed",
                resolved_at=datetime.now(UTC),
                resolved_by_username="___probe___-admin",
            )
        )
        await database_session.commit()

    answer = await _connect_and_read_hello(endpoint, current, previous.inference_node_id)
    assert answer.WhichOneof("payload") == "hello"


async def test_a_removed_node_is_refused_with_inference_node_removed(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    async with endpoint.sessions() as database_session:
        node = await database_session.get(InferenceNodeRow, identity.inference_node_id)
        assert node is not None
        node.administrative_state = "removed"
        await database_session.commit()

    details = await _expect_refused(
        _connect_and_read_hello(endpoint, identity, identity.inference_node_id),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_REMOVED",
        {"inference_node_id": str(identity.inference_node_id)},
    )
    assert "onprem-ai-node connect" in details


async def test_file_transfer_needs_the_nodes_certificate(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    resource_name = (
        f"inference-nodes/{identity.inference_node_id}/error-reports/"
        "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c55/package.zip"
    )
    async with endpoint.channel(identity) as channel:
        with pytest.raises(grpc.aio.AioRpcError) as refused:
            await bs_grpc.ByteStreamStub(channel).QueryWriteStatus(
                bs.QueryWriteStatusRequest(resource_name=resource_name), timeout=10
            )
    # Authenticated, then answered by the transfer lookup: the call got service.
    assert refused.value.code() == grpc.StatusCode.NOT_FOUND, refused.value.details()

    async with endpoint.sessions() as database_session:
        node = await database_session.get(InferenceNodeRow, identity.inference_node_id)
        assert node is not None
        node.administrative_state = "removed"
        await database_session.commit()
    async with endpoint.channel(identity) as channel:
        await _expect_refused(
            bs_grpc.ByteStreamStub(channel).QueryWriteStatus(
                bs.QueryWriteStatusRequest(resource_name=resource_name), timeout=10
            ),
            grpc.StatusCode.PERMISSION_DENIED,
            "INFERENCE_NODE_REMOVED",
            {"inference_node_id": str(identity.inference_node_id)},
        )


async def test_joining_is_not_served_on_the_management_port(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    csr_pem, _key = certificate_signing_request()
    async with endpoint.channel(identity) as channel:
        await _expect_plain_status(
            pb_grpc.InferenceNodeEnrollmentServiceStub(channel).EnrollInferenceNode(
                pb.EnrollInferenceNodeRequest(
                    join_token=await endpoint.join_token(),
                    certificate_signing_request_pem=csr_pem,
                ),
                timeout=10,
            ),
            grpc.StatusCode.UNIMPLEMENTED,
            "Joining is served on the control plane's enrollment listener",
        )


async def test_leaving_is_not_served_on_the_enrollment_port(endpoint: Endpoint) -> None:
    """The edge forwards LeaveInferenceNode to the management listener only; the
    enrollment listener refuses it even with a certificate."""
    identity = await endpoint.joined_node()
    async with endpoint.channel(identity, enrollment=True) as channel:
        await _expect_plain_status(
            pb_grpc.InferenceNodeEnrollmentServiceStub(channel).LeaveInferenceNode(
                pb.LeaveInferenceNodeRequest(), timeout=10
            ),
            grpc.StatusCode.UNIMPLEMENTED,
            "Leaving is served on the control plane's management listener",
        )


async def test_leaving_without_a_certificate_is_refused(endpoint: Endpoint) -> None:
    async with endpoint.channel(None) as channel:
        await _expect_refused(
            pb_grpc.InferenceNodeEnrollmentServiceStub(channel).LeaveInferenceNode(
                pb.LeaveInferenceNodeRequest(), timeout=10
            ),
            grpc.StatusCode.UNAUTHENTICATED,
            "INFERENCE_NODE_CERTIFICATE_MISSING",
        )


# -- leaving -----------------------------------------------------------------------------


async def test_leaving_removes_revokes_audits_and_is_idempotent(endpoint: Endpoint) -> None:
    identity = await endpoint.joined_node()
    other = await endpoint.joined_node()
    await endpoint.leave(identity)
    await endpoint.leave(identity)  # an interrupted uninstall runs it again

    async with endpoint.sessions() as database_session:
        node = await database_session.get(InferenceNodeRow, identity.inference_node_id)
        other_node = await database_session.get(InferenceNodeRow, other.inference_node_id)
        certificates = (
            await database_session.scalars(
                select(IssuedCertificateRow).where(
                    IssuedCertificateRow.inference_node_id == identity.inference_node_id
                )
            )
        ).all()
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.set-administrative-state"
                )
            )
        ).all()
    assert node is not None and node.administrative_state == "removed"
    # A node's certificate removes only that node.
    assert other_node is not None and other_node.administrative_state == "active"
    assert certificates and all(row.revoked_at is not None for row in certificates)
    assert len(audit) == 1
    record = audit[0]
    assert record.trigger_kind == "grpc"
    assert record.actor_kind == "system"
    assert record.actor_user_id is None and record.actor_username is None
    assert record.inference_node_id == identity.inference_node_id
    assert record.parameters is not None
    assert record.parameters["requested_by"] == "inference node uninstall"
    assert record.parameters["administrative_state"] == "removed"
    assert endpoint.removed_callbacks == [identity.inference_node_id]


async def test_the_set_administrative_state_command_still_refuses_a_removed_node(
    endpoint: Endpoint,
) -> None:
    """Only a join with a new token switches a removed node back on."""
    from fastapi import HTTPException

    from control_plane.inference_nodes import (
        InferenceNodeAdministrativeStateRequest,
        set_inference_node_administrative_state,
    )

    identity = await endpoint.joined_node()
    await endpoint.leave(identity)
    async with endpoint.sessions() as database_session:
        with pytest.raises(HTTPException) as refused:
            await set_inference_node_administrative_state(
                InferenceNodeAdministrativeStateRequest(
                    inference_node_id=identity.inference_node_id,
                    administrative_state="active",
                ),
                request=None,  # type: ignore[arg-type] -- refused before it is read
                _administrator=account("___probe___-admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()),
                database_session=database_session,
            )
    assert refused.value.status_code == 409


# -- renewal and the desired state ---------------------------------------------------------


async def test_renewal_on_the_stream_issues_a_certificate_under_the_request_id(
    endpoint: Endpoint,
) -> None:
    identity = await endpoint.joined_node()
    csr_pem, _key = certificate_signing_request()
    outbound: asyncio.Queue[pb.InferenceNodeMessage | None] = asyncio.Queue()
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            hello=pb.NodeHello(
                inference_node_id=str(identity.inference_node_id),
                boot_id="___probe___-boot",
                lifecycle_manager_version="0.0.0-test",
            ),
        )
    )
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            inference_node_certificate_renewal=pb.InferenceNodeCertificateRenewal(
                request_id="___probe___-renewal", certificate_signing_request_pem=csr_pem
            ),
        )
    )
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            inference_node_certificate_renewal=pb.InferenceNodeCertificateRenewal(
                request_id="___probe___-refused", certificate_signing_request_pem="___probe___"
            ),
        )
    )

    async def requests() -> AsyncIterator[pb.InferenceNodeMessage]:
        while (message := await outbound.get()) is not None:
            yield message

    answers: dict[str, pb.InferenceNodeCertificateIssued] = {}
    desired_state: pb.DesiredState | None = None
    async with endpoint.channel(identity) as channel:
        call = pb_grpc.InferenceManagementServiceStub(channel).Connect(requests())
        async for message in call:
            if message.WhichOneof("payload") == "desired_state":
                desired_state = message.desired_state
            if message.WhichOneof("payload") == "inference_node_certificate_issued":
                issued = message.inference_node_certificate_issued
                answers[issued.request_id] = issued
            # The renewals are answered by their own tasks, so their answers may arrive
            # before or after the stream's first desired state: wait for all three.
            if len(answers) == 2 and desired_state is not None:
                break
        outbound.put_nowait(None)
        call.cancel()

    renewed = answers["___probe___-renewal"]
    certificate = x509.load_pem_x509_certificate(renewed.inference_node_certificate_pem.encode())
    assert inference_node_id_of_certificate(
        certificate.public_bytes(serialization.Encoding.DER)
    ) == identity.inference_node_id
    assert not renewed.HasField("error")
    refused = answers["___probe___-refused"]
    assert refused.inference_node_certificate_pem == ""
    assert refused.error.code == "certificate-signing-request-invalid"
    # The ErrorDetail carries the code; its message is the operator's, with no code in it.
    assert refused.error.message.startswith("The inference node asked to renew its certificate")
    # The desired state carries the trust bundle, one PEM per trusted root.
    assert desired_state is not None
    assert list(desired_state.connections.trust_bundle_pem) == [endpoint.trust_bundle_pem]


async def _renew_as_adopted(
    endpoint: Endpoint,
    superseded: TestInferenceNodeIdentity,
    adopted_inference_node_id: uuid.UUID,
) -> pb.InferenceNodeCertificateIssued:
    """Connect with the superseded registration's certificate, say hello as the adopted
    node, renew, and return the answer: what a machine does right after an adoption."""
    csr_pem, _key = certificate_signing_request()
    outbound: asyncio.Queue[pb.InferenceNodeMessage | None] = asyncio.Queue()
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            hello=pb.NodeHello(
                inference_node_id=str(adopted_inference_node_id),
                boot_id="___probe___-boot",
                lifecycle_manager_version="0.0.0-test",
            ),
        )
    )
    outbound.put_nowait(
        pb.InferenceNodeMessage(
            message_id=str(uuid.uuid4()),
            inference_node_certificate_renewal=pb.InferenceNodeCertificateRenewal(
                request_id="___probe___-adopted-renewal", certificate_signing_request_pem=csr_pem
            ),
        )
    )

    async def requests() -> AsyncIterator[pb.InferenceNodeMessage]:
        while (message := await outbound.get()) is not None:
            yield message

    async with asyncio.timeout(30), endpoint.channel(superseded) as channel:
        call = pb_grpc.InferenceManagementServiceStub(channel).Connect(requests(), timeout=20)
        try:
            async for message in call:
                if message.WhichOneof("payload") == "inference_node_certificate_issued":
                    return message.inference_node_certificate_issued
        finally:
            outbound.put_nowait(None)
            call.cancel()
    raise AssertionError("the management stream closed without answering the renewal")


async def test_renewal_after_an_adoption_removes_the_superseded_registration(
    endpoint: Endpoint,
) -> None:
    """A confirmed adoption completes when the machine renews under the adopted id: the
    new certificate names the adopted node, and the registration it superseded is
    removed the way the Remove action removes a node, so the machine is listed once.
    A second renewal finds it removed already and changes nothing."""
    adopted = await endpoint.joined_node()
    superseded = await endpoint.joined_node()
    async with endpoint.sessions() as database_session:
        database_session.add(
            InferenceNodeHardwareIdentityRow(
                inference_node_id=superseded.inference_node_id,
                signals={},
                answered_at=datetime.now(UTC),
                match_status="single_candidate",
                candidate_inference_node_ids=[str(adopted.inference_node_id)],
                resolution="confirmed",
                resolved_at=datetime.now(UTC),
                resolved_by_username="___probe___-admin",
            )
        )
        await database_session.commit()

    issued = await _renew_as_adopted(endpoint, superseded, adopted.inference_node_id)
    assert not issued.HasField("error"), issued.error
    certificate = x509.load_pem_x509_certificate(issued.inference_node_certificate_pem.encode())
    assert inference_node_id_of_certificate(
        certificate.public_bytes(serialization.Encoding.DER)
    ) == adopted.inference_node_id

    async def state() -> tuple[str, str, list[IssuedCertificateRow], list[ControlPlaneAuditLogRow]]:
        async with endpoint.sessions() as database_session:
            adopted_node = await database_session.get(InferenceNodeRow, adopted.inference_node_id)
            superseded_node = await database_session.get(
                InferenceNodeRow, superseded.inference_node_id
            )
            certificates = (
                await database_session.scalars(
                    select(IssuedCertificateRow).where(
                        IssuedCertificateRow.inference_node_id == superseded.inference_node_id
                    )
                )
            ).all()
            audit = (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow).where(
                        ControlPlaneAuditLogRow.action == "inference-node.set-administrative-state",
                        ControlPlaneAuditLogRow.inference_node_id == superseded.inference_node_id,
                    )
                )
            ).all()
        assert adopted_node is not None and superseded_node is not None
        return (
            adopted_node.administrative_state,
            superseded_node.administrative_state,
            list(certificates),
            list(audit),
        )

    adopted_state, superseded_state, certificates, audit = await state()
    assert adopted_state == "active"
    assert superseded_state == "removed"
    assert certificates and all(row.revoked_at is not None for row in certificates)
    assert len(audit) == 1
    record = audit[0]
    assert record.trigger_kind == "grpc"
    assert record.actor_kind == "system"
    assert record.parameters is not None
    assert record.parameters["requested_by"] == "hardware fingerprint identity adoption"
    assert record.parameters["administrative_state"] == "removed"
    assert record.parameters["previous_administrative_state"] == "active"
    assert endpoint.removed_callbacks == [superseded.inference_node_id]

    # The superseded registration's certificate no longer opens a stream: its node is
    # removed, and the refusal says so.
    await _expect_refused(
        _connect_and_read_hello(endpoint, superseded, adopted.inference_node_id),
        grpc.StatusCode.PERMISSION_DENIED,
        "INFERENCE_NODE_REMOVED",
        {"inference_node_id": str(superseded.inference_node_id)},
    )

    # A renewal answered again for the same pair (a retried request) finds the
    # superseded registration removed already: no second removal, no second notice.
    csr_pem, _key = certificate_signing_request()
    await InferenceNodeMembership(endpoint.sessions).renew(
        adopted.inference_node_id,
        csr_pem,
        certificate_inference_node_id=superseded.inference_node_id,
    )
    _adopted_state, superseded_state_after, _certificates, audit_after = await state()
    assert superseded_state_after == "removed"
    assert len(audit_after) == 1
    assert endpoint.removed_callbacks == [superseded.inference_node_id]


# -- the control plane installer's join token -------------------------------------------


async def test_the_installers_join_token_is_the_dialogs_and_prints_two_lines(
    endpoint: Endpoint,
) -> None:
    import io

    created = await create_local_join_token(endpoint.sessions)
    output = io.StringIO()
    write_join_token(created, output)

    assert output.getvalue() == (
        f"join_token={created.join_token.get_secret_value()}\nca_sha256={created.ca_sha256}\n"
    )
    root = x509.load_pem_x509_certificate(endpoint.trust_bundle_pem.encode())
    assert created.ca_sha256 == sha256_fingerprint_of(root)
    async with endpoint.sessions() as database_session:
        token = await database_session.get(
            InferenceNodeJoinTokenRow, join_token_digest(created.join_token.get_secret_value())
        )
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.create-join-token"
                )
            )
        ).one()
    assert token is not None and token.created_by_user_id is None
    assert audit.trigger_kind == "internal"
    assert audit.actor_kind == "system" and audit.actor_user_id is None
    assert audit.parameters is not None
    assert audit.parameters["requested_by"] == "control plane installer"
    assert created.join_token.get_secret_value() not in str(audit.parameters)
    # The token joins a node like any other.
    await endpoint.enroll(created.join_token.get_secret_value())
