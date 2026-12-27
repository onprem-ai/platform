"""The edge proxy's certificate writer: two server certificates from the root naming
the machine's IP addresses (R1), keys written 0600, the revoked inference node serials
derived from ``issued_certificates.revoked_at``, renewal, address changes, and one
reload signal per change.

control_plane/edge_certificate_writer.py; docs/architecture/certificate-management.md.
"""

import ipaddress
import stat
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from cryptography import x509
from cryptography.hazmat.primitives import serialization
from cryptography.x509.oid import ExtendedKeyUsageOID
from sqlalchemy import select

from control_plane.certificate_authority import (
    ensure_root,
    issue_inference_node_certificate,
    revoke_inference_node_certificates,
)
from control_plane.config import settings
from control_plane.edge_certificate_writer import (
    EDGE_CONTROL_PLANE_ENDPOINT,
    EDGE_ENDPOINTS,
    EDGE_INFERENCE_API_ENDPOINT,
    READY_FILE,
    REVOKED_INFERENCE_NODE_SERIALS_FILE,
    TRANSPORT_ENDPOINT,
    TRANSPORT_ENDPOINT_URI,
    TRUST_BUNDLE_FILE,
    WRITTEN_ENDPOINTS,
    EdgeCertificateWriter,
    EdgeCertificateWriterError,
    certificate_serial_in_nginx_spelling,
    revoked_inference_node_serials_map,
)
from control_plane import edge_certificate_writer
from control_plane.edge_node_connections_conf import API_PORT_INFERENCE_NODES_FILE
from control_plane.edge_tls_policy import POLICY_FILE
from control_plane.machine_addresses import MachineAddressesUnavailable
from control_plane.models import ControlPlaneNodeRow, ControlPlaneSettingsRow, IssuedCertificateRow
from tests.control_plane.machine_address_support import fixed_machine_addresses
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_certificate_authority import signing_request

MACHINE_ADDRESSES = ["192.0.2.10", "2001:db8::10", "___probe___-machine.example.invalid"]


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


@pytest.fixture
def directory(tmp_path):
    path = tmp_path / "edge-certificates"
    path.mkdir()
    return path


def certificate_names(chain_pem: bytes) -> tuple[x509.Certificate, list[str]]:
    leaf = x509.load_pem_x509_certificates(chain_pem)[0]
    alternative_names = leaf.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
    names = [str(address) for address in alternative_names.get_values_for_type(x509.IPAddress)]
    names += alternative_names.get_values_for_type(x509.DNSName)
    names += alternative_names.get_values_for_type(x509.UniformResourceIdentifier)
    return leaf, names


@pytest.mark.asyncio
async def test_it_writes_two_certificates_naming_the_machines_ip_addresses(
    session_factory, directory, monkeypatch
) -> None:
    monkeypatch.setattr(settings, "node_connect_address", "198.51.100.7")
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    assert await writer.write_once() is True

    root = x509.load_pem_x509_certificate((directory / TRUST_BUNDLE_FILE).read_bytes())
    for endpoint in EDGE_ENDPOINTS:
        chain = (directory / f"{endpoint}.crt").read_bytes()
        leaf, names = certificate_names(chain)
        # The chain is the leaf followed by its root, and the leaf verifies against it.
        assert x509.load_pem_x509_certificates(chain)[1] == root
        leaf.verify_directly_issued_by(root)
        assert leaf.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value == (
            x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH])
        )
        # R1: every IP address the machine is reached by is an IP SAN, not a DNS name.
        alternative_names = leaf.extensions.get_extension_for_class(
            x509.SubjectAlternativeName
        ).value
        ip_addresses = alternative_names.get_values_for_type(x509.IPAddress)
        assert ipaddress.ip_address("192.0.2.10") in ip_addresses
        assert ipaddress.ip_address("2001:db8::10") in ip_addresses
        assert ipaddress.ip_address("198.51.100.7") in ip_addresses
        assert "___probe___-machine.example.invalid" in names
        # No endpoint identity and no fixed server name: a client checks the address
        # it dialled.
        assert not any(name.startswith("urn:") or name.endswith(".onprem-ai.invalid") for name in names)
        # The key on disk belongs to the certificate, and only its owner reads it.
        key_path = directory / f"{endpoint}.key"
        key = serialization.load_pem_private_key(key_path.read_bytes(), password=None)
        assert key.public_key() == leaf.public_key()
        assert stat.S_IMODE(key_path.stat().st_mode) == 0o600

    _leaf, inference_api_names = certificate_names(
        (directory / f"{EDGE_INFERENCE_API_ENDPOINT}.crt").read_bytes()
    )
    assert "127.0.0.1" in inference_api_names and "localhost" in inference_api_names
    assert (directory / READY_FILE).exists()
    # Nothing the edge no longer reads is written.
    assert sorted(path.name for path in directory.iterdir() if not path.name.startswith(".")) == sorted(
        [
            *(f"{endpoint}.{suffix}" for endpoint in WRITTEN_ENDPOINTS for suffix in ("crt", "key")),
            TRUST_BUNDLE_FILE,
            REVOKED_INFERENCE_NODE_SERIALS_FILE,
            *POLICY_FILE.values(),
            API_PORT_INFERENCE_NODES_FILE,
            READY_FILE,
        ]
    )

    async with session_factory() as database_session:
        endpoints = sorted(
            await database_session.scalars(
                select(IssuedCertificateRow.endpoint).where(
                    IssuedCertificateRow.certificate_kind == "server"
                )
            )
        )
    assert endpoints == sorted(WRITTEN_ENDPOINTS)


@pytest.mark.asyncio
async def test_the_transport_endpoint_certificate_names_only_its_uri(
    session_factory, directory
) -> None:
    """The inference node transport endpoint's certificate names no address: an
    inference node verifies it against the control plane's own root and its URI, so
    it is the same on every machine and survives any address change."""
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    assert await writer.write_once() is True
    root = x509.load_pem_x509_certificate((directory / TRUST_BUNDLE_FILE).read_bytes())
    chain = (directory / f"{TRANSPORT_ENDPOINT}.crt").read_bytes()
    leaf, names = certificate_names(chain)
    leaf.verify_directly_issued_by(root)
    assert names == [TRANSPORT_ENDPOINT_URI]
    assert leaf.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value == (
        x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH])
    )
    key = serialization.load_pem_private_key(
        (directory / f"{TRANSPORT_ENDPOINT}.key").read_bytes(), password=None
    )
    assert key.public_key() == leaf.public_key()

    # A second machine with other addresses presents the same certificate.
    other = directory.parent / "other-machine"
    other.mkdir()
    await EdgeCertificateWriter(session_factory, other, fixed_machine_addresses(["203.0.113.9"])).write_once()
    assert (other / f"{TRANSPORT_ENDPOINT}.crt").read_bytes() == chain


@pytest.mark.asyncio
async def test_an_unchanged_pass_writes_nothing_and_signals_no_reload(
    session_factory, directory
) -> None:
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    assert await writer.write_once() is True
    ready_before = (directory / READY_FILE).stat().st_mtime_ns
    assert await writer.write_once() is False
    assert (directory / READY_FILE).stat().st_mtime_ns == ready_before
    async with session_factory() as database_session:
        issued = list(
            await database_session.scalars(
                select(IssuedCertificateRow).where(IssuedCertificateRow.certificate_kind == "server")
            )
        )
    assert len(issued) == len(WRITTEN_ENDPOINTS)


@pytest.mark.asyncio
async def test_a_changed_address_reissues_the_certificates_naming_it(
    session_factory, directory, monkeypatch
) -> None:
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    await writer.write_once()
    monkeypatch.setattr(settings, "node_connect_address", "203.0.113.44")
    assert await writer.write_once() is True
    for endpoint in EDGE_ENDPOINTS:
        _leaf, names = certificate_names((directory / f"{endpoint}.crt").read_bytes())
        assert "203.0.113.44" in names


@pytest.mark.asyncio
async def test_a_changed_machine_address_file_reissues_the_certificates_naming_the_new_lan_address(
    session_factory, directory, machine_addresses_file
) -> None:
    """The writer reads the machine-address-detector service's file at every pass: a
    machine that moved to another network address gets certificates naming it at the
    next pass, without a restart."""
    machine_addresses_file.write("192.0.2.30", ["192.0.2.30", "172.17.0.1"])
    writer = EdgeCertificateWriter(
        session_factory, directory, edge_certificate_writer._detected_machine_addresses
    )
    assert await writer.write_once() is True
    for endpoint in EDGE_ENDPOINTS:
        _leaf, names = certificate_names((directory / f"{endpoint}.crt").read_bytes())
        assert "192.0.2.30" in names

    machine_addresses_file.write("192.0.2.31", ["192.0.2.31", "172.17.0.1"])
    assert await writer.write_once() is True
    for endpoint in EDGE_ENDPOINTS:
        _leaf, names = certificate_names((directory / f"{endpoint}.crt").read_bytes())
        assert "192.0.2.31" in names
        assert "192.0.2.30" not in names


@pytest.mark.asyncio
async def test_a_pass_without_the_machine_address_file_fails_with_the_reason(
    session_factory, directory
) -> None:
    writer = EdgeCertificateWriter(
        session_factory, directory, edge_certificate_writer._detected_machine_addresses
    )
    with pytest.raises(MachineAddressesUnavailable) as refused:
        await writer.write_once()
    assert "machine-address-detector" in str(refused.value)
    assert not (directory / READY_FILE).exists()


@pytest.mark.asyncio
async def test_two_machines_keep_their_own_certificates(session_factory, tmp_path) -> None:
    first_directory = tmp_path / "first"
    second_directory = tmp_path / "second"
    first_directory.mkdir()
    second_directory.mkdir()
    first = EdgeCertificateWriter(session_factory, first_directory, fixed_machine_addresses(["192.0.2.1"]))
    second = EdgeCertificateWriter(session_factory, second_directory, fixed_machine_addresses(["192.0.2.2"]))
    await first.write_once()
    await second.write_once()
    # Each machine's next pass finds its own certificate and issues nothing.
    assert await first.write_once() is False
    assert await second.write_once() is False
    _leaf, first_names = certificate_names((first_directory / "edge-inference-api.crt").read_bytes())
    _leaf, second_names = certificate_names((second_directory / "edge-inference-api.crt").read_bytes())
    assert "192.0.2.1" in first_names and "192.0.2.2" not in first_names
    assert "192.0.2.2" in second_names and "192.0.2.1" not in second_names


@pytest.mark.asyncio
async def test_a_certificate_past_two_thirds_of_its_life_is_renewed(
    session_factory, directory
) -> None:
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    await writer.write_once()
    before = (directory / "edge-control-plane.crt").read_bytes()
    assert await writer.write_once(now=datetime.now(UTC) + timedelta(days=61)) is True
    assert (directory / "edge-control-plane.crt").read_bytes() != before


@pytest.mark.asyncio
async def test_the_inference_port_certificate_names_every_address_a_client_dials(
    session_factory, directory, monkeypatch
) -> None:
    """The edge terminates every inference node connection on the inference port, so
    its one certificate names the address for inference nodes beside API_ADDRESS."""
    monkeypatch.setattr(settings, "node_connect_address", "cp-nodes.example.test")
    monkeypatch.setattr(settings, "api_address", "api.example.test")
    async with session_factory() as database_session:
        database_session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="UTC",
                api_gateway_lan_base_url_mode="automatic",
                additional_certificate_names=["vip.example.test"],
            )
        )
        await database_session.commit()
    await EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES)).write_once()
    _leaf, names = certificate_names((directory / f"{EDGE_INFERENCE_API_ENDPOINT}.crt").read_bytes())
    for name in (
        "cp-nodes.example.test",
        "192.0.2.10",
        "2001:db8::10",
        "___probe___-machine.example.invalid",
        "api.example.test",
        "vip.example.test",
        "localhost",
        "127.0.0.1",
    ):
        assert name in names, name


@pytest.mark.asyncio
@pytest.mark.parametrize("admin_address", ["admin.example.test", None])
async def test_the_web_uis_certificate_names_the_address_its_links_name(
    session_factory, directory, monkeypatch, admin_address: str | None
) -> None:
    """Links to the web UI name ADMIN_ADDRESS, else API_ADDRESS: a browser that opens one
    must find that name in the certificate."""
    monkeypatch.setattr(settings, "api_address", "api.example.test")
    monkeypatch.setattr(settings, "admin_address", admin_address)
    await EdgeCertificateWriter(
        session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES)
    ).write_once()

    _leaf, web_ui = certificate_names(
        (directory / f"{EDGE_CONTROL_PLANE_ENDPOINT}.crt").read_bytes()
    )
    _leaf, inference_api = certificate_names(
        (directory / f"{EDGE_INFERENCE_API_ENDPOINT}.crt").read_bytes()
    )
    assert (admin_address or "api.example.test") in web_ui
    assert "api.example.test" in inference_api
    assert "admin.example.test" not in inference_api


@pytest.mark.parametrize(
    ("serial_number", "spelled"),
    [(0x1, "01"), (0xABC, "0ABC"), (0x1F2E, "1F2E"), (0xDEADBEEF01, "DEADBEEF01")],
)
def test_a_serial_is_spelled_as_nginx_spells_it(serial_number: int, spelled: str) -> None:
    assert certificate_serial_in_nginx_spelling(serial_number) == spelled


def test_the_serials_map_is_sorted_deduplicated_and_empty_without_revocations() -> None:
    assert revoked_inference_node_serials_map([]) == ""
    assert revoked_inference_node_serials_map([0xABC, 0x1F, 0xABC]) == "0ABC 1;\n1F 1;\n"


@pytest.mark.asyncio
async def test_the_serials_map_names_exactly_the_revoked_inference_node_certificates(
    session_factory, directory
) -> None:
    kept_node = uuid.uuid4()
    removed_node = uuid.uuid4()
    async with session_factory() as database_session:
        kept = await issue_inference_node_certificate(
            database_session, kept_node, signing_request()[0], 30
        )
        removed = await issue_inference_node_certificate(
            database_session, removed_node, signing_request()[0], 30
        )
        await database_session.commit()
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    await writer.write_once()
    serials_path = directory / REVOKED_INFERENCE_NODE_SERIALS_FILE

    # Nothing revoked: the file exists and is empty, so nginx's include never fails.
    assert serials_path.read_text(encoding="ascii") == ""

    async with session_factory() as database_session:
        await revoke_inference_node_certificates(database_session, removed_node)
        await database_session.commit()
    # The revocation reloads the edge.
    assert await writer.write_once() is True
    removed_serial = x509.load_pem_x509_certificate(removed.certificate_pem.encode()).serial_number
    kept_serial = x509.load_pem_x509_certificate(kept.certificate_pem.encode()).serial_number
    content = serials_path.read_text(encoding="ascii")
    assert content == f"{certificate_serial_in_nginx_spelling(removed_serial)} 1;\n"
    assert certificate_serial_in_nginx_spelling(kept_serial) not in content
    # A certificate past its expiry is no longer listed.
    assert await writer.write_once(now=datetime.now(UTC) + timedelta(days=31)) is True
    assert serials_path.read_text(encoding="ascii") == ""


@pytest.mark.asyncio
async def test_without_a_root_it_says_how_to_make_one(tmp_path, encryption_secret) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "db.sqlite")
    directory = tmp_path / "edge"
    directory.mkdir()
    with pytest.raises(EdgeCertificateWriterError) as refused:
        await EdgeCertificateWriter(sessions, directory, fixed_machine_addresses(["192.0.2.1"])).write_once()
    assert "docker compose up -d" in str(refused.value)
    assert not (directory / READY_FILE).exists()
    await engine.dispose()


@pytest.mark.asyncio
async def test_additional_names_reach_both_certificates_and_replace_them(
    session_factory, directory
) -> None:
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    await writer.write_once()
    async with session_factory() as database_session:
        row = await database_session.get(ControlPlaneSettingsRow, 1)
        if row is None:
            row = ControlPlaneSettingsRow(
                singleton_key=1, timezone="UTC", api_gateway_lan_base_url_mode="automatic"
            )
            database_session.add(row)
        row.additional_certificate_names = ["cp.example.test", "198.51.100.77"]
        await database_session.commit()
    assert await writer.write_once() is True
    for endpoint in (EDGE_CONTROL_PLANE_ENDPOINT, EDGE_INFERENCE_API_ENDPOINT):
        _leaf, names = certificate_names((directory / f"{endpoint}.crt").read_bytes())
        assert "cp.example.test" in names and "198.51.100.77" in names
    async with session_factory() as database_session:
        valid = list(
            await database_session.scalars(
                select(IssuedCertificateRow).where(
                    IssuedCertificateRow.certificate_kind == "server",
                    IssuedCertificateRow.revoked_at.is_(None),
                )
            )
        )
    # The two reissued certificates revoked the ones they replaced; the transport
    # endpoint's names no address and was not reissued.
    assert len(valid) == len(WRITTEN_ENDPOINTS)


@pytest.mark.asyncio
async def test_a_port_of_their_own_makes_the_api_port_refuse_inference_nodes(
    session_factory, directory, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The edge proxy hears of it like of a new certificate: a file and a reload. The
    refusal names the port inference nodes connect to."""
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    assert await writer.write_once() is True
    rule = directory / API_PORT_INFERENCE_NODES_FILE
    assert "return" not in rule.read_text(encoding="ascii")

    monkeypatch.setattr(settings, "node_connect_https_port", 8444)
    assert await writer.write_once() is True
    assert "if ($server_port = 443)" in rule.read_text(encoding="ascii")
    assert "Inference nodes connect to port 8444" in rule.read_text(encoding="ascii")
    assert await writer.write_once() is False


@pytest.mark.asyncio
async def test_each_ports_minimum_tls_version_reaches_the_edge_and_a_change_reloads_it(
    session_factory, directory
) -> None:
    writer = EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESSES))
    assert await writer.write_once() is True
    # The default: TLS 1.2 and 1.3 on both ports.
    for port in ("inference_port", "control_plane_port"):
        policy = (directory / POLICY_FILE[port]).read_text(encoding="ascii")
        assert "ssl_protocols TLSv1.2 TLSv1.3;" in policy
        assert stat.S_IMODE((directory / POLICY_FILE[port]).stat().st_mode) == 0o644

    async with session_factory() as database_session:
        control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
        if control_plane_settings is None:
            control_plane_settings = ControlPlaneSettingsRow(
                singleton_key=1, timezone="UTC", api_gateway_lan_base_url_mode="automatic"
            )
            database_session.add(control_plane_settings)
        control_plane_settings.control_plane_port_minimum_tls_version = "1.3"
        await database_session.commit()

    # A change is a new file and a reload; the other port's file is untouched.
    inference_before = (directory / POLICY_FILE["inference_port"]).read_text(encoding="ascii")
    assert await writer.write_once() is True
    assert (directory / POLICY_FILE["control_plane_port"]).read_text(
        encoding="ascii"
    ).endswith("ssl_protocols TLSv1.3;\n")
    assert (directory / POLICY_FILE["inference_port"]).read_text(encoding="ascii") == inference_before
    # Unchanged again: no reload.
    assert await writer.write_once() is False

