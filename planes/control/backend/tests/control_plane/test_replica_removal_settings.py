"""How long a removed replica's running requests may take to finish (GET and PUT
/api/config/replica-removal): bounded, audited, announced to every inference node, and
refused out of range with where to fix it."""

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

from control_plane import settings_api
from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow, ControlPlaneSettingsRow
from control_plane.permissions import Role
from control_plane.settings_api import config_router
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PATH = "/api/config/replica-removal"


@pytest.fixture
async def removal_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "settings.sqlite")
    inference_node_ids = [uuid.uuid4(), uuid.uuid4()]
    for inference_node_id in inference_node_ids:
        await add_connected_inference_node(session_factory, inference_node_id, display_name=f"gpu-{inference_node_id.hex[:4]}")
    announced: list[uuid.UUID] = []

    async def announce(_request, inference_node_id: uuid.UUID, **_kwargs) -> None:
        announced.append(inference_node_id)

    monkeypatch.setattr(settings_api, "announce_desired_state_change", announce)
    application = FastAPI()
    application.include_router(config_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    state = SimpleNamespace(user=account("___probe___admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()))
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: state.user
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield SimpleNamespace(
            client=client, sessions=session_factory, announced=announced, inference_node_ids=inference_node_ids
        )
    await database_engine.dispose()


@pytest.mark.asyncio
async def test_unset_uses_the_node_default(removal_api) -> None:
    response = await removal_api.client.get(PATH)
    assert response.status_code == 200
    assert response.json() == {
        "replica_removal_request_grace_seconds": None,
        "default_replica_removal_request_grace_seconds": 30,
        "maximum_replica_removal_request_grace_seconds": 600,
        "replica_removal_request_grace_seconds_sent_to_inference_nodes": 30,
    }


@pytest.mark.asyncio
async def test_a_grace_is_stored_audited_and_announced_to_every_node(removal_api) -> None:
    response = await removal_api.client.put(PATH, json={"replica_removal_request_grace_seconds": 120})
    assert response.status_code == 200, response.text
    assert response.json()["replica_removal_request_grace_seconds_sent_to_inference_nodes"] == 120
    async with removal_api.sessions() as session:
        row = await session.get(ControlPlaneSettingsRow, 1)
        audited = await session.scalar(
            select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "settings.replica-removal.update")
        )
    assert row.replica_removal_request_grace_seconds == 120
    assert audited is not None and audited.parameters == {"replica_removal_request_grace_seconds": 120}
    assert sorted(removal_api.announced, key=str) == sorted(removal_api.inference_node_ids, key=str)

    response = await removal_api.client.put(PATH, json={"replica_removal_request_grace_seconds": None})
    assert response.json()["replica_removal_request_grace_seconds_sent_to_inference_nodes"] == 30


@pytest.mark.asyncio
async def test_zero_means_no_wait(removal_api) -> None:
    response = await removal_api.client.put(PATH, json={"replica_removal_request_grace_seconds": 0})
    assert response.status_code == 200
    assert response.json()["replica_removal_request_grace_seconds_sent_to_inference_nodes"] == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("seconds", [-1, 601, 100_000])
async def test_a_grace_out_of_range_is_refused_with_the_range_and_where_to_fix_it(removal_api, seconds: int) -> None:
    response = await removal_api.client.put(PATH, json={"replica_removal_request_grace_seconds": seconds})
    assert response.status_code == 422
    text = json.dumps(response.json()["detail"])
    assert "from 0 to 600 seconds" in text
    assert "Network" in text and "Replica removal" in text
    assert removal_api.announced == []


@pytest.mark.asyncio
async def test_an_operator_reads_it_and_cannot_change_it(removal_api) -> None:
    removal_api.client._transport.app.dependency_overrides[require_user] = lambda: account(
        "___probe___operator", Role.OPERATOR, user_id=uuid.uuid4()
    )
    assert (await removal_api.client.get(PATH)).status_code == 200
    refused = await removal_api.client.put(PATH, json={"replica_removal_request_grace_seconds": 10})
    assert refused.status_code == 403
