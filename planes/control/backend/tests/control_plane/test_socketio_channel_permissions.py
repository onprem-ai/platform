"""A Socket.IO subscription needs the read permission of its channel's data, checked
against the roles the socket's account holds at that moment."""

import uuid
from pathlib import Path
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module
from control_plane.permissions import Permission, Role
from tests.control_plane.accounts import store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


@pytest.fixture
async def sessions(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, session_factory = await create_sqlite_sessions(tmp_path / "channels.sqlite")
    monkeypatch.setattr(socketio_module, "session_factory", session_factory)
    yield session_factory
    await engine.dispose()


async def _connected_as(sessions, monkeypatch: pytest.MonkeyPatch, *roles: Role) -> str:
    """A socket whose session names a stored account holding ``roles``."""
    user_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "___probe___account", *roles, user_id=user_id)
        await session.commit()
    monkeypatch.setattr(
        socketio_module.socketio_server,
        "get_session",
        AsyncMock(return_value={"user_id": str(user_id)}),
    )
    return "socket-___probe___"


def test_every_channel_names_the_permission_it_needs() -> None:
    assert set(socketio_module.CHANNEL_PERMISSIONS) == set(socketio_module.SUPPORTED_CHANNELS)


@pytest.mark.asyncio
async def test_an_operator_is_refused_the_error_report_channel_with_the_permission_named(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    socket_id = await _connected_as(sessions, monkeypatch, Role.OPERATOR)
    enter_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)

    await socketio_module.subscribe(socket_id, socketio_module.ERROR_REPORT_INVENTORY_CHANNEL)

    enter_room.assert_not_awaited()
    (event, payload), kwargs = emit.await_args
    assert event == "subscription_refused"
    assert payload["channel"] == socketio_module.ERROR_REPORT_INVENTORY_CHANNEL
    assert Permission.ERROR_REPORTS_READ.value in payload["reason"]
    assert kwargs == {"to": socket_id}


@pytest.mark.asyncio
async def test_a_viewer_joins_the_error_report_channel(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    socket_id = await _connected_as(sessions, monkeypatch, Role.VIEWER)
    assert await socketio_module._socket_holds(socket_id, Permission.ERROR_REPORTS_READ)
    assert not await socketio_module._socket_holds(socket_id, Permission.SETTINGS_WRITE)


@pytest.mark.asyncio
async def test_a_role_taken_away_applies_to_the_next_subscription(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    from sqlalchemy import delete

    from control_plane.models import UserRoleRow

    socket_id = await _connected_as(sessions, monkeypatch, Role.VIEWER, Role.OPERATOR)
    assert await socketio_module._socket_holds(socket_id, Permission.AUDIT_LOG_READ)
    async with sessions() as session:
        await session.execute(delete(UserRoleRow).where(UserRoleRow.role == Role.VIEWER.value))
        await session.commit()
    assert not await socketio_module._socket_holds(socket_id, Permission.AUDIT_LOG_READ)


@pytest.mark.asyncio
async def test_a_channel_the_control_plane_does_not_carry_is_refused_with_a_report(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A page that subscribes to a channel this control plane does not carry is told so,
    the way a refused permission is, instead of waiting for a snapshot that never comes;
    the refusal names the error report the defect left, and the report names every
    channel the control plane does carry."""
    socket_id = await _connected_as(sessions, monkeypatch, Role.VIEWER)
    enter_room = AsyncMock()
    emit = AsyncMock()
    record = AsyncMock(return_value="01a14326-0000-7000-8000-___probe___01")
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)
    monkeypatch.setattr(socketio_module, "record_error_report", record)

    await socketio_module.subscribe(socket_id, "stats")

    enter_room.assert_not_awaited()
    (event, payload), kwargs = emit.await_args
    assert event == "subscription_refused"
    assert kwargs == {"to": socket_id}
    assert payload["channel"] == "stats"
    assert payload["error_report_id"] == "01a14326-0000-7000-8000-___probe___01"
    assert "01a14326-0000-7000-8000-___probe___01" in payload["reason"]
    assert "not something you did" in payload["reason"]
    reported = record.await_args.kwargs
    assert reported["error"].code == socketio_module.UNKNOWN_LIVE_CHANNEL_CODE
    for channel in socketio_module.SUPPORTED_CHANNELS:
        assert channel in reported["error"].message
    assert reported["error"].context == {"channel": "stats"}
    assert reported["authenticated_user_id"] is not None


@pytest.mark.asyncio
async def test_a_name_no_channel_could_have_is_refused_without_being_carried_along(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    socket_id = await _connected_as(sessions, monkeypatch, Role.VIEWER)
    emit = AsyncMock()
    record = AsyncMock(return_value="___probe___report")
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)
    monkeypatch.setattr(socketio_module, "record_error_report", record)

    await socketio_module.subscribe(socket_id, "x" * 10_000)

    (_event, payload), _kwargs = emit.await_args
    assert "x" * 100 not in payload["reason"]
    assert payload["channel"] == "a name of 10000 characters, longer than any channel's"
    assert "x" * 100 not in record.await_args.kwargs["error"].message


def test_every_carried_channel_name_fits_the_name_limit() -> None:
    assert all(
        len(channel) <= socketio_module.MAXIMUM_CHANNEL_NAME_CHARACTERS
        for channel in socketio_module.SUPPORTED_CHANNELS | {socketio_module.CONSOLE_LOG_STREAM_CHANNEL}
    )
