"""The Certificates card's routes: the view always carries every part, every change is
an administrator's in a browser session, confirmed with their password and audited, and
every refusal names the fix. The trusted certificate authorities part reads the folder
against the shared bundle's readiness marker, and reading it writes nothing.

control_plane/certificates_api.py; docs/architecture/certificate-management.md.
"""

import tempfile
import time
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from starlette.middleware.sessions import SessionMiddleware

from tests.control_plane.machine_address_support import this_machine_row
from control_plane.auth import password_hash
from control_plane.auth import router as auth_router
from control_plane.certificate_authority import ensure_root, sha256_fingerprint_of
from control_plane.certificates_api import certificates_router
from control_plane.config import settings
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.database import get_session
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import list_error_reports
from control_plane.models import (
    CertificateAuthorityRow,
    ControlPlaneAuditLogRow,
    ControlPlaneSettingsRow,
    IssuedCertificateRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.sessions import SESSION_STARTED_AT_KEY
from control_plane import trusted_certificate_authorities_bundle
from control_plane.trusted_certificate_authorities_bundle import (
    write_trusted_certificate_authorities_bundle,
)
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
    report_unusable_trusted_certificate_authorities,
)
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

ADMIN_USERNAME = "___probe___-admin"
ADMIN_PASSWORD = "___probe___-a-long-enough-password"
OPERATOR_USERNAME = "___probe___-operator"
OPERATOR_PASSWORD = "___probe___-another-long-password"
ADDRESS = "192.0.2.60"


def _application(sessions) -> FastAPI:
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="___probe___-session-secret")
    application.include_router(auth_router)
    application.include_router(certificates_router)
    application.include_router(control_plane_api_keys_router)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, machine_addresses_file):
    engine, sessions = await create_sqlite_sessions(tmp_path / "certificates-api.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    secret = tmp_path / "config-encryption-key"
    secret.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(secret))
    machine_addresses_file.write(ADDRESS, [ADDRESS, "172.17.0.1"])
    monkeypatch.setattr(settings, "node_connect_address", ADDRESS)
    monkeypatch.setattr(settings, "provisioned_certificate_directory", None)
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
    application = _application(sessions)
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=f"https://{ADDRESS}:3443"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        yield browser, sessions, application
    await engine.dispose()


async def _audit_actions(sessions) -> list[str]:
    async with sessions() as database_session:
        return list(await database_session.scalars(select(ControlPlaneAuditLogRow.action)))


async def test_the_view_draws_every_part_with_nothing_to_show(harness) -> None:
    browser, _sessions, _application = harness
    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()
    assert view["root"]["common_name"].startswith("onprem.ai control plane root")
    assert [surface["endpoint"] for surface in view["public_certificates"]] == [
        "edge-control-plane",
        "edge-inference-api",
    ]
    for surface in view["public_certificates"]:
        assert surface["certificate_source"] == "issued"
        assert surface["provisioned_available"] is False
        assert surface["provisioned_files_read_at"] is None
    assert view["rotation"]["in_progress"] is False
    assert view["rotation"]["summary"] == "No rotation in progress."


async def test_an_upload_is_validated_used_and_audited_with_the_password(harness) -> None:
    browser, sessions, _application = harness
    authority = OperatorCertificateAuthority()
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    body = {"endpoint": "edge-control-plane", "certificate_chain_pem": chain, "private_key_pem": key}

    missing = await browser.post("/api/certificates/upload", json=body)
    assert missing.status_code == status.HTTP_403_FORBIDDEN
    assert "needs your password" in missing.json()["detail"]
    assert missing.headers["X-Onprem-Ai-Confirm-Identity"] == "password"
    wrong = await browser.post("/api/certificates/upload", json={**body, "password": "___probe___-wrong"})
    assert wrong.status_code == status.HTTP_403_FORBIDDEN
    assert "not correct" in wrong.json()["detail"]
    assert wrong.headers["X-Onprem-Ai-Confirm-Identity"] == "password"

    response = await browser.post("/api/certificates/upload", json={**body, "password": ADMIN_PASSWORD})
    assert response.status_code == status.HTTP_200_OK, response.text
    answer = response.json()
    assert answer["public_certificate"]["certificate_source"] == "uploaded"
    assert ADDRESS in answer["public_certificate"]["subject_alternative_names"]
    # The bridge address is named as not covered, never a refusal.
    assert "172.17.0.1" in answer["message"]
    assert answer["public_certificate"]["uncovered_machine_addresses"] == ["172.17.0.1"]
    assert "certificate.upload" in await _audit_actions(sessions)
    async with sessions() as database_session:
        record = await database_session.scalar(
            select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "certificate.upload")
        )
    # The audit record names the certificate, never the key or the password.
    assert "PRIVATE KEY" not in str(record.parameters)
    assert ADMIN_PASSWORD not in str(record.parameters)


async def test_an_upload_not_naming_the_browsers_address_is_refused_with_the_fix(harness) -> None:
    browser, sessions, _application = harness
    authority = OperatorCertificateAuthority()
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    response = await browser.post(
        "/api/certificates/upload",
        headers={"Host": "cp.example.test:3443"},
        json={
            "endpoint": "edge-control-plane",
            "certificate_chain_pem": chain,
            "private_key_pem": key,
            "password": ADMIN_PASSWORD,
        },
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = response.json()["detail"]
    assert "does not cover cp.example.test" in detail
    assert "the address this browser reached the control plane on" in detail
    async with sessions() as database_session:
        stored = await database_session.scalar(
            select(IssuedCertificateRow).where(IssuedCertificateRow.source == "uploaded")
        )
    assert stored is None


async def test_choosing_built_in_and_back_switches_the_source(harness) -> None:
    browser, _sessions, _application = harness
    authority = OperatorCertificateAuthority()
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    await browser.post(
        "/api/certificates/upload",
        json={
            "endpoint": "edge-inference-api",
            "certificate_chain_pem": chain,
            "private_key_pem": key,
            "password": ADMIN_PASSWORD,
        },
    )
    built_in = await browser.post(
        "/api/certificates/set-source",
        json={"endpoint": "edge-inference-api", "certificate_source": "issued", "password": ADMIN_PASSWORD},
    )
    assert built_in.status_code == status.HTTP_200_OK, built_in.text
    assert built_in.json()["public_certificate"]["certificate_source"] == "issued"
    assert built_in.json()["public_certificate"]["uploaded_available"] is True
    back = await browser.post(
        "/api/certificates/set-source",
        json={"endpoint": "edge-inference-api", "certificate_source": "uploaded", "password": ADMIN_PASSWORD},
    )
    assert back.json()["public_certificate"]["certificate_source"] == "uploaded"


async def test_installer_files_without_any_say_how_to_provide_them(harness) -> None:
    browser, _sessions, _application = harness
    response = await browser.post(
        "/api/certificates/set-source",
        json={"endpoint": "edge-control-plane", "certificate_source": "provisioned", "password": ADMIN_PASSWORD},
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE" in response.json()["detail"]


async def test_handing_back_to_the_installer_imports_its_files_for_both_surfaces(
    harness, tmp_path, monkeypatch
) -> None:
    browser, _sessions, _application = harness
    authority = OperatorCertificateAuthority()
    _leaf, chain, key = authority.server_certificate([ADDRESS])
    directory = tmp_path / "tls"
    directory.mkdir()
    (directory / "certificate.pem").write_text(chain)
    (directory / "private-key.pem").write_text(key)
    monkeypatch.setattr(settings, "provisioned_certificate_directory", str(directory))
    response = await browser.post(
        "/api/certificates/set-source",
        json={"endpoint": "edge-control-plane", "certificate_source": "provisioned", "password": ADMIN_PASSWORD},
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    view = (await browser.get("/api/certificates/list")).json()
    for surface in view["public_certificates"]:
        assert surface["certificate_source"] == "provisioned"
        assert surface["provisioned_files_read_at"] is not None


async def test_a_rotation_is_confirmed_audited_and_shows_its_progress(harness) -> None:
    browser, sessions, _application = harness
    before = (await browser.get("/api/certificates/ca-info")).json()
    refused = await browser.post("/api/certificates/rotate-root", json={"password": "___probe___-wrong"})
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    response = await browser.post("/api/certificates/rotate-root", json={"password": ADMIN_PASSWORD})
    assert response.status_code == status.HTTP_200_OK, response.text
    rotated = response.json()
    assert rotated["root"]["sha256_fingerprint"] != before["sha256_fingerprint"]
    assert rotated["certificate_pem"].startswith("-----BEGIN CERTIFICATE-----")
    assert "certificate.rotate-root" in await _audit_actions(sessions)
    view = (await browser.get("/api/certificates/list")).json()
    assert view["root"]["sha256_fingerprint"] == rotated["root"]["sha256_fingerprint"]
    assert view["rotation"]["in_progress"] is True
    assert view["rotation"]["previous_root_sha256_fingerprint"] == before["sha256_fingerprint"]
    assert view["rotation"]["summary"].startswith("0 of 0 inference nodes use the new root.")
    again = await browser.post("/api/certificates/rotate-root", json={"password": ADMIN_PASSWORD})
    assert again.status_code == status.HTTP_409_CONFLICT
    assert "already in progress" in again.json()["detail"]
    async with sessions() as database_session:
        states = sorted(
            await database_session.scalars(select(CertificateAuthorityRow.state))
        )
    assert states == ["active", "retiring"]


async def test_the_progress_names_an_offline_node_and_since_when(harness) -> None:
    browser, sessions, _application = harness
    from control_plane.certificate_authority import issue_inference_node_certificate
    from control_plane.certificates_api import rotation_progress
    from tests.control_plane.test_certificate_authority import add_node, signing_request

    node = uuid.uuid4()
    await add_node(sessions, node)
    request, _key = signing_request()
    async with sessions() as database_session:
        await issue_inference_node_certificate(database_session, node, request, 30)
        await database_session.commit()
    await browser.post("/api/certificates/rotate-root", json={"password": ADMIN_PASSWORD})
    async with sessions() as database_session:
        progress = await rotation_progress(database_session, datetime.now(UTC))
    assert progress.inference_nodes_total == 1
    assert progress.inference_nodes_on_new_root == 0
    assert [waiting.inference_node_id for waiting in progress.waiting_inference_nodes] == [node]
    assert progress.summary.startswith("0 of 1 inference nodes use the new root. ___probe___-node")
    assert "move to the new root once every inference node uses it" in progress.summary


async def test_an_operator_cannot_change_certificates(harness) -> None:
    browser, sessions, application = harness
    async with sessions() as database_session:
        await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, user_id=uuid.uuid4(), password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=datetime.now(UTC),)
        await database_session.commit()
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=f"https://{ADDRESS}:3443"
    ) as operator:
        await operator.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        assert (await operator.get("/api/certificates/list")).status_code == status.HTTP_200_OK
        response = await operator.post(
            "/api/certificates/rotate-root", json={"password": OPERATOR_PASSWORD}
        )
        assert response.status_code == status.HTTP_403_FORBIDDEN


async def test_a_provisioner_uploads_with_a_key_and_rotates_only_with_the_named_scope(
    harness,
) -> None:
    """A provisioner uploads with an administrator's control plane API key, which is its
    credential (no password). Rotating the root needs the privileged scope
    certificates:rotate-root named on the key: all-of-account does not reach it."""
    browser, _sessions, application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "probe-certificates", "store_secret_value": False}
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    key = created.json()["key"]
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=f"https://{ADDRESS}:3443"
    ) as agent:
        response = await agent.post(
            "/api/certificates/rotate-root",
            headers={"Authorization": f"Bearer {key}"},
            json={"password": ADMIN_PASSWORD},
        )
        assert response.status_code == status.HTTP_403_FORBIDDEN
        assert "certificates:rotate-root" in response.json()["detail"]
        _leaf, chain, private_key = OperatorCertificateAuthority().server_certificate([ADDRESS])
        uploaded = await agent.post(
            "/api/certificates/upload",
            headers={"Authorization": f"Bearer {key}"},
            json={
                "endpoint": "edge-inference-api",
                "certificate_chain_pem": chain,
                "private_key_pem": private_key,
            },
        )
    assert uploaded.status_code == status.HTTP_200_OK, uploaded.text
    assert uploaded.json()["public_certificate"]["certificate_source"] == "uploaded"


async def test_a_single_sign_on_account_confirms_with_a_recent_sign_in(harness) -> None:
    from fastapi import HTTPException

    from control_plane.auth import confirm_own_identity

    _browser, sessions, _application = harness
    user_id = uuid.uuid4()
    async with sessions() as database_session:
        await store_account(database_session, "___probe___-sso", Role.ADMINISTRATOR, user_id=user_id, password_hash=None, created_at=datetime.now(UTC),)
        await database_session.commit()
    user = account("___probe___-sso", Role.ADMINISTRATOR, user_id=user_id)

    class _Request:
        def __init__(self, started_at: int) -> None:
            self.session = {SESSION_STARTED_AT_KEY: started_at}

    async with sessions() as database_session:
        await confirm_own_identity(
            _Request(int(time.time()) - 60), database_session, user, None, "Rotating the root certificate"
        )
        with pytest.raises(HTTPException) as refused:
            await confirm_own_identity(
                _Request(int(time.time()) - 3600), database_session, user, None, "Rotating the root certificate"
            )
    assert refused.value.status_code == status.HTTP_403_FORBIDDEN
    assert "Sign out, sign in again" in refused.value.detail
    assert refused.value.headers == {"X-Onprem-Ai-Confirm-Identity": "recent-sign-in"}


async def test_additional_names_are_validated_stored_audited_and_named_by_the_management_certificate(
    harness,
) -> None:
    browser, sessions, _application = harness
    view = (await browser.get("/api/certificates/list")).json()
    assert view["additional_certificate_names"] == []

    refused = await browser.post(
        "/api/certificates/set-additional-names",
        json={"additional_certificate_names": ["https://cp.example.test:3443", "ok.example.test"]},
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = refused.json()["detail"]
    assert "'https://cp.example.test:3443'" in detail and "without a scheme, port" in detail

    response = await browser.post(
        "/api/certificates/set-additional-names",
        json={
            "additional_certificate_names": [
                " CP.Example.Test. ",
                "cp.example.test",
                "2001:DB8::0:7",
                "198.51.100.9",
            ]
        },
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json()["additional_certificate_names"] == [
        "cp.example.test",
        "2001:db8::7",
        "198.51.100.9",
    ]
    view = (await browser.get("/api/certificates/list")).json()
    assert view["additional_certificate_names"] == ["cp.example.test", "2001:db8::7", "198.51.100.9"]
    assert "certificate.set-additional-names" in await _audit_actions(sessions)
    assert "within 30 seconds" in response.json()["message"]


async def test_a_certificate_inference_nodes_must_trust_first_is_said_to_be_one(harness) -> None:
    """A connected inference node keeps its streams, so nothing else shows that it is lost at
    its next restart."""
    browser, _sessions, _application = harness
    _leaf, chain, key = OperatorCertificateAuthority().server_certificate([ADDRESS])
    note = "one whose machine does not trust its root certificate is lost at its next restart"

    async def change(operation: str, endpoint: str, **body: str) -> str:
        answer = await browser.post(
            f"/api/certificates/{operation}",
            json={"endpoint": endpoint, "password": ADMIN_PASSWORD, **body},
        )
        assert answer.status_code == status.HTTP_200_OK, answer.text
        return answer.json()["message"]

    pem = {"certificate_chain_pem": chain, "private_key_pem": key}
    assert note in await change("upload", "edge-inference-api", **pem)
    assert note not in await change("upload", "edge-control-plane", **pem)
    assert note not in await change("set-source", "edge-inference-api", certificate_source="issued")
    assert note in await change("set-source", "edge-inference-api", certificate_source="uploaded")


async def test_too_many_additional_names_are_refused_with_the_limit(harness) -> None:
    browser, _sessions, _application = harness
    response = await browser.post(
        "/api/certificates/set-additional-names",
        json={"additional_certificate_names": [f"n{index}.example.test" for index in range(33)]},
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "at most 32" in response.json()["detail"]


async def test_an_operator_cannot_set_additional_names(harness) -> None:
    _browser, sessions, application = harness
    async with sessions() as database_session:
        await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, user_id=uuid.uuid4(), password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=datetime.now(UTC),)
        await database_session.commit()
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=f"https://{ADDRESS}:3443"
    ) as operator:
        await operator.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        response = await operator.post(
            "/api/certificates/set-additional-names",
            json={"additional_certificate_names": ["cp.example.test"]},
        )
    assert response.status_code == status.HTTP_403_FORBIDDEN


async def test_include_revoked_lists_every_certificate_newest_first_with_its_record_facts(
    harness,
) -> None:
    browser, sessions, _application = harness
    from control_plane.certificate_authority import (
        issue_inference_node_certificate,
        revoke_inference_node_certificates,
    )
    from tests.control_plane.test_certificate_authority import add_node, signing_request

    node = uuid.uuid4()
    await add_node(sessions, node)
    for _ in range(2):
        request, _key = signing_request()
        async with sessions() as database_session:
            await issue_inference_node_certificate(database_session, node, request, 30)
            await database_session.commit()
    async with sessions() as database_session:
        stored = list(
            await database_session.scalars(
                select(IssuedCertificateRow)
                .where(IssuedCertificateRow.inference_node_id == node)
                .order_by(IssuedCertificateRow.issued_at)
            )
        )
        stored[0].revoked_at = datetime.now(UTC)
        await database_session.commit()
        older_id = stored[0].issued_certificate_id

    current = (await browser.get("/api/certificates/list")).json()["issued_certificates"]
    node_rows = [row for row in current if row["inference_node_id"] == str(node)]
    assert len(node_rows) == 1
    assert node_rows[0]["revoked_at"] is None
    assert node_rows[0]["state"] == "valid"
    assert node_rows[0]["issued_certificate_id"] != str(older_id)
    assert int(node_rows[0]["serial_number"], 16) > 0
    for field in ("issued_at", "not_valid_before", "not_valid_after"):
        assert node_rows[0][field] is not None

    response = await browser.get("/api/certificates/list", params={"include_revoked": "true"})
    assert response.status_code == status.HTTP_200_OK, response.text
    every = response.json()["issued_certificates"]
    issued_at = [row["issued_at"] for row in every]
    assert issued_at == sorted(issued_at, reverse=True)
    history = [row for row in every if row["inference_node_id"] == str(node)]
    assert len(history) == 2
    revoked = next(row for row in history if row["issued_certificate_id"] == str(older_id))
    assert revoked["revoked_at"] is not None
    assert revoked["state"] == "revoked"
    assert revoked["state_detail"] == "revoked"

    async with sessions() as database_session:
        await revoke_inference_node_certificates(database_session, node)
        await database_session.commit()
    after = (await browser.get("/api/certificates/list")).json()["issued_certificates"]
    assert [row for row in after if row["inference_node_id"] == str(node)] == []
    every_after = (
        await browser.get("/api/certificates/list", params={"include_revoked": True})
    ).json()["issued_certificates"]
    assert {row["state"] for row in every_after if row["inference_node_id"] == str(node)} == {
        "revoked"
    }


async def test_every_issued_certificate_field_is_described_for_agents() -> None:
    from control_plane.certificates_api import IssuedCertificateView

    for name, field in IssuedCertificateView.model_fields.items():
        assert field.description, f"IssuedCertificateView.{name} has no description"


async def test_the_minimum_tls_version_defaults_to_1_2_on_both_ports(harness) -> None:
    browser, _sessions, _application = harness
    view = (await browser.get("/api/certificates/list")).json()
    assert view["minimum_tls_versions"] == [
        {
            "port": "inference_port",
            "minimum_tls_version": "1.2",
            "source": "default",
            "stored_minimum_tls_version": None,
            "deployment_variable": "API_MINIMUM_TLS_VERSION",
        },
        {
            "port": "control_plane_port",
            "minimum_tls_version": "1.2",
            "source": "default",
            "stored_minimum_tls_version": None,
            "deployment_variable": "ADMIN_MINIMUM_TLS_VERSION",
        },
    ]


async def test_the_minimum_tls_version_is_set_per_port_audited_and_reset(harness) -> None:
    browser, sessions, _application = harness
    response = await browser.post(
        "/api/certificates/set-minimum-tls-version",
        json={"port": "control_plane_port", "minimum_tls_version": "1.3"},
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    body = response.json()
    assert body["message"] == (
        "The control plane port accepts TLS 1.3 only: clients that cannot speak TLS 1.3 "
        "are refused, within 30 seconds."
    )
    by_port = {entry["port"]: entry for entry in body["minimum_tls_versions"]}
    assert by_port["control_plane_port"]["minimum_tls_version"] == "1.3"
    assert by_port["control_plane_port"]["source"] == "stored"
    # The other port keeps its own value.
    assert by_port["inference_port"]["minimum_tls_version"] == "1.2"
    assert by_port["inference_port"]["source"] == "default"
    assert "certificate.set-minimum-tls-version" in await _audit_actions(sessions)

    reset = await browser.post(
        "/api/certificates/set-minimum-tls-version",
        json={"port": "control_plane_port", "minimum_tls_version": None},
    )
    assert reset.status_code == status.HTTP_200_OK, reset.text
    by_port = {entry["port"]: entry for entry in reset.json()["minimum_tls_versions"]}
    assert by_port["control_plane_port"] == {
        "port": "control_plane_port",
        "minimum_tls_version": "1.2",
        "source": "default",
        "stored_minimum_tls_version": None,
        "deployment_variable": "ADMIN_MINIMUM_TLS_VERSION",
    }


async def test_a_minimum_tls_version_that_is_neither_1_2_nor_1_3_is_refused(harness) -> None:
    browser, _sessions, _application = harness
    response = await browser.post(
        "/api/certificates/set-minimum-tls-version",
        json={"port": "inference_port", "minimum_tls_version": "1.1"},
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_a_deployment_minimum_tls_version_is_shown_and_cannot_be_changed(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    browser, _sessions, _application = harness
    monkeypatch.setattr(settings, "api_minimum_tls_version", "1.3")
    view = (await browser.get("/api/certificates/list")).json()
    by_port = {entry["port"]: entry for entry in view["minimum_tls_versions"]}
    assert by_port["inference_port"]["minimum_tls_version"] == "1.3"
    assert by_port["inference_port"]["source"] == "deployment"
    response = await browser.post(
        "/api/certificates/set-minimum-tls-version",
        json={"port": "inference_port", "minimum_tls_version": "1.2"},
    )
    assert response.status_code == status.HTTP_409_CONFLICT
    detail = response.json()["detail"]
    # Names the variable, its value, and where to change it.
    assert "API_MINIMUM_TLS_VERSION=1.3" in detail
    assert "/etc/onprem-ai/control-plane/config.env" in detail
    assert "sudo onprem-ai-ctl config apply" in detail
    # The other port is still the page's to change.
    other = await browser.post(
        "/api/certificates/set-minimum-tls-version",
        json={"port": "control_plane_port", "minimum_tls_version": "1.3"},
    )
    assert other.status_code == status.HTTP_200_OK, other.text


async def test_an_operator_cannot_set_the_minimum_tls_version(harness) -> None:
    _browser, sessions, application = harness
    async with sessions() as database_session:
        await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, user_id=uuid.uuid4(), password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=datetime.now(UTC),)
        await database_session.commit()
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=f"https://{ADDRESS}:3443"
    ) as operator:
        await operator.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        response = await operator.post(
            "/api/certificates/set-minimum-tls-version",
            json={"port": "inference_port", "minimum_tls_version": "1.3"},
        )
    assert response.status_code == status.HTTP_403_FORBIDDEN



# -- the operator's own trusted certificate authorities (issue #350, decision E11) ---


@pytest.fixture
async def error_report_store(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    """The error report machinery as the lifespan configures it, on this test's own
    SQLite database and scratch under the test's temporary directory: the reports
    the start writes for the folder's unusable files land where every other report
    lands (decision E7), so a test that reads the certificates list can assert what
    an operator reads in the report list, and that reading the list writes none."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path / "scratch"))
    engine, sessions = await create_sqlite_sessions(tmp_path / "error-reports.sqlite")

    async def _no_collector(error_report_id: str) -> None:
        return None

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collector,
    )
    yield sessions
    configure_error_reports()
    await engine.dispose()


def _bundle_directory(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    """The shared trust bundle's volume, on this test's own temporary directory:
    the route reads its readiness marker from here."""
    bundle_directory = tmp_path / "trusted-certificate-authorities-bundle"
    monkeypatch.setattr(
        trusted_certificate_authorities_bundle, "BUNDLE_DIRECTORY", bundle_directory
    )
    return bundle_directory


def _trust_folder(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    """The folder of the operator's own certificate authorities, as the release's
    compose file mounts it, on this test's own temporary directory, with no shared
    bundle written yet."""
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(
        settings, "trusted_certificate_authorities_directory", str(folder)
    )
    _bundle_directory(tmp_path, monkeypatch)
    return folder


async def _publish_bundle(tmp_path: Path) -> None:
    """The start as Compose runs it: the writer publishes the bundle and its
    readiness marker from the folder as it is now."""
    system_file = tmp_path / "system-roots.pem"
    system_file.write_text("___probe___ system roots\n", encoding="ascii")
    await write_trusted_certificate_authorities_bundle(
        trusted_certificate_authorities_bundle.BUNDLE_DIRECTORY, system_file
    )


def _own_pem_certificate(
    common_name: str, *, valid_until: datetime, basic_constraints: bool | None
) -> str:
    """A self-signed certificate for the folder, with the validity and the
    basicConstraints the test needs: an expired one or a live one, a certificate
    authority, a leaf, or a certificate that states neither (the folder trusts
    whatever PEM file the operator puts in it, and the list shows each as what it
    is)."""
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, common_name)])
    certificate = (
        x509.CertificateBuilder()
        .subject_name(name)
        .issuer_name(name)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(valid_until - timedelta(days=10))
        .not_valid_after(valid_until)
    )
    if basic_constraints is not None:
        certificate = certificate.add_extension(
            x509.BasicConstraints(ca=basic_constraints, path_length=None), critical=True
        )
    certificate = certificate.sign(key, hashes.SHA256())
    return certificate.public_bytes(serialization.Encoding.PEM).decode("ascii")


async def test_a_file_added_after_the_start_shows_added_since_start(
    harness, tmp_path, monkeypatch
) -> None:
    """The part compares the folder with the set this control-plane backend instance
    loaded at start, per certificate and never per file name (decision E11): a file
    copied in after the start is in the folder but not yet trusted, and the view
    says the restart that applies it (decision C6)."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(operator.root_pem)
    # The start, which the test performs as Compose and the lifespan do.
    await _publish_bundle(tmp_path)
    load_trusted_certificate_authorities_at_start()

    (folder / "proxy-ca.crt").write_text(operator.intermediate_pem())
    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["cp_backend_instance_id"] == str(settings.cp_backend_instance_id)
    assert datetime.fromisoformat(view["loaded_at"]).tzinfo is not None
    assert view["folder_present"] is True
    assert view["restart_required"] is True
    assert [
        (authority["file_name"], authority["state"])
        for authority in view["certificate_authorities"]
    ] == [
        ("corp-root-ca.pem", "loaded"),
        ("proxy-ca.crt", "added_since_start"),
    ]
    for authority in view["certificate_authorities"]:
        assert authority["subject"].startswith("CN=___probe___ operator")
        assert len(authority["sha256_fingerprint"]) == 64
        assert authority["position_in_file"] == 1
        assert authority["expired"] is False
        assert authority["is_certificate_authority"] is True
    assert view["unusable_files"] == []


async def test_a_file_removed_after_the_start_shows_removed_since_start(
    harness, tmp_path, monkeypatch
) -> None:
    """A file deleted after the start leaves its certificate still trusted by this
    instance (decision C6): the entry keeps the certificate's facts and says the
    restart that stops trusting it."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(operator.root_pem)
    (folder / "proxy-ca.crt").write_text(operator.intermediate_pem())
    load_trusted_certificate_authorities_at_start()
    (folder / "proxy-ca.crt").unlink()

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["restart_required"] is True
    assert [
        (authority["file_name"], authority["state"])
        for authority in view["certificate_authorities"]
    ] == [
        ("corp-root-ca.pem", "loaded"),
        ("proxy-ca.crt", "removed_since_start"),
    ]
    # The removed entry is the certificate this instance still trusts, with its facts.
    removed = view["certificate_authorities"][1]
    assert removed["subject"] == "CN=___probe___ operator intermediate"
    assert removed["sha256_fingerprint"] == sha256_fingerprint_of(operator.intermediate)


async def test_a_file_replaced_under_the_same_name_shows_both_certificates(
    harness, tmp_path, monkeypatch
) -> None:
    """A replacement counts as both a removal and an addition (decision E11): the
    comparison reads the certificates' fingerprints, never the file name, so the
    entry for the certificate the folder holds now comes first and the one this
    instance still trusts follows it."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    replaced = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(replaced.root_pem)
    load_trusted_certificate_authorities_at_start()
    replacement = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(replacement.root_pem)

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["restart_required"] is True
    assert [
        (authority["state"], authority["sha256_fingerprint"])
        for authority in view["certificate_authorities"]
    ] == [
        ("added_since_start", sha256_fingerprint_of(replacement.root)),
        ("removed_since_start", sha256_fingerprint_of(replaced.root)),
    ]
    assert all(
        authority["file_name"] == "corp-root-ca.pem"
        for authority in view["certificate_authorities"]
    )


async def test_a_file_holding_two_certificates_shows_two_entries_with_positions(
    harness, tmp_path, monkeypatch
) -> None:
    """A file may hold several certificates, a chain's root and its intermediate:
    each is its own entry with its place in the file, and an unchanged folder asks
    for no restart."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "chain.pem").write_text(operator.root_pem + operator.intermediate_pem())
    load_trusted_certificate_authorities_at_start()
    await _publish_bundle(tmp_path)

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["restart_required"] is False
    assert [
        (authority["position_in_file"], authority["subject"], authority["state"])
        for authority in view["certificate_authorities"]
    ] == [
        (1, "CN=___probe___ operator root", "loaded"),
        (2, "CN=___probe___ operator intermediate", "loaded"),
    ]


async def test_an_expired_certificate_and_a_leaf_are_shown_as_what_they_are(
    harness, tmp_path, monkeypatch
) -> None:
    """The facts the card shows are the certificate's own (decision E11): an
    authority past its expiry carries expired, a leaf certificate -- trusted like
    an authority when the operator puts it in the folder -- is shown with
    is_certificate_authority false, and so is one that states no basicConstraints
    at all."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    now = datetime.now(UTC)
    (folder / "expired-ca.pem").write_text(
        _own_pem_certificate(
            "___probe___ expired authority",
            valid_until=now - timedelta(days=1),
            basic_constraints=True,
        )
    )
    (folder / "plain.pem").write_text(
        _own_pem_certificate(
            "___probe___ plain certificate",
            valid_until=now + timedelta(days=200),
            basic_constraints=None,
        )
    )
    leaf_pem, _chain, _key = operator.server_certificate(["192.0.2.61"])
    (folder / "server.pem").write_text(leaf_pem)
    load_trusted_certificate_authorities_at_start()

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    authorities = {
        authority["file_name"]: authority
        for authority in response.json()["trusted_certificate_authorities"][
            "certificate_authorities"
        ]
    }
    assert authorities["expired-ca.pem"]["expired"] is True
    assert authorities["expired-ca.pem"]["is_certificate_authority"] is True
    assert authorities["plain.pem"]["expired"] is False
    assert authorities["plain.pem"]["is_certificate_authority"] is False
    assert authorities["server.pem"]["expired"] is False
    assert authorities["server.pem"]["is_certificate_authority"] is False


async def test_an_unusable_file_carries_the_report_the_start_wrote(
    harness, tmp_path, monkeypatch, error_report_store
) -> None:
    """A file the control plane cannot use is linked to the report the start wrote
    for it (decisions E7 and E11), and it is no certificate change: the good file
    next to it stays the loaded set, and no restart is asked for."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(operator.root_pem)
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")
    load_trusted_certificate_authorities_at_start()
    await _publish_bundle(tmp_path)
    await report_unusable_trusted_certificate_authorities()
    await drain_seed_tasks()

    async with error_report_store() as database_session:
        reports = await list_error_reports(database_session)
    assert len(reports) == 1

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["restart_required"] is False
    assert [
        (authority["file_name"], authority["state"])
        for authority in view["certificate_authorities"]
    ] == [("corp-root-ca.pem", "loaded")]
    assert [unusable["file_name"] for unusable in view["unusable_files"]] == [
        "proxy-ca.der"
    ]
    unusable = view["unusable_files"][0]
    assert "proxy-ca.der is ignored" in unusable["reason"]
    assert unusable["error_report_id"] == reports[0].error_report_id


async def test_reading_the_list_writes_no_error_report_and_nothing_audited(
    harness, tmp_path, monkeypatch, error_report_store
) -> None:
    """Reading the route writes nothing (decision E11): no error report, no audit
    entry. A problem that appeared after the start shows with its reason and no
    report id, because the next start reports it (decision E7)."""
    browser, sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(operator.root_pem)
    load_trusted_certificate_authorities_at_start()
    # The operator drops in a file the control plane cannot use, after the start.
    (folder / "proxy-ca.der").write_bytes(b"not a pem file")

    audit_before = await _audit_actions(sessions)
    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert [unusable["file_name"] for unusable in view["unusable_files"]] == [
        "proxy-ca.der"
    ]
    assert view["unusable_files"][0]["error_report_id"] is None

    async with error_report_store() as database_session:
        reports = await list_error_reports(database_session)
    assert reports == []
    assert await _audit_actions(sessions) == audit_before


async def test_a_control_plane_without_the_folder_shows_it_absent_with_empty_lists(
    harness, tmp_path, monkeypatch
) -> None:
    """A control plane the folder is not mounted into, a development stack or a
    mount problem, shows the folder absent, never as an empty one: no certificate,
    no unusable file, and no restart asked for (decision E11)."""
    browser, _sessions, _application = harness
    monkeypatch.setattr(
        settings, "trusted_certificate_authorities_directory", str(tmp_path / "absent")
    )
    _bundle_directory(tmp_path, monkeypatch)
    await _publish_bundle(tmp_path)
    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["folder_present"] is False
    assert view["certificate_authorities"] == []
    assert view["unusable_files"] == []
    assert view["restart_required"] is False


async def test_the_bundle_marker_decides_the_restart_not_this_instances_start(
    harness, tmp_path, monkeypatch
) -> None:
    """The restart publishes the folder to every service that reads the shared
    bundle, so the bundle's readiness marker decides it: a bundle written from the
    folder as it is now asks for none, even when this instance started before the
    last change, and a bundle written before the change asks for one."""
    browser, _sessions, _application = harness
    folder = _trust_folder(tmp_path, monkeypatch)
    operator = OperatorCertificateAuthority()
    (folder / "corp-root-ca.pem").write_text(operator.root_pem)
    load_trusted_certificate_authorities_at_start()
    await _publish_bundle(tmp_path)
    (folder / "proxy-ca.crt").write_text(operator.intermediate_pem())

    response = await browser.get("/api/certificates/list")
    assert response.json()["trusted_certificate_authorities"]["restart_required"] is True

    await _publish_bundle(tmp_path)
    response = await browser.get("/api/certificates/list")
    view = response.json()["trusted_certificate_authorities"]
    assert view["restart_required"] is False
    # The entries still compare with what this instance loaded at its start.
    assert [authority["state"] for authority in view["certificate_authorities"]] == [
        "loaded",
        "added_since_start",
    ]


@pytest.mark.parametrize("marker", ["missing", "unreadable", "malformed"])
async def test_a_bundle_marker_that_cannot_be_read_asks_for_a_restart(
    harness, tmp_path, monkeypatch, marker
) -> None:
    """Without a readable marker nothing says which certificates the services
    trust, so the view asks for the restart that writes one, also for an empty
    folder."""
    browser, _sessions, _application = harness
    _trust_folder(tmp_path, monkeypatch)
    load_trusted_certificate_authorities_at_start()
    ready_file = trusted_certificate_authorities_bundle.BUNDLE_DIRECTORY / "ca-bundle.ready"
    ready_file.parent.mkdir()
    if marker == "unreadable":
        ready_file.mkdir()
    elif marker == "malformed":
        ready_file.write_text("___probe___ not a marker\n", encoding="ascii")

    response = await browser.get("/api/certificates/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()["trusted_certificate_authorities"]
    assert view["certificate_authorities"] == []
    assert view["restart_required"] is True


async def test_every_trusted_certificate_authority_field_is_described_for_agents() -> None:
    from control_plane.certificates_api import (
        TrustedCertificateAuthoritiesView,
        TrustedCertificateAuthorityView,
        UnusableTrustedFileView,
    )

    for model in (
        TrustedCertificateAuthoritiesView,
        TrustedCertificateAuthorityView,
        UnusableTrustedFileView,
    ):
        for name, field in model.model_fields.items():
            assert field.description, f"{model.__name__}.{name} has no description"
