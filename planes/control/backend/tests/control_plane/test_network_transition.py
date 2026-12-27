"""What still moves on a control-plane machine after a change of its addresses and ports,
as ``GET /api/config/network-settings`` tells it.

control_plane/network_transition.py, control_plane/network_settings_api.py.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane import network_settings_api
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.control_plane_address_change import retire_previous_endpoints_when_reached
from control_plane.control_plane_instances import set_control_plane_address_endpoint
from control_plane.database import get_session
from control_plane.inference_nodes import read_inference_nodes
from control_plane.models import (
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)
from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADDRESS = "192.0.2.10"
NEW_ADDRESS = "192.0.2.20"
THIS_MACHINE = "cp-b"


@pytest.fixture
async def sessions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    """A machine whose inference nodes connect to ADDRESS on port 443."""
    engine, session_factory = await create_sqlite_sessions(tmp_path / "transition.sqlite")
    monkeypatch.setattr(settings, "node_connect_address", ADDRESS)
    async with session_factory() as database_session:
        database_session.add(this_machine_row(hostname=THIS_MACHINE))
        await database_session.commit()
    await _announce(session_factory, ADDRESS)
    yield session_factory
    await engine.dispose()


@pytest.fixture
async def api(sessions) -> AsyncIterator[AsyncClient]:
    application = FastAPI()
    application.include_router(network_settings_api.network_settings_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with sessions() as database_session:
            yield database_session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="https://192.0.2.10:3443"
    ) as client:
        yield client


async def _announce(sessions, address: str) -> None:
    """The machine's heartbeat: the endpoint in effect beside the ones before."""
    async with sessions() as database_session:
        await set_control_plane_address_endpoint(database_session, address)
        await database_session.commit()


async def _retire(sessions, address: str) -> bool:
    async with sessions() as database_session:
        retired = await retire_previous_endpoints_when_reached(database_session, address)
        await database_session.commit()
        return retired


async def _machine_has(sessions, hostname: str = THIS_MACHINE, **columns) -> None:
    async with sessions() as database_session:
        row = (
            await database_session.scalars(
                select(ControlPlaneNodeRow).where(ControlPlaneNodeRow.hostname == hostname)
            )
        ).one()
        for name, value in columns.items():
            setattr(row, name, value)
        await database_session.commit()


async def _node(sessions, name: str) -> uuid.UUID:
    node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, node_id, display_name=name)
    return node_id


async def _checked(sessions, node_id: uuid.UUID, endpoint: str, error: str | None = None) -> None:
    async with sessions() as database_session:
        node = await database_session.get(InferenceNodeRow, node_id)
        assert node is not None
        node.management_connection = {
            "recovery_fallback": {
                "announced_endpoint_checks": [
                    {
                        "endpoint": endpoint,
                        "checked_at": datetime.now(UTC).isoformat(),
                        "error": None if error is None else {"code": "x", "message": error},
                    }
                ]
            }
        }
        await database_session.commit()


async def _connection_lost(sessions, node_id: uuid.UUID) -> None:
    async with sessions() as database_session:
        for row in await database_session.scalars(
            select(InferenceNodeSessionRow).where(
                InferenceNodeSessionRow.inference_node_id == node_id
            )
        ):
            row.ended_at = datetime.now(UTC)
            row.end_reason = "___probe___-connection-lost"
        await database_session.commit()


async def _transition(api: AsyncClient, hostname: str = THIS_MACHINE) -> dict | None:
    answer = await api.get("/api/config/network-settings")
    assert answer.status_code == 200, answer.text
    [machine] = [
        entry
        for entry in answer.json()["control_plane_machines"]
        if entry["hostname"] == hostname
    ]
    return machine["transition"]


async def _steps(api: AsyncClient, hostname: str = THIS_MACHINE) -> dict[str, dict]:
    transition = await _transition(api, hostname)
    assert transition is not None
    return {step["step"]: step for step in transition["steps"]}


@pytest.mark.asyncio
async def test_a_machine_where_nothing_moves_has_no_transition(api) -> None:
    assert await _transition(api) is None


@pytest.mark.asyncio
async def test_a_changed_port_is_followed_until_the_port_before_is_closed(
    api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    moved, offline = await _node(sessions, "gpu-a"), await _node(sessions, "gpu-b")
    monkeypatch.setattr(settings, "api_https_port", 8443)
    await _machine_has(sessions, api_https_port=8443, previous_node_connect_https_port=443)

    # The control plane has just started: its first heartbeat announces the new port.
    steps = await _steps(api)
    assert steps["move-inference-nodes"]["now"] == (
        f"inference nodes hear of {ADDRESS}:8443 within a minute"
    )
    assert steps["close-previous-node-port"]["state"] == "waiting"

    await _announce(sessions, ADDRESS)
    await _checked(sessions, moved, f"{ADDRESS}:8443")
    await _connection_lost(sessions, offline)
    steps = await _steps(api)
    assert list(steps) == ["move-inference-nodes", "close-previous-node-port"]
    move, close = steps.values()
    assert (move["state"], move["now"], move["target"]) == (
        "in-progress", f"1 of 2 inference nodes reach {ADDRESS}:8443", "2 of 2",
    )
    [waits_for] = move["waits_for"]
    assert waits_for.startswith("gpu-b: not connected since ")
    assert (move["ends_by"], move["what_to_do"]) == (None, None)
    assert (close["state"], close["now"], close["target"], close["waits_for"]) == (
        "waiting", "port 443 open, closes by itself 2 to 4 minutes after the last move", "port 443 closed",
        ["move-inference-nodes"],
    )

    await _checked(sessions, offline, f"{ADDRESS}:8443", error="connection timed out")
    assert (await _steps(api))["close-previous-node-port"]["now"] == "port 443 open"

    await _checked(sessions, offline, f"{ADDRESS}:8443")
    assert await _retire(sessions, ADDRESS) is True
    move, close = (await _steps(api)).values()
    assert (move["state"], move["now"], move["waits_for"]) == (
        "done", f"2 of 2 inference nodes reach {ADDRESS}:8443", [],
    )
    assert (close["state"], close["waits_for"], close["what_to_do"]) == ("in-progress", [], None)
    left = datetime.fromisoformat(close["ends_by"]) - datetime.now(UTC)
    assert timedelta(minutes=4) < left <= timedelta(minutes=5)

    # The time is over, and the machine still says that the port is open.
    async with sessions() as database_session:
        [row] = await database_session.scalars(
            select(ControlPlaneEndpointRow).where(ControlPlaneEndpointRow.enabled.is_(False))
        )
        row.updated_at = datetime.now(UTC) - timedelta(minutes=6)
        await database_session.commit()
    close = (await _steps(api))["close-previous-node-port"]
    assert close["state"] == "overdue"
    assert "sudo onprem-ai-ctl status on cp-b" in close["what_to_do"]

    await _machine_has(sessions, previous_node_connect_https_port=None)
    assert await _transition(api) is None


@pytest.mark.asyncio
async def test_a_node_that_cannot_move_is_named_with_its_reason_and_what_to_do(
    api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A changed address: no port closes at its end."""
    node = await _node(sessions, "gpu-a")
    monkeypatch.setattr(settings, "node_connect_address", NEW_ADDRESS)
    await _announce(sessions, NEW_ADDRESS)
    await _checked(sessions, node, f"{NEW_ADDRESS}:443", error="connection timed out")

    [move] = (await _steps(api)).values()
    assert move["now"] == f"0 of 1 inference nodes reach {NEW_ADDRESS}:443"
    assert move["waits_for"] == ["gpu-a: cannot reach the new endpoint: connection timed out"]
    assert f"connect --control-plane-addresses {NEW_ADDRESS}." in move["what_to_do"]
    assert "/api/config/inference-node-endpoints/finish-change" in move["what_to_do"]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("detected", "comes_back"),
    [
        ([NEW_ADDRESS], False),
        ([NEW_ADDRESS, ADDRESS], True),
        ([], True),
    ],
)
async def test_a_node_that_lost_the_address_it_knows_needs_a_command_on_its_machine(
    api, sessions, monkeypatch: pytest.MonkeyPatch, detected: list[str], comes_back: bool
) -> None:
    """It learns a new address only over one that it knows. So it comes back by itself while
    the machine still has the address before, and when nobody can say which it has."""
    node = await _node(sessions, "gpu-a")
    monkeypatch.setattr(settings, "node_connect_address", NEW_ADDRESS)
    await _announce(sessions, NEW_ADDRESS)
    await _connection_lost(sessions, node)
    await _machine_has(
        sessions,
        lan_address_detected=next(iter(detected), None),
        other_lan_addresses_detected=detected[1:],
    )

    [move] = (await _steps(api)).values()
    [reason] = move["waits_for"]
    assert "moves by itself when it connects again" in reason if comes_back else (
        f"{ADDRESS} is no address of this machine any more" in reason
    )
    command = f"sudo onprem-ai-node connect --control-plane-addresses {NEW_ADDRESS}."
    assert (move["what_to_do"] is None) is comes_back
    assert comes_back or command in move["what_to_do"]
    # The node's own status, on the Servers page and for agents, says the same.
    async with sessions() as database_session:
        [listed] = await read_inference_nodes(database_session)
    assert (command in listed.operator_connection_status.message) is not comes_back


@pytest.mark.asyncio
async def test_the_api_keeps_its_port_when_inference_nodes_get_one_of_their_own(
    api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    await _node(sessions, "gpu-a")
    monkeypatch.setattr(settings, "node_connect_https_port", 8444)
    await _announce(sessions, ADDRESS)
    await _machine_has(sessions, api_https_port=443, previous_node_connect_https_port=443)

    close = (await _steps(api))["close-previous-node-port"]
    assert (close["now"], close["target"]) == (
        "port 443 open for inference nodes too, closes by itself 2 to 4 minutes after the last move",
        "port 443 open for the API only",
    )


@pytest.mark.asyncio
async def test_the_web_uis_port_before_waits_for_a_person(api, sessions) -> None:
    await _machine_has(sessions, admin_https_port=9443, previous_admin_https_port=3443)

    [step] = (await _steps(api)).values()
    assert (step["step"], step["now"], step["target"]) == (
        "close-previous-web-ui-port", "port 3443 open beside port 9443", "port 3443 closed",
    )
    assert step["waits_for"] == ["a sign-in to the web UI on port 9443"]
    assert "with a browser" in step["what_to_do"]


@pytest.mark.asyncio
async def test_machines_are_changed_one_after_the_other(api, sessions) -> None:
    change_id, now = uuid.uuid4(), datetime.now(UTC)
    change = {
        "settings_change_id": change_id,
        "settings_change_requested_at": now,
        "settings_change_lines": ["API_ADDRESS=", "API_HTTPS_PORT=8443"],
    }
    async with sessions() as database_session:
        first = this_machine_row(lan_address_detected="192.0.2.30", hostname="cp-a")
        first.control_plane_node_id = uuid.uuid4()
        database_session.add(first)
        await database_session.commit()
    await _machine_has(sessions, "cp-a", settings_change_state="applying", **change)
    await _machine_has(sessions, settings_change_state="requested", **change)

    apply = (await _steps(api, "cp-a"))["apply-settings"]
    assert (apply["state"], apply["target"]) == (
        "in-progress", "API_ADDRESS=(default), API_HTTPS_PORT=8443",
    )
    assert apply["now"] == "the control plane restarts, away for about a minute"
    apply = (await _steps(api))["apply-settings"]
    assert (apply["state"], apply["waits_for"], apply["ends_by"]) == ("waiting", ["cp-a"], None)

    # The second machine's time begins when the first one ended.
    await _machine_has(
        sessions, "cp-a", settings_change_state="applied",
        settings_change_ended_at=now + timedelta(minutes=2),
    )
    apply = (await _steps(api))["apply-settings"]
    assert apply["state"] == "in-progress"
    assert datetime.fromisoformat(apply["ends_by"]) == now + timedelta(minutes=24)

    long_ago = now - timedelta(minutes=30)
    await _machine_has(sessions, "cp-a", settings_change_ended_at=long_ago)
    await _machine_has(sessions, settings_change_requested_at=long_ago)
    apply = (await _steps(api))["apply-settings"]
    assert apply["state"] == "overdue"
    assert "sudo onprem-ai-ctl status on cp-b" in apply["what_to_do"]
