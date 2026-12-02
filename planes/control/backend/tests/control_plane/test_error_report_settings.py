"""Where the packages go and how many bytes are kept, for both planes (docs/architecture/error-reports.md, "Storage on the control plane")."""

import json
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace

import pytest
import uuid
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.error_reports.store import read_control_plane_package_cap_bytes
from control_plane.models import ControlPlaneSettingsRow
from control_plane.settings_api import config_router

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


@pytest.fixture
async def settings_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "settings.sqlite"
    )

    application = FastAPI()
    application.include_router(config_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin

    async with AsyncClient(
        transport=ASGITransport(app=application),
        base_url="http://test",
    ) as client:
        yield SimpleNamespace(client=client, sessions=session_factory)

    await database_engine.dispose()


@pytest.mark.asyncio
async def test_the_settings_round_trip_and_null_means_the_default(settings_api) -> None:
    empty = await settings_api.client.get("/api/config/error-reports")
    assert empty.status_code == 200
    assert empty.json() == {
        "error_report_package_cap_bytes": None,
        "inference_node_error_report_package_directory": None,
        "inference_node_error_report_package_cap_bytes": None,
    }

    stored = await settings_api.client.put(
        "/api/config/error-reports",
        json={
            "error_report_package_cap_bytes": 5 * (1 << 30),
            "inference_node_error_report_package_directory": "/srv/error-reports",
            "inference_node_error_report_package_cap_bytes": 1 << 30,
        },
    )
    assert stored.status_code == 200
    assert (await settings_api.client.get("/api/config/error-reports")).json() == stored.json()


@pytest.mark.asyncio
async def test_a_partial_put_keeps_the_fields_it_does_not_name(settings_api) -> None:
    """The Configuration page saves one section; it must not blank the other three."""
    await settings_api.client.put(
        "/api/config/error-reports",
        json={
            "error_report_package_cap_bytes": 5 * (1 << 30),
            "inference_node_error_report_package_directory": "/srv/node-error-reports",
            "inference_node_error_report_package_cap_bytes": 1 << 30,
        },
    )

    # Absent: keep what is stored.
    changed = await settings_api.client.put(
        "/api/config/error-reports", json={"error_report_package_cap_bytes": 9 * (1 << 30)}
    )
    assert changed.status_code == 200
    assert changed.json() == {
        "error_report_package_cap_bytes": 9 * (1 << 30),
        "inference_node_error_report_package_directory": "/srv/node-error-reports",
        "inference_node_error_report_package_cap_bytes": 1 << 30,
    }

    # Explicitly null: back to the default.
    reset = await settings_api.client.put(
        "/api/config/error-reports",
        json={"inference_node_error_report_package_directory": None},
    )
    assert reset.json()["inference_node_error_report_package_directory"] is None
    assert reset.json()["error_report_package_cap_bytes"] == 9 * (1 << 30)


@pytest.mark.asyncio
async def test_a_relative_directory_or_a_zero_cap_is_refused_with_a_sentence(
    settings_api,
) -> None:
    relative = await settings_api.client.put(
        "/api/config/error-reports",
        json={"inference_node_error_report_package_directory": "error-reports"},
    )
    assert relative.status_code == 422
    assert "absolute" in json.dumps(relative.json()["detail"])

    zero = await settings_api.client.put(
        "/api/config/error-reports", json={"error_report_package_cap_bytes": 0}
    )
    assert zero.status_code == 422


@pytest.mark.asyncio
async def test_the_control_plane_folder_can_no_longer_be_set(settings_api) -> None:
    """It is not a setting any more: the packages are in object storage."""
    response = await settings_api.client.put(
        "/api/config/error-reports",
        json={"error_report_package_directory": "/mnt/diagnostics"},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


@pytest.mark.asyncio
async def test_the_writer_reads_the_configured_cap(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "settings.sqlite")
    async with sessions() as session:
        session.add(
            ControlPlaneSettingsRow(
                singleton_key=1,
                timezone="UTC",
                api_gateway_public_base_url=None,
                error_report_package_cap_bytes=1234,
            )
        )
        await session.commit()
    async with sessions() as session:
        assert await read_control_plane_package_cap_bytes(session) == 1234
    await engine.dispose()
