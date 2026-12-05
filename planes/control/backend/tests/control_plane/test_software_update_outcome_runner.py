"""The periodic pass that records inference node software update outcomes without a
page or a node message: the requests it decides, and the ways one pass can fail or be
skipped. The pass only records: the pin stays as the update left it.

Every pass is called directly with an explicit ``now``; nothing waits.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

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
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ErrorReportRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    InferenceNodeSoftwareUpdateRequestRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.software_updates import outcome_runner
from control_plane.software_updates.outcome_runner import (
    record_software_update_outcomes_once,
    run_software_update_outcome_pass_guarded,
)
from control_plane.software_updates.request_outcomes import (
    CONNECTED_ON_REQUESTED_RELEASE_HEALTHY_AFTER,
    INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
)

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

NODE_ID = uuid.UUID(int=11)
REQUESTED = "5.10.4"
RUNNING = "5.10.2"
BASE = datetime(2026, 12, 5, 9, 0, tzinfo=UTC)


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
                rolled_back_at=None,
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
    await record_software_update_outcomes_once(
        sessions, now=BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"
    assert request_row.error_report_id is not None
    reports = await _error_reports(sessions)
    assert [report.error_report_id for report in reports] == [request_row.error_report_id]
    # The pass only records: the pin stays in force, as the update left it.
    assert pin_row.rolled_back_at is None
    assert pin_row.inference_node_software_update_request_id == request_id


async def test_pass_ends_a_node_connected_on_the_release_for_150_seconds_healthy(sessions):
    """A healthy notice that was lost: the session's connected time reaches the decision."""
    connected_at = BASE + timedelta(minutes=1)
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    await _connect_the_node_since(sessions, connected_at, version=REQUESTED)
    before = connected_at + CONNECTED_ON_REQUESTED_RELEASE_HEALTHY_AFTER - timedelta(seconds=1)
    await record_software_update_outcomes_once(sessions, now=before)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome is None
    await record_software_update_outcomes_once(
        sessions, now=connected_at + timedelta(seconds=150)
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "healthy" and request_row.error_report_id is None
    assert pin_row.rolled_back_at is None


async def test_second_instance_skips_the_pass_while_the_lock_is_held(
    sessions, error_reports, monkeypatch: pytest.MonkeyPatch
):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    now = BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE

    async def lock_held_elsewhere(database_session: AsyncSession, key: str) -> bool:
        del database_session
        assert key == outcome_runner._OUTCOME_PASS_LOCK_KEY
        return False

    monkeypatch.setattr(outcome_runner, "try_advisory_transaction_lock", lock_held_elsewhere)
    await record_software_update_outcomes_once(sessions, now=now)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome is None


async def test_a_pass_that_fails_outside_its_guarded_steps_is_reported_and_the_next_one_runs(
    sessions, error_reports, monkeypatch: pytest.MonkeyPatch
):
    request_id = await _node_with_open_request(sessions, requested_at=BASE)
    now = BASE + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE
    working_query = outcome_runner._inference_node_ids_with_an_open_request

    async def broken_query(database_session: AsyncSession) -> list[uuid.UUID]:
        raise RuntimeError("___probe___ the node query broke")

    monkeypatch.setattr(outcome_runner, "_inference_node_ids_with_an_open_request", broken_query)
    await run_software_update_outcome_pass_guarded(sessions, now=now)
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
    await run_software_update_outcome_pass_guarded(sessions, now=now)
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed"
