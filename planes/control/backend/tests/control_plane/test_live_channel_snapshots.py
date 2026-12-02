"""The live channel snapshot commands: the channels' current payloads as reads.

The same builders the Socket.IO channels push from, behind the same session
gate every other control-plane route holds.
"""

import uuid
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest
from fastapi import status
from httpx import ASGITransport, AsyncClient

from control_plane import socketio_server as socketio_module
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role

LIST_PATH = "/api/v1/live-channels/list"
GET_PATH = "/api/v1/live-channels/get"


@pytest.fixture
async def live_channel_api(monkeypatch: pytest.MonkeyPatch, tmp_path):
    """The commands on the real application, behind a session, with the
    inference service channel's builder replaced so the payload is pinned
    without a database full of replicas."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "live-channels.sqlite")
    inventory = socketio_module.InferenceServiceInventorySnapshot(
        generated_at=datetime(2026, 9, 25, 18, tzinfo=UTC), inference_nodes_by_id={}, routing_models_by_id={}
    )
    monkeypatch.setattr(
        socketio_module,
        "_build_inference_service_inventory",
        AsyncMock(return_value=inventory),
    )

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.dependency_overrides[require_user] = lambda: operator

    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as http_client:
        yield http_client, inventory

    fastapi_app.dependency_overrides.clear()
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_commands_require_a_session(live_channel_api) -> None:
    http_client, _inventory = live_channel_api
    from control_plane.main import fastapi_app

    fastapi_app.dependency_overrides.pop(require_user)

    listed = await http_client.get(LIST_PATH)
    snapshot = await http_client.post(
        GET_PATH, json={"channel": socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL}
    )

    assert listed.status_code == status.HTTP_401_UNAUTHORIZED
    assert snapshot.status_code == status.HTTP_401_UNAUTHORIZED


@pytest.mark.asyncio
async def test_a_snapshot_answers_with_the_payload_the_channel_pushes(
    live_channel_api,
) -> None:
    """The read and the push come from the one builder, so the browser and
    every other consumer see the same thing: this is the whole point of the
    registry, and this test pins it end to end."""
    http_client, inventory = live_channel_api

    response = await http_client.post(
        GET_PATH, json={"channel": socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL}
    )

    assert response.status_code == status.HTTP_200_OK
    assert response.json() == {
        "channel": socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL,
        "description": socketio_module.SNAPSHOT_CHANNELS[
            socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL
        ].description,
        "payload": inventory.model_dump(mode="json"),
    }


@pytest.mark.asyncio
async def test_a_channel_with_nothing_to_say_answers_null_not_a_stand_in(
    live_channel_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The sparkline channel with no gateway publishing a window: the snapshot
    is None, and the answer carries the null the wire's absence convention
    defines, never an invented empty window."""
    http_client, _inventory = live_channel_api
    monkeypatch.setattr(
        socketio_module, "_build_api_gateway_sparklines", AsyncMock(return_value=None)
    )

    response = await http_client.post(
        GET_PATH, json={"channel": socketio_module.API_GATEWAY_SPARKLINES_CHANNEL}
    )

    assert response.status_code == status.HTTP_200_OK
    body = response.json()
    assert body["channel"] == socketio_module.API_GATEWAY_SPARKLINES_CHANNEL
    assert body["payload"] is None


@pytest.mark.asyncio
async def test_a_live_chart_read_takes_the_window_and_defaults_to_five_minutes(
    live_channel_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    http_client, _inventory = live_channel_api
    build = AsyncMock(return_value=None)
    monkeypatch.setattr(socketio_module, "_build_api_gateway_sparklines", build)

    picked = await http_client.post(
        GET_PATH,
        json={"channel": socketio_module.API_GATEWAY_SPARKLINES_CHANNEL, "window_minutes": 10},
    )
    unnamed = await http_client.post(
        GET_PATH, json={"channel": socketio_module.API_GATEWAY_SPARKLINES_CHANNEL}
    )

    assert picked.status_code == status.HTTP_200_OK
    assert unnamed.status_code == status.HTTP_200_OK
    assert [call.args[0].window_minutes for call in build.await_args_list] == [10, 5]


@pytest.mark.asyncio
async def test_a_window_the_chart_does_not_offer_is_refused_with_the_choices(
    live_channel_api,
) -> None:
    http_client, _inventory = live_channel_api

    response = await http_client.post(
        GET_PATH,
        json={"channel": socketio_module.INFERENCE_NODE_USAGE_HISTORY_CHANNEL, "window_minutes": 7},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_ENTITY
    assert "[3, 5, 10, 15]" in response.json()["detail"]


@pytest.mark.asyncio
async def test_a_window_on_a_channel_without_one_is_refused_with_the_reason(
    live_channel_api,
) -> None:
    http_client, _inventory = live_channel_api

    response = await http_client.post(
        GET_PATH,
        json={"channel": socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL, "window_minutes": 5},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_ENTITY
    detail = response.json()["detail"]
    assert "no time window" in detail
    assert socketio_module.API_GATEWAY_SPARKLINES_CHANNEL in detail


@pytest.mark.asyncio
async def test_the_list_answers_the_honest_inventory(live_channel_api) -> None:
    """Every supported channel appears once, with its description and whether
    a read answers for it: the event-only channels are listed as such, not
    hidden, so a consumer of the list knows the whole surface."""
    http_client, _inventory = live_channel_api

    response = await http_client.get(LIST_PATH)

    assert response.status_code == status.HTTP_200_OK
    listed = {entry["channel"]: entry for entry in response.json()}
    assert set(listed) == set(socketio_module.SUPPORTED_CHANNELS)
    for name, channel in socketio_module.SNAPSHOT_CHANNELS.items():
        assert listed[name]["snapshot"] is True
        assert listed[name]["description"] == channel.description
    # The live chart channels list the windows they offer; every other one, none.
    # The APIs page opens on 5 minutes, the Servers page on 15.
    for name, default_window_minutes in (
        (socketio_module.API_GATEWAY_SPARKLINES_CHANNEL, 5),
        (socketio_module.INFERENCE_NODE_USAGE_HISTORY_CHANNEL, 15),
    ):
        assert listed[name]["window_minutes_choices"] == [3, 5, 10, 15]
        assert listed[name]["default_window_minutes"] == default_window_minutes
    assert listed[socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL]["window_minutes_choices"] is None
    for name, entry in listed.items():
        if name in socketio_module.SNAPSHOT_CHANNELS:
            continue
        # The event-only channels are listed with their own descriptions,
        # not hidden and not description-less: a consumer of the list knows
        # what every channel carries.
        assert entry["snapshot"] is False
        assert isinstance(entry["description"], str) and entry["description"] != ""


@pytest.mark.asyncio
async def test_an_event_only_channel_is_refused_with_the_reason(
    live_channel_api,
) -> None:
    http_client, _inventory = live_channel_api

    response = await http_client.post(
        GET_PATH, json={"channel": socketio_module.DOCKER_CONTAINER_VERIFICATION_CHANNEL}
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_ENTITY
    detail = response.json()["detail"]
    assert socketio_module.DOCKER_CONTAINER_VERIFICATION_CHANNEL in detail
    # The reason names the channels a read does answer for, so the caller
    # knows what to ask instead of guessing.
    assert socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL in detail


@pytest.mark.asyncio
async def test_an_unknown_channel_is_refused_with_the_carried_channels(
    live_channel_api,
) -> None:
    http_client, _inventory = live_channel_api

    response = await http_client.post(GET_PATH, json={"channel": "replica_metrics"})

    assert response.status_code == status.HTTP_404_NOT_FOUND
    detail = response.json()["detail"]
    assert "replica_metrics" in detail
    assert socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL in detail


def test_the_registry_is_the_honest_inventory_of_live_channels() -> None:
    """The supported set is derived from what registered, never a second
    list to keep in step: every supported channel is a snapshot channel or
    an event-only channel; every snapshot channel names its heartbeat or
    is pushed on change only; every event-only channel carries its
    description; and the per-stream console log channel -- a replay of one
    stream, not a state to read -- is an event-only channel, not a snapshot
    one."""
    assert socketio_module.SUPPORTED_CHANNELS == (
        frozenset(socketio_module.SNAPSHOT_CHANNELS)
        | frozenset(socketio_module.EVENT_CHANNELS)
    )
    for channel in socketio_module.SNAPSHOT_CHANNELS.values():
        assert channel.description != ""
        assert channel.interval is not None or channel.name == (
            socketio_module.MODEL_CATALOG_INVENTORY_CHANNEL
        )
    for description in socketio_module.EVENT_CHANNELS.values():
        assert description != ""
    assert (
        socketio_module.CONSOLE_LOG_STREAM_CHANNEL not in socketio_module.SNAPSHOT_CHANNELS
    )
    # The pushes and the reads answer with the same payload shape: the wire
    # conversion is one function, not one per consumer.
    model = socketio_module.InferenceServiceInventorySnapshot(
        generated_at=datetime(2026, 9, 25, 18, tzinfo=UTC), inference_nodes_by_id={}, routing_models_by_id={}
    )
    assert socketio_module.wire_payload_of(model) == model.model_dump(mode="json")
    assert socketio_module.wire_payload_of({"model_catalogs": []}) == {
        "model_catalogs": []
    }
