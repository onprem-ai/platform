"""The error report channel, on the one existing Socket.IO server (docs/architecture/error-reports.md, "Operator surfaces")."""

import asyncio
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module

#: Subscriptions here are called without a connection; see the fixture.
pytestmark = pytest.mark.usefixtures("socket_account_holds_every_permission")


def test_the_channel_is_supported_and_named_for_what_it_carries() -> None:
    assert socketio_module.ERROR_REPORT_INVENTORY_CHANNEL == "error_report_inventory"
    assert socketio_module.ERROR_REPORT_INVENTORY_CHANNEL in socketio_module.SUPPORTED_CHANNELS
    # One concept, one name: no second channel for the same rows.
    assert "error_reports" not in socketio_module.SUPPORTED_CHANNELS


@pytest.mark.asyncio
async def test_subscribing_sends_an_immediate_complete_snapshot(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = socketio_module.ErrorReportInventorySnapshot(
        generated_at=datetime(2026, 9, 6, 8, tzinfo=UTC), error_reports=[]
    )
    enter_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(
        socketio_module, "_build_error_report_inventory", AsyncMock(return_value=inventory)
    )
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)

    await socketio_module.subscribe("socket-1", socketio_module.ERROR_REPORT_INVENTORY_CHANNEL)

    enter_room.assert_awaited_once_with(
        "socket-1", socketio_module.ERROR_REPORT_INVENTORY_CHANNEL
    )
    emit.assert_awaited_once_with(
        socketio_module.ERROR_REPORT_INVENTORY_CHANNEL,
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
    monkeypatch.setattr(socketio_module, "_build_error_report_inventory", build_inventory)
    monkeypatch.setattr(
        socketio_module.asyncio, "sleep", AsyncMock(side_effect=asyncio.CancelledError)
    )

    with pytest.raises(asyncio.CancelledError):
        await socketio_module._broadcast_channel_forever(
            socketio_module.SNAPSHOT_CHANNELS[socketio_module.ERROR_REPORT_INVENTORY_CHANNEL]
        )

    build_inventory.assert_not_awaited()
