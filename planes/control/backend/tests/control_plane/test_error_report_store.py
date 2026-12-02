"""The error reports table through its one store module.

Coalescing keeps a crash loop to one row; a node's replayed report is stored once; the
resume cursor spans replica events and node error reports, because they are one ordered
event stream per inference node.
"""

import uuid
from datetime import UTC, datetime, timedelta

import pytest

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    INFERENCE_NODE_PLANE,
    ErrorReportRecord,
    PackageLocation,
    PackageState,
    coalescing_key,
    new_error_report_id,
)
from control_plane.error_reports.store import (
    find_coalescing_candidate,
    get_error_report,
    get_error_report_record,
    increment_occurrence,
    insert_error_report,
    latest_error_report_event_sequence,
    list_error_reports,
    mark_available,
    mark_evicted,
    mark_partial,
    record_error_report_from_inference_node,
)
from control_plane.models import ObservedInferenceServiceReplicaEventRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


def _record(**overrides) -> ErrorReportRecord:
    fields = {
        "error_report_id": new_error_report_id(),
        "occurred_at": datetime(2026, 9, 6, 10, 0, tzinfo=UTC),
        "plane": CONTROL_PLANE_PLANE,
        "inference_node_id": None,
        "domain": "inference-services",
        "operation": "POST /api/v1/inference-services/deploy",
        "error": ErrorDetailView(
            code="unexpected-exception",
            message="FOREIGN KEY constraint failed",
            retryable=False,
            context={"deploy_profile_path": "rtx6k/model-a"},
        ),
        "exception_class_name": "sqlalchemy.exc.IntegrityError",
        "source_file": "control_plane/inference_services.py",
        "source_function": "deploy_inference_service",
        "source_line": 433,
        "involved_object_ids": {"deploy_profile_path": "rtx6k/model-a"},
        "correlation_id": None,
        "username": "operator",
        "client_ip": "10.0.0.4",
        "package_location": PackageLocation.CONTROL_PLANE,
    }
    fields.update(overrides)
    return ErrorReportRecord(**fields)


LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"


def test_every_free_text_field_of_a_record_is_redacted() -> None:
    """Spec section 10: a secret reaches no column, whichever column it was put in."""
    record = _record(
        operation=f"POST /api/v1/license-keys/activate {LICENSE_KEY}",
        involved_object_ids={
            "license_key": LICENSE_KEY,
            "deploy_profile_path": f"rtx6k/model-a {LICENSE_KEY}",
        },
        username=f"operator {LICENSE_KEY}",
        client_ip=f"10.0.0.4 {LICENSE_KEY}",
    )
    redacted = record.redacted()

    assert LICENSE_KEY not in redacted.operation
    assert "POST /api/v1/license-keys/activate" in redacted.operation
    assert LICENSE_KEY not in str(redacted.involved_object_ids)
    assert "rtx6k/model-a" in redacted.involved_object_ids["deploy_profile_path"]
    assert LICENSE_KEY not in redacted.username
    assert "operator" in redacted.username
    assert LICENSE_KEY not in redacted.client_ip
    assert "10.0.0.4" in redacted.client_ip


@pytest.mark.asyncio
async def test_a_report_whose_operation_holds_a_secret_still_coalesces(tmp_path) -> None:
    """Redaction must not move the coalescing key out from under the lookup that made it."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "coalesce-redacted.sqlite")
    record = _record(operation=f"POST /api/v1/license-keys/activate {LICENSE_KEY}")
    async with sessions() as session:
        await insert_error_report(session, record)
        await session.commit()
    async with sessions() as session:
        candidate = await find_coalescing_candidate(
            session, record.coalescing_key, since=record.occurred_at
        )
    assert candidate == record.error_report_id
    await engine.dispose()


def test_the_id_is_a_uuid_version_7_and_ids_sort_by_time() -> None:
    first = new_error_report_id()
    second = new_error_report_id()
    assert uuid.UUID(first).version == 7
    assert len(first) == 36
    assert first < second


def test_the_coalescing_key_covers_the_involved_objects() -> None:
    base = dict(
        plane=CONTROL_PLANE_PLANE,
        inference_node_id=None,
        domain="inference-services",
        operation="reconcile inference service replica",
        error_code="unexpected-exception",
        exception_class_name="RuntimeError",
        source_file="control_plane/inference_services.py",
        source_line=433,
    )
    one_replica = coalescing_key(**base, involved_object_ids={"inference_service_replica_id": "a"})
    same_replica = coalescing_key(**base, involved_object_ids={"inference_service_replica_id": "a"})
    other_replica = coalescing_key(**base, involved_object_ids={"inference_service_replica_id": "b"})
    assert one_replica == same_replica  # a crash loop coalesces
    assert one_replica != other_replica  # ten replicas failing give ten rows
    assert len(one_replica) == 64


@pytest.mark.asyncio
async def test_a_pending_row_becomes_available_partial_or_evicted(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "reports.sqlite")
    record = _record()
    async with sessions() as session:
        await insert_error_report(session, record)
        await session.commit()

    async with sessions() as session:
        stored = await get_error_report(session, record.error_report_id)
    assert stored.package_state == PackageState.PENDING
    assert stored.occurrence_count == 1
    assert stored.error.message == "FOREIGN KEY constraint failed"

    async with sessions() as session:
        await mark_available(
            session,
            record.error_report_id,
            package_size_bytes=4096,
            package_files=[{"path": "manifest.json", "byte_size": 512, "description": "The report"}],
        )
        await session.commit()
    async with sessions() as session:
        stored = await get_error_report(session, record.error_report_id)
    assert stored.package_state == PackageState.AVAILABLE
    assert stored.package_size_bytes == 4096
    assert [package_file.path for package_file in stored.package_files] == ["manifest.json"]

    async with sessions() as session:
        await mark_partial(
            session,
            record.error_report_id,
            reason="Collector exited with status 1: MemoryError: cannot allocate 900 MiB",
        )
        await session.commit()
    async with sessions() as session:
        stored = await get_error_report(session, record.error_report_id)
    assert stored.package_state == PackageState.PARTIAL
    # The complete reason survives, not just "collector failed".
    assert "MemoryError: cannot allocate 900 MiB" in stored.package_state_reason

    async with sessions() as session:
        await mark_evicted(
            session,
            record.error_report_id,
            reason="Deleted to stay under the 2 GiB error report package cap",
        )
        await session.commit()
    async with sessions() as session:
        stored = await get_error_report(session, record.error_report_id)
    assert stored.package_state == PackageState.EVICTED
    # The bytes are gone and the row says so; the report itself is kept.
    assert stored.package_size_bytes == 0
    async with sessions() as session:
        evicted = await get_error_report_record(session, record.error_report_id)
    assert evicted.package_state is PackageState.EVICTED
    await engine.dispose()


@pytest.mark.asyncio
async def test_coalescing_inside_the_window_and_a_new_row_outside_it(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "coalescing.sqlite")
    occurred_at = datetime(2026, 9, 6, 10, 0, tzinfo=UTC)
    record = _record(occurred_at=occurred_at)
    async with sessions() as session:
        await insert_error_report(session, record)
        await session.commit()

    async with sessions() as session:
        candidate = await find_coalescing_candidate(
            session, record.coalescing_key, since=occurred_at + timedelta(seconds=30)
        )
        assert candidate == record.error_report_id
        await increment_occurrence(
            session, candidate, occurred_at=occurred_at + timedelta(seconds=30)
        )
        await session.commit()
    async with sessions() as session:
        stored = await get_error_report(session, record.error_report_id)
    assert stored.occurrence_count == 2
    assert stored.last_occurred_at == occurred_at + timedelta(seconds=30)

    async with sessions() as session:
        assert (
            await find_coalescing_candidate(
                session, record.coalescing_key, since=occurred_at + timedelta(seconds=91)
            )
            is None
        )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_start_time_repeat_joins_the_newest_report_however_old_and_never_an_evicted_one(
    tmp_path,
) -> None:
    """Decision E7 (issue #350): a problem a start reports at every start joins the
    report an earlier start wrote however long ago that report last occurred -- the
    sixty-second window that keeps one report per streak does not apply. An evicted
    report is never joined: the repeat writes a report with a package of its own, and
    when more than one report carries the key, the newest is the one joined."""
    engine, sessions = await create_sqlite_sessions(
        tmp_path / "coalescing-across-starts.sqlite"
    )
    at_the_earlier_start = datetime(2026, 9, 6, 10, 0, tzinfo=UTC)
    a_month_later = at_the_earlier_start + timedelta(days=30)
    persisted = _record(occurred_at=at_the_earlier_start)
    async with sessions() as session:
        await insert_error_report(session, persisted)
        await session.commit()

    async with sessions() as session:
        # The streak window finds nothing a month later: a repeat outside it is a
        # report of its own.
        assert (
            await find_coalescing_candidate(
                session, persisted.coalescing_key, since=a_month_later
            )
            is None
        )
        # A start-time repeat joins the report however long ago it last occurred.
        assert (
            await find_coalescing_candidate(
                session, persisted.coalescing_key, since=a_month_later, within=None
            )
            == persisted.error_report_id
        )

    async with sessions() as session:
        await mark_evicted(
            session,
            persisted.error_report_id,
            reason="Deleted to stay under the 2 GiB error report package cap",
        )
        await session.commit()
    async with sessions() as session:
        # An evicted report is never joined, however old or new: counting the repeat
        # on it would leave the operator with a failure that has no package.
        assert (
            await find_coalescing_candidate(
                session, persisted.coalescing_key, since=a_month_later, within=None
            )
            is None
        )

    written_because_the_first_was_evicted = _record(occurred_at=a_month_later)
    async with sessions() as session:
        await insert_error_report(session, written_because_the_first_was_evicted)
        await session.commit()
    async with sessions() as session:
        assert (
            await find_coalescing_candidate(
                session, persisted.coalescing_key, since=a_month_later, within=None
            )
            == written_because_the_first_was_evicted.error_report_id
        )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_report_is_stored_once_and_moves_its_streams_cursor(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "node-reports.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    report = pb.ErrorReport(
        error_report_id=new_error_report_id(),
        plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
        inference_node_id=str(inference_node_id),
        domain="inference-services",
        operation="reconcile inference service replica",
        error=pb.ErrorDetail(
            code="container-exited",
            message="container kserve-container exited with code 1",
            retryable=True,
        ),
        exception_class_name="",
        source_file="lifecycle_manager/reconciliation/inference_service_replicas.py",
        source_function="reconcile",
        source_line=214,
        involved_object_ids={"inference_service_replica_id": "r-1"},
        package_size_bytes=8192,
        package_files=[
            pb.ErrorReportPackageFile(
                path="containers/kserve-container.log",
                byte_size=4096,
                description="Last 5000 lines of the container's log",
            )
        ],
        event_sequence=11,
    )
    report.occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 0, tzinfo=UTC))

    async with sessions() as session:
        assert (
            await record_error_report_from_inference_node(session, report, inference_node_id)
        ).inserted
        await session.commit()
    async with sessions() as session:
        first = await get_error_report(session, report.error_report_id)
    assert first.plane == INFERENCE_NODE_PLANE
    assert first.package_location == PackageLocation.INFERENCE_NODE
    assert first.package_state == PackageState.AVAILABLE
    assert first.error.code == "container-exited"
    assert first.package_files[0].description.startswith("Last 5000 lines")
    assert first.event_sequence == 11
    async with sessions() as session:
        # A replay after a reconnect is expected and harmless: same id, no second row.
        assert not (
            await record_error_report_from_inference_node(session, report, inference_node_id)
        ).inserted
        await session.commit()

    # The node coalesced another occurrence and its package was evicted there.
    repeat = pb.ErrorReport()
    repeat.CopyFrom(report)
    repeat.occurrence_count = 4
    repeat.last_occurred_at.FromDatetime(datetime(2026, 9, 6, 10, 5, tzinfo=UTC))
    repeat.package_state = pb.ERROR_REPORT_PACKAGE_STATE_EVICTED
    repeat.package_state_reason = "Deleted to stay under this node's 2 GiB package cap"
    repeat.package_size_bytes = 0
    repeat.event_sequence = 14
    async with sessions() as session:
        assert not (
            await record_error_report_from_inference_node(session, repeat, inference_node_id)
        ).inserted
        await session.commit()
    async with sessions() as session:
        updated = await get_error_report(session, report.error_report_id)
        assert len(await list_error_reports(session)) == 1
    assert updated.occurrence_count == 4
    assert updated.last_occurred_at == datetime(2026, 9, 6, 10, 5, tzinfo=UTC)
    assert updated.package_state == PackageState.EVICTED
    assert "2 GiB package cap" in updated.package_state_reason
    assert updated.event_sequence == 14
    # What happened at the moment of failure never changes.
    assert updated.operation == "reconcile inference service replica"
    assert updated.occurred_at == datetime(2026, 9, 6, 10, 0, tzinfo=UTC)

    # The error report stream's cursor follows the last arrival.
    async with sessions() as session:
        assert await latest_error_report_event_sequence(session, inference_node_id) == 14
    await engine.dispose()


@pytest.mark.asyncio
async def test_list_filters_by_plane_domain_node_and_crashes_only(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "list.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        await insert_error_report(session, _record(occurred_at=datetime(2026, 9, 6, 10, 0, tzinfo=UTC)))
        await insert_error_report(
            session,
            _record(
                occurred_at=datetime(2026, 9, 6, 11, 0, tzinfo=UTC),
                domain="model-weights",
                error=ErrorDetailView(
                    code="download-failed", message="disk full", retryable=True, context={}
                ),
            ),
        )
        await insert_error_report(
            session,
            _record(
                occurred_at=datetime(2026, 9, 6, 12, 0, tzinfo=UTC),
                plane=INFERENCE_NODE_PLANE,
                inference_node_id=inference_node_id,
                package_location=PackageLocation.INFERENCE_NODE,
            ),
        )
        await session.commit()

    async with sessions() as session:
        newest_first = await list_error_reports(session)
        assert [view.domain for view in newest_first] == [
            "inference-services", "model-weights", "inference-services"
        ]
        assert len(await list_error_reports(session, plane=INFERENCE_NODE_PLANE)) == 1
        assert len(await list_error_reports(session, domain="model-weights")) == 1
        assert len(await list_error_reports(session, inference_node_id=inference_node_id)) == 1
        assert len(await list_error_reports(session, crashes_only=True)) == 2
        assert (
            len(
                await list_error_reports(
                    session, occurred_before=datetime(2026, 9, 6, 11, 30, tzinfo=UTC)
                )
            )
            == 2
        )
        assert [
            view.occurred_at
            for view in await list_error_reports(
                session, occurred_after=datetime(2026, 9, 6, 11, 0, tzinfo=UTC)
            )
        ] == [datetime(2026, 9, 6, 12, 0, tzinfo=UTC)]
        assert len(await list_error_reports(session, page_size=1)) == 1
    await engine.dispose()


def _replica_event_row(
    inference_node_id: uuid.UUID, event_sequence: int
) -> ObservedInferenceServiceReplicaEventRow:
    occurred_at = datetime(2026, 9, 6, 10, 0, tzinfo=UTC)
    return ObservedInferenceServiceReplicaEventRow(
        event_id=f"event-{event_sequence}",
        inference_node_id=inference_node_id,
        inference_service_replica_id="r-1",
        event_sequence=event_sequence,
        desired_state_revision=7,
        spec_fingerprint="fingerprint",
        transition_id=f"transition-{event_sequence}",
        occurred_at=occurred_at,
        phase_from="INFERENCE_SERVICE_REPLICA_PHASE_STARTING",
        phase_to="INFERENCE_SERVICE_REPLICA_PHASE_FAILED",
        kind="docker-call-failed",
        error=None,
        context={},
        error_report_id=None,
        received_at=occurred_at,
    )


@pytest.mark.parametrize(
    ("replica_event_sequence", "error_report_sequence"), [(5, 9), (9, 5)]
)
@pytest.mark.asyncio
async def test_the_error_report_cursor_is_its_own_stream(
    tmp_path, replica_event_sequence: int, error_report_sequence: int
) -> None:
    """Replica events and error reports are separate event streams per inference node.

    Each stream resumes from its own cursor, so one stream's progress -- or one stuck
    event in it -- never moves or holds up the other's.
    """
    engine, sessions = await create_sqlite_sessions(
        tmp_path / f"cursor-{replica_event_sequence}-{error_report_sequence}.sqlite"
    )
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add(_replica_event_row(inference_node_id, replica_event_sequence))
        await insert_error_report(
            session,
            _record(
                plane=INFERENCE_NODE_PLANE,
                inference_node_id=inference_node_id,
                package_location=PackageLocation.INFERENCE_NODE,
                event_sequence=error_report_sequence,
            ),
        )
        await session.commit()

    async with sessions() as session:
        cursor = await latest_error_report_event_sequence(session, inference_node_id)
    # The error report stream's cursor is its own: a replica event with a higher
    # sequence on the node's other stream never moves it.
    assert cursor == error_report_sequence
    await engine.dispose()


def test_the_primary_key_is_named_as_the_migration_names_it() -> None:
    """A constraint the migration named and the model did not is one nothing can alter."""
    from control_plane.models import ErrorReportRow

    assert ErrorReportRow.__table__.primary_key.name == "pk_error_reports"


@pytest.mark.asyncio
async def test_list_filters_by_error_code_inference_service_and_replica(tmp_path) -> None:
    """The questions an investigation asks first: every report of one failure kind, and
    every report about one inference service or one of its replicas, without scanning the
    whole list."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "list-by-object.sqlite")
    inference_service_id = uuid.uuid4()
    replica_id = uuid.uuid4()
    other_replica_id = uuid.uuid4()
    async with sessions() as session:
        await insert_error_report(
            session,
            _record(
                occurred_at=datetime(2026, 9, 6, 10, 0, tzinfo=UTC),
                error=ErrorDetailView(
                    code="inference-service-replica-container-exited",
                    message="exited with code 0",
                    retryable=True,
                    context={},
                ),
                involved_object_ids={
                    "inference_service_id": str(inference_service_id),
                    "inference_service_replica_id": str(replica_id),
                },
            ),
        )
        await insert_error_report(
            session,
            _record(
                occurred_at=datetime(2026, 9, 6, 11, 0, tzinfo=UTC),
                error=ErrorDetailView(
                    code="gpu-vram-drain-timeout", message="waited 120s", retryable=True, context={}
                ),
                involved_object_ids={
                    "inference_service_id": str(inference_service_id),
                    "inference_service_replica_id": str(other_replica_id),
                },
            ),
        )
        await insert_error_report(
            session, _record(occurred_at=datetime(2026, 9, 6, 12, 0, tzinfo=UTC))
        )
        await session.commit()

    async with sessions() as session:
        by_code = await list_error_reports(
            session, error_code="inference-service-replica-container-exited"
        )
        assert [view.error.code for view in by_code] == [
            "inference-service-replica-container-exited"
        ]
        by_service = await list_error_reports(session, inference_service_id=inference_service_id)
        assert {view.error.code for view in by_service} == {
            "inference-service-replica-container-exited",
            "gpu-vram-drain-timeout",
        }
        by_replica = await list_error_reports(session, inference_service_replica_id=replica_id)
        assert [view.involved_object_ids["inference_service_replica_id"] for view in by_replica] == [
            str(replica_id)
        ]
        assert await list_error_reports(session, inference_service_replica_id=uuid.uuid4()) == []
    await engine.dispose()
