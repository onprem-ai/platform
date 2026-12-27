"""The rules that keep ``issued_certificates`` at one valid certificate per party, and
the tests that would have caught a certificate issued on every restart:

- restart idempotence: the edge proxy's certificates, written again against the same
  database, and again with another hostname (a container's hostname is its id, new at
  every start), issue no new certificate;
- the invariant: after a sequence of issues, renewals and restarts, at most one valid
  server certificate per endpoint and set of names, and at most one per inference node
  that is not past its renewal point; and the certificate maintenance pass reports a
  violation as one error report;
- nothing local to this process reaches shared state: no stored name is this process's
  hostname unless the machine-address-detector service listed it among the machine's
  addresses;
- the card's state: a certificate renewed automatically is expiring only past its
  renewal point; a root or an uploaded certificate within 30 days.

control_plane/certificate_maintenance.py, control_plane/edge_certificate_writer.py,
control_plane/certificate_authority.py, control_plane/certificates_api.py.
"""

import socket
import uuid
from datetime import UTC, datetime, timedelta

import pytest
from sqlalchemy import select

import control_plane.certificate_maintenance as certificate_maintenance
from control_plane.certificate_authority import (
    ensure_root,
    issue_inference_node_certificate,
    issue_server_certificate,
    issued_certificate_invariant_violations,
)
from control_plane.certificates_api import (
    issued_certificate_state,
    operator_renewed_state,
)
from control_plane.config import settings
from control_plane.certificate_maintenance import (
    ISSUED_CERTIFICATES_INVARIANT_CODE,
    run_certificate_maintenance_pass,
)
from control_plane.edge_certificate_writer import (
    EDGE_CONTROL_PLANE_ENDPOINT,
    EDGE_ENDPOINTS,
    WRITTEN_ENDPOINTS,
    EdgeCertificateWriter,
)
from control_plane.models import ControlPlaneSettingsRow, IssuedCertificateRow
from tests.control_plane.machine_address_support import fixed_machine_addresses, this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_certificate_authority import signing_request

MACHINE_ADDRESS_LIST: list[str] = ["192.0.2.21", "2001:db8::21"]


@pytest.fixture
def encryption_secret(tmp_path, monkeypatch):
    path = tmp_path / "config-encryption-key"
    path.write_text("___probe___-config-encryption-secret")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(path))
    return path


@pytest.fixture
async def session_factory(tmp_path, encryption_secret, monkeypatch):
    monkeypatch.setattr(settings, "node_connect_address", "198.51.100.21")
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
        database_session.add(this_machine_row())
        await database_session.commit()
    yield sessions
    await engine.dispose()


def _restart_as(monkeypatch: pytest.MonkeyPatch, hostname: str) -> None:
    """A new container: a new hostname, the same database and the same environment."""
    monkeypatch.setattr(socket, "gethostname", lambda: hostname)


async def _server_rows(session_factory, endpoint: str | None = None) -> list[IssuedCertificateRow]:
    async with session_factory() as database_session:
        query = select(IssuedCertificateRow).where(IssuedCertificateRow.certificate_kind == "server")
        if endpoint is not None:
            query = query.where(IssuedCertificateRow.endpoint == endpoint)
        return list(await database_session.scalars(query))


# -- restart idempotence ------------------------------------------------------------


async def test_the_edge_writer_survives_restarts_and_new_hostnames(
    session_factory, monkeypatch, tmp_path
) -> None:
    directory = tmp_path / "edge"
    directory.mkdir()
    addresses = list(MACHINE_ADDRESS_LIST)
    _restart_as(monkeypatch, "___probe___-container-a")
    await EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(addresses)).write_once()
    certificates = {
        endpoint: (directory / f"{endpoint}.crt").read_bytes() for endpoint in WRITTEN_ENDPOINTS
    }
    _restart_as(monkeypatch, "___probe___-container-b")
    # A new writer process: no memory of the last pass, the same volume, the same
    # certificates.
    await EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(addresses)).write_once()
    for endpoint in WRITTEN_ENDPOINTS:
        assert (directory / f"{endpoint}.crt").read_bytes() == certificates[endpoint]
    assert len(await _server_rows(session_factory)) == len(WRITTEN_ENDPOINTS)


# -- supersession ---------------------------------------------------------------------


async def test_the_edge_writer_never_revokes_another_machines_certificates(
    session_factory, tmp_path
) -> None:
    first_directory = tmp_path / "first"
    second_directory = tmp_path / "second"
    first_directory.mkdir()
    second_directory.mkdir()
    await EdgeCertificateWriter(session_factory, first_directory, fixed_machine_addresses(["192.0.2.1"])).write_once()
    await EdgeCertificateWriter(session_factory, second_directory, fixed_machine_addresses(["192.0.2.2"])).write_once()
    # The first machine's addresses change: it replaces its own certificates only.
    await EdgeCertificateWriter(session_factory, first_directory, fixed_machine_addresses(["192.0.2.3"])).write_once()
    rows = await _server_rows(session_factory)
    valid_names = [
        set(row.subject_alternative_names) for row in rows if row.revoked_at is None
    ]
    # Each machine's edge certificates, and the one transport endpoint certificate
    # every machine shares.
    assert len(valid_names) == 2 * len(EDGE_ENDPOINTS) + 1
    assert all("192.0.2.1" not in names for names in valid_names)
    assert sum("192.0.2.2" in names for names in valid_names) == len(EDGE_ENDPOINTS)


# -- the invariant ------------------------------------------------------------------


async def test_issue_renew_restart_sequences_keep_one_valid_certificate_per_party(
    session_factory, monkeypatch, tmp_path
) -> None:
    directory = tmp_path / "edge"
    directory.mkdir()
    addresses = list(MACHINE_ADDRESS_LIST)
    node = uuid.uuid4()
    now = datetime.now(UTC)
    for step, hostname in enumerate(("___probe___-a", "___probe___-b", "___probe___-c")):
        _restart_as(monkeypatch, hostname)
        await run_certificate_maintenance_pass(session_factory)
        await EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(addresses)).write_once(
            now=now + timedelta(days=61 * step)
        )
    async with session_factory() as database_session:
        await issue_inference_node_certificate(database_session, node, signing_request()[0], 30)
        await database_session.commit()
        assert await issued_certificate_invariant_violations(database_session) == []


async def test_the_invariant_names_a_party_with_two_valid_certificates(session_factory) -> None:
    node = uuid.uuid4()
    async with session_factory() as database_session:
        for _ in range(2):
            await issue_server_certificate(database_session, EDGE_CONTROL_PLANE_ENDPOINT, ["192.0.2.5"])
            await issue_inference_node_certificate(database_session, node, signing_request()[0], 30)
        await database_session.commit()
        violations = await issued_certificate_invariant_violations(database_session)
    assert {(violation.endpoint, violation.inference_node_id, violation.count) for violation in violations} == {
        (EDGE_CONTROL_PLANE_ENDPOINT, None, 2),
        (None, node, 2),
    }


async def test_the_maintenance_pass_reports_a_violation_once(session_factory, monkeypatch) -> None:
    reports: list[dict] = []

    async def record(**arguments) -> str:
        reports.append(arguments)
        return f"___probe___-report-{len(reports)}"

    monkeypatch.setattr(certificate_maintenance, "record_error_report", record)
    monkeypatch.setattr(certificate_maintenance, "_reported_invariant_violations", set())
    async with session_factory() as database_session:
        for _ in range(2):
            await issue_server_certificate(database_session, EDGE_CONTROL_PLANE_ENDPOINT, ["192.0.2.5"])
        await database_session.commit()
    await run_certificate_maintenance_pass(session_factory)
    await run_certificate_maintenance_pass(session_factory)
    assert len(reports) == 1
    assert reports[0]["error"].code == ISSUED_CERTIFICATES_INVARIANT_CODE
    assert reports[0]["involved_object_ids"]["endpoint"] == EDGE_CONTROL_PLANE_ENDPOINT
    assert (
        f"2 valid certificates exist for endpoint {EDGE_CONTROL_PLANE_ENDPOINT}"
        in reports[0]["error"].message
    )


# -- container-local identity never reaches shared state ----------------------------


async def test_no_stored_name_is_this_processs_hostname(
    session_factory, monkeypatch, tmp_path
) -> None:
    hostname = "___probe___-3f9c2a7b1d04"
    _restart_as(monkeypatch, hostname)
    directory = tmp_path / "edge"
    directory.mkdir()
    await EdgeCertificateWriter(session_factory, directory, fixed_machine_addresses(MACHINE_ADDRESS_LIST)).write_once()
    listed = set(MACHINE_ADDRESS_LIST)
    for row in await _server_rows(session_factory):
        assert hostname not in row.subject_alternative_names or hostname in listed, (
            f"{row.endpoint} names this process's hostname {hostname}"
        )


async def test_a_hostname_the_machine_address_detector_listed_is_named(
    session_factory, tmp_path
) -> None:
    directory = tmp_path / "edge"
    directory.mkdir()
    await EdgeCertificateWriter(
        session_factory, directory, fixed_machine_addresses(["192.0.2.21", "___probe___-machine"])
    ).write_once()
    for endpoint in EDGE_ENDPOINTS:
        for row in await _server_rows(session_factory, endpoint):
            assert "___probe___-machine" in row.subject_alternative_names
            assert "192.0.2.21" in row.subject_alternative_names


# -- the card's state ---------------------------------------------------------------


async def test_a_fresh_node_certificate_is_valid_and_one_past_two_thirds_is_expiring(
    session_factory,
) -> None:
    async with session_factory() as database_session:
        await issue_inference_node_certificate(
            database_session, uuid.uuid4(), signing_request()[0], 30
        )
        await database_session.commit()
        row = await database_session.scalar(
            select(IssuedCertificateRow).where(IssuedCertificateRow.certificate_kind == "inference-node")
        )
    assert row is not None
    now = datetime.now(UTC)
    assert issued_certificate_state(row, now) == "valid"
    assert issued_certificate_state(row, now + timedelta(days=21)) == "expiring"


async def test_a_fresh_server_certificate_is_valid_until_its_renewal_point(session_factory) -> None:
    async with session_factory() as database_session:
        await issue_server_certificate(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, ["192.0.2.21"]
        )
        await database_session.commit()
    (row,) = await _server_rows(session_factory, EDGE_CONTROL_PLANE_ENDPOINT)
    now = datetime.now(UTC)
    assert issued_certificate_state(row, now) == "valid"
    assert issued_certificate_state(row, now + timedelta(days=59)) == "valid"
    assert issued_certificate_state(row, now + timedelta(days=61)) == "expiring"


def test_a_root_within_30_days_is_expiring() -> None:
    now = datetime.now(UTC)
    assert operator_renewed_state(now + timedelta(days=29), now) == "expiring"
    assert operator_renewed_state(now + timedelta(days=31), now) == "valid"
