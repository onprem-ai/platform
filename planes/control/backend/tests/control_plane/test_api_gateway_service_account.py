"""The API gateway's service account and key, applied from the installer's digest at
every start: the account reads nothing, the key submits error reports only, and a new
digest replaces the old key."""

import hashlib
from pathlib import Path

import pytest
from sqlalchemy import select

from control_plane.api_gateway_service_account import (
    API_GATEWAY_SERVICE_ACCOUNT_USERNAME,
    ApiGatewayServiceAccountError,
    apply_api_gateway_service_account,
)
from control_plane.auth import roles_of_account
from control_plane.config import Settings
from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow, UserRow
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


def _digest(key: str) -> str:
    return hashlib.sha256(key.encode()).hexdigest()


def _settings(tmp_path: Path, key: str | None) -> Settings:
    if key is None:
        return Settings.model_validate({})
    digest_file = tmp_path / "api_gateway_control_plane_api_key_digest"
    digest_file.write_text(_digest(key) + "\n", encoding="utf-8")
    return Settings.model_validate(
        {"API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE": str(digest_file)}
    )


@pytest.fixture
async def sessions(tmp_path: Path):
    engine, session_factory = await create_sqlite_sessions(tmp_path / "gateway-account.sqlite")
    yield session_factory
    await engine.dispose()


async def _keys(sessions) -> list[ControlPlaneApiKeyRow]:
    async with sessions() as session:
        return list((await session.scalars(select(ControlPlaneApiKeyRow))).all())


async def test_the_account_and_its_key_are_made_once(sessions, tmp_path) -> None:
    deployment = _settings(tmp_path, "onprem-cp-___probe___-gateway-1")
    first = await apply_api_gateway_service_account(deployment, sessions)
    again = await apply_api_gateway_service_account(deployment, sessions)
    assert first is not None and first.created_account and first.created_key
    assert again is not None and not again.created_key
    assert again.control_plane_api_key_id == first.control_plane_api_key_id

    async with sessions() as session:
        account = await session.scalar(
            select(UserRow).where(UserRow.username == API_GATEWAY_SERVICE_ACCOUNT_USERNAME)
        )
        assert account is not None
        assert account.account_kind == "service-account"
        assert account.password_hash is None
        assert await roles_of_account(session, account.user_id) == {Role.ERROR_REPORT_SUBMITTER}
    (key,) = await _keys(sessions)
    assert key.scopes == ["error-reports:submit"]
    assert key.expires_at is None and key.key_prefix is None
    assert key.key_digest == _digest("onprem-cp-___probe___-gateway-1")


async def test_a_new_digest_replaces_the_old_key(sessions, tmp_path) -> None:
    await apply_api_gateway_service_account(_settings(tmp_path, "onprem-cp-___probe___-old"), sessions)
    outcome = await apply_api_gateway_service_account(
        _settings(tmp_path, "onprem-cp-___probe___-new"), sessions
    )
    assert outcome is not None and outcome.revoked_key_count == 1
    by_digest = {key.key_digest: key for key in await _keys(sessions)}
    assert by_digest[_digest("onprem-cp-___probe___-old")].revoked_at is not None
    assert by_digest[_digest("onprem-cp-___probe___-new")].revoked_at is None
    async with sessions() as session:
        revocations = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "control-plane-api-key.revoke"
                )
            )
        ).all()
    assert [record.actor_kind for record in revocations] == ["system"]


async def test_extra_roles_are_taken_back(sessions, tmp_path) -> None:
    deployment = _settings(tmp_path, "onprem-cp-___probe___-gateway")
    await apply_api_gateway_service_account(deployment, sessions)
    async with sessions() as session:
        account = await session.scalar(
            select(UserRow).where(UserRow.username == API_GATEWAY_SERVICE_ACCOUNT_USERNAME)
        )
        assert account is not None
        from control_plane.models import UserRoleRow

        session.add(UserRoleRow(user_id=account.user_id, role=Role.ADMINISTRATOR.value))
        await session.commit()
    await apply_api_gateway_service_account(deployment, sessions)
    async with sessions() as session:
        assert await roles_of_account(session, account.user_id) == {Role.ERROR_REPORT_SUBMITTER}


async def test_a_revoked_key_stops_the_start_with_the_next_step(sessions, tmp_path) -> None:
    deployment = _settings(tmp_path, "onprem-cp-___probe___-gateway")
    await apply_api_gateway_service_account(deployment, sessions)
    async with sessions() as session:
        key = await session.scalar(select(ControlPlaneApiKeyRow))
        assert key is not None
        from datetime import UTC, datetime

        key.revoked_at = datetime.now(UTC)
        await session.commit()
    with pytest.raises(ApiGatewayServiceAccountError, match="installer again"):
        await apply_api_gateway_service_account(deployment, sessions)


async def test_a_person_with_the_name_is_never_taken_over(sessions, tmp_path) -> None:
    async with sessions() as session:
        await store_account(session, API_GATEWAY_SERVICE_ACCOUNT_USERNAME, Role.OPERATOR)
        await session.commit()
    with pytest.raises(ApiGatewayServiceAccountError, match="a person's account"):
        await apply_api_gateway_service_account(
            _settings(tmp_path, "onprem-cp-___probe___-gateway"), sessions
        )


async def test_an_unreadable_digest_names_the_path(sessions, tmp_path) -> None:
    deployment = Settings.model_validate(
        {"API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE": str(tmp_path / "absent")}
    )
    with pytest.raises(ApiGatewayServiceAccountError, match="absent"):
        await apply_api_gateway_service_account(deployment, sessions)


async def test_nothing_is_applied_without_the_setting(sessions, tmp_path) -> None:
    assert await apply_api_gateway_service_account(_settings(tmp_path, None), sessions) is None
    assert await _keys(sessions) == []
