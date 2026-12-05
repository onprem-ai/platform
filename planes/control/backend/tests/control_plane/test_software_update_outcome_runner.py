"""The periodic pass that records software update outcomes without a page or a node
message: the inference node requests it decides, the control plane's own update it
records, and the ways one pass can fail or be skipped.

Every pass is called directly with an explicit ``now``; nothing waits.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneSoftwareUpdateRequestRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ErrorReportRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    InferenceNodeSoftwareUpdateRequestRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.software_updates import outcome_runner
from control_plane.software_updates.control_plane_updates import UpdateSidecarClient
from control_plane.software_updates.outcome_runner import (
    desired_state_announcer,
    record_software_update_outcomes_once,
    run_software_update_outcome_pass_guarded,
)
from control_plane.software_updates.request_outcomes import (
    FAILED_NOTICE_SETTLE_TIME,
    INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
)

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

NODE_ID = uuid.UUID(int=11)
REQUESTED = "5.10.4"
RUNNING = "5.10.2"
BASE = datetime(2026, 12, 5, 9, 0, tzinfo=UTC)


class FakeSidecar:
    """The update-sidecar's status, answered from a dict; counts the reads."""

    def __init__(self, status: dict[str, Any] | Exception) -> None:
        self.status = status
        self.status_calls = 0

    async def read_status(self) -> dict[str, Any]:
        self.status_calls += 1
        if isinstance(self.status, Exception):
            raise self.status
        return self.status


def as_sidecar(fake: FakeSidecar) -> UpdateSidecarClient:
    """The fake where the pass wants the client (the pass only reads the status)."""
    return fake  # type: ignore[return-value]


class Announcements:
    """Records the nodes the pass sent a new desired state."""

    def __init__(self) -> None:
        self.inference_node_ids: list[uuid.UUID] = []

    async def __call__(self, inference_node_id: uuid.UUID) -> None:
        self.inference_node_ids.append(inference_node_id)


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    engine, session_factory = await create_sqlite_sessions(tmp_path / "runner.sqlite")
    yield session_factory
    await engine.dispose()


@pytest.fixture
async def error_reports(sessions) -> AsyncIterator[None]:
    async def _no_collection(error_report_id: str) -> None:
        del error_report_id

    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    yield
    await drain_seed_tasks()
    configure_error_reports()


async def _node_with_open_request(
    sessions: async_sessionmaker[AsyncSession], *, requested_at: datetime
) -> uuid.UUID:
    """A node running RUNNING, pinned to REQUESTED by an open request; returns the
    request id."""
    await add_connected_inference_node(sessions, NODE_ID)
    # Connected on the old release since the request was made, with leases that are live
    # at every moment these tests decide at.
    await _connect_the_node_since(sessions, requested_at, version=RUNNING)
    request_id = uuid.uuid4()
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, NODE_ID)
        assert node is not None
        node.lifecycle_manager_version = RUNNING
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_software_update_request_id=request_id,
                inference_node_id=NODE_ID,
                version=REQUESTED,
                manifest_sha256="a" * 64,
                requested_at=requested_at,
                from_version=RUNNING,
            )
        )
        await session.flush()
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=NODE_ID,
                version=REQUESTED,
                manifest_sha256="a" * 64,
                requested_at=requested_at,
                withdrawn_at=None,
                inference_node_software_update_request_id=request_id,
            )
        )
        await session.commit()
    return request_id


async def _connect_the_node_since(
    sessions: async_sessionmaker[AsyncSession], connected_at: datetime, *, version: str
) -> None:
    """The node's session began at ``connected_at`` on ``version``, and its leases run
    long enough to be live at every moment these tests decide at."""
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, NODE_ID)
        assert node is not None
        node.lifecycle_manager_version = version
        node_session = (await session.scalars(select(InferenceNodeSessionRow))).one()
        node_session.connected_at = connected_at
        node_session.lease_renewed_at = connected_at
        node_session.lease_expires_at = connected_at + timedelta(hours=2)
        instance = (await session.scalars(select(ControlPlaneBackendInstanceRow))).one()
        instance.lease_expires_at = connected_at + timedelta(hours=2)
        await session.commit()


async def _rows(
    sessions: async_sessionmaker[AsyncSession], request_id: uuid.UUID
) -> tuple[InferenceNodeSoftwareUpdateRequestRow, DesiredInferenceNodeLifecycleManagerReleaseRow]:
    async with sessions() as session:
        request_row = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_id)
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    assert request_row is not None and pin_row is not None
    return request_row, pin_row


async def _error_reports(sessions: async_sessionmaker[AsyncSession]) -> list[ErrorReportRow]:
    await drain_seed_tasks()
    async with sessions() as session:
        return list((await session.scalars(select(ErrorReportRow))).all())


async def test_pass_closes_a_node_request_past_its_deadline(sessions, error_reports):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    announcements = Announcements()
    await record_software_update_outcomes_once(
        sessions,
        None,
        announcements,
        now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"
    assert pin_row.withdrawn_at is not None
    assert request_row.error_report_id is not None
    reports = await _error_reports(sessions)
    assert [report.error_report_id for report in reports] == [request_row.error_report_id]
    # The pin was withdrawn, so the node is sent its new desired state.
    assert announcements.inference_node_ids == [NODE_ID]


async def test_pass_ends_a_node_connected_on_the_release_for_the_settle_time_healthy(sessions):
    """A healthy notice that was lost: the session's connected time reaches the decision."""
    connected_at = BASE + timedelta(minutes=1)
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    await _connect_the_node_since(sessions, connected_at, version=REQUESTED)
    announcements = Announcements()
    before = connected_at + FAILED_NOTICE_SETTLE_TIME - timedelta(seconds=1)
    await record_software_update_outcomes_once(sessions, None, announcements, now=before)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome is None
    await record_software_update_outcomes_once(
        sessions, None, announcements, now=connected_at + timedelta(seconds=150)
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "healthy" and request_row.error_report_id is None
    assert pin_row.withdrawn_at is None
    # A healthy update keeps its pin: the node needs no new desired state.
    assert announcements.inference_node_ids == []


async def test_pass_without_a_sidecar_still_settles_node_requests(sessions, error_reports):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    await record_software_update_outcomes_once(
        sessions,
        None,
        Announcements(),
        now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE + timedelta(seconds=1),
    )
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"


async def test_pass_records_a_finished_control_plane_update(sessions):
    request_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneSoftwareUpdateRequestRow(
                control_plane_software_update_request_id=request_id,
                from_version=RUNNING,
                target_version=REQUESTED,
                manifest_sha256="b" * 64,
                requested_by_user_id=None,
                requested_at=datetime.now(UTC) - timedelta(minutes=10),
            )
        )
        await session.commit()
    sidecar = FakeSidecar(
        {
            "update_status": {
                "phase": "healthy",
                "update_request_id": str(request_id),
                "message": "___probe___ the control plane runs the new release",
            },
            "update_job": {"update_request_id": str(request_id), "running": False},
        }
    )
    await record_software_update_outcomes_once(
        sessions, as_sidecar(sidecar), Announcements(), now=BASE
    )
    async with sessions() as session:
        row = await session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
    assert row is not None
    assert row.outcome == "healthy" and row.finished_at is not None
    assert sidecar.status_calls == 1


async def test_a_failing_pass_writes_one_error_report_and_does_not_raise(
    sessions, error_reports
):
    sidecar = FakeSidecar(RuntimeError("___probe___ the update-sidecar answered nonsense"))
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    await record_software_update_outcomes_once(
        sessions,
        as_sidecar(sidecar),
        Announcements(),
        now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
    )
    reports = await _error_reports(sessions)
    sidecar_reports = [
        report
        for report in reports
        if report.error_code == outcome_runner.CONTROL_PLANE_UPDATE_OUTCOME_FAILED_CODE
    ]
    assert len(sidecar_reports) == 1
    assert "___probe___ the update-sidecar answered nonsense" in str(
        sidecar_reports[0].error_context
    )
    # The control plane half failing does not stop the inference node half.
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"


async def test_a_node_whose_desired_state_cannot_be_sent_is_reported_and_the_pass_goes_on(
    sessions, error_reports
):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)

    async def broken_announce(inference_node_id: uuid.UUID) -> None:
        raise RuntimeError(f"___probe___ cannot push to {inference_node_id}")

    await record_software_update_outcomes_once(
        sessions,
        None,
        broken_announce,
        now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
    )
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"
    codes = [report.error_code for report in await _error_reports(sessions)]
    assert outcome_runner.INFERENCE_NODE_DESIRED_STATE_AFTER_UPDATE_FAILED_CODE in codes


async def test_second_instance_skips_the_pass_while_the_lock_is_held(
    sessions, monkeypatch: pytest.MonkeyPatch
):
    sidecar = FakeSidecar({})
    await record_software_update_outcomes_once(
        sessions, as_sidecar(sidecar), Announcements(), now=BASE
    )
    assert sidecar.status_calls == 1

    async def lock_held_elsewhere(database_session: AsyncSession, key: str) -> bool:
        del database_session
        assert key == outcome_runner._OUTCOME_PASS_LOCK_KEY
        return False

    monkeypatch.setattr(outcome_runner, "try_advisory_transaction_lock", lock_held_elsewhere)
    await record_software_update_outcomes_once(
        sessions, as_sidecar(sidecar), Announcements(), now=BASE
    )
    assert sidecar.status_calls == 1


async def test_a_pass_that_fails_outside_its_guarded_steps_is_reported_and_the_next_one_runs(
    sessions, error_reports, monkeypatch: pytest.MonkeyPatch
):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    now = BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE
    working_query = outcome_runner._inference_node_ids_with_an_open_request

    async def broken_query(database_session: AsyncSession) -> list[uuid.UUID]:
        raise RuntimeError("___probe___ the node query broke")

    monkeypatch.setattr(outcome_runner, "_inference_node_ids_with_an_open_request", broken_query)
    await run_software_update_outcome_pass_guarded(sessions, None, Announcements(), now=now)
    reports = [
        report
        for report in await _error_reports(sessions)
        if report.error_code == outcome_runner.OUTCOME_PASS_FAILED_CODE
    ]
    assert len(reports) == 1
    assert "___probe___ the node query broke" in str(reports[0].error_context)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome is None

    monkeypatch.setattr(outcome_runner, "_inference_node_ids_with_an_open_request", working_query)
    await run_software_update_outcome_pass_guarded(sessions, None, Announcements(), now=now)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"


async def _pin(sessions: async_sessionmaker[AsyncSession]) -> DesiredInferenceNodeLifecycleManagerReleaseRow:
    async with sessions() as session:
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    assert pin_row is not None
    return pin_row


async def test_an_announcement_that_failed_is_made_again_until_it_succeeds(
    sessions, error_reports
):
    await _node_with_open_request(sessions, requested_at=BASE)
    now = BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE

    async def broken_announce(inference_node_id: uuid.UUID) -> None:
        raise RuntimeError(f"___probe___ cannot push to {inference_node_id}")

    await record_software_update_outcomes_once(sessions, None, broken_announce, now=now)
    pin_row = await _pin(sessions)
    assert pin_row.withdrawn_at is not None and pin_row.withdrawal_announced_at is None
    codes = [report.error_code for report in await _error_reports(sessions)]
    assert outcome_runner.INFERENCE_NODE_DESIRED_STATE_AFTER_UPDATE_FAILED_CODE in codes

    # The request is closed; the pin's own record says the node was not told, so the next
    # pass announces again.
    announcements = Announcements()
    announced_at = now + timedelta(seconds=5)
    await record_software_update_outcomes_once(sessions, None, announcements, now=announced_at)
    assert announcements.inference_node_ids == [NODE_ID]
    assert (await _pin(sessions)).withdrawal_announced_at is not None


async def test_after_a_successful_announcement_there_is_no_further_one(sessions, error_reports):
    """Also for a node in update_required, whose push builds no revision: the pin's own
    mark ends the retries, not a revision."""
    await _node_with_open_request(sessions, requested_at=BASE)
    now = BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE
    announcements = Announcements()  # builds no revision, as a pin-only push does
    for seconds in (0, 5, 10):
        await record_software_update_outcomes_once(
            sessions, None, announcements, now=now + timedelta(seconds=seconds)
        )
    assert announcements.inference_node_ids == [NODE_ID]


async def test_the_bus_announcement_follows_a_failed_push_and_the_node_stays_unmarked(
    sessions, error_reports
):
    await _node_with_open_request(sessions, requested_at=BASE)
    published: list[uuid.UUID] = []

    class BrokenService:
        async def push_desired_state(
            self, inference_node_id: uuid.UUID, *, force_new_revision: bool
        ) -> bool:
            raise RuntimeError(f"___probe___ cannot push to {inference_node_id}")

    class RecordingBus:
        async def publish_inference_node_state_changed(
            self, *, event_type: str, inference_node_id: uuid.UUID
        ) -> None:
            del event_type
            published.append(inference_node_id)

    await record_software_update_outcomes_once(
        sessions,
        None,
        desired_state_announcer(BrokenService(), RecordingBus()),
        now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
    )
    assert published == [NODE_ID]
    pin_row = await _pin(sessions)
    assert pin_row.withdrawn_at is not None and pin_row.withdrawal_announced_at is None
    reports = [
        report
        for report in await _error_reports(sessions)
        if report.error_code == outcome_runner.INFERENCE_NODE_DESIRED_STATE_AFTER_UPDATE_FAILED_CODE
    ]
    assert len(reports) == 1 and "___probe___ cannot push" in str(reports[0].error_context)
