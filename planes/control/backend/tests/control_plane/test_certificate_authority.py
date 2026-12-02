"""The control plane's certificate authority: one root, issued leaves that verify, keys
that never leave encrypted storage, and revocation.

docs/architecture/certificate-management.md.
"""

import asyncio
import uuid

import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
from sqlalchemy import select

from control_plane.certificate_authority import (
    CertificateAuthorityError,
    CertificateSigningRequestError,
    active_root,
    current_server_certificate,
    ensure_root,
    inference_node_certificate_is_valid,
    inference_node_id_of_certificate,
    issue_inference_node_certificate,
    issue_server_certificate,
    needs_renewal,
    revoke_inference_node_certificates,
)
from control_plane.config import settings
from control_plane.models import (
    CertificateAuthorityRow,
    InferenceNodeRow,
    IssuedCertificateRow,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


@pytest.fixture
def encryption_secret(tmp_path, monkeypatch):
    path = tmp_path / "config-encryption-key"
    path.write_text("___probe___-config-encryption-secret")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(path))
    return path


def signing_request(key=None) -> tuple[str, ec.EllipticCurvePrivateKey]:
    key = key or ec.generate_private_key(ec.SECP256R1())
    request = (
        x509.CertificateSigningRequestBuilder()
        .subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "___probe___")]))
        .sign(key, hashes.SHA256())
    )
    return request.public_bytes(serialization.Encoding.PEM).decode("ascii"), key


async def add_node(session_factory, inference_node_id: uuid.UUID) -> None:
    from datetime import UTC, datetime

    async with session_factory() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                hostname="___probe___-node",
                latest_boot_id="boot",
                lifecycle_manager_version="3.1.0",
                execution_class="container",
                container_runtime="docker",
                container_runtime_version="27",
                administrative_state="active",
                administrative_state_changed_at=datetime.now(UTC),
                first_seen_at=datetime.now(UTC),
            )
        )
        await database_session.commit()


@pytest.mark.asyncio
async def test_the_first_start_generates_one_root_and_later_starts_reuse_it(
    tmp_path, encryption_secret
) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    first = await ensure_root(session_factory)
    second = await ensure_root(session_factory)
    assert first.certificate_authority_id == second.certificate_authority_id
    root = x509.load_pem_x509_certificate(first.certificate_pem.encode())
    constraints = root.extensions.get_extension_for_class(x509.BasicConstraints).value
    assert constraints.ca and constraints.path_length == 0
    assert isinstance(root.public_key(), ec.EllipticCurvePublicKey)
    assert root.fingerprint(hashes.SHA256()).hex() == first.sha256_fingerprint
    async with session_factory() as database_session:
        rows = list(await database_session.scalars(select(CertificateAuthorityRow)))
    assert len(rows) == 1
    # The key is stored encrypted: no PEM private key text in the row.
    assert "PRIVATE KEY" not in rows[0].encrypted_private_key


@pytest.mark.asyncio
async def test_two_instances_starting_at_once_end_with_one_root(tmp_path, encryption_secret) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    roots = await asyncio.gather(*(ensure_root(session_factory) for _ in range(4)))
    assert len({root.certificate_authority_id for root in roots}) == 1
    async with session_factory() as database_session:
        active = list(
            await database_session.scalars(
                select(CertificateAuthorityRow).where(CertificateAuthorityRow.state == "active")
            )
        )
    assert len(active) == 1


@pytest.mark.asyncio
async def test_an_inference_node_certificate_names_its_node_and_verifies(
    tmp_path, encryption_secret
) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    root_view = await ensure_root(session_factory)
    inference_node_id = uuid.uuid4()
    await add_node(session_factory, inference_node_id)
    request_pem, node_key = signing_request()
    async with session_factory() as database_session:
        issued = await issue_inference_node_certificate(
            database_session, inference_node_id, request_pem, 30
        )
        await database_session.commit()
    certificate = x509.load_pem_x509_certificate(issued.certificate_pem.encode())
    root = x509.load_pem_x509_certificate(root_view.certificate_pem.encode())
    certificate.verify_directly_issued_by(root)
    assert certificate.public_key().public_numbers() == node_key.public_key().public_numbers()
    usage = certificate.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value
    assert ExtendedKeyUsageOID.CLIENT_AUTH in usage
    der = certificate.public_bytes(serialization.Encoding.DER)
    assert inference_node_id_of_certificate(der) == inference_node_id
    # The node's key never reached the control plane, so none is stored.
    assert issued.private_key_pem is None
    lifetime = certificate.not_valid_after_utc - certificate.not_valid_before_utc
    assert lifetime.days == 30


@pytest.mark.asyncio
async def test_a_signing_request_that_is_not_p256_is_refused_with_the_reason(
    tmp_path, encryption_secret
) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(session_factory)
    rsa_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    request_pem = (
        x509.CertificateSigningRequestBuilder()
        .subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "x")]))
        .sign(rsa_key, hashes.SHA256())
        .public_bytes(serialization.Encoding.PEM)
        .decode()
    )
    async with session_factory() as database_session:
        with pytest.raises(CertificateSigningRequestError, match="ECDSA P-256"):
            await issue_inference_node_certificate(database_session, uuid.uuid4(), request_pem, 30)
        with pytest.raises(CertificateSigningRequestError, match="not a PEM CSR"):
            await issue_inference_node_certificate(database_session, uuid.uuid4(), "garbage", 30)


@pytest.mark.asyncio
async def test_a_server_certificate_carries_its_names_and_its_key_back_out(
    tmp_path, encryption_secret
) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(session_factory)
    async with session_factory() as database_session:
        await issue_server_certificate(
            database_session, "edge-control-plane", ["cp.example.com", "192.168.0.240"]
        )
        await database_session.commit()
    async with session_factory() as database_session:
        current = await current_server_certificate(database_session, "edge-control-plane")
        row = await database_session.scalar(select(IssuedCertificateRow))
    assert current is not None
    certificate_pem, key_pem = current
    certificate = x509.load_pem_x509_certificate(certificate_pem.encode())
    names = certificate.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
    assert "cp.example.com" in names.get_values_for_type(x509.DNSName)
    assert [str(ip) for ip in names.get_values_for_type(x509.IPAddress)] == ["192.168.0.240"]
    key = serialization.load_pem_private_key(key_pem.encode(), password=None)
    assert key.public_key().public_numbers() == certificate.public_key().public_numbers()
    assert row is not None and "PRIVATE KEY" not in (row.encrypted_private_key or "")


@pytest.mark.asyncio
async def test_a_key_under_another_encryption_secret_is_a_defect_with_the_reason(
    tmp_path, encryption_secret, monkeypatch
) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(session_factory)
    other = tmp_path / "other-secret"
    other.write_text("___probe___-another-secret")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(other))
    request_pem, _key = signing_request()
    async with session_factory() as database_session:
        with pytest.raises(CertificateAuthorityError, match="cannot be decrypted"):
            await issue_inference_node_certificate(database_session, uuid.uuid4(), request_pem, 30)


@pytest.mark.asyncio
async def test_revocation_makes_a_presented_certificate_invalid(tmp_path, encryption_secret) -> None:
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(session_factory)
    inference_node_id = uuid.uuid4()
    await add_node(session_factory, inference_node_id)
    request_pem, _key = signing_request()
    async with session_factory() as database_session:
        await issue_inference_node_certificate(database_session, inference_node_id, request_pem, 30)
        await database_session.commit()
    async with session_factory() as database_session:
        row = await database_session.scalar(select(IssuedCertificateRow))
        assert row is not None
        fingerprint = row.sha256_fingerprint
        assert await inference_node_certificate_is_valid(
            database_session, inference_node_id, fingerprint
        )
        assert await revoke_inference_node_certificates(database_session, inference_node_id) == 1
        await database_session.commit()
    async with session_factory() as database_session:
        assert not await inference_node_certificate_is_valid(
            database_session, inference_node_id, fingerprint
        )
        # Another node's id with this fingerprint is never valid either.
        assert not await inference_node_certificate_is_valid(
            database_session, uuid.uuid4(), fingerprint
        )
        assert await active_root(database_session) is not None


def test_renewal_starts_at_two_thirds_of_the_lifetime() -> None:
    from datetime import UTC, datetime, timedelta

    start = datetime(2026, 10, 1, tzinfo=UTC)
    end = start + timedelta(days=30)
    assert not needs_renewal(start, end, start + timedelta(days=19))
    assert needs_renewal(start, end, start + timedelta(days=20))


@pytest.mark.asyncio
async def test_a_leaf_asserts_only_what_tls_1_3_needs_and_names_its_key(
    tmp_path, encryption_secret
) -> None:
    """Digital signature only (no key agreement), a subject key identifier, and no
    URI on a server certificate: a client checks the address it dialled."""
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    await ensure_root(session_factory)
    async with session_factory() as database_session:
        issued = await issue_server_certificate(database_session, "edge-control-plane", ["localhost"])
        await database_session.commit()
    certificate = x509.load_pem_x509_certificate(issued.certificate_pem.encode())
    usage = certificate.extensions.get_extension_for_class(x509.KeyUsage).value
    assert usage.digital_signature and not usage.key_agreement
    identifier = certificate.extensions.get_extension_for_class(x509.SubjectKeyIdentifier).value
    assert identifier == x509.SubjectKeyIdentifier.from_public_key(certificate.public_key())
    names = certificate.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
    assert names.get_values_for_type(x509.UniformResourceIdentifier) == []


@pytest.mark.asyncio
async def test_a_leaf_never_outlives_its_root(tmp_path, encryption_secret, monkeypatch) -> None:
    from datetime import timedelta

    from control_plane import certificate_authority

    monkeypatch.setattr(certificate_authority, "ROOT_CERTIFICATE_LIFETIME", timedelta(days=10))
    _engine, session_factory = await create_sqlite_sessions(tmp_path / "db.sqlite")
    root_view = await ensure_root(session_factory)
    async with session_factory() as database_session:
        issued = await issue_server_certificate(database_session, "edge-control-plane", ["localhost"])
        await database_session.commit()
    certificate = x509.load_pem_x509_certificate(issued.certificate_pem.encode())
    assert certificate.not_valid_after_utc == root_view.not_valid_after.replace(microsecond=0)
