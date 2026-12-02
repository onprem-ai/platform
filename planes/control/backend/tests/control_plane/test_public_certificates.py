"""Uploaded and provisioned certificates: validation names the fix for every refusal,
the source of a surface is the one unrevoked operator's certificate, and the edge
certificate writer serves it and imports the installer's files.

control_plane/public_certificates.py, control_plane/edge_certificate_writer.py;
docs/architecture/certificate-management.md, "Uploaded and
provisioned certificates".
"""

import os
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from cryptography import x509
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from sqlalchemy import select

from control_plane.certificate_authority import ensure_root
from control_plane.config import settings
from control_plane.edge_certificate_writer import (
    EdgeCertificateWriter,
    check_provisioned,
    import_provisioned_certificate,
)
from control_plane.models import ControlPlaneNodeRow, ControlPlaneSettingsRow, IssuedCertificateRow
from control_plane.public_certificates import (
    EDGE_CONTROL_PLANE_ENDPOINT,
    EDGE_INFERENCE_API_ENDPOINT,
    PublicCertificateRefusal,
    RequiredName,
    certificate_source,
    name_is_covered,
    public_certificate_material,
    read_provisioned_files,
    required_names,
    store_public_certificate,
    take_public_certificate_out_of_service,
    validate_public_certificate,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority, key_pem
from tests.control_plane.machine_address_support import fixed_machine_addresses, this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADDRESS = "192.0.2.40"
MACHINE_ADDRESSES = [ADDRESS, "172.17.0.1", "___probe___-machine.example.invalid"]
NOW = datetime.now(UTC)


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
    async with sessions() as database_session:
        database_session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="UTC",
                api_gateway_lan_base_url_mode="automatic",
            )
        )
        database_session.add(this_machine_row(mode="manual", address=ADDRESS))
        await database_session.commit()
    yield sessions
    await engine.dispose()


@pytest.fixture
def authority() -> OperatorCertificateAuthority:
    return OperatorCertificateAuthority()


def _required(name: str = ADDRESS) -> list[RequiredName]:
    return [RequiredName(name=name, set_where="___probe___ the address set for this control plane")]


def _validate(chain: str, key: str, names=None, now=NOW):
    return validate_public_certificate(
        chain,
        key,
        names=_required() if names is None else names,
        machine_addresses=MACHINE_ADDRESSES,
        now=now,
    )


# -- validation -----------------------------------------------------------------------


def test_a_complete_chain_naming_the_address_is_accepted(authority) -> None:
    _leaf, chain, key = authority.server_certificate([ADDRESS, "cp.example.test"])
    validated = _validate(chain, key)
    assert ADDRESS in validated.subject_alternative_names
    assert validated.not_valid_after > NOW + timedelta(days=100)
    # The bridge address no certificate authority would sign is a warning, not a
    # refusal; the address the certificate names is not in it, and a reserved .invalid
    # name never resolves for a client, so it is not either.
    assert validated.uncovered_machine_addresses == ["172.17.0.1"]


def test_an_rsa_key_of_2048_bits_is_accepted(authority) -> None:
    _leaf, chain, key = authority.server_certificate(
        [ADDRESS], key=rsa.generate_private_key(public_exponent=65537, key_size=2048)
    )
    assert _validate(chain, key).sha256_fingerprint


def test_a_key_of_another_certificate_is_refused_with_the_fix(authority) -> None:
    _leaf, chain, _key = authority.server_certificate([ADDRESS])
    other = key_pem(ec.generate_private_key(ec.SECP256R1()))
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, other)
    assert "does not match" in str(refused.value)
    assert "Give the key that belongs to this certificate" in str(refused.value)


def test_a_chain_missing_its_intermediate_is_refused_naming_the_missing_issuer(authority) -> None:
    leaf, _chain, key = authority.server_certificate([ADDRESS])
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(leaf, key)
    assert "is incomplete" in str(refused.value)
    assert "___probe___ operator intermediate" in str(refused.value)
    assert "Add the intermediate certificates" in str(refused.value)


def test_a_chain_out_of_order_is_refused(authority) -> None:
    leaf, _chain, key = authority.server_certificate([ADDRESS])
    out_of_order = leaf + authority.root_pem + authority.intermediate_pem()
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(out_of_order, key)
    assert "is not in order" in str(refused.value)


def test_a_certificate_expiring_within_7_days_is_refused(authority) -> None:
    _leaf, chain, key = authority.server_certificate([ADDRESS], valid_for=timedelta(days=6))
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, key)
    assert "less than 7 days" in str(refused.value)
    assert "Renew it with your certificate authority" in str(refused.value)


def test_an_expired_certificate_is_refused(authority) -> None:
    _leaf, chain, key = authority.server_certificate([ADDRESS], valid_for=timedelta(days=30))
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, key, now=NOW + timedelta(days=31))
    assert "expired on" in str(refused.value)


def test_a_certificate_not_naming_the_configured_address_says_which_and_where(authority) -> None:
    _leaf, chain, key = authority.server_certificate(["cp.example.test"])
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, key)
    message = str(refused.value)
    assert f"does not cover {ADDRESS}" in message
    assert "the address set for this control plane" in message
    assert "It names cp.example.test" in message


def test_an_ip_address_is_matched_only_by_an_ip_san(authority) -> None:
    """R1: a client dialling an IP checks an IP SAN; a DNS SAN spelling the same digits
    does not count."""
    assert name_is_covered("192.0.2.40", ["192.0.2.40"])
    assert not name_is_covered("192.0.2.40", ["192.0.2.41"])
    assert name_is_covered("2001:db8::1", ["2001:0db8::0001"])
    assert name_is_covered("cp.example.test", ["*.example.test"])
    assert not name_is_covered("a.cp.example.test", ["*.example.test"])


def test_a_client_certificate_is_refused_for_a_server(authority) -> None:
    _leaf, chain, key = authority.server_certificate([ADDRESS], server_auth=False)
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, key)
    assert "not for a web server" in str(refused.value)


def test_garbage_is_refused_without_echoing_the_key() -> None:
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate("not a certificate", "-----BEGIN PRIVATE KEY-----\nsecret\n-----END PRIVATE KEY-----\n")
    assert "not a PEM certificate chain" in str(refused.value)
    assert "secret" not in str(refused.value)


def test_a_weak_key_is_refused(authority) -> None:
    weak = rsa.generate_private_key(public_exponent=65537, key_size=1024)
    _leaf, chain, key = authority.server_certificate([ADDRESS], key=weak)
    with pytest.raises(PublicCertificateRefusal) as refused:
        _validate(chain, key)
    assert "1024 bits" in str(refused.value)


@pytest.mark.asyncio
async def test_the_required_names_are_the_configured_addresses_and_never_loopback(
    session_factory,
) -> None:
    async with session_factory() as database_session:
        settings_row = await database_session.get(ControlPlaneSettingsRow, 1)
        settings_row.api_gateway_public_base_url = "https://api.example.test"
        await database_session.commit()
        control_plane = await required_names(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, browser_address="127.0.0.1"
        )
        inference_api = await required_names(
            database_session, EDGE_INFERENCE_API_ENDPOINT, browser_address="cp.example.test"
        )
    assert [name.name for name in control_plane] == [ADDRESS]
    assert [name.name for name in inference_api] == ["cp.example.test", ADDRESS, "api.example.test"]


# -- the source -------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_the_source_is_the_one_unrevoked_operator_certificate(session_factory, authority) -> None:
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    validated = _validate(chain, key)
    async with session_factory() as database_session:
        assert await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT) == "issued"
        await store_public_certificate(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, validated, "uploaded", in_use=True, now=NOW
        )
        await database_session.commit()
        assert await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT) == "uploaded"
        assert await certificate_source(database_session, EDGE_INFERENCE_API_ENDPOINT) == "issued"
        material = await public_certificate_material(database_session, EDGE_CONTROL_PLANE_ENDPOINT)
        assert material is not None and material.private_key_pem.strip() == key.strip()
        # The key is stored encrypted, never as PEM.
        row = await database_session.scalar(
            select(IssuedCertificateRow).where(IssuedCertificateRow.source == "uploaded")
        )
        assert row.encrypted_private_key is not None
        assert "PRIVATE KEY" not in row.encrypted_private_key
        assert row.certificate_authority_id is None
        # A second upload replaces the first; one in use at a time.
        await store_public_certificate(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, validated, "uploaded", in_use=True, now=NOW
        )
        await database_session.commit()
        in_use = list(
            await database_session.scalars(
                select(IssuedCertificateRow).where(
                    IssuedCertificateRow.source == "uploaded",
                    IssuedCertificateRow.revoked_at.is_(None),
                )
            )
        )
        assert len(in_use) == 1
        assert await take_public_certificate_out_of_service(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, NOW
        )
        await database_session.commit()
        assert await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT) == "issued"


# -- the edge certificate writer ------------------------------------------------------


def _write_provisioned(directory, chain: str, key: str) -> None:
    directory.mkdir(exist_ok=True)
    (directory / "certificate.pem").write_text(chain)
    (directory / "private-key.pem").write_text(key)


@pytest.mark.asyncio
async def test_the_writer_serves_an_uploaded_certificate_on_its_surface_only(
    session_factory, authority, tmp_path
) -> None:
    directory = tmp_path / "edge"
    directory.mkdir()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    await writer.write_once()
    built_in = (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_text()
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    async with session_factory() as database_session:
        await store_public_certificate(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, _validate(chain, key), "uploaded",
            in_use=True, now=NOW,
        )
        await database_session.commit()
    assert await writer.write_once() is True
    assert (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_text() == chain
    assert (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.key").read_text().strip() == key.strip()
    # The other surface stays on our root.
    inference_api_chain = x509.load_pem_x509_certificates(
        (directory / f"{EDGE_INFERENCE_API_ENDPOINT}.crt").read_bytes()
    )
    assert "onprem.ai control plane root" in inference_api_chain[-1].subject.rfc4514_string()
    assert "___probe___ operator" not in (directory / f"{EDGE_INFERENCE_API_ENDPOINT}.crt").read_text()
    # Built-in again: the writer's own certificate is back at once.
    async with session_factory() as database_session:
        await take_public_certificate_out_of_service(database_session, EDGE_CONTROL_PLANE_ENDPOINT, NOW)
        await database_session.commit()
    assert await writer.write_once() is True
    assert (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_text() == built_in


@pytest.mark.asyncio
async def test_the_installer_files_are_used_at_first_and_followed_on_renewal(
    session_factory, authority, tmp_path
) -> None:
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, chain, key)
    directory = tmp_path / "edge"
    directory.mkdir()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES), provisioned)
    await writer.write_once()
    for endpoint in (EDGE_CONTROL_PLANE_ENDPOINT, EDGE_INFERENCE_API_ENDPOINT):
        assert (directory / f"{endpoint}.crt").read_text() == chain
    async with session_factory() as database_session:
        assert await certificate_source(database_session, EDGE_INFERENCE_API_ENDPOINT) == "provisioned"
    # An unchanged directory stores nothing new.
    assert await writer.write_once() is False
    # A renewal tool writes a new certificate: it is followed.
    _leaf, renewed_chain, renewed_key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, renewed_chain, renewed_key)
    assert await writer.write_once() is True
    assert (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_text() == renewed_chain


@pytest.mark.asyncio
async def test_a_bad_renewal_keeps_the_last_valid_certificate_in_service(
    session_factory, authority, tmp_path, caplog
) -> None:
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, chain, key)
    directory = tmp_path / "edge"
    directory.mkdir()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES), provisioned)
    await writer.write_once()
    _leaf, other_chain, _other_key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, other_chain, key)
    with caplog.at_level("ERROR"):
        await writer.write_once()
    assert (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_text() == chain
    assert "does not match" in caplog.text
    assert "The last valid certificate stays in service" in caplog.text


@pytest.mark.asyncio
async def test_after_a_takeover_new_files_are_stored_but_not_used_until_handed_back(
    session_factory, authority, tmp_path
) -> None:
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, chain, key)
    async with session_factory() as database_session:
        result = await import_provisioned_certificate(database_session, provisioned, [], NOW)
        await database_session.commit()
        assert result.outcome == "in-use"
        # The operator takes over: Built-in.
        await take_public_certificate_out_of_service(database_session, EDGE_CONTROL_PLANE_ENDPOINT, NOW)
        await take_public_certificate_out_of_service(database_session, EDGE_INFERENCE_API_ENDPOINT, NOW)
        await database_session.commit()
    _leaf, renewed_chain, renewed_key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, renewed_chain, renewed_key)
    later = NOW + timedelta(minutes=5)
    async with session_factory() as database_session:
        result = await import_provisioned_certificate(database_session, provisioned, [], later)
        await database_session.commit()
        assert result.outcome == "not-in-use"
        assert "Choose Installer files" in result.message
        assert await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT) == "issued"
        # Handing back uses the current files at once.
        result = await import_provisioned_certificate(
            database_session, provisioned, [], later + timedelta(minutes=1), use_now=True
        )
        await database_session.commit()
        assert result.outcome == "in-use"
        assert await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT) == "provisioned"
        material = await public_certificate_material(database_session, EDGE_INFERENCE_API_ENDPOINT)
        assert material is not None and material.certificate_chain_pem == renewed_chain


@pytest.mark.asyncio
async def test_the_installer_check_refuses_with_the_reason_and_accepts_good_files(
    session_factory, authority, tmp_path
) -> None:
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate(["cp.example.test"])
    _write_provisioned(provisioned, chain, key)
    status, message = await check_provisioned(session_factory, provisioned, MACHINE_ADDRESSES)
    assert status == 1
    assert f"does not cover {ADDRESS}" in message
    assert "<install directory>/tls/certificate.pem" in message
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, chain, key)
    status, message = await check_provisioned(session_factory, provisioned, MACHINE_ADDRESSES)
    assert status == 0
    assert "in use" in message
    assert "172.17.0.1" in message


def test_an_unreadable_key_file_names_the_owner_and_mode(authority, tmp_path) -> None:
    if os.geteuid() == 0:
        pytest.skip("root reads every file, so a mode cannot refuse it")
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    _write_provisioned(provisioned, chain, key)
    (provisioned / "private-key.pem").chmod(0)
    with pytest.raises(PublicCertificateRefusal) as refused:
        read_provisioned_files(provisioned)
    assert "cannot read <install directory>/tls/private-key.pem" in str(refused.value)
    assert "mode 0400" in str(refused.value)


def test_a_directory_without_files_is_no_certificate(tmp_path) -> None:
    assert read_provisioned_files(tmp_path) is None


def test_a_chain_ending_at_an_intermediate_completes_with_a_public_root_this_machine_trusts(
    authority, monkeypatch
) -> None:
    """A public certificate authority's chain is often handed over without its root,
    which every browser already has: the machine's trust store completes it."""
    import control_plane.public_certificates as public_certificates

    leaf, _chain, key = authority.server_certificate([ADDRESS])
    without_root = leaf + authority.intermediate_pem()
    with pytest.raises(PublicCertificateRefusal):
        monkeypatch.setattr(public_certificates, "_system_trust_roots", lambda: [])
        _validate(without_root, key)
    monkeypatch.setattr(public_certificates, "_system_trust_roots", lambda: [authority.root])
    assert _validate(without_root, key).certificate_chain_pem == without_root


# -- the control-plane address for inference nodes, at install --------------------------

_WILDCARD = "*.___probe___-managed.example.test"
_ROUTER_NAME = "platform-7066.___probe___-managed.example.test"
_PRIVATE_LAN_ADDRESS = "10.0.0.234"


async def _automatic_with_detected_lan_address(session_factory, machine_addresses_file) -> None:
    machine_addresses_file.write(_PRIVATE_LAN_ADDRESS, [_PRIVATE_LAN_ADDRESS])
    async with session_factory() as database_session:
        row = await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        row.control_plane_address_mode = "automatic"
        row.control_plane_address = None
        row.lan_address_detected = _PRIVATE_LAN_ADDRESS
        await database_session.commit()


@pytest.mark.asyncio
async def test_a_wildcard_certificate_installs_beside_a_private_address_detected_automatically(
    session_factory, authority, tmp_path, machine_addresses_file
) -> None:
    """A managed machine behind a router: its certificate is a public wildcard, its own
    address a private one the control plane detected and nobody chose. No certificate
    authority signs a private address, so the install is not stopped for it; it says
    that inference nodes cannot connect through that address and how to name another."""
    await _automatic_with_detected_lan_address(session_factory, machine_addresses_file)
    provisioned = tmp_path / "tls"
    _leaf, chain, key = authority.server_certificate([_WILDCARD])
    _write_provisioned(provisioned, chain, key)

    status, message = await check_provisioned(
        session_factory, provisioned, [_PRIVATE_LAN_ADDRESS]
    )

    assert status == 0, message
    assert "in use" in message
    assert f"Inference nodes connect to {_PRIVATE_LAN_ADDRESS}" in message
    assert "--control-plane-gateway-address" not in message
    assert "Configuration → Network → Inference node endpoints" in message


@pytest.mark.asyncio
async def test_an_address_named_at_install_is_one_the_certificate_must_name(
    session_factory, authority, tmp_path, machine_addresses_file
) -> None:
    """An address set by hand (under Configuration, or by a deployment's
    CONTROL_PLANE_ADDRESS seed) is chosen, not guessed: a certificate that names it is accepted with no
    warning about it, and one that does not is refused with the reason."""
    machine_addresses_file.write(_PRIVATE_LAN_ADDRESS, [_PRIVATE_LAN_ADDRESS])
    async with session_factory() as database_session:
        row = await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id)
        row.control_plane_address_mode = "manual"
        row.control_plane_address = _ROUTER_NAME
        await database_session.commit()
    provisioned = tmp_path / "tls"

    _leaf, chain, key = authority.server_certificate([_WILDCARD])
    _write_provisioned(provisioned, chain, key)
    status, message = await check_provisioned(
        session_factory, provisioned, [_PRIVATE_LAN_ADDRESS]
    )
    assert status == 0, message
    assert "Inference nodes connect to" not in message

    _leaf, chain, key = authority.server_certificate(["other.example.test"])
    _write_provisioned(provisioned, chain, key)
    status, message = await check_provisioned(
        session_factory, provisioned, [_PRIVATE_LAN_ADDRESS]
    )
    assert status == 1
    assert f"does not cover {_ROUTER_NAME}" in message


@pytest.mark.asyncio
async def test_the_detected_address_is_not_a_required_name(
    session_factory, machine_addresses_file
) -> None:
    await _automatic_with_detected_lan_address(session_factory, machine_addresses_file)
    async with session_factory() as database_session:
        names = await required_names(database_session, EDGE_INFERENCE_API_ENDPOINT)
    assert [name.name for name in names] == []


@pytest.mark.asyncio
async def test_before_the_first_start_the_installer_address_is_the_one_required(
    tmp_path, encryption_secret, authority, monkeypatch, machine_addresses_file
) -> None:
    """The installer's certificate check runs before the control plane's first start,
    when no settings row exists yet: the address the installer named
    (CONTROL_PLANE_ADDRESS) is then the address in effect, and the certificate must
    name it."""
    machine_addresses_file.write(_PRIVATE_LAN_ADDRESS, [_PRIVATE_LAN_ADDRESS])
    monkeypatch.setattr(settings, "control_plane_address", _ROUTER_NAME)
    engine, sessions = await create_sqlite_sessions(tmp_path / "first-start.sqlite")
    try:
        await ensure_root(sessions)
        provisioned = tmp_path / "tls"
        _leaf, chain, key = authority.server_certificate([_WILDCARD])
        _write_provisioned(provisioned, chain, key)
        status, message = await check_provisioned(sessions, provisioned, [_PRIVATE_LAN_ADDRESS])
        assert status == 0, message
        assert "Inference nodes connect to" not in message

        _leaf, chain, key = authority.server_certificate(["other.example.test"])
        _write_provisioned(provisioned, chain, key)
        status, message = await check_provisioned(sessions, provisioned, [_PRIVATE_LAN_ADDRESS])
        assert status == 1
        assert f"does not cover {_ROUTER_NAME}" in message
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_before_the_first_start_the_public_base_url_alone_requires_its_host_on_the_inference_port(
    tmp_path, encryption_secret, authority, monkeypatch, machine_addresses_file
) -> None:
    """The API gateway public base URL is for API clients: before the first start its
    host is a name the certificate on the inference port must cover, and not a
    control-plane address for inference nodes (each machine has its own)."""
    machine_addresses_file.write(_PRIVATE_LAN_ADDRESS, [_PRIVATE_LAN_ADDRESS])
    monkeypatch.setattr(settings, "control_plane_address", None)
    monkeypatch.setattr(settings, "api_gateway_public_base_url", f"https://{_ROUTER_NAME}")
    engine, sessions = await create_sqlite_sessions(tmp_path / "first-start.sqlite")
    try:
        await ensure_root(sessions)
        async with sessions() as database_session:
            inference_api = await required_names(database_session, EDGE_INFERENCE_API_ENDPOINT)
            control_plane = await required_names(database_session, EDGE_CONTROL_PLANE_ENDPOINT)
        assert [name.name for name in inference_api] == [_ROUTER_NAME]
        assert [name.name for name in control_plane] == []

        provisioned = tmp_path / "tls"
        _leaf, chain, key = authority.server_certificate(["other.example.test"])
        _write_provisioned(provisioned, chain, key)
        status, message = await check_provisioned(sessions, provisioned, [_PRIVATE_LAN_ADDRESS])
        assert status == 1
        assert f"does not cover {_ROUTER_NAME}" in message
    finally:
        await engine.dispose()


@pytest.mark.asyncio
async def test_an_operator_certificate_must_name_every_machines_chosen_address(
    session_factory, monkeypatch
) -> None:
    """One operator certificate serves every control-plane machine, so it must name
    each machine's address someone chose; another machine's detected address is not
    required."""
    async with session_factory() as database_session:
        for hostname, mode, address, detected in (
            ("cp-2", "manual", "198.51.100.22", None),
            ("cp-3", "automatic", None, "198.51.100.23"),
        ):
            database_session.add(
                ControlPlaneNodeRow(
                    control_plane_node_id=uuid.uuid4(),
                    hostname=hostname,
                    first_registered_at=datetime.now(UTC),
                    last_registered_at=datetime.now(UTC),
                    control_plane_address_mode=mode,
                    control_plane_address=address,
                    lan_address_detected=detected,
                    lan_address_reported_at=datetime.now(UTC),
                )
            )
        await database_session.commit()
        names = await required_names(database_session, EDGE_CONTROL_PLANE_ENDPOINT)
    assert sorted(name.name for name in names) == [ADDRESS, "198.51.100.22"]
    assert any("cp-2" in name.set_where for name in names)
