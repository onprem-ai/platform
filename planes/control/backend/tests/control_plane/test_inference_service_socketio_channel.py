"""The one new real-time channel, on the one existing Socket.IO server.

The frontend connects only after authenticating, and the server refuses an unauthenticated
connection before any subscription is possible, so the channel needs no gate of its own
beyond being one of the supported channels.
"""

import asyncio
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module

#: Subscriptions here are called without a connection; see the fixture.
pytestmark = pytest.mark.usefixtures("socket_account_holds_every_permission")


def test_the_channel_is_supported_and_named_for_what_it_carries() -> None:
    assert socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL == "inference_service_inventory"
    assert (
        socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL in socketio_module.SUPPORTED_CHANNELS
    )
    # No second transport and no second name for one concept.
    assert "inference_service_replicas" not in socketio_module.SUPPORTED_CHANNELS
    assert not hasattr(socketio_module, "INFERENCE_SERVICE_REPLICA_INVENTORY_CHANNEL")


@pytest.mark.asyncio
async def test_subscribing_sends_an_immediate_complete_snapshot(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = socketio_module.InferenceServiceInventorySnapshot(
        generated_at=datetime(2026, 9, 6, 8, tzinfo=UTC), inference_nodes_by_id={}, routing_models_by_id={}
    )
    enter_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(
        socketio_module, "_build_inference_service_inventory", AsyncMock(return_value=inventory)
    )
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)

    await socketio_module.subscribe(
        "socket-1", socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL
    )

    enter_room.assert_awaited_once_with(
        "socket-1", socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL
    )
    emit.assert_awaited_once_with(
        socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL,
        inventory.model_dump(mode="json"),
        to="socket-1",
    )


@pytest.mark.asyncio
async def test_the_broadcaster_builds_nothing_without_subscribers(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    build_inventory = AsyncMock()
    monkeypatch.setattr(
        socketio_module.socketio_server.manager,
        "get_participants",
        lambda namespace, room: iter(()),
    )
    monkeypatch.setattr(
        socketio_module, "_build_inference_service_inventory", build_inventory
    )
    monkeypatch.setattr(
        socketio_module.asyncio, "sleep", AsyncMock(side_effect=asyncio.CancelledError)
    )

    with pytest.raises(asyncio.CancelledError):
        await socketio_module._broadcast_channel_forever(
            socketio_module.SNAPSHOT_CHANNELS[socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL]
        )

    build_inventory.assert_not_awaited()


@pytest.mark.asyncio
async def test_an_unknown_channel_is_refused_rather_than_subscribed(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The channel's former name joins no room; the refusal and its error report are
    tested in test_socketio_channel_permissions.py."""
    enter_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)
    monkeypatch.setattr(
        socketio_module.socketio_server, "get_session", AsyncMock(return_value={"user_id": None})
    )
    monkeypatch.setattr(socketio_module, "record_error_report", AsyncMock(return_value="___probe___"))
    await socketio_module.subscribe("socket-1", "inference_service_replicas")
    enter_room.assert_not_awaited()
    assert emit.await_args.args[0] == "subscription_refused"
