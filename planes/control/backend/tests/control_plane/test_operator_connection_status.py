"""The connection status an operator reads for an inference node during a software update.

The derivation (``software_updates/connection_status.py``) is pinned state by state and at
every boundary without a database; the read is pinned through the inference node list and
the Updates page's list, which carry the same answer, and the liveness series the
InferenceNodeLost alert reads is pinned to treat a planned restart as heard from.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import update

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.inference_nodes import read_inference_nodes, router as inference_nodes_router
from control_plane.inference_node_liveness import INFERENCE_NODE_CONNECTION_LOST_CODE
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ErrorReportRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.node_liveness_series import SERIES, counts_as_heard_from, liveness_payload
from control_plane.software_updates.connection_status import (
    LatestUpdateNotice,
    derive_operator_connection_status,
    reconnecting_window_seconds,
    update_window_seconds,
)

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

NOW = datetime(2026, 9, 30, 12, tzinfo=UTC)
REQUESTED_AT = NOW - timedelta(minutes=3)
PINNED = "3.3.0"
RUNNING = "3.2.1"
INTERNAL_WORDS = ("management stream", "lifecycle manager", "session lease", "reconciler")


def _derive(**overrides: Any):
    facts: dict[str, Any] = {
        "display_name": "gpu-1",
        "connection_status": "disconnected",
        "reported_version": RUNNING,
        "pinned_version": PINNED,
        "update_requested_at": REQUESTED_AT,
        "latest_update_notice": LatestUpdateNotice(
            phase="switching", message="Switching to 3.3.0", occurred_at=REQUESTED_AT
        ),
        "connection_ended_at": NOW - timedelta(seconds=20),
        "connection_refused": False,
        "update_error_report_id": None,
        "now": NOW,
    }
    facts.update(overrides)
    return derive_operator_connection_status(**facts)


class TestTheDerivation:
    def test_a_drop_after_the_request_while_the_update_runs_is_updating(self) -> None:
        status = _derive()
        assert status.status == "updating"
        assert status.label == "Updating"
        assert "restarting into release 3.3.0" in status.message
        assert "Update failed" in status.message
        assert status.error_report_id is None

    def test_a_requested_update_with_no_phase_yet_is_updating(self) -> None:
        assert _derive(latest_update_notice=None).status == "updating"

    def test_a_drop_before_the_request_is_disconnected(self) -> None:
        status = _derive(connection_ended_at=REQUESTED_AT - timedelta(seconds=1))
        assert status.status == "disconnected"
        assert status.label == "Disconnected"

    def test_a_connected_node_is_connected_whatever_the_update_says(self) -> None:
        status = _derive(connection_status="connected", reported_version=PINNED)
        assert status.status == "connected"
        assert _derive(connection_status="connected").status == "connected"

    def test_a_node_reporting_the_pinned_version_is_not_updating(self) -> None:
        # It came back with the new release and dropped again later: no longer the update.
        assert _derive(reported_version=PINNED).status == "reconnecting"

    def test_a_reported_healthy_update_explains_no_drop(self) -> None:
        healthy = LatestUpdateNotice(phase="healthy", message="done", occurred_at=REQUESTED_AT)
        assert _derive(latest_update_notice=healthy).status == "reconnecting"

    def test_a_drop_without_an_update_is_reconnecting(self) -> None:
        status = _derive(pinned_version=None, update_requested_at=None)
        assert status.status == "reconnecting"
        assert status.label == "Reconnecting"
        assert "ended less than 60 seconds ago" in status.message

    def test_reconnecting_starts_ten_seconds_after_the_end(self) -> None:
        assert settings.inference_node_reconnecting_after_seconds == 10
        no_update = {"pinned_version": None, "update_requested_at": None}
        before = _derive(**no_update, connection_ended_at=NOW - timedelta(seconds=9.9))
        assert before.status == "connected"
        assert "ended less than 10 seconds ago" in before.message
        at = _derive(**no_update, connection_ended_at=NOW - timedelta(seconds=10))
        assert at.status == "reconnecting"

    def test_an_update_shows_updating_from_the_first_second(self) -> None:
        assert _derive(connection_ended_at=NOW - timedelta(seconds=1)).status == "updating"

    def test_reconnecting_lasts_one_session_lease(self) -> None:
        window = timedelta(seconds=reconnecting_window_seconds())
        no_update = {"pinned_version": None, "update_requested_at": None}
        just_inside = NOW - window + timedelta(seconds=1)
        assert _derive(**no_update, connection_ended_at=just_inside).status == "reconnecting"
        assert _derive(**no_update, connection_ended_at=NOW - window).status == "disconnected"

    def test_a_refused_connection_is_disconnected_at_once(self) -> None:
        status = _derive(
            pinned_version=None, update_requested_at=None, connection_refused=True
        )
        assert status.status == "disconnected"

    def test_a_node_that_never_connected_is_not_updating(self) -> None:
        assert _derive(connection_ended_at=None).status == "disconnected"

    def test_the_window_is_the_lost_bound(self) -> None:
        assert update_window_seconds() == settings.inference_node_lost_after_seconds

    def test_at_the_window_it_is_still_updating(self) -> None:
        window = timedelta(seconds=update_window_seconds())
        status = _derive(
            update_requested_at=NOW - window - timedelta(minutes=1),
            connection_ended_at=NOW - window,
        )
        assert status.status == "updating"

    def test_past_the_window_it_is_update_failed(self) -> None:
        window = timedelta(seconds=update_window_seconds())
        status = _derive(
            connection_status="lost",
            update_requested_at=NOW - window - timedelta(minutes=1),
            connection_ended_at=NOW - window - timedelta(seconds=1),
        )
        assert status.status == "update_failed"
        assert status.label == "Update failed"
        assert "has not connected again within 15 minutes" in status.message
        assert "sudo onprem-ai-node doctor" in status.message
        assert status.error_report_id is None

    def test_past_the_window_names_the_error_report_the_update_wrote(self) -> None:
        window = timedelta(seconds=update_window_seconds())
        status = _derive(
            connection_status="lost",
            update_requested_at=NOW - window - timedelta(minutes=6),
            connection_ended_at=NOW - window - timedelta(minutes=5),
            update_error_report_id="___probe___-report",
        )
        assert status.status == "update_failed"
        assert status.error_report_id == "___probe___-report"
        assert "error report id ___probe___-report" in status.message

    @pytest.mark.parametrize("phase", ["failed", "rolled-back"])
    def test_a_failure_notice_wins_over_updating(self, phase: str) -> None:
        notice = LatestUpdateNotice(
            phase=phase,
            message="The new software version did not become healthy in time",
            occurred_at=NOW - timedelta(seconds=30),
        )
        status = _derive(
            latest_update_notice=notice,
            # Rolled back: the node runs the previous version, not the pinned one.
            update_error_report_id="___probe___-report",
        )
        assert status.status == "update_failed"
        assert "did not become healthy in time" in status.message
        assert status.error_report_id == "___probe___-report"

    def test_a_failure_notice_wins_even_when_the_node_reports_the_pin(self) -> None:
        notice = LatestUpdateNotice(phase="failed", message="broke", occurred_at=NOW)
        status = _derive(latest_update_notice=notice, reported_version=PINNED)
        assert status.status == "update_failed"

    def test_a_drop_long_after_a_failure_notice_is_disconnected(self) -> None:
        window = timedelta(seconds=update_window_seconds())
        notice = LatestUpdateNotice(
            phase="failed", message="broke", occurred_at=NOW - 2 * window
        )
        status = _derive(
            latest_update_notice=notice, connection_ended_at=NOW - timedelta(seconds=15)
        )
        assert status.status == "reconnecting"

    def test_no_operator_text_names_an_internal_component(self) -> None:
        window = timedelta(seconds=update_window_seconds())
        for status in (
            _derive(),
            _derive(
                connection_status="lost",
                update_requested_at=NOW - 3 * window,
                connection_ended_at=NOW - 2 * window,
            ),
            _derive(connection_status="lost", connection_ended_at=None),
            _derive(pinned_version=None),
        ):
            for word in INTERNAL_WORDS:
                assert word not in status.message.lower(), (word, status.message)


# --- The read: the inference node list, the Updates page, the liveness series -------


@pytest.fixture
async def api(tmp_path: Path) -> AsyncIterator[tuple[AsyncClient, Any]]:
    database_engine, sessions = await create_sqlite_sessions(tmp_path / "status.sqlite")
    administrator_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(session, "admin", Role.ADMINISTRATOR, user_id=administrator_id, created_at=datetime.now(UTC))
        await session.commit()
    application = FastAPI()
    application.include_router(inference_nodes_router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=administrator_id)
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session():
        async with sessions() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, sessions
    await database_engine.dispose()


async def _node_mid_update(
    sessions: Any,
    *,
    ended_ago: timedelta,
    requested_ago: timedelta = timedelta(minutes=2),
    notice_phase: str | None = "switching",
    error_report_id: str | None = None,
) -> uuid.UUID:
    """A node pinned to PINNED, running RUNNING, whose connection ended ``ended_ago``."""
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name="gpu-1")
    now = datetime.now(UTC)
    requested_at = now - requested_ago
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == inference_node_id)
            .values(lifecycle_manager_version=RUNNING)
        )
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .values(
                connected_at=requested_at - timedelta(hours=1),
                lease_renewed_at=now - ended_ago,
                ended_at=now - ended_ago,
                end_reason="stream_closed",
            )
        )
        session.add(DesiredInferenceNodeLifecycleManagerReleaseRow(
            inference_node_id=inference_node_id,
            version=PINNED,
            manifest_sha256="a" * 64,
            requested_at=requested_at,
            requested_by_user_id=None,
        ))
        if notice_phase is not None:
            session.add(SoftwareUpdateNoticeRow(
                inference_node_id=inference_node_id,
                phase=notice_phase,
                message=f"___probe___ {notice_phase}",
                occurred_at=requested_at + timedelta(seconds=10),
                event_id=f"___probe___-notice-{inference_node_id}-{notice_phase}",
                event_sequence=1,
            ))
        if error_report_id is not None:
            session.add(_update_error_report(error_report_id, inference_node_id, now))
        await session.commit()
    return inference_node_id


def _update_error_report(
    error_report_id: str, inference_node_id: uuid.UUID, occurred_at: datetime
) -> ErrorReportRow:
    return ErrorReportRow(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at,
        occurrence_count=1,
        plane="ERROR_REPORT_PLANE_INFERENCE_NODE",
        inference_node_id=inference_node_id,
        domain="inference-nodes",
        operation="software update rollback",
        error_code="unexpected-exception",
        error_message="___probe___",
        error_retryable=False,
        error_context={},
        exception_class_name="",
        source_file="___probe___.go",
        source_function="___probe___",
        source_line=1,
        involved_object_ids={},
        correlation_id=None,
        username=None,
        client_ip=None,
        package_location="INFERENCE_NODE",
        package_state="PENDING",
        package_state_reason=None,
        package_size_bytes=0,
        package_files=[],
        event_sequence=None,
        coalescing_key="0" * 64,
    )


async def _listed(client: AsyncClient, inference_node_id: uuid.UUID) -> dict[str, Any]:
    response = await client.get("/api/v1/inference-nodes/list")
    assert response.status_code == 200, response.text
    return next(
        node for node in response.json()["inference_nodes"]
        if node["inference_node_id"] == str(inference_node_id)
    )


async def test_the_list_answers_updating_and_keeps_the_raw_status(api) -> None:
    client, sessions = api
    inference_node_id = await _node_mid_update(sessions, ended_ago=timedelta(seconds=20))
    node = await _listed(client, inference_node_id)
    assert node["connection_status"] == "disconnected"
    assert node["operator_connection_status"]["status"] == "updating"
    assert node["operator_connection_status"]["label"] == "Updating"
    assert "restarting into release 3.3.0" in node["operator_connection_status"]["message"]


async def test_a_drop_before_the_request_lists_as_disconnected(api) -> None:
    client, sessions = api
    inference_node_id = await _node_mid_update(
        sessions,
        ended_ago=timedelta(minutes=5),
        requested_ago=timedelta(minutes=2),
        notice_phase=None,
    )
    node = await _listed(client, inference_node_id)
    assert node["operator_connection_status"]["status"] == "disconnected"


async def test_a_node_away_past_the_window_lists_as_update_failed_with_its_report(api) -> None:
    client, sessions = api
    window = timedelta(seconds=update_window_seconds())
    inference_node_id = await _node_mid_update(
        sessions,
        ended_ago=window + timedelta(minutes=1),
        requested_ago=window + timedelta(minutes=2),
        error_report_id="___probe___-update-report",
    )
    node = await _listed(client, inference_node_id)
    assert node["connection_status"] == "lost"
    assert node["operator_connection_status"]["status"] == "update_failed"
    assert node["operator_connection_status"]["error_report_id"] == "___probe___-update-report"
    assert "___probe___-update-report" in node["operator_connection_status"]["message"]


async def test_a_failure_notice_lists_as_update_failed(api) -> None:
    client, sessions = api
    inference_node_id = await _node_mid_update(
        sessions, ended_ago=timedelta(seconds=5), notice_phase="rolled-back"
    )
    node = await _listed(client, inference_node_id)
    assert node["operator_connection_status"]["status"] == "update_failed"
    assert "___probe___ rolled-back" in node["operator_connection_status"]["message"]
    assert node["operator_connection_status"]["error_report_id"] is None


async def test_a_node_back_with_the_new_version_lists_as_connected(api) -> None:
    client, sessions = api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name="gpu-1")
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == inference_node_id)
            .values(lifecycle_manager_version=PINNED)
        )
        session.add(DesiredInferenceNodeLifecycleManagerReleaseRow(
            inference_node_id=inference_node_id,
            version=PINNED,
            manifest_sha256="a" * 64,
            requested_at=datetime.now(UTC) - timedelta(minutes=1),
            requested_by_user_id=None,
        ))
        await session.commit()
    node = await _listed(client, inference_node_id)
    assert node["connection_status"] == "connected"
    assert node["operator_connection_status"]["status"] == "connected"
    assert node["lifecycle_manager_version"] == PINNED


async def _node_with_session(sessions: Any, **session_values: Any) -> uuid.UUID:
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name="gpu-2")
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .values(**session_values)
        )
        await session.commit()
    return inference_node_id


@pytest.mark.parametrize("end_error_code", [None, INFERENCE_NODE_CONNECTION_LOST_CODE])
@pytest.mark.parametrize(("ended_seconds_ago", "shown"), [(3, "connected"), (15, "reconnecting")])
async def test_a_session_that_ended_lists_as_reconnecting_after_ten_seconds(
    api, end_error_code: str | None, ended_seconds_ago: int, shown: str
) -> None:
    """The raw status stays disconnected, so nothing is scheduled on the node."""
    client, sessions = api
    inference_node_id = await _node_with_session(
        sessions,
        ended_at=datetime.now(UTC) - timedelta(seconds=ended_seconds_ago),
        end_reason="connection_lost",
        end_error_code=end_error_code,
    )
    node = await _listed(client, inference_node_id)
    assert node["operator_connection_status"]["status"] == shown
    assert node["connection_status"] == "disconnected"
    assert node["scheduling_eligible"] is False


@pytest.mark.parametrize(
    ("end_reason", "end_error_code"),
    [
        ("stream_failed", "___probe___-defect"),
        ("control_plane_update_required", "control-plane-update-required"),
        ("inference_node_removed", None),
    ],
)
async def test_a_session_the_control_plane_ended_lists_as_disconnected(
    api, end_reason: str, end_error_code: str | None
) -> None:
    client, sessions = api
    inference_node_id = await _node_with_session(
        sessions,
        ended_at=datetime.now(UTC) - timedelta(seconds=5),
        end_reason=end_reason,
        end_error_code=end_error_code,
    )
    node = await _listed(client, inference_node_id)
    assert node["operator_connection_status"]["status"] == "disconnected"


async def test_a_lease_that_ran_out_without_a_close_lists_as_disconnected(api) -> None:
    client, sessions = api
    now = datetime.now(UTC)
    lease = timedelta(seconds=settings.inference_node_session_lease_duration_seconds)
    inference_node_id = await _node_with_session(
        sessions,
        lease_renewed_at=now - lease - timedelta(seconds=1),
        lease_expires_at=now - timedelta(seconds=1),
    )
    node = await _listed(client, inference_node_id)
    assert node["connection_status"] == "disconnected"
    assert node["operator_connection_status"]["status"] == "disconnected"


async def test_a_session_whose_backend_instance_stopped_lists_as_reconnecting(api) -> None:
    """The instance that held the stream stopped before it closed the session."""
    client, sessions = api
    now = datetime.now(UTC)
    inference_node_id = await _node_with_session(
        sessions, lease_renewed_at=now - timedelta(seconds=25)
    )
    async with sessions() as session:
        await session.execute(
            update(ControlPlaneBackendInstanceRow).values(
                process_ended_at=now - timedelta(seconds=15)
            )
        )
        await session.commit()
    node = await _listed(client, inference_node_id)
    assert node["connection_status"] == "disconnected"
    assert node["operator_connection_status"]["status"] == "reconnecting"


async def test_the_liveness_series_counts_an_updating_node_as_heard_from(api) -> None:
    """InferenceNodeLost fires on 0: a planned restart writes 1, a failed one 0."""
    _client, sessions = api
    window = timedelta(seconds=update_window_seconds())
    updating_id = await _node_mid_update(sessions, ended_ago=timedelta(seconds=20))
    failed_id = await _node_mid_update(
        sessions,
        ended_ago=window + timedelta(minutes=1),
        requested_ago=window + timedelta(minutes=2),
    )
    plain_id = uuid.uuid4()
    await add_connected_inference_node(sessions, plain_id, display_name="gpu-3")
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == plain_id)
            .values(ended_at=datetime.now(UTC), end_reason="stream_closed")
        )
        await session.commit()
        nodes = await read_inference_nodes(session)
    by_id = {node.inference_node_id: node for node in nodes}
    assert counts_as_heard_from(by_id[updating_id]) is True
    assert counts_as_heard_from(by_id[failed_id]) is False
    assert counts_as_heard_from(by_id[plain_id]) is False

    text = liveness_payload(nodes, datetime.now(UTC)).decode()
    values = {
        line.split('inference_node_id="')[1].split('"')[0]: line.rsplit(" ", 2)[1]
        for line in text.splitlines()
        if line.startswith(SERIES + "{")
    }
    assert values[str(updating_id)] == "1"
    assert values[str(failed_id)] == "0"
    assert values[str(plain_id)] == "0"


# --- A connected node whose other connections do not all work -----------------------

_TUNNEL_REASON = (
    "could not open the inference API tunnel to the API gateway at grpcs://192.0.2.1:443: "
    "dial tcp 192.0.2.1:443: connect: no route to host"
)


def _report(phase: str, reason: str | None = None) -> dict:
    report: dict = {"phase": phase, "endpoint": "grpcs://192.0.2.1:443"}
    if reason is not None:
        report["error"] = {"code": "___probe___", "message": reason, "retryable": True}
    return report


def test_a_connected_node_with_every_connection_working_is_connected() -> None:
    from control_plane.software_updates.connection_status import degraded_connections_of

    assert degraded_connections_of(
        management_connection=None,
        inference_gateway_connection=_report("CONNECTION_PHASE_CONNECTED"),
        victoria_metrics_connection=_report("CONNECTION_PHASE_CONNECTED"),
        # Never opened: not a failure.
        file_transfers_connection=_report("CONNECTION_PHASE_DISCONNECTED"),
    ) == []


def test_an_api_gateway_retrying_after_a_failure_degrades_the_node_with_its_reason() -> None:
    from control_plane.software_updates.connection_status import (
        degraded_connections_of,
        degraded_operator_connection_status,
    )

    degraded = degraded_connections_of(
        management_connection=None,
        inference_gateway_connection=_report("CONNECTION_PHASE_CONNECTING", _TUNNEL_REASON),
        victoria_metrics_connection=_report("CONNECTION_PHASE_CONNECTED"),
        file_transfers_connection=None,
    )
    status = degraded_operator_connection_status("ain-___probe___", degraded)

    assert [each.connection for each in degraded] == ["API gateway"]
    assert status.status == "degraded"
    assert status.label == "Connection degraded"
    assert "its models answer no requests" in status.message
    assert _TUNNEL_REASON in status.message


def test_a_first_connecting_without_an_error_is_not_a_failure() -> None:
    from control_plane.software_updates.connection_status import degraded_connections_of

    assert degraded_connections_of(
        management_connection=None,
        inference_gateway_connection=_report("CONNECTION_PHASE_CONNECTING"),
        victoria_metrics_connection=None,
        file_transfers_connection=None,
    ) == []


def test_every_failing_connection_is_named() -> None:
    from control_plane.software_updates.connection_status import degraded_connections_of

    degraded = degraded_connections_of(
        management_connection=None,
        inference_gateway_connection=_report("CONNECTION_PHASE_FAILED", _TUNNEL_REASON),
        victoria_metrics_connection=_report("CONNECTION_PHASE_FAILED"),
        file_transfers_connection=_report("CONNECTION_PHASE_FAILED", "___probe___ refused"),
    )

    assert [each.connection for each in degraded] == ["API gateway", "metrics", "file transfers"]
    assert degraded[1].reason is None


@pytest.mark.parametrize(
    ("checked", "error", "degraded"),
    [
        ("192.0.2.10:443", {"code": "announced-endpoint-unreachable", "message": "not trusted"}, True),
        ("192.0.2.10:443", None, False),
        # An announced address the node does not use yet: the address change shows it.
        ("192.0.2.20:443", {"code": "announced-endpoint-unreachable", "message": "refused"}, False),
    ],
)
def test_a_node_whose_next_connection_would_fail_is_degraded(
    checked: str, error: dict | None, degraded: bool
) -> None:
    """A company's certificate its machine does not trust: the connection it holds stays up."""
    from control_plane.software_updates.connection_status import (
        degraded_connections_of,
        degraded_operator_connection_status,
    )

    found = degraded_connections_of(
        management_connection={
            "endpoint": "grpcs://192.0.2.10:443",
            "recovery_fallback": {
                "announced_endpoint_checks": [
                    {"endpoint": checked, "checked_at": None, "error": error}
                ]
            },
        },
        inference_gateway_connection=None,
        victoria_metrics_connection=None,
        file_transfers_connection=None,
    )

    assert bool(found) is degraded
    if degraded:
        message = degraded_operator_connection_status("___probe___", found).message
        assert "Its next control plane connection does not work" in message
        assert "not trusted" in message


async def test_the_list_answers_degraded_for_a_connected_node_whose_api_gateway_fails(
    tmp_path: Path,
) -> None:
    from control_plane.inference_nodes import read_inference_nodes

    engine, sessions = await create_sqlite_sessions(tmp_path / "degraded.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeRow)
            .where(InferenceNodeRow.inference_node_id == inference_node_id)
            .values(
                inference_gateway_connection=_report("CONNECTION_PHASE_CONNECTING", _TUNNEL_REASON)
            )
        )
        await session.commit()
        [listed] = await read_inference_nodes(session)

    assert listed.connection_status == "connected"
    assert listed.operator_connection_status.status == "degraded"
    assert _TUNNEL_REASON in listed.operator_connection_status.message
    await engine.dispose()


# --- A node that keeps its connection while its control-plane process cannot record it --


async def _node_held_by_a_stale_cp_backend_instance(
    sessions: Any, *, renewal_report_id: str | None
) -> uuid.UUID:
    """A node whose session is current, held by an instance whose own lease ran out, and,
    when given, the renewal failure report that instance wrote."""
    from control_plane.inference_node_liveness import (
        CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE,
    )
    from control_plane.models import ControlPlaneBackendInstanceRow

    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name="gpu-1")
    stale_at = datetime.now(UTC) - timedelta(minutes=10)
    async with sessions() as session:
        holding = await session.scalar(
            InferenceNodeSessionRow.__table__.select()
            .with_only_columns(InferenceNodeSessionRow.cp_backend_instance_id)
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
        )
        await session.execute(
            update(ControlPlaneBackendInstanceRow)
            .where(ControlPlaneBackendInstanceRow.cp_backend_instance_id == holding)
            .values(lease_renewed_at=stale_at, lease_expires_at=stale_at)
        )
        if renewal_report_id is not None:
            report = _update_error_report(renewal_report_id, inference_node_id, datetime.now(UTC))
            report.plane = "ERROR_REPORT_PLANE_CONTROL_PLANE"
            report.inference_node_id = None
            report.domain = "control-plane"
            report.operation = "record that the control plane is running"
            report.error_code = CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE
            report.involved_object_ids = {"cp_backend_instance_id": str(holding)}
            report.package_location = "CONTROL_PLANE"
            session.add(report)
        await session.commit()
    return inference_node_id


async def test_a_node_held_by_a_stale_instance_names_the_control_plane_and_its_report(
    api,
) -> None:
    """Issue #153: the node keeps its connection; the operator is not sent to check the
    node's machine and network, and the card opens the control plane's report."""
    client, sessions = api
    inference_node_id = await _node_held_by_a_stale_cp_backend_instance(
        sessions, renewal_report_id="___probe___-renewal-report"
    )

    node = await _listed(client, inference_node_id)

    assert node["connection_status"] == "disconnected"
    assert node["scheduling_eligible"] is False
    status = node["operator_connection_status"]
    assert status["status"] == "disconnected"
    assert status["error_report_id"] == "___probe___-renewal-report"
    assert "___probe___-renewal-report" in status["message"]
    assert "cause is on the control plane, not on the node" in status["message"]
    assert "check the machine and its network" not in status["message"]
    for word in INTERNAL_WORDS + ("lease", "backend instance"):
        assert word not in status["message"].lower(), (word, status["message"])
    assert len(status["message"]) < 1000


async def test_a_node_held_by_a_stale_instance_without_a_report_says_so(api) -> None:
    client, sessions = api
    inference_node_id = await _node_held_by_a_stale_cp_backend_instance(
        sessions, renewal_report_id=None
    )

    status = (await _listed(client, inference_node_id))["operator_connection_status"]

    assert status["error_report_id"] is None
    assert "cause is on the control plane" in status["message"]
    assert "No error report could be written" in status["message"]


async def test_a_node_whose_session_ran_out_keeps_the_plain_disconnected_message(api) -> None:
    """The node stopped renewing its own session: it is the node that went away."""
    client, sessions = api
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id, display_name="gpu-1")
    expired_at = datetime.now(UTC) - timedelta(minutes=2)
    async with sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow)
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .values(lease_renewed_at=expired_at, lease_expires_at=expired_at)
        )
        await session.commit()

    status = (await _listed(client, inference_node_id))["operator_connection_status"]

    assert status["status"] == "disconnected"
    assert "check the machine and its network" in status["message"]
    assert status["error_report_id"] is None
