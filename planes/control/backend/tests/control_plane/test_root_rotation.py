"""Rotating the root certificate: the new root signs inference node certificates at
once, both roots are trusted, the edge proxy's built-in server certificates follow the
new root once every inference node trusts it, join commands pin the root the edge's
built-in chain ends in, and the previous root retires when nothing it issued is still
needed.

control_plane/certificate_authority.py; docs/architecture/certificate-management.md,
"Rotating the root certificate".
"""

import uuid
from datetime import UTC, datetime, timedelta

import pytest
from cryptography import x509
from sqlalchemy import select

from control_plane.audit import AuditTrigger, SystemActor
from control_plane.certificate_authority import (
    RootRotationRefusal,
    active_root,
    certificates_still_needing_retiring_root,
    ensure_root,
    inference_nodes_waiting_for_new_root,
    issue_inference_node_certificate,
    retire_root_when_superseded,
    revoke_inference_node_certificates,
    rotate_root,
    server_issuing_root,
    trusted_roots,
)
from control_plane.config import settings
from control_plane.edge_certificate_writer import EDGE_ENDPOINTS, EdgeCertificateWriter
from control_plane.inference_node_membership import create_join_token
from control_plane.models import CertificateAuthorityRow, IssuedCertificateRow
from tests.control_plane.machine_address_support import fixed_machine_addresses
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_certificate_authority import signing_request


@pytest.fixture
def encryption_secret(tmp_path, monkeypatch):
    path = tmp_path / "config-encryption-key"
    path.write_text("___probe___-config-encryption-secret")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(path))
    return path


@pytest.fixture
async def session_factory(tmp_path, encryption_secret):
    engine, sessions = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(sessions)
    yield sessions
    await engine.dispose()


async def _node_certificate(session_factory, inference_node_id: uuid.UUID) -> uuid.UUID:
    request, _key = signing_request()
    async with session_factory() as database_session:
        issued = await issue_inference_node_certificate(
            database_session, inference_node_id, request, 30
        )
        await database_session.commit()
    async with session_factory() as database_session:
        row = await database_session.get(IssuedCertificateRow, issued.issued_certificate_id)
        assert row is not None and row.certificate_authority_id is not None
        return row.certificate_authority_id


async def _join_token(database_session):
    return await create_join_token(
        database_session,
        created_by_user_id=None,
        trigger=AuditTrigger(kind="api", context={"route": "___probe___"}),
        actor=SystemActor(),
    )


async def _rotate(session_factory) -> tuple[CertificateAuthorityRow, CertificateAuthorityRow]:
    async with session_factory() as database_session:
        previous = await active_root(database_session)
        new = await rotate_root(database_session)
        await database_session.commit()
    assert previous is not None
    return previous, new


async def _issuer_of_edge_certificates(writer: EdgeCertificateWriter, directory) -> set[str]:
    """Write the edge's certificates and name the root each one's chain ends in."""
    await writer.write_once()
    return {
        x509.load_pem_x509_certificates((directory / f"{endpoint}.crt").read_bytes())[-1]
        .subject.rfc4514_string()
        for endpoint in EDGE_ENDPOINTS
    }


@pytest.mark.asyncio
async def test_a_rotation_trusts_both_roots_and_signs_nodes_with_the_new_one(session_factory) -> None:
    node = uuid.uuid4()
    await _node_certificate(session_factory, node)
    previous, new = await _rotate(session_factory)
    async with session_factory() as database_session:
        states = {
            row.certificate_authority_id: row.state
            for row in await database_session.scalars(select(CertificateAuthorityRow))
        }
        bundle = [root.certificate_authority_id for root in await trusted_roots(database_session)]
    assert states == {
        previous.certificate_authority_id: "retiring",
        new.certificate_authority_id: "active",
    }
    # The new root first: an inference node renews when the newest root did not sign it.
    assert bundle == [new.certificate_authority_id, previous.certificate_authority_id]
    # A renewal is signed by the new root at once.
    assert await _node_certificate(session_factory, node) == new.certificate_authority_id


@pytest.mark.asyncio
async def test_a_second_rotation_waits_for_the_first(session_factory) -> None:
    await _rotate(session_factory)
    async with session_factory() as database_session:
        with pytest.raises(RootRotationRefusal) as refused:
            await rotate_root(database_session)
    assert "already in progress" in str(refused.value)
    assert "Rotation progress" in str(refused.value)


@pytest.mark.asyncio
async def test_server_certificates_follow_the_new_root_once_every_node_trusts_it(
    session_factory, tmp_path
) -> None:
    """While an inference node holds only a certificate from the previous root, the
    edge's built-in certificates stay on the previous root, so that node can still
    verify them; once it renewed, they are reissued from the new root."""
    first, second = uuid.uuid4(), uuid.uuid4()
    await _node_certificate(session_factory, first)
    await _node_certificate(session_factory, second)
    directory = tmp_path / "edge"
    directory.mkdir()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(["192.0.2.50"]))
    await writer.write_once()
    previous, new = await _rotate(session_factory)

    await _node_certificate(session_factory, first)
    async with session_factory() as database_session:
        assert await inference_nodes_waiting_for_new_root(database_session) == [second]
        assert (await server_issuing_root(database_session)).certificate_authority_id == (
            previous.certificate_authority_id
        )
        # A join command made now pins the root the edge's built-in chain ends in.
        created = await _join_token(database_session)
        assert created.ca_sha256 == previous.sha256_fingerprint
    assert await _issuer_of_edge_certificates(writer, directory) == {
        f"CN={previous.common_name}"
    }

    await _node_certificate(session_factory, second)
    async with session_factory() as database_session:
        assert await inference_nodes_waiting_for_new_root(database_session) == []
        assert (await server_issuing_root(database_session)).certificate_authority_id == (
            new.certificate_authority_id
        )
        created = await _join_token(database_session)
        assert created.ca_sha256 == new.sha256_fingerprint
    assert await _issuer_of_edge_certificates(writer, directory) == {f"CN={new.common_name}"}


@pytest.mark.asyncio
async def test_a_removed_node_does_not_hold_the_rotation(session_factory) -> None:
    removed = uuid.uuid4()
    await _node_certificate(session_factory, removed)
    _previous, new = await _rotate(session_factory)
    async with session_factory() as database_session:
        await revoke_inference_node_certificates(database_session, removed)
        await database_session.commit()
        assert await inference_nodes_waiting_for_new_root(database_session) == []
        assert (await server_issuing_root(database_session)).certificate_authority_id == (
            new.certificate_authority_id
        )


@pytest.mark.asyncio
async def test_the_previous_root_retires_once_nothing_it_issued_is_needed(
    session_factory, tmp_path
) -> None:
    node = uuid.uuid4()
    await _node_certificate(session_factory, node)
    directory = tmp_path / "edge"
    directory.mkdir()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(["192.0.2.51"]))
    await writer.write_once()
    previous, new = await _rotate(session_factory)
    async with session_factory() as database_session:
        assert not await retire_root_when_superseded(database_session)
        needed = await certificates_still_needing_retiring_root(database_session)
    assert {item.certificate_kind for item in needed} == {"server", "inference-node"}

    await _node_certificate(session_factory, node)
    async with session_factory() as database_session:
        # The node renewed; the edge's certificates still come from the old root.
        assert not await retire_root_when_superseded(database_session)
    await writer.write_once()
    async with session_factory() as database_session:
        assert await retire_root_when_superseded(database_session)
        await database_session.commit()
        bundle = [root.certificate_authority_id for root in await trusted_roots(database_session)]
        retired = await database_session.get(CertificateAuthorityRow, previous.certificate_authority_id)
    assert bundle == [new.certificate_authority_id]
    assert retired is not None and retired.state == "retired" and retired.retired_at is not None


@pytest.mark.asyncio
async def test_nothing_retires_without_a_rotation(session_factory) -> None:
    async with session_factory() as database_session:
        assert not await retire_root_when_superseded(database_session)
        assert await certificates_still_needing_retiring_root(database_session) == []
        assert await inference_nodes_waiting_for_new_root(
            database_session, datetime.now(UTC) + timedelta(days=1)
        ) == []
