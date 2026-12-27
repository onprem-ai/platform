"""Changing the control-plane address for inference nodes without losing a node.

A changed address gets its endpoint row beside the one the inference nodes use; that one
stays enabled (announced, and named by the edge certificates) until every inference node
that is not removed, connected or not, reports in its snapshots a passed check of the new
endpoint. Then the previous rows are retired and the topology revision advances. With no
inference node there is nobody to wait for, and the previous rows are retired at once.

control_plane/control_plane_address_change.py, control_plane/control_plane_instances.py,
control_plane/edge_certificate_writer.py (read_edge_addresses), control_plane/
inference_nodes.py (recovery_fallback_to_storage), control_plane/settings_api.py.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from unittest.mock import AsyncMock

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.certificate_authority import ensure_root
from control_plane.config import settings
from control_plane.control_plane_address_change import (
    NewEndpointCheck,
    inference_nodes_waiting_for,
    node_endpoint,
    read_address_change,
    retire_previous_endpoints_when_reached,
)
from control_plane.control_plane_instances import (
    ControlPlaneInstanceRegistry,
    set_control_plane_address_endpoint,
)
from control_plane.database import get_session
from control_plane.edge_certificate_writer import (
    EDGE_INFERENCE_API_ENDPOINT,
    api_port_takes_inference_nodes,
    edge_subject_alternative_names,
    read_edge_addresses,
)
from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneTopologyRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)
from control_plane.permissions import Role
from control_plane.previous_node_connect_port import (
    OPEN_AFTER_RETIREMENT,
    previous_node_connect_port,
)
from control_plane.settings_api import config_router
from control_plane.stored_moments import as_utc
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    inference_node_row,
)
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

OLD_ADDRESS = "192.0.2.10"
NEW_ADDRESS = "192.0.2.20"
OLD_ENDPOINT = f"{OLD_ADDRESS}:443"
NEW_ENDPOINT = f"{NEW_ADDRESS}:443"


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator:
    engine, session_factory = await create_sqlite_sessions(tmp_path / "address-change.sqlite")
    yield session_factory
    await engine.dispose()


async def _register_this_machine(session_factory) -> None:
    async with session_factory() as database_session:
        if await database_session.get(ControlPlaneNodeRow, settings.control_plane_node_id) is None:
            database_session.add(this_machine_row())
            await database_session.commit()


async def _set_endpoint(session_factory, address: str) -> None:
    async with session_factory() as database_session:
        await set_control_plane_address_endpoint(database_session, address)
        await database_session.commit()


async def _change_address(session_factory) -> None:
    """This machine announced OLD_ADDRESS; the address in effect moves to NEW_ADDRESS."""
    await _register_this_machine(session_factory)
    await _set_endpoint(session_factory, OLD_ADDRESS)
    await _set_endpoint(session_factory, NEW_ADDRESS)


async def _endpoints(session_factory) -> dict[str, bool]:
    async with session_factory() as database_session:
        rows = await database_session.scalars(select(ControlPlaneEndpointRow))
        return {row.management_address: row.enabled for row in rows}


async def _topology_revision(session_factory) -> int:
    async with session_factory() as database_session:
        topology = await database_session.get(ControlPlaneTopologyRow, 1)
        assert topology is not None
        return topology.topology_revision


_CHECKED_AT = "2026-10-20T09:40:58+00:00"
_CERTIFICATE_REASON = (
    "tls: failed to verify certificate: x509: certificate is valid for 192.0.2.10, "
    "not 192.0.2.20"
)


async def _report_checks(
    session_factory,
    inference_node_id: uuid.UUID,
    passed: list[str],
    failed: dict[str, str] | None = None,
    checked_at: str | None = None,
) -> None:
    """Store the announced endpoint checks the node's snapshot reported, as the snapshot
    ingest stores them: ``passed`` endpoints with no error, ``failed`` with their reason.
    A passed check is stamped now unless ``checked_at`` says otherwise: only a check after
    the change started counts."""
    passed_at = checked_at or datetime.now(UTC).isoformat()
    checks = [
        {"endpoint": endpoint, "checked_at": passed_at, "error": None} for endpoint in passed
    ] + [
        {
            "endpoint": endpoint,
            "checked_at": _CHECKED_AT,
            "error": {"code": "announced-endpoint-unreachable", "message": reason},
        }
        for endpoint, reason in (failed or {}).items()
    ]
    async with session_factory() as database_session:
        inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
        assert inference_node is not None
        inference_node.management_connection = {
            "kind": "CONNECTION_KIND_MANAGEMENT",
            "phase": "CONNECTION_PHASE_CONNECTED",
            "endpoint": f"grpcs://{OLD_ENDPOINT}",
            "recovery_fallback": {
                "through_recovery_endpoint": False,
                "announced_endpoint_checks": sorted(checks, key=lambda check: check["endpoint"]),
                "unreachable_announced_endpoints": [],
                "unreachable_since": None,
            },
        }
        await database_session.commit()


async def _disconnect(session_factory, inference_node_id: uuid.UUID) -> datetime:
    """End the node's session as a connection loss does; answers its last contact."""
    async with session_factory() as database_session:
        rows = (
            await database_session.scalars(
                select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_id == inference_node_id
                )
            )
        ).all()
        ended_at = datetime.now(UTC)
        for row in rows:
            row.ended_at = ended_at
            row.end_reason = "___probe___-connection-lost"
        last_contact_at = rows[0].lease_renewed_at
        await database_session.commit()
    return last_contact_at if last_contact_at.tzinfo else last_contact_at.replace(tzinfo=UTC)


async def _retire(session_factory, address: str) -> bool:
    async with session_factory() as database_session:
        retired = await retire_previous_endpoints_when_reached(database_session, address)
        await database_session.commit()
        return retired


async def _previous_port(session_factory, port: int):
    return await previous_node_connect_port(session_factory, port)


async def _announced(session_factory) -> dict[tuple[str, int], bool]:
    async with session_factory() as database_session:
        rows = await database_session.scalars(select(ControlPlaneEndpointRow))
        return {(row.management_address, row.management_port): row.enabled for row in rows}


async def _api_port_takes_inference_nodes(session_factory) -> bool:
    async with session_factory() as database_session:
        return await api_port_takes_inference_nodes(database_session)


@pytest.mark.asyncio
async def test_a_changed_port_is_announced_beside_the_one_before_until_every_node_moved(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Inference nodes get a port of their own: the API port stays announced, and takes
    their connections, until every one of them reached the new port."""
    monkeypatch.setattr(settings, "node_connect_address", OLD_ADDRESS)
    connected = uuid.uuid4()
    offline = uuid.uuid4()
    await add_connected_inference_node(sessions, connected, display_name="gpu-a")
    await add_connected_inference_node(sessions, offline, display_name="gpu-offline")
    last_contact_at = await _disconnect(sessions, offline)
    await _register_this_machine(sessions)
    await _set_endpoint(sessions, OLD_ADDRESS)
    assert await _api_port_takes_inference_nodes(sessions) is True

    monkeypatch.setattr(settings, "node_connect_https_port", 8444)
    await _set_endpoint(sessions, OLD_ADDRESS)
    assert await _announced(sessions) == {(OLD_ADDRESS, 443): True, (OLD_ADDRESS, 8444): True}
    assert await _api_port_takes_inference_nodes(sessions) is True

    await _report_checks(sessions, connected, [f"{OLD_ADDRESS}:8444", OLD_ENDPOINT])
    assert await _retire(sessions, OLD_ADDRESS) is False
    answer = await _previous_port(sessions, 443)
    assert (answer.announced, answer.can_be_closed) == (True, False)
    assert answer.address_change is not None
    assert answer.address_change.new_endpoint == f"{OLD_ADDRESS}:8444"
    [waiting] = answer.address_change.waiting_for_inference_nodes
    assert (waiting.display_name, waiting.connection_status) == ("gpu-offline", "disconnected")
    assert waiting.last_contact_at == last_contact_at

    await _report_checks(sessions, offline, [f"{OLD_ADDRESS}:8444"])
    assert await _retire(sessions, OLD_ADDRESS) is True
    assert await _announced(sessions) == {(OLD_ADDRESS, 443): False, (OLD_ADDRESS, 8444): True}
    assert await _api_port_takes_inference_nodes(sessions) is False


@pytest.mark.asyncio
async def test_a_previous_port_closes_only_when_the_nodes_had_time_to_leave_it(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A node moves its connections off a retired port at its next check round, so the
    port stays open for a while after its retirement."""
    monkeypatch.setattr(settings, "node_connect_address", OLD_ADDRESS)
    await _register_this_machine(sessions)
    await _set_endpoint(sessions, OLD_ADDRESS)
    monkeypatch.setattr(settings, "api_https_port", 8443)
    await _set_endpoint(sessions, OLD_ADDRESS)
    assert await _retire(sessions, OLD_ADDRESS) is True

    just_retired = await _previous_port(sessions, 443)
    assert (just_retired.can_be_closed, just_retired.address_change) == (False, None)
    assert just_retired.announced is False

    async with sessions() as database_session:
        row = (
            await database_session.scalars(
                select(ControlPlaneEndpointRow).where(
                    ControlPlaneEndpointRow.management_port == 443
                )
            )
        ).one()
        row.updated_at = datetime.now(UTC) - OPEN_AFTER_RETIREMENT - timedelta(seconds=5)
        await database_session.commit()
    assert (await _previous_port(sessions, 443)).can_be_closed is True
    # A port nothing ever announced has nobody to wait for.
    assert (await _previous_port(sessions, 9443)).can_be_closed is True


@pytest.mark.asyncio
async def test_going_back_to_the_previous_port_ends_the_change_the_other_way_round(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "node_connect_address", OLD_ADDRESS)
    connected = uuid.uuid4()
    await add_connected_inference_node(sessions, connected, display_name="gpu-a")
    await _register_this_machine(sessions)
    await _set_endpoint(sessions, OLD_ADDRESS)
    monkeypatch.setattr(settings, "node_connect_https_port", 8444)
    await _set_endpoint(sessions, OLD_ADDRESS)
    await _report_checks(sessions, connected, [OLD_ENDPOINT])

    monkeypatch.setattr(settings, "node_connect_https_port", None)
    await _set_endpoint(sessions, OLD_ADDRESS)
    change = await _address_change(sessions, OLD_ADDRESS)
    assert change is not None
    assert change.new_endpoint == OLD_ENDPOINT
    assert change.previous_endpoints == [f"{OLD_ADDRESS}:8444"]
    assert change.waiting_for_inference_nodes == []
    assert await _retire(sessions, OLD_ADDRESS) is True
    assert await _announced(sessions) == {(OLD_ADDRESS, 443): True, (OLD_ADDRESS, 8444): False}


async def _address_change(session_factory, address: str | None):
    async with session_factory() as database_session:
        return await read_address_change(database_session, address)


@pytest.mark.asyncio
async def test_changing_the_address_keeps_the_old_row_and_names_the_nodes_still_to_confirm(
    sessions,
) -> None:
    first = uuid.uuid4()
    second = uuid.uuid4()
    await add_connected_inference_node(sessions, first, display_name="gpu-a")
    await add_connected_inference_node(sessions, second, display_name="gpu-b")
    await _report_checks(
        sessions, first, [OLD_ENDPOINT], failed={NEW_ENDPOINT: _CERTIFICATE_REASON}
    )

    await _change_address(sessions)

    assert await _endpoints(sessions) == {OLD_ADDRESS: True, NEW_ADDRESS: True}
    change = await _address_change(sessions, NEW_ADDRESS)
    assert change is not None
    assert change.new_endpoint == NEW_ENDPOINT
    assert change.previous_endpoints == [OLD_ENDPOINT]
    # When the new address was announced beside the previous one: its row's enabling.
    async with sessions() as database_session:
        new_row_enabled_at = await database_session.scalar(
            select(ControlPlaneEndpointRow.updated_at).where(
                ControlPlaneEndpointRow.management_address == NEW_ADDRESS
            )
        )
    assert change.started_at == as_utc(new_row_enabled_at)
    [gpu_a, gpu_b] = change.waiting_for_inference_nodes
    assert gpu_a.inference_node_id == first
    assert gpu_a.display_name == "gpu-a"
    assert gpu_a.connection_status == "connected"
    assert gpu_a.last_contact_at is not None
    # A failed check carries the node's complete reason and when it ran.
    assert gpu_a.new_endpoint_check == NewEndpointCheck(
        checked_at=datetime.fromisoformat(_CHECKED_AT), failure_reason=_CERTIFICATE_REASON
    )
    assert gpu_a.reachable_endpoints == [OLD_ENDPOINT]
    # A node that has reported no check yet is waited for, with no check and no list
    # (null, not empty): "not checked yet" is told apart from "failed" and from
    # "reached nothing".
    assert gpu_b.display_name == "gpu-b"
    assert gpu_b.connection_status == "connected"
    assert gpu_b.new_endpoint_check is None
    assert gpu_b.reachable_endpoints is None


@pytest.mark.asyncio
async def test_a_node_that_is_offline_is_waited_for_with_its_last_contact(sessions) -> None:
    connected = uuid.uuid4()
    offline = uuid.uuid4()
    await add_connected_inference_node(sessions, connected, display_name="gpu-connected")
    await add_connected_inference_node(sessions, offline, display_name="gpu-offline")
    last_contact_at = await _disconnect(sessions, offline)
    async with sessions() as database_session:
        database_session.add(inference_node_row(uuid.uuid4(), display_name="gpu-never"))
        database_session.add(
            inference_node_row(
                uuid.uuid4(), display_name="gpu-removed", administrative_state="removed"
            )
        )
        await database_session.commit()
    await _change_address(sessions)
    await _report_checks(sessions, connected, [NEW_ENDPOINT, OLD_ENDPOINT])

    async with sessions() as database_session:
        database_current_time = await database_session.scalar(select(func.now()))
        assert database_current_time is not None
        change = await read_address_change(database_session, NEW_ADDRESS)
        assert change is not None
        waiting = await inference_nodes_waiting_for(
            database_session, NEW_ENDPOINT, change.started_at, database_current_time
        )

    # The connected node passed its check; a removed node is never waited for.
    assert [node.display_name for node in waiting] == ["gpu-never", "gpu-offline"]
    never, offline_node = waiting
    assert never.connection_status == "lost"
    assert never.last_contact_at is None
    assert offline_node.connection_status == "disconnected"
    assert offline_node.last_contact_at == last_contact_at
    assert offline_node.new_endpoint_check is None
    # An offline node holds the previous address.
    assert await _retire(sessions, NEW_ADDRESS) is False
    assert await _endpoints(sessions) == {OLD_ADDRESS: True, NEW_ADDRESS: True}


@pytest.mark.asyncio
async def test_removing_the_last_waiting_node_ends_the_wait(sessions) -> None:
    offline = uuid.uuid4()
    await add_connected_inference_node(sessions, offline, display_name="gpu-offline")
    await _disconnect(sessions, offline)
    await _change_address(sessions)
    assert await _retire(sessions, NEW_ADDRESS) is False

    async with sessions() as database_session:
        inference_node = await database_session.get(InferenceNodeRow, offline)
        assert inference_node is not None
        inference_node.administrative_state = "removed"
        await database_session.commit()

    assert await _retire(sessions, NEW_ADDRESS) is True
    assert await _endpoints(sessions) == {OLD_ADDRESS: False, NEW_ADDRESS: True}


@pytest.mark.asyncio
async def test_the_old_rows_are_retired_once_every_connected_node_reaches_the_new_endpoint(
    sessions,
) -> None:
    first = uuid.uuid4()
    second = uuid.uuid4()
    await add_connected_inference_node(sessions, first, display_name="gpu-a")
    await add_connected_inference_node(sessions, second, display_name="gpu-b")
    await _change_address(sessions)
    revision_during_change = await _topology_revision(sessions)

    # One node reaches the new endpoint, the other does not yet: nothing is retired.
    await _report_checks(sessions, first, [NEW_ENDPOINT, OLD_ENDPOINT])
    # A failed check does not count as reached.
    await _report_checks(sessions, second, [OLD_ENDPOINT], failed={NEW_ENDPOINT: "refused"})
    assert await _retire(sessions, NEW_ADDRESS) is False
    assert await _endpoints(sessions) == {OLD_ADDRESS: True, NEW_ADDRESS: True}
    assert await _topology_revision(sessions) == revision_during_change
    change = await _address_change(sessions, NEW_ADDRESS)
    assert change is not None
    assert [node.display_name for node in change.waiting_for_inference_nodes] == ["gpu-b"]

    await _report_checks(sessions, second, [NEW_ENDPOINT])
    assert await _retire(sessions, NEW_ADDRESS) is True

    assert await _endpoints(sessions) == {OLD_ADDRESS: False, NEW_ADDRESS: True}
    assert await _topology_revision(sessions) == revision_during_change + 1
    assert await _address_change(sessions, NEW_ADDRESS) is None
    # Nothing left to retire: a later heartbeat changes nothing.
    assert await _retire(sessions, NEW_ADDRESS) is False
    assert await _topology_revision(sessions) == revision_during_change + 1


@pytest.mark.asyncio
async def test_with_no_inference_node_the_old_rows_are_retired_at_once(sessions) -> None:
    await _change_address(sessions)
    revision_during_change = await _topology_revision(sessions)

    assert await _retire(sessions, NEW_ADDRESS) is True

    assert await _endpoints(sessions) == {OLD_ADDRESS: False, NEW_ADDRESS: True}
    assert await _topology_revision(sessions) == revision_during_change + 1


@pytest.mark.asyncio
async def test_the_endpoint_is_spelled_as_inference_nodes_report_it(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    """host:port, the port always named (443 included) and an IPv6 address unbracketed,
    so the control plane's endpoint and a node's report compare as text."""
    assert node_endpoint("192.0.2.20", 443) == "192.0.2.20:443"
    assert node_endpoint("fd00::5", 8444) == "fd00::5:8444"
    assert node_endpoint("cp.example.test", 443) == "cp.example.test:443"

    connected = uuid.uuid4()
    await add_connected_inference_node(sessions, connected)
    await _change_address(sessions)
    # A report without the port names another spelling: the node is still waited for.
    await _report_checks(sessions, connected, [NEW_ADDRESS])
    change = await _address_change(sessions, NEW_ADDRESS)
    assert change is not None
    assert change.new_endpoint == NEW_ENDPOINT
    assert len(change.waiting_for_inference_nodes) == 1

    await _report_checks(sessions, connected, [NEW_ENDPOINT])
    assert await _address_change(sessions, NEW_ADDRESS) is not None
    assert await _retire(sessions, NEW_ADDRESS) is True

    # Another inference port is named in the endpoint.
    monkeypatch.setattr(settings, "api_https_port", 8444)
    await _set_endpoint(sessions, "fd00::5")
    change = await _address_change(sessions, "fd00::5")
    assert change is not None
    assert change.new_endpoint == "fd00::5:8444"


@pytest.mark.asyncio
async def test_the_edge_certificate_names_both_addresses_during_the_change_and_then_the_new_one(
    sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "node_connect_address", NEW_ADDRESS)
    connected = uuid.uuid4()
    await add_connected_inference_node(sessions, connected)
    await _change_address(sessions)

    async with sessions() as database_session:
        during = await read_edge_addresses(database_session, [])
    assert during.control_plane_address == NEW_ADDRESS
    assert during.announced_control_plane_addresses == [OLD_ADDRESS, NEW_ADDRESS]
    names = edge_subject_alternative_names(EDGE_INFERENCE_API_ENDPOINT, during)
    assert OLD_ADDRESS in names
    assert NEW_ADDRESS in names

    await _report_checks(sessions, connected, [NEW_ENDPOINT])
    assert await _retire(sessions, NEW_ADDRESS) is True

    async with sessions() as database_session:
        after = await read_edge_addresses(database_session, [])
    assert after.announced_control_plane_addresses == [NEW_ADDRESS]
    names = edge_subject_alternative_names(EDGE_INFERENCE_API_ENDPOINT, after)
    assert NEW_ADDRESS in names
    assert OLD_ADDRESS not in names


@pytest.mark.asyncio
async def test_the_snapshot_ingest_stores_the_announced_endpoint_checks(sessions) -> None:
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    management = pb.ConnectionStatus(
        kind=pb.CONNECTION_KIND_MANAGEMENT,
        phase=pb.CONNECTION_PHASE_CONNECTED,
        endpoint=f"grpcs://{OLD_ENDPOINT}",
    )
    management.changed_at.GetCurrentTime()
    checked_at = datetime.now(UTC).replace(microsecond=0)
    failed = pb.AnnouncedControlPlaneEndpointCheck(
        endpoint=NEW_ENDPOINT,
        error=pb.ErrorDetail(code="announced-endpoint-unreachable", message=_CERTIFICATE_REASON),
    )
    failed.checked_at.FromDatetime(checked_at)
    passed = pb.AnnouncedControlPlaneEndpointCheck(endpoint=OLD_ENDPOINT)
    passed.checked_at.FromDatetime(checked_at)
    snapshot = pb.NodeSnapshot(
        snapshot_id="___probe___-snapshot",
        inference_node_id=str(inference_node_id),
        connections=[management],
        announced_control_plane_endpoint_checks=[failed, passed],
    )

    await InferenceNodeRegistry(sessions).record_snapshot(snapshot, session_id)

    async with sessions() as database_session:
        inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
        assert inference_node is not None
        assert inference_node.management_connection is not None
        fallback = inference_node.management_connection["recovery_fallback"]
    # Sorted by endpoint, the reason kept complete, a passed check without an error.
    assert fallback["announced_endpoint_checks"] == [
        {"endpoint": OLD_ENDPOINT, "checked_at": checked_at.isoformat(), "error": None},
        {
            "endpoint": NEW_ENDPOINT,
            "checked_at": checked_at.isoformat(),
            "error": {
                "code": "announced-endpoint-unreachable",
                "message": _CERTIFICATE_REASON,
            },
        },
    ]


def _machine(payload: dict) -> dict:
    """This machine's entry in the endpoints view."""
    return next(
        machine
        for machine in payload["control_plane_machines"]
        if machine["control_plane_node_id"] == str(settings.control_plane_node_id)
    )


@pytest.fixture
async def endpoints_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, sessions):
    encryption_key = tmp_path / "config-encryption-key"
    encryption_key.write_text("___probe___-config-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_key))
    await ensure_root(sessions)
    async with sessions() as database_session:
        database_session.add(this_machine_row())
        await database_session.commit()
    application = FastAPI()
    application.include_router(config_router)
    application.state.control_plane_notification_bus = AsyncMock()

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with sessions() as database_session:
            yield database_session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        yield client


async def _start_with_address(
    session_factory, monkeypatch: pytest.MonkeyPatch, address: str
) -> None:
    """One start of this machine's control plane with ``address`` as the
    NODE_CONNECT_ADDRESS of its config file: a new process on the same machine."""
    monkeypatch.setattr(settings, "node_connect_address", address)
    monkeypatch.setattr(settings, "cp_backend_instance_id", uuid.uuid4())
    await ControlPlaneInstanceRegistry(session_factory).register_cp_backend_instance()


@pytest.mark.asyncio
async def test_the_endpoints_view_answers_the_address_change_with_the_waiting_nodes(
    endpoints_api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    connected = uuid.uuid4()
    await add_connected_inference_node(sessions, connected, display_name="gpu-a")
    await _start_with_address(sessions, monkeypatch, OLD_ADDRESS)
    before = (await endpoints_api.get("/api/config/inference-node-endpoints")).json()
    # Only the address in effect is announced: no change in progress.
    assert _machine(before)["address_change"] is None
    assert _machine(before)["control_plane_endpoint"] == OLD_ENDPOINT

    await _start_with_address(sessions, monkeypatch, NEW_ADDRESS)

    # The start does not retire the address the connected node uses.
    assert await _endpoints(sessions) == {OLD_ADDRESS: True, NEW_ADDRESS: True}
    read = await endpoints_api.get("/api/config/inference-node-endpoints")
    assert _machine(read.json())["control_plane_endpoint"] == NEW_ENDPOINT
    address_change = _machine(read.json())["address_change"]
    assert address_change["new_endpoint"] == NEW_ENDPOINT
    assert address_change["previous_endpoints"] == [OLD_ENDPOINT]
    [waiting] = address_change["waiting_for_inference_nodes"]
    assert waiting["inference_node_id"] == str(connected)
    assert waiting["display_name"] == "gpu-a"
    assert waiting["connection_status"] == "connected"
    assert waiting["last_contact_at"] is not None
    assert waiting["new_endpoint_check"] is None
    assert waiting["reachable_endpoints"] is None
    assert address_change["started_at"] is not None

    await _report_checks(sessions, connected, [NEW_ENDPOINT, OLD_ENDPOINT])
    await _retire(sessions, NEW_ADDRESS)
    assert _machine((await endpoints_api.get("/api/config/inference-node-endpoints")).json())[
        "address_change"
    ] is None


@pytest.mark.asyncio
async def test_with_no_inference_node_the_first_heartbeat_retires_the_previous_address(
    endpoints_api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    await _start_with_address(sessions, monkeypatch, OLD_ADDRESS)

    await _start_with_address(sessions, monkeypatch, NEW_ADDRESS)
    assert await _retire(sessions, NEW_ADDRESS) is True

    read = await endpoints_api.get("/api/config/inference-node-endpoints")
    assert _machine(read.json())["address_change"] is None
    assert await _endpoints(sessions) == {OLD_ADDRESS: False, NEW_ADDRESS: True}


async def _finish_change(endpoints_api, leave_behind: list[uuid.UUID]):
    return await endpoints_api.post(
        "/api/config/inference-node-endpoints/finish-change",
        json={
            "control_plane_node_id": str(settings.control_plane_node_id),
            "leave_behind_inference_node_ids": [str(node_id) for node_id in leave_behind],
        },
    )


@pytest.mark.asyncio
async def test_an_administrator_finishes_a_change_without_the_nodes_that_do_not_come_back(
    endpoints_api, sessions, monkeypatch: pytest.MonkeyPatch
) -> None:
    offline, moved = uuid.uuid4(), uuid.uuid4()
    await add_connected_inference_node(sessions, offline, display_name="gpu-offline")
    await add_connected_inference_node(sessions, moved, display_name="gpu-moved")
    monkeypatch.setattr(settings, "api_https_port", 443)
    await _start_with_address(sessions, monkeypatch, OLD_ADDRESS)
    monkeypatch.setattr(settings, "api_https_port", 8443)
    await _start_with_address(sessions, monkeypatch, OLD_ADDRESS)
    await _report_checks(sessions, moved, [f"{OLD_ADDRESS}:8443", OLD_ENDPOINT])

    # A node the caller did not name is never cut off unseen.
    refused = await _finish_change(endpoints_api, [])
    assert refused.status_code == 409
    assert "gpu-offline" in refused.json()["detail"]
    assert "gpu-moved" not in refused.json()["detail"]
    assert "Nothing was changed" in refused.json()["detail"]
    assert await _announced(sessions) == {(OLD_ADDRESS, 443): True, (OLD_ADDRESS, 8443): True}
    revision = await _topology_revision(sessions)

    finished = await _finish_change(endpoints_api, [offline])

    assert finished.status_code == 200, finished.text
    answer = finished.json()
    assert answer["control_plane_endpoint"] == f"{OLD_ADDRESS}:8443"
    assert answer["retired_endpoints"] == [OLD_ENDPOINT]
    assert [node["display_name"] for node in answer["inference_nodes_left_behind"]] == [
        "gpu-offline"
    ]
    assert answer["reconnect_command"] == (
        f"sudo onprem-ai-node connect --control-plane-addresses {OLD_ADDRESS}:8443"
    )
    assert await _announced(sessions) == {(OLD_ADDRESS, 443): False, (OLD_ADDRESS, 8443): True}
    assert await _topology_revision(sessions) == revision + 1
    async with sessions() as database_session:
        [record] = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "settings.inference-node-endpoints.finish-change"
                )
            )
        ).all()
    assert record.parameters["inference_nodes_left_behind"] == ["gpu-offline"]
    assert record.parameters["retired_endpoints"] == [OLD_ENDPOINT]

    again = await _finish_change(endpoints_api, [offline])
    assert again.status_code == 409
    assert "No change is in progress" in again.json()["detail"]


@pytest.mark.asyncio
async def test_finishing_the_change_of_a_machine_that_does_not_exist_changes_nothing(
    endpoints_api,
) -> None:
    answer = await endpoints_api.post(
        "/api/config/inference-node-endpoints/finish-change",
        json={
            "control_plane_node_id": str(uuid.uuid4()),
            "leave_behind_inference_node_ids": [],
        },
    )
    assert answer.status_code == 404
    assert "There is no control-plane machine" in answer.json()["detail"]


@pytest.mark.asyncio
async def test_an_address_not_announced_yet_has_no_change_in_progress(sessions) -> None:
    """The address in effect moved, but its endpoint row is added only at the next save
    or heartbeat: until then nothing was announced, so no change has started."""
    await add_connected_inference_node(sessions, uuid.uuid4(), display_name="gpu-a")
    async with sessions() as database_session:
        await set_control_plane_address_endpoint(database_session, OLD_ADDRESS)
        await database_session.commit()

    assert await _address_change(sessions, NEW_ADDRESS) is None


@pytest.mark.asyncio
async def test_a_check_from_before_the_change_started_does_not_count(sessions) -> None:
    """The same address may have been announced in an earlier change: a check that
    passed then proves nothing about the certificates and the network now, so the
    previous address stays until a check after the change started passes."""
    node = uuid.uuid4()
    await add_connected_inference_node(sessions, node, display_name="gpu-a")
    await _report_checks(
        sessions, node, [NEW_ENDPOINT, OLD_ENDPOINT], checked_at="2026-01-01T00:00:00+00:00"
    )
    await _change_address(sessions)

    assert await _retire(sessions, NEW_ADDRESS) is False
    change = await _address_change(sessions, NEW_ADDRESS)
    assert change is not None
    assert [waiting.display_name for waiting in change.waiting_for_inference_nodes] == ["gpu-a"]

    await _report_checks(sessions, node, [NEW_ENDPOINT, OLD_ENDPOINT])
    assert await _retire(sessions, NEW_ADDRESS) is True
