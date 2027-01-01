"""When the API gateway sends a request again to another replica (GET and PUT
/api/config/api-gateway-retries): bounded, audited, readable by the API gateway's role,
and refused out of range with where to fix it."""

import json
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.api_gateway_database_role import API_GATEWAY_DATABASE_GRANTS
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow, ControlPlaneSettingsRow
from control_plane.permissions import Role
from control_plane.settings_api import config_router
from tests.control_plane.accounts import account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PATH = "/api/config/api-gateway-retries"
UNSET = {
    "api_gateway_retries_enabled": None,
    "api_gateway_retry_max_attempts": None,
    "api_gateway_retry_backoff_milliseconds": None,
}


@pytest.fixture
async def retries_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "settings.sqlite")
    application = FastAPI()
    application.include_router(config_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: account(
        "___probe___admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()
    )
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield SimpleNamespace(client=client, sessions=session_factory, app=application)
    await database_engine.dispose()


@pytest.mark.asyncio
async def test_unset_reads_the_defaults(retries_api) -> None:
    body = (await retries_api.client.get(PATH)).json()
    assert body["api_gateway_retries_enabled_read_by_api_gateway"] is True
    assert body["api_gateway_retry_max_attempts_read_by_api_gateway"] == 2
    assert body["api_gateway_retry_backoff_milliseconds_read_by_api_gateway"] == 0
    assert body["maximum_api_gateway_retry_max_attempts"] == 5


@pytest.mark.asyncio
async def test_values_are_stored_and_audited(retries_api) -> None:
    response = await retries_api.client.put(
        PATH,
        json={
            "api_gateway_retries_enabled": False,
            "api_gateway_retry_max_attempts": 3,
            "api_gateway_retry_backoff_milliseconds": 100,
        },
    )
    assert response.status_code == 200, response.text
    async with retries_api.sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        audited = await session.scalar(
            select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "settings.api-gateway-retries.update")
        )
    assert (row.api_gateway_retries_enabled, row.api_gateway_retry_max_attempts, row.api_gateway_retry_backoff_milliseconds) == (False, 3, 100)
    assert audited is not None
    reset = await retries_api.client.put(PATH, json=UNSET)
    assert reset.json()["api_gateway_retry_max_attempts_read_by_api_gateway"] == 2


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("field", "value", "range_text"),
    [
        ("api_gateway_retry_max_attempts", 0, "from 1 to 5"),
        ("api_gateway_retry_max_attempts", 6, "from 1 to 5"),
        ("api_gateway_retry_backoff_milliseconds", -1, "from 0 to 5000 milliseconds"),
        ("api_gateway_retry_backoff_milliseconds", 5001, "from 0 to 5000 milliseconds"),
    ],
)
async def test_values_out_of_range_are_refused_with_where_to_fix_them(retries_api, field, value, range_text) -> None:
    response = await retries_api.client.put(PATH, json={**UNSET, field: value})
    assert response.status_code == 422
    text = json.dumps(response.json()["detail"], ensure_ascii=False)
    assert range_text in text
    assert "Configuration → Network → Retry on another replica" in text


@pytest.mark.asyncio
async def test_a_field_left_out_keeps_its_stored_value(retries_api) -> None:
    await retries_api.client.put(PATH, json={"api_gateway_retry_max_attempts": 4})
    response = await retries_api.client.put(PATH, json={"api_gateway_retries_enabled": False})
    assert response.status_code == 200
    body = response.json()
    assert body["api_gateway_retry_max_attempts"] == 4
    assert body["api_gateway_retries_enabled"] is False


def test_the_api_gateway_role_may_read_exactly_these_settings() -> None:
    assert API_GATEWAY_DATABASE_GRANTS["control_plane_settings"] == (
        "api_gateway_retries_enabled",
        "api_gateway_retry_max_attempts",
        "api_gateway_retry_backoff_milliseconds",
        "api_gateway_stream_for_non_streaming_clients",
    )


@pytest.mark.asyncio
async def test_engine_streaming_is_explicit_persistent_and_audited(retries_api) -> None:
    path = "/api/config/api-gateway-streaming"
    field = "api_gateway_stream_for_non_streaming_clients"
    client = retries_api.client
    assert (await client.get(path)).json() == {field: False}
    for invalid in ({}, {field: None}, {field: "true"}, {field: True, "extra": 1}):
        assert (await client.put(path, json=invalid)).status_code == 422
    for value in (True, False):
        assert (await client.put(path, json={field: value})).json() == {field: value}
        assert (await client.get(path)).json() == {field: value}
    async with retries_api.sessions() as session:
        writes = await session.scalars(
            select(ControlPlaneAuditLogRow).where(
                ControlPlaneAuditLogRow.action == "settings.api-gateway-streaming.update"
            )
        )
        assert len(writes.all()) == 2
