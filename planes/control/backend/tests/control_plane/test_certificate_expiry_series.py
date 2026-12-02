"""The certificate expiry series: one sample per certificate the control plane cannot
renew itself, in the liveness push, labelled the way the certificate expiry alerts
select it.

control_plane/certificate_expiry_series.py, alert-rules/certificates.yaml.
"""

from datetime import UTC, datetime

import pytest

from control_plane.certificate_authority import ensure_root, rotate_root
from control_plane.certificate_expiry_series import SERIES, read_certificate_expiries
from control_plane.config import settings
from control_plane.node_liveness_series import liveness_payload
from control_plane.public_certificates import (
    EDGE_CONTROL_PLANE_ENDPOINT,
    RequiredName,
    store_public_certificate,
    take_public_certificate_out_of_service,
    validate_public_certificate,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

NOW = datetime.now(UTC)


@pytest.fixture
async def session_factory(tmp_path, monkeypatch):
    secret = tmp_path / "config-encryption-key"
    secret.write_text("___probe___-config-encryption-secret")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(secret))
    engine, sessions = await create_sqlite_sessions(tmp_path / "db.sqlite")
    root = await ensure_root(sessions)
    yield sessions, root
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_root_and_an_uploaded_certificate_are_written_until_taken_out_of_service(
    session_factory,
) -> None:
    sessions, root = session_factory
    _leaf, chain, key = OperatorCertificateAuthority().server_certificate(["192.0.2.70"])
    validated = validate_public_certificate(
        chain,
        key,
        names=[RequiredName(name="192.0.2.70", set_where="___probe___")],
        machine_addresses=[],
        now=NOW,
    )
    async with sessions() as database_session:
        await store_public_certificate(
            database_session, EDGE_CONTROL_PLANE_ENDPOINT, validated, "uploaded", in_use=True, now=NOW
        )
        await database_session.commit()
        expiries = await read_certificate_expiries(database_session)
    payload = liveness_payload([], NOW, [], expiries).decode()
    assert (
        f'{SERIES}{{certificate="root",endpoint="",source="issued",'
        f'sha256_fingerprint="{root.sha256_fingerprint}"}} {int(root.not_valid_after.timestamp())}'
    ) in payload
    assert (
        f'{SERIES}{{certificate="public",endpoint="edge-control-plane",source="uploaded",'
        f'sha256_fingerprint="{validated.sha256_fingerprint}"}} '
        f"{int(validated.not_valid_after.timestamp())}"
    ) in payload
    # Each line carries the cycle's own moment, as the other series do.
    assert all(line.endswith(f" {int(NOW.timestamp())}") for line in payload.strip().splitlines())

    async with sessions() as database_session:
        await take_public_certificate_out_of_service(database_session, EDGE_CONTROL_PLANE_ENDPOINT, NOW)
        await rotate_root(database_session)
        await database_session.commit()
        expiries = await read_certificate_expiries(database_session)
    # Both trusted roots during a rotation; the certificate out of service is gone.
    assert [expiry.certificate for expiry in expiries] == ["root", "root"]
