"""Tests for encrypted control-plane license-key configuration."""

from collections.abc import AsyncIterator
from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest
import uuid
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from starlette.middleware.sessions import SessionMiddleware
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.license_keys import (
    _decrypt_license_key,
    _encrypt_license_key,
    read_decrypted_license_key,
    router,
)
from control_plane.license_validation import (
    LicenseValidationClient,
    LicenseValidationError,
    get_license_validation_client,
    validate_license_key_format,
)
from control_plane.models import ControlPlaneSecretRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


@pytest.fixture
async def license_key_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "license-key.sqlite"
    )

    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))

    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="test-session-secret")
    application.include_router(router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    license_validation_client = AsyncMock(spec=LicenseValidationClient)
    application.state.license_validation_client = license_validation_client
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin
    application.dependency_overrides[get_license_validation_client] = (
        lambda: license_validation_client
    )

    async with AsyncClient(
        transport=ASGITransport(app=application),
        base_url="http://test",
    ) as client:
        yield client, application, session_factory

    await database_engine.dispose()


@pytest.mark.asyncio
async def test_unset_license_key_reports_not_configured(license_key_api) -> None:
    client, _application, _session_factory = license_key_api

    response = await client.get("/api/config/license-key")

    assert response.status_code == 200
    assert response.json() == {"configured": False}


@pytest.mark.asyncio
async def test_set_replaces_and_clears_encrypted_license_key(license_key_api) -> None:
    client, application, session_factory = license_key_api

    first_response = await client.put(
        "/api/config/license-key",
        json={"license_key": "  ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE  "},
    )
    assert first_response.status_code == 200
    assert first_response.json() == {"configured": True}
    application.state.license_validation_client.validate.assert_awaited_once_with(
        "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
    )
    assert "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE" not in first_response.text

    async with session_factory() as session:
        row = await session.get(ControlPlaneSecretRow, "license_key")
        assert row is not None
        assert "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE" not in row.encrypted_value
        assert await read_decrypted_license_key(session) == "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
        first_ciphertext = row.encrypted_value

    replacement_response = await client.put(
        "/api/config/license-key",
        json={"license_key": "ONPRM-11111-22222-33333-44444-55555"},
    )
    assert replacement_response.status_code == 200
    assert replacement_response.json() == {"configured": True}

    async with session_factory() as session:
        row = await session.get(ControlPlaneSecretRow, "license_key")
        assert row is not None
        assert row.encrypted_value != first_ciphertext
        assert "ONPRM-11111-22222-33333-44444-55555" not in row.encrypted_value
        assert await read_decrypted_license_key(session) == "ONPRM-11111-22222-33333-44444-55555"

    clear_response = await client.delete("/api/config/license-key")
    assert clear_response.status_code == 200
    assert clear_response.json() == {"configured": False}

    async with session_factory() as session:
        assert await session.get(ControlPlaneSecretRow, "license_key") is None
        assert await read_decrypted_license_key(session) is None


@pytest.mark.parametrize(
    "invalid_license_key",
    ["   \t ", "xxx", "onprm-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE", "ONPRM-AAAAA"],
)
@pytest.mark.asyncio
async def test_invalid_license_key_format_is_rejected_before_server_validation(
    license_key_api, invalid_license_key: str
) -> None:
    client, application, session_factory = license_key_api

    response = await client.put(
        "/api/config/license-key",
        json={"license_key": invalid_license_key},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "must match ONPRM" in response.json()["detail"]
    application.state.license_validation_client.validate.assert_not_awaited()
    async with session_factory() as session:
        assert await session.get(ControlPlaneSecretRow, "license_key") is None


@pytest.mark.asyncio
async def test_rejected_license_key_is_not_stored(license_key_api) -> None:
    client, application, session_factory = license_key_api
    application.state.license_validation_client.validate.side_effect = LicenseValidationError(
        "License key was rejected by the license server (HTTP 403): invalid entitlement",
        status_code=422,
    )

    response = await client.put(
        "/api/config/license-key",
        json={"license_key": "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert response.json()["detail"] == (
        "License key was rejected by the license server (HTTP 403): invalid entitlement"
    )
    async with session_factory() as session:
        assert await session.get(ControlPlaneSecretRow, "license_key") is None


@pytest.mark.asyncio
async def test_license_server_failure_is_not_stored(license_key_api) -> None:
    client, application, session_factory = license_key_api
    application.state.license_validation_client.validate.side_effect = LicenseValidationError(
        "Cannot reach the license server; check internet connectivity (ConnectError: refused)",
        status_code=502,
    )

    response = await client.put(
        "/api/config/license-key",
        json={"license_key": "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"},
    )

    assert response.status_code == status.HTTP_502_BAD_GATEWAY
    assert "ConnectError: refused" in response.json()["detail"]
    async with session_factory() as session:
        assert await session.get(ControlPlaneSecretRow, "license_key") is None


@pytest.mark.asyncio
async def test_unauthenticated_user_cannot_read_set_or_clear_license_key(license_key_api) -> None:
    client, application, _session_factory = license_key_api
    application.dependency_overrides.pop(require_user)

    read_response = await client.get("/api/config/license-key")
    set_response = await client.put(
        "/api/config/license-key",
        json={"license_key": "must-not-be-stored"},
    )
    clear_response = await client.delete("/api/config/license-key")

    assert read_response.status_code == status.HTTP_401_UNAUTHORIZED
    assert set_response.status_code == status.HTTP_401_UNAUTHORIZED
    assert clear_response.status_code == status.HTTP_401_UNAUTHORIZED


@pytest.mark.asyncio
async def test_non_admin_cannot_set_or_clear_license_key(license_key_api) -> None:
    client, application, _session_factory = license_key_api
    regular_user = account("user", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: regular_user

    set_response = await client.put(
        "/api/config/license-key",
        json={"license_key": "must-not-be-stored"},
    )
    clear_response = await client.delete("/api/config/license-key")

    assert set_response.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in set_response.json()["detail"]
    assert clear_response.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in clear_response.json()["detail"]


@pytest.mark.asyncio
async def test_non_admin_can_read_license_key_status(license_key_api) -> None:
    client, application, _session_factory = license_key_api
    regular_user = account("user", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: regular_user

    response = await client.get("/api/config/license-key")

    assert response.status_code == 200
    assert response.json() == {"configured": False}


@pytest.mark.asyncio
async def test_corrupted_ciphertext_reports_actionable_error(license_key_api) -> None:
    _client, _application, session_factory = license_key_api
    async with session_factory() as session:
        session.add(ControlPlaneSecretRow(secret_name="license_key", encrypted_value="broken"))
        await session.commit()

    async with session_factory() as session:
        with pytest.raises(RuntimeError, match="Stored license key cannot be decrypted"):
            await read_decrypted_license_key(session)


def test_encrypt_and_decrypt_round_trip_without_exposing_plaintext(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))

    encrypted = _encrypt_license_key("sensitive-license-key")

    assert "sensitive-license-key" not in encrypted
    assert _decrypt_license_key(encrypted) == "sensitive-license-key"


def test_wrong_encryption_secret_reports_actionable_error(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    first_secret_path = tmp_path / "first-config-encryption-key"
    first_secret_path.write_text("first-test-only-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(first_secret_path))
    encrypted = _encrypt_license_key("sensitive-license-key")

    second_secret_path = tmp_path / "second-config-encryption-key"
    second_secret_path.write_text("second-test-only-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(second_secret_path))

    with pytest.raises(RuntimeError, match="ciphertext authentication failed"):
        _decrypt_license_key(encrypted)


def test_missing_encryption_secret_preserves_actionable_error(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    missing_path = tmp_path / "missing-config-encryption-key"
    monkeypatch.setattr(settings, "config_encryption_key_file", str(missing_path))

    with pytest.raises(RuntimeError) as error:
        _encrypt_license_key("sensitive-license-key")

    assert str(missing_path) in str(error.value)
    assert "No such file or directory" in str(error.value)
    assert "sensitive-license-key" not in str(error.value)


def test_license_key_format_accepts_documented_shape() -> None:
    validate_license_key_format("ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE")


def test_license_key_format_rejects_lowercase_and_wrong_group_lengths() -> None:
    with pytest.raises(LicenseValidationError, match="must match ONPRM"):
        validate_license_key_format("onprm-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE")
    with pytest.raises(LicenseValidationError, match="must match ONPRM"):
        validate_license_key_format("ONPRM-AAAA-BBBBB-CCCCC-DDDDD-EEEEE")


@pytest.mark.asyncio
async def test_license_validation_client_accepts_valid_entitlement() -> None:
    async def handler(request: httpx.Request) -> httpx.Response:
        assert request.headers["Authorization"] == (
            "Bearer ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
        )
        return httpx.Response(
            200,
            json={
                "package_registry": {
                    "host": "registry.example.com",
                    "repository": "releases/control-plane",
                    "credentials": {"username": "license", "password": "temporary-secret"},
                }
            },
        )

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http_client:
        client = LicenseValidationClient(
            http_client,
            entitlement_url="https://license.test/v1/entitlement",
        )
        await client.validate("ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE")


@pytest.mark.asyncio
async def test_license_validation_client_preserves_bounded_server_detail_and_redacts_key() -> None:
    license_key = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"

    async def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(403, json={"detail": f"revoked credential Bearer {license_key}"})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http_client:
        client = LicenseValidationClient(
            http_client,
            entitlement_url="https://license.test/v1/entitlement",
        )
        with pytest.raises(LicenseValidationError) as error:
            await client.validate(license_key)

    assert error.value.status_code == 422
    assert "HTTP 403" in str(error.value)
    assert "revoked credential" in str(error.value)
    assert license_key not in str(error.value)
    assert "Bearer [REDACTED]" in str(error.value)


@pytest.mark.asyncio
async def test_license_validation_client_rejects_invalid_success_contract() -> None:
    async def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"unexpected": "response"})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http_client:
        client = LicenseValidationClient(
            http_client,
            entitlement_url="https://license.test/v1/entitlement",
        )
        with pytest.raises(LicenseValidationError, match="entitlement response") as error:
            await client.validate("ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE")

    assert error.value.status_code == 502


@pytest.mark.asyncio
async def test_storage_error_detail_redacts_plaintext_license_key(
    license_key_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, _application, _session_factory = license_key_api
    plaintext_license_key = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"

    def fail_encryption(license_key: str) -> str:
        raise RuntimeError(f"encryption provider rejected {license_key}")

    monkeypatch.setattr("control_plane.license_keys._encrypt_license_key", fail_encryption)

    response = await client.put(
        "/api/config/license-key",
        json={"license_key": plaintext_license_key},
    )

    assert response.status_code == status.HTTP_500_INTERNAL_SERVER_ERROR
    assert plaintext_license_key not in response.text
    assert "encryption provider rejected [REDACTED]" in response.json()["detail"]
