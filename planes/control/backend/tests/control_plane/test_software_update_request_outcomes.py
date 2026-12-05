"""How an inference node's software update request ends: decided once, from the release
the node reports, its update notices and the deadline.

``decide_request_outcome`` is pure and is tested with explicit moments. Settling reads
the open request, its notices and the node's connection from the database, and writes
the outcome with one conditional update, so two control-plane backend instances that
settle the same request write one outcome and one error report.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ErrorReportRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    InferenceNodeSoftwareUpdateRequestRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.software_updates import request_outcomes
from control_plane.software_updates.domain import (
    SoftwareUpdateNoticeRecord,
    software_update_notice_record_from_protobuf,
)
from control_plane.software_updates.ingest import SoftwareUpdateIngester
from control_plane.software_updates.request_outcomes import (
    FAILED_NOTICE_SETTLE_TIME,
    INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE,
    RequestOutcome,
    decide_request_outcome,
    settle_open_software_update_request,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

T0 = datetime(2026, 12, 5, 9, 0, tzinfo=UTC)
NODE_ID = uuid.UUID(int=7)
REQUESTED = "5.10.4"
RUNNING = "5.10.2"


def notice(phase: str, message: str, occurred_at: datetime) -> SoftwareUpdateNoticeRecord:
    return SoftwareUpdateNoticeRecord(
        inference_node_id=NODE_ID,
        phase=phase,
        message=message,
        occurred_at=occurred_at,
        software_update_request_id=None,
    )


def decide(**overrides: Any) -> RequestOutcome | None:
    arguments: dict[str, Any] = {
        "inference_node_display_name": "gpu-1",
        "request_version": REQUESTED,
        "requested_at": T0,
        "reported_version": RUNNING,
        "connected": True,
        "notices": [],
        "now": T0 + timedelta(minutes=1),
    }
    arguments.update(overrides)
    return decide_request_outcome(**arguments)


# --- The decision ---------------------------------------------------------------------


def test_the_deadline_and_the_settle_time_are_the_agreed_values():
    assert INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE == timedelta(minutes=30)
    assert FAILED_NOTICE_SETTLE_TIME == timedelta(seconds=150)


def test_connected_on_the_requested_release_is_healthy():
    now = T0 + timedelta(minutes=4)
    outcome = decide(reported_version=REQUESTED, now=now)
    assert outcome is not None
    assert (outcome.outcome, outcome.outcome_message, outcome.finished_at) == ("healthy", None, now)


def test_requested_release_but_not_connected_is_open():
    assert decide(reported_version=REQUESTED, connected=False) is None


def test_reconnect_on_the_old_release_is_open():
    assert decide(reported_version=RUNNING, now=T0 + timedelta(minutes=10)) is None


def test_a_release_candidate_counts_only_in_its_own_spelling():
    """The pin names the exact release, a release candidate included: the node runs it
    when it reports that spelling, and a development build of the release counts the
    way it does for the pin the desired state skips sending."""
    candidate = "5.10.4-rc.2"
    healthy = decide(request_version=candidate, reported_version=candidate)
    assert healthy is not None and healthy.outcome == "healthy"
    assert decide(request_version=candidate, reported_version="5.10.4-rc.1") is None
    assert decide(request_version=REQUESTED, reported_version=candidate) is None
    development_build = decide(reported_version=f"{REQUESTED}-dirty")
    assert development_build is not None and development_build.outcome == "healthy"
    assert decide(reported_version="not a release") is None


def test_rolled_back_notice_ends_it():
    rolled_back_at = T0 + timedelta(minutes=5)
    outcome = decide(notices=[notice("rolled-back", "went back to 5.10.2", rolled_back_at)])
    assert outcome is not None
    assert (outcome.outcome, outcome.outcome_message, outcome.finished_at) == (
        "rolled-back",
        "went back to 5.10.2",
        rolled_back_at,
    )


def test_failed_notice_is_not_final_before_the_settle_time():
    failed_at = T0 + timedelta(seconds=60)
    assert (
        decide(notices=[notice("failed", "m", failed_at)], now=failed_at + timedelta(seconds=149))
        is None
    )


def test_failed_notice_is_final_after_the_settle_time():
    failed_at = T0 + timedelta(seconds=60)
    outcome = decide(
        notices=[notice("failed", "marker not cleared", failed_at)],
        now=failed_at + timedelta(seconds=150),
    )
    assert outcome is not None
    assert outcome.outcome == "failed" and outcome.outcome_message == "marker not cleared"


def test_failed_then_healthy_is_not_failed():
    notices = [
        notice("failed", "m", T0 + timedelta(seconds=60)),
        notice("healthy", "ok", T0 + timedelta(seconds=70)),
    ]
    assert decide(notices=notices, now=T0 + timedelta(minutes=10)) is None
    healthy = decide(notices=notices, reported_version=REQUESTED, now=T0 + timedelta(minutes=10))
    assert healthy is not None and healthy.outcome == "healthy"


def test_a_healthy_notice_alone_does_not_hold_the_request_open_past_the_deadline():
    notices = [notice("healthy", "ok", T0 + timedelta(minutes=2))]
    assert decide(notices=notices, now=T0 + timedelta(minutes=29)) is None
    outcome = decide(notices=notices, now=T0 + timedelta(minutes=30))
    assert outcome is not None and outcome.outcome == "failed"


def test_deadline_fails_with_the_last_report():
    now = T0 + timedelta(minutes=30)
    outcome = decide(
        notices=[notice("downloading", "file 2 of 3", T0 + timedelta(minutes=1))], now=now
    )
    assert outcome is not None
    assert outcome.outcome == "failed" and outcome.finished_at == now
    message = outcome.outcome_message or ""
    assert message.splitlines()[0] == (
        f"The update of inference node gpu-1 to {REQUESTED} did not finish in 30 minutes."
    )
    assert "Cause: downloading: file 2 of 3" in message and "Fix:" in message
    assert "(Servers)" in message and "(Updates)" in message
    assert decide(now=now - timedelta(seconds=1)) is None


def test_deadline_with_no_report_says_so():
    outcome = decide(connected=False, now=T0 + timedelta(minutes=30))
    assert outcome is not None
    assert "Cause: the inference node sent no report" in (outcome.outcome_message or "")


# --- The notice record ----------------------------------------------------------------


def test_the_notice_record_carries_the_request_it_names(caplog: pytest.LogCaptureFixture):
    request_id = uuid.uuid4()

    def record(software_update_request_id: str) -> SoftwareUpdateNoticeRecord:
        return software_update_notice_record_from_protobuf(
            inference_node_id=NODE_ID,
            notice=pb.SoftwareUpdateNotice(
                phase="healthy",
                message="___probe___",
                event_sequence=1,
                software_update_request_id=software_update_request_id,
            ),
            occurred_at=T0,
        )

    assert record(str(request_id)).software_update_request_id == request_id
    assert record("").software_update_request_id is None
    with caplog.at_level("WARNING"):
        assert record("___probe___-no-uuid").software_update_request_id is None
    assert "___probe___-no-uuid" in caplog.text


# --- Settling -------------------------------------------------------------------------


class _NoBus:
    async def publish(self, record: SoftwareUpdateNoticeRecord) -> None:
        del record


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    engine, session_factory = await create_sqlite_sessions(tmp_path / "outcomes.sqlite")
    yield session_factory
    await engine.dispose()


async def _node_with_open_request(
    session_factory: async_sessionmaker[AsyncSession],
    *,
    requested_at: datetime,
    version: str = REQUESTED,
) -> tuple[uuid.UUID, uuid.UUID]:
    """A connected node running RUNNING, pinned to ``version`` by an open request;
    returns the node's session id and the request id."""
    inference_node_session_id = await add_connected_inference_node(session_factory, NODE_ID)
    request_id = await _open_request(session_factory, requested_at=requested_at, version=version)
    async with session_factory() as session:
        node = await session.get(InferenceNodeRow, NODE_ID)
        assert node is not None
        node.lifecycle_manager_version = RUNNING
        await session.commit()
    return inference_node_session_id, request_id


async def _open_request(
    session_factory: async_sessionmaker[AsyncSession],
    *,
    requested_at: datetime,
    version: str = REQUESTED,
) -> uuid.UUID:
    """A new request, and the node's pin naming it, as the request route writes them."""
    request_id = uuid.uuid4()
    async with session_factory() as session:
        session.add(
            InferenceNodeSoftwareUpdateRequestRow(
                inference_node_software_update_request_id=request_id,
                inference_node_id=NODE_ID,
                version=version,
                manifest_sha256="a" * 64,
                requested_at=requested_at,
                from_version=RUNNING,
            )
        )
        await session.flush()
        pin = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
        if pin is None:
            pin = DesiredInferenceNodeLifecycleManagerReleaseRow(inference_node_id=NODE_ID)
            session.add(pin)
        pin.version = version
        pin.manifest_sha256 = "a" * 64
        pin.requested_at = requested_at
        pin.withdrawn_at = None
        pin.inference_node_software_update_request_id = request_id
        await session.commit()
    return request_id


async def _add_notice(
    session_factory: async_sessionmaker[AsyncSession],
    *,
    phase: str,
    message: str,
    occurred_at: datetime,
    request_id: uuid.UUID | None,
) -> None:
    async with session_factory() as session:
        highest = await session.scalar(select(func.max(SoftwareUpdateNoticeRow.event_sequence)))
        session.add(
            SoftwareUpdateNoticeRow(
                inference_node_id=NODE_ID,
                phase=phase,
                message=message,
                occurred_at=occurred_at,
                event_id=f"___probe___-{uuid.uuid4()}",
                event_sequence=(highest or 0) + 1,
                inference_node_software_update_request_id=request_id,
            )
        )
        await session.commit()


async def _rows(
    session_factory: async_sessionmaker[AsyncSession], request_id: uuid.UUID
) -> tuple[InferenceNodeSoftwareUpdateRequestRow, DesiredInferenceNodeLifecycleManagerReleaseRow]:
    async with session_factory() as session:
        request_row = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_id)
        pin_row = await session.get(DesiredInferenceNodeLifecycleManagerReleaseRow, NODE_ID)
    assert request_row is not None and pin_row is not None
    return request_row, pin_row


def _node_error_report(error_report_id: str, occurred_at: datetime) -> ErrorReportRow:
    """The error report an inference node sends for a failed software update."""
    return ErrorReportRow(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at,
        occurrence_count=1,
        plane="ERROR_REPORT_PLANE_INFERENCE_NODE",
        inference_node_id=NODE_ID,
        domain="inference-nodes",
        operation="software update",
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


async def test_notice_without_a_request_id_closes_the_open_request_by_time(sessions):
    """A node that does not state the request (an earlier release of the node software)
    still ends the request: its notice belongs to the open request by time."""
    requested_at = datetime.now(UTC) - timedelta(minutes=5)
    inference_node_session_id, request_id = await _node_with_open_request(
        sessions, requested_at=requested_at
    )
    ingester = SoftwareUpdateIngester(sessions, _NoBus())
    withdrawn = await ingester.record_software_update_notice(
        inference_node_id=NODE_ID,
        inference_node_session_id=inference_node_session_id,
        notice=pb.SoftwareUpdateNotice(
            phase="rolled-back",
            message="___probe___ went back to 5.10.2",
            event_sequence=1,
            software_update_request_id="",
        ),
        occurred_at=requested_at + timedelta(minutes=1),
        event_id="___probe___-rolled-back",
    )
    assert withdrawn
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "rolled-back" and pin_row.withdrawn_at is not None
    assert request_row.outcome_message == "___probe___ went back to 5.10.2"


async def test_a_notice_naming_a_request_the_control_plane_does_not_hold_is_matched_by_time(
    sessions, caplog: pytest.LogCaptureFixture
):
    requested_at = datetime.now(UTC) - timedelta(minutes=5)
    inference_node_session_id, request_id = await _node_with_open_request(
        sessions, requested_at=requested_at
    )
    unknown_request_id = uuid.uuid4()
    with caplog.at_level("WARNING"):
        withdrawn = await SoftwareUpdateIngester(sessions, _NoBus()).record_software_update_notice(
            inference_node_id=NODE_ID,
            inference_node_session_id=inference_node_session_id,
            notice=pb.SoftwareUpdateNotice(
                phase="rolled-back",
                message="___probe___ went back",
                event_sequence=1,
                software_update_request_id=str(unknown_request_id),
            ),
            occurred_at=requested_at + timedelta(minutes=1),
            event_id="___probe___-unknown-request",
        )
    assert withdrawn
    assert str(unknown_request_id) in caplog.text
    async with sessions() as session:
        stored = (await session.scalars(select(SoftwareUpdateNoticeRow))).one()
    assert stored.inference_node_software_update_request_id is None
    request_row, _pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "rolled-back"


async def test_late_notice_of_an_earlier_request_does_not_touch_the_new_one(sessions):
    requested_at = datetime.now(UTC) - timedelta(minutes=10)
    inference_node_session_id, request_a = await _node_with_open_request(
        sessions, requested_at=requested_at
    )
    async with sessions() as session:
        row_a = await session.get(InferenceNodeSoftwareUpdateRequestRow, request_a)
        assert row_a is not None
        row_a.outcome = "failed"
        row_a.finished_at = requested_at + timedelta(minutes=1)
        await session.commit()
    request_b = await _open_request(sessions, requested_at=requested_at + timedelta(minutes=2))
    ingester = SoftwareUpdateIngester(sessions, _NoBus())
    withdrawn = await ingester.record_software_update_notice(
        inference_node_id=NODE_ID,
        inference_node_session_id=inference_node_session_id,
        notice=pb.SoftwareUpdateNotice(
            phase="rolled-back",
            message="___probe___ the earlier attempt went back",
            event_sequence=1,
            software_update_request_id=str(request_a),
        ),
        occurred_at=requested_at + timedelta(minutes=3),
        event_id="___probe___-late-rolled-back",
    )
    assert not withdrawn
    request_row_b, pin_row = await _rows(sessions, request_b)
    assert request_row_b.outcome is None and pin_row.withdrawn_at is None
    async with sessions() as session:
        stored = (await session.scalars(select(SoftwareUpdateNoticeRow))).one()
    assert stored.inference_node_software_update_request_id == request_a


async def test_failed_request_withdraws_the_pin_and_keeps_the_report_id(sessions):
    requested_at = datetime.now(UTC) - timedelta(minutes=10)
    _session_id, request_id = await _node_with_open_request(sessions, requested_at=requested_at)
    failed_at = requested_at + timedelta(minutes=2)
    await _add_notice(
        sessions,
        phase="failed",
        message="___probe___ the new release did not report healthy",
        occurred_at=failed_at,
        request_id=request_id,
    )
    the_report_the_node_sent = "01aaaaaa-0000-7000-8000-0000000000a1"
    async with sessions() as session:
        session.add(_node_error_report(the_report_the_node_sent, failed_at))
        await session.commit()
    async with sessions() as session:
        outcome = await settle_open_software_update_request(
            session, NODE_ID, now=failed_at + FAILED_NOTICE_SETTLE_TIME
        )
    assert outcome is not None and outcome.outcome == "failed"
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed" and pin_row.withdrawn_at is not None
    assert request_row.outcome_message == "___probe___ the new release did not report healthy"
    assert request_row.error_report_id == the_report_the_node_sent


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


async def test_deadline_failure_writes_one_error_report(sessions, error_reports):
    requested_at = datetime.now(UTC) - timedelta(minutes=40)
    _session_id, request_id = await _node_with_open_request(sessions, requested_at=requested_at)
    async with sessions() as session:
        outcome = await settle_open_software_update_request(
            session, NODE_ID, now=requested_at + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE
        )
    assert outcome is not None and outcome.outcome == "failed"
    await drain_seed_tasks()
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "failed" and request_row.error_report_id is not None
    assert pin_row.withdrawn_at is not None
    message = request_row.outcome_message or ""
    assert "did not finish in 30 minutes" in message
    assert message.splitlines()[-1] == f"Report: {request_row.error_report_id}"
    async with sessions() as session:
        reports = (await session.scalars(select(ErrorReportRow))).all()
    assert [report.error_report_id for report in reports] == [request_row.error_report_id]
    # Operator words only: no internal component reaches the message.
    for internal in ("pin", "lifecycle manager", "management stream", "notice"):
        assert internal not in message.lower()


async def test_settling_twice_writes_once(sessions, monkeypatch: pytest.MonkeyPatch):
    """Two control-plane backend instances settle the same request: the conditional
    update lets one of them write the outcome and the error report."""
    requested_at = datetime.now(UTC) - timedelta(minutes=40)
    await _node_with_open_request(sessions, requested_at=requested_at)
    reports: list[dict[str, Any]] = []

    async def counting_report(**kwargs: Any) -> str:
        reports.append(kwargs)
        return "01aaaaaa-0000-7000-8000-0000000000b2"

    monkeypatch.setattr(request_outcomes, "record_error_report", counting_report)
    late = requested_at + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE + timedelta(seconds=1)
    async with sessions() as session_one, sessions() as session_two:
        # Both instances read the request while it is open, then each writes: the
        # second one decides on what it read before the first one wrote.
        read_while_open = {
            id(session): await request_outcomes.open_software_update_request(session, NODE_ID)
            for session in (session_one, session_two)
        }
        assert all(row is not None for row in read_while_open.values())

        async def read_before_either_wrote(
            database_session: AsyncSession, inference_node_id: uuid.UUID
        ) -> InferenceNodeSoftwareUpdateRequestRow | None:
            assert inference_node_id == NODE_ID
            return read_while_open[id(database_session)]

        monkeypatch.setattr(
            request_outcomes, "open_software_update_request", read_before_either_wrote
        )
        first = await settle_open_software_update_request(session_one, NODE_ID, now=late)
        second = await settle_open_software_update_request(session_two, NODE_ID, now=late)
    assert first is not None and second is None
    assert len(reports) == 1


async def test_hello_on_the_requested_release_closes_the_request_healthy(sessions):
    requested_at = datetime.now(UTC) - timedelta(minutes=3)
    _session_id, request_id = await _node_with_open_request(sessions, requested_at=requested_at)
    async with sessions() as session:
        current_session = (
            await session.scalars(
                select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_id == NODE_ID
                )
            )
        ).one()
    registry = InferenceNodeRegistry(sessions)
    await registry.register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(NODE_ID),
            boot_id="___probe___-boot-2",
            lifecycle_manager_version=REQUESTED,
            capabilities=pb.NodeCapabilities(hostname="gpu-1"),
        ),
        inference_node_session_id=uuid.uuid4(),
        control_plane_node_id=current_session.control_plane_node_id,
        cp_backend_instance_id=current_session.cp_backend_instance_id,
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome == "healthy" and pin_row.withdrawn_at is None
    assert request_row.finished_at is not None and request_row.error_report_id is None


async def test_hello_on_the_old_release_leaves_the_request_open(sessions):
    requested_at = datetime.now(UTC) - timedelta(minutes=3)
    _session_id, request_id = await _node_with_open_request(sessions, requested_at=requested_at)
    async with sessions() as session:
        current_session = (await session.scalars(select(InferenceNodeSessionRow))).one()
    await InferenceNodeRegistry(sessions).register_connection(
        inference_node_hello=pb.NodeHello(
            inference_node_id=str(NODE_ID),
            boot_id="___probe___-boot-2",
            lifecycle_manager_version=RUNNING,
            capabilities=pb.NodeCapabilities(hostname="gpu-1"),
        ),
        inference_node_session_id=uuid.uuid4(),
        control_plane_node_id=current_session.control_plane_node_id,
        cp_backend_instance_id=current_session.cp_backend_instance_id,
    )
    request_row, pin_row = await _rows(sessions, request_id)
    assert request_row.outcome is None and pin_row.withdrawn_at is None


async def test_node_with_no_open_request_is_left_alone(sessions):
    await add_connected_inference_node(sessions, NODE_ID)
    async with sessions() as session:
        assert await settle_open_software_update_request(
            session, NODE_ID, now=datetime.now(UTC)
        ) is None
