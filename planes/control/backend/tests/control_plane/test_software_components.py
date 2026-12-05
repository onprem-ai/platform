"""The Updates page's two lists: control-plane machines and inference nodes, each row
with the same shared facts, decided by the control plane.

The release server and the update-sidecar are the fakes of the control plane's own
update tests: the release server names the control plane's next release (TARGET) and,
for each inference node, whether it takes its control plane's release (INSTALLED) and
how. The database is SQLite.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import update

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneEndpointRow,
    ControlPlaneSettingsRow,
    ControlPlaneSoftwareUpdateRequestRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    InferenceNodeSoftwareUpdateRequestRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.software_updates.components import router as components_router
from control_plane.software_updates.control_plane_updates import NO_UPDATE_SIDECAR_REASON

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.release_server_fake import FakeReleaseServer, control_plane_runs, reason
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_control_plane_software_updates import (
    INSTALLED,
    STEP_REASON,
    TARGET,
    FakeUpdateSidecar,
    release_server,
)
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

MACHINES = "/api/v1/software-updates/control-plane-machines"
NODES = "/api/v1/software-updates/inference-nodes"


@pytest.fixture
def fake_release_server() -> FakeReleaseServer:
    server = release_server()
    # Every inference node takes its control plane's release in place, unless a test
    # says otherwise.
    server.offers_every_node(INSTALLED)
    return server


@pytest.fixture
async def api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_release_server: FakeReleaseServer
) -> AsyncIterator[tuple[AsyncClient, Any, FastAPI]]:
    database_engine, sessions = await create_sqlite_sessions(tmp_path / "components.sqlite")
    administrator_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "admin", Role.ADMINISTRATOR, user_id=administrator_id, created_at=datetime.now(UTC))
        # The release candidate channel.
        session.add(ControlPlaneSettingsRow(singleton_key=1, software_update_channel="rc"))
        await session.commit()
    application = FastAPI()
    application.include_router(components_router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=administrator_id)
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    control_plane_runs(monkeypatch, tmp_path, INSTALLED)
    application.state.distribution_service_client = fake_release_server.client()
    application.state.update_sidecar_client = FakeUpdateSidecar()
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, sessions, application
    await application.state.distribution_service_client.aclose()
    await database_engine.dispose()


async def _connected_node(sessions: Any, name: str, version: str) -> uuid.UUID:
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name=name)
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == inference_node_id)
            .values(lifecycle_manager_version=version)
        )
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .values(observed_lan_address="192.0.2.21")
        )
        # The control-plane machine the helper registered: its address and version.
        instance = (await session.execute(
            ControlPlaneBackendInstanceRow.__table__.select()
        )).first()
        await session.execute(
            update(ControlPlaneBackendInstanceRow).values(control_plane_version=INSTALLED)
        )
        session.add(ControlPlaneEndpointRow(
            control_plane_node_id=instance.control_plane_node_id,
            management_address="192.0.2.10",
            management_port=443,
            enabled=True,
            updated_at=datetime.now(UTC),
        ))
        await session.commit()
    return inference_node_id


async def test_both_lists_carry_the_same_shared_facts(api) -> None:
    client, sessions, _application = api
    behind = await _connected_node(sessions, "gpu-behind", "3.2.0")

    machines = (await client.get(MACHINES)).json()["control_plane_machines"]
    nodes = (await client.get(NODES)).json()["inference_nodes"]

    shared = {
        "name", "ip_address", "current_version", "update_available",
        "update_available_reason", "status", "update_unavailable_reason",
    }
    machine = machines[0]
    assert shared <= set(machine)
    assert machine["name"] == "control"
    assert machine["ip_address"] == "192.0.2.10"
    assert machine["current_version"] == INSTALLED
    assert machine["update_available"] == TARGET
    assert machine["update_step_reason"] == STEP_REASON["message"]
    assert machine["update_unavailable_reason"] is None

    node = nodes[0]
    assert shared <= set(node)
    assert node["inference_node_id"] == str(behind)
    assert node["name"] == "gpu-behind"
    assert node["ip_address"] == "192.0.2.21"
    assert node["current_version"] == "3.2.0"
    # The node is offered its control plane's own release, never the control plane's
    # next one.
    assert node["update_available"] == INSTALLED
    assert node["maintenance_for_update_reason"] is None
    assert "update_step_reason" not in node
    assert node["connection_status"] == "connected"
    assert node["status"] is None
    assert node["update_unavailable_reason"] is None


async def test_up_to_date_has_no_update_and_says_so(api, fake_release_server) -> None:
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-current", INSTALLED)
    # The release server names no next release for a node on its control plane's release.
    fake_release_server.default_inference_node = {"next_release": None, "update_method": None, "reason": None}

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] is None
    assert node["update_available_reason"] == "Up to date"
    assert node["update_unavailable_reason"] == "Up to date"


async def test_a_disconnected_node_is_listed_with_why_it_cannot_update(api) -> None:
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-away", "3.3.0-rc.1")
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == node_id)
            .values(ended_at=datetime.now(UTC))
        )
        await session.commit()

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["connection_status"] != "connected"
    assert "not connected to the control plane" in node["update_unavailable_reason"]


async def test_a_node_restarting_for_its_update_shows_updating_in_the_connection(api) -> None:
    """The row carries the same operator status the Servers page shows, and the raw one."""
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-updating", "3.2.1")
    now = datetime.now(UTC)
    async with sessions() as session:
        session.add(DesiredInferenceNodeLifecycleManagerReleaseRow(
            inference_node_id=node_id,
            version="3.3.0-rc.1",
            manifest_sha256="a" * 64,
            requested_at=now - timedelta(minutes=1),
            requested_by_user_id=None,
        ))
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == node_id)
            .values(
                connected_at=now - timedelta(hours=1),
                ended_at=now - timedelta(seconds=10),
                lease_renewed_at=now - timedelta(seconds=10),
            )
        )
        await session.commit()

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["connection_status"] == "disconnected"
    assert node["operator_connection_status"]["status"] == "updating"
    assert node["operator_connection_status"]["label"] == "Updating"


async def test_a_node_that_reports_why_it_cannot_update_shows_its_reason(api) -> None:
    """The node's own reason disables its update action word for word, ahead of
    every reason the control plane derives itself."""
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-blocked", "3.3.0-rc.1")
    reason = (
        "This inference node cannot write its update cache directory "
        "/var/cache/___probe___/inference-node (owner root:root, mode 0750). "
        "Run on the node: sudo chown -R onprem-ai:onprem-ai "
        "/var/cache/___probe___/inference-node, then restart the inference node."
    )
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == node_id)
            .values(software_update_unavailable_reason=reason)
        )
        await session.commit()

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] == INSTALLED
    assert node["update_unavailable_reason"] == reason


async def _request_of(
    sessions: Any, node_id: uuid.UUID, *, outcome: str | None = None, pinned: bool = True
) -> uuid.UUID:
    """A request of the node, made a minute ago; the node's pin names it when ``pinned``
    (the open request is the one its pin names)."""
    now = datetime.now(UTC)
    request_id = uuid.uuid4()
    async with sessions() as session:
        session.add(InferenceNodeSoftwareUpdateRequestRow(
            inference_node_software_update_request_id=request_id,
            inference_node_id=node_id, version=TARGET, manifest_sha256="a" * 64,
            requested_by_user_id=None, requested_at=now - timedelta(minutes=1),
            outcome=outcome, finished_at=None if outcome is None else now,
        ))
        await session.flush()
        if pinned:
            session.add(DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=node_id, version=TARGET, manifest_sha256="a" * 64,
                requested_at=now - timedelta(minutes=1),
                inference_node_software_update_request_id=request_id,
            ))
        await session.commit()
    return request_id


async def _notice(sessions: Any, node_id: uuid.UUID, phase: str, request_id: uuid.UUID | None) -> None:
    async with sessions() as session:
        session.add(SoftwareUpdateNoticeRow(
            inference_node_id=node_id, phase=phase, message=phase,
            occurred_at=datetime.now(UTC), event_id=f"___probe___-notice-{phase}", event_sequence=1,
            inference_node_software_update_request_id=request_id,
        ))
        await session.commit()


async def test_a_node_update_in_flight_shows_its_phase_and_blocks_another(api) -> None:
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-updating", "3.3.0-rc.1")
    request_id = await _request_of(sessions, node_id)
    await _notice(sessions, node_id, "downloading", request_id)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Downloading"
    assert "is running" in node["update_unavailable_reason"]


async def test_a_failed_notice_leaves_the_request_open_and_a_new_request_available(api) -> None:
    # A failed notice ends nothing by itself (the node tries again), so the request
    # stays open; a failed phase is terminal, so the update action is available, as it
    # always was.
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-updating", "3.3.0-rc.1")
    request_id = await _request_of(sessions, node_id)
    await _notice(sessions, node_id, "failed", request_id)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Update failed"
    assert "is running" not in (node["update_unavailable_reason"] or "")
    async with sessions() as session:
        request_row = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_id)
    assert request_row is not None and request_row.outcome is None


async def test_a_closed_request_shows_its_stored_outcome_and_blocks_nothing(api) -> None:
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-done", "3.3.0-rc.1")
    request_id = await _request_of(sessions, node_id, outcome="rolled-back")
    # The notices say healthy; the stored outcome is the answer.
    await _notice(sessions, node_id, "healthy", request_id)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Rolled back"
    assert "is running" not in (node["update_unavailable_reason"] or "")


async def test_a_request_closed_failed_at_the_deadline_while_running_stays_unavailable(api) -> None:
    # (a) The stored outcome names the status; whether an update is running is the
    # phases' answer, as it always was: the last phase is a running one.
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-deadline", "3.3.0-rc.1")
    request_id = await _request_of(sessions, node_id, outcome="failed")
    await _notice(sessions, node_id, "downloading", request_id)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Update failed"
    assert "is running" in node["update_unavailable_reason"]


async def test_a_request_closed_healthy_by_the_connected_time_while_switching_stays_unavailable(
    api,
) -> None:
    # (b) Closed healthy after 150 seconds connected, the last notice still switching.
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-switched", "3.3.0-rc.1")
    request_id = await _request_of(sessions, node_id, outcome="healthy")
    await _notice(sessions, node_id, "switching", request_id)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Updated"
    assert "is running" in node["update_unavailable_reason"]


async def test_a_request_from_before_outcomes_were_stored_follows_its_phases(api) -> None:
    # (c) A request that was running across the upgrade: no pin names it and it has no
    # stored outcome; its phases decide, as they always did.
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-old", "3.3.0-rc.1")
    await _request_of(sessions, node_id, pinned=False)
    await _notice(sessions, node_id, "downloading", None)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Downloading"
    assert "is running" in node["update_unavailable_reason"]


async def test_a_request_from_before_outcomes_were_stored_shows_its_last_phase(api) -> None:
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-old-done", "3.3.0-rc.1")
    await _request_of(sessions, node_id, pinned=False)
    await _notice(sessions, node_id, "healthy", None)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["status"] == "Updated"
    assert "is running" not in (node["update_unavailable_reason"] or "")


async def test_the_control_plane_without_its_update_helper_says_why(api) -> None:
    client, sessions, application = api
    await _connected_node(sessions, "gpu-1", "3.3.0-rc.1")
    application.state.update_sidecar_client = None

    machine = (await client.get(MACHINES)).json()["control_plane_machines"][0]

    assert machine["update_unavailable_reason"] == NO_UPDATE_SIDECAR_REASON


async def test_the_control_plane_status_is_its_last_update(api) -> None:
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-1", "3.3.0-rc.1")
    async with sessions() as session:
        session.add(ControlPlaneSoftwareUpdateRequestRow(
            control_plane_software_update_request_id=uuid.uuid4(),
            from_version="3.3.0-rc.0", target_version="3.3.0-rc.1", manifest_sha256="b" * 64,
            requested_by_user_id=None, requested_at=datetime.now(UTC),
            outcome="rolled-back", outcome_message="went back", finished_at=datetime.now(UTC),
        ))
        await session.commit()

    machine = (await client.get(MACHINES)).json()["control_plane_machines"][0]

    assert machine["status"] == "Rolled back"


def test_release_order_puts_candidates_before_their_release() -> None:
    from control_plane.software_updates.release_version import ReleaseVersion

    ordered = ["3.1.0-rc.1", "3.1.0-rc.2", "3.1.0", "3.1.1-rc.1", "3.1.1"]
    orders = [ReleaseVersion(exact=version).release_order for version in ordered]
    assert orders == sorted(orders)
    assert len(set(orders)) == len(orders)


async def test_a_node_is_offered_only_its_control_planes_release(api, fake_release_server) -> None:
    """Whatever release the answer names for a node, the node is offered the release its
    control plane runs: a node is never newer than its control plane."""
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-1", "3.2.0")
    fake_release_server.offers_every_node("___probe___-9.9.9")

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] == INSTALLED
    assert node["update_unavailable_reason"] is None


async def test_one_read_asks_the_release_server_once_for_every_node(api, fake_release_server) -> None:
    client, sessions, _application = api
    first = await _connected_node(sessions, "gpu-1", "3.2.0")
    second = await _connected_node(sessions, "gpu-2", "3.1.0")

    nodes = (await client.get(NODES)).json()["inference_nodes"]

    assert len(nodes) == 2
    [request] = fake_release_server.requests
    assert {entry["machine_id"] for entry in request["inference_nodes"]} == {str(first), str(second)}
    assert {entry["installed_release"] for entry in request["inference_nodes"]} == {"3.2.0", "3.1.0"}


async def test_a_reinstall_shows_the_release_servers_reason_before_the_click(
    api, fake_release_server
) -> None:
    """The release server says the node is reinstalled: the row carries its reason, the
    same one the update request refuses with."""
    client, sessions, _application = api
    node_id = await _connected_node(sessions, "gpu-old", "3.0.0")
    why = reason("reinstall-required", "___probe___ Releases before 3.1.0 cannot update in place.")
    fake_release_server.inference_node_answers[str(node_id)] = {
        "next_release": INSTALLED, "update_method": "reinstall", "reason": why,
    }

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] == INSTALLED
    assert node["update_unavailable_reason"] == why["message"]
    assert node["maintenance_for_update_reason"] is None


async def test_an_update_with_maintenance_says_why_and_can_run(api, fake_release_server) -> None:
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-1", "3.2.0")
    why = reason("maintenance-required", "___probe___ The update replaces the files the models hold open.")
    fake_release_server.offers_every_node(INSTALLED, "in-place-with-maintenance", why)

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] == INSTALLED
    assert node["maintenance_for_update_reason"] == why["message"]
    assert node["update_unavailable_reason"] is None


async def test_a_node_the_answer_does_not_name_is_offered_nothing(api, fake_release_server) -> None:
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-missing", "3.2.0")
    fake_release_server.default_inference_node = None

    node = (await client.get(NODES)).json()["inference_nodes"][0]

    assert node["update_available"] is None
    assert "does not name inference node gpu-missing" in node["update_available_reason"]
    assert node["update_unavailable_reason"] == node["update_available_reason"]


async def test_an_update_api_failure_offers_nothing_to_anyone_with_the_reason(
    api, fake_release_server
) -> None:
    client, sessions, _application = api
    await _connected_node(sessions, "gpu-1", "3.2.0")
    fake_release_server.failure = httpx.Response(503, text="___probe___ the update API is down")

    machine = (await client.get(MACHINES)).json()["control_plane_machines"][0]
    node = (await client.get(NODES)).json()["inference_nodes"][0]

    for row in (machine, node):
        assert row["update_available"] is None
        assert "HTTP 503" in row["update_available_reason"]
        assert "___probe___ the update API is down" in row["update_available_reason"]
    assert node["update_unavailable_reason"] == node["update_available_reason"]
