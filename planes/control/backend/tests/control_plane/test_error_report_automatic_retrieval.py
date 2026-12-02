"""Packages travel by themselves: the node's oldest package goes first, one at a time.

An inference node is disposable, so a package left on it is lost with it
(docs/architecture/error-reports.md). The control plane retrieves each
package soon after its report arrives; while one of a node's packages is on its way, the next
waits, so a burst of failures never competes with the node's inference traffic.
"""

import asyncio
import tempfile
import uuid
from datetime import UTC, datetime, timedelta
from unittest.mock import AsyncMock

import pytest
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from sqlalchemy import select

from control_plane.error_reports.domain import PackageState
from control_plane.error_reports.store import (
    RETRIEVAL_RETRY_BACKOFF,
    mark_retrieval_failed,
    mark_retrieved,
    next_package_to_retrieve,
    record_error_report_from_inference_node,
)
from control_plane.file_transfers import coordinator as coordinator_module
from control_plane.file_transfers.coordinator import FileTransferCoordinator
from control_plane.package_store import MemoryPackageStore
from control_plane.management import InferenceManagementService
from control_plane.models import ErrorReportRow

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_error_report_ingest import _error_report
from tests.control_plane.test_management_desired_state import (
    _ContextStub,
    _DesiredStateBuilderStub,
)


def _report(error_report_id: str, occurred_at: datetime, sequence: int) -> pb.ErrorReport:
    report = pb.ErrorReport(
        error_report_id=error_report_id,
        plane=pb.ERROR_REPORT_PLANE_INFERENCE_NODE,
        domain="inference-services",
        operation="reconcile inference service replica",
        error=pb.ErrorDetail(code="inference-service-replica-container-exited", message="exited"),
        event_sequence=sequence,
        occurrence_count=1,
        package_state=pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
        package_size_bytes=1_400_000,
    )
    report.occurred_at.FromDatetime(occurred_at)
    return report


@pytest.mark.asyncio
async def test_the_oldest_package_goes_first_and_one_at_a_time(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "retrieval.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    moment = datetime(2026, 11, 29, 22, 0, tzinfo=UTC)
    older = "0198c2f4-1c2d-7abc-8def-000000000001"
    newer = "0198c2f4-1c2d-7abc-8def-000000000002"
    async with sessions() as session:
        await record_error_report_from_inference_node(
            session, _report(newer, moment + timedelta(minutes=5), 2), inference_node_id
        )
        await record_error_report_from_inference_node(
            session, _report(older, moment, 1), inference_node_id
        )
        await session.commit()

        assert await next_package_to_retrieve(session, inference_node_id) == older
        assert await next_package_to_retrieve(session, uuid.uuid4()) is None

        row = await session.get(ErrorReportRow, older)
        assert row is not None
        row.package_state = PackageState.RETRIEVING.value
        await session.flush()
        # One of the node's packages is on its way: the next waits.
        assert await next_package_to_retrieve(session, inference_node_id) is None

        row.package_state = PackageState.EVICTED.value
        await session.flush()
        # Nothing on its way, and the evicted one cannot be retrieved: the next goes.
        assert await next_package_to_retrieve(session, inference_node_id) == newer
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_arriving_report_sends_the_node_a_file_transfer_request() -> None:
    """Nobody presses a button: the report's arrival asks the node for its package."""
    from control_plane.error_reports.store import ErrorReportIngestOutcome

    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    registry.register_connection.return_value = uuid.uuid4()
    registry.record_error_report_from_inference_node.return_value = ErrorReportIngestOutcome(
        inserted=True
    )
    asked: list[uuid.UUID] = []

    class _CoordinatorStub:
        async def request_next_error_report_package(
            self, node_id: uuid.UUID
        ) -> pb.FileTransferRequest | None:
            asked.append(node_id)
            if len(asked) > 1:
                return None
            return pb.FileTransferRequest(
                file_transfer_id="0198c2f4-1c2d-7abc-8def-0000000000aa",
                direction=pb.FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
                resource_name="error-report-packages/x",
            )

    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        file_transfer_coordinator=_CoordinatorStub(),
    )

    async def messages():
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(event=pb.NodeEvent(error_report=_error_report(2)))

    responses = [response async for response in service.Connect(messages(), _ContextStub())]

    assert inference_node_id in asked
    requests = [r for r in responses if r.HasField("file_transfer_request")]
    assert [r.file_transfer_request.file_transfer_id for r in requests] == [
        "0198c2f4-1c2d-7abc-8def-0000000000aa"
    ]


async def _two_reports(tmp_path, moment: datetime):
    engine, sessions = await create_sqlite_sessions(tmp_path / "retrieval.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    older = "0198c2f4-1c2d-7abc-8def-000000000001"
    newer = "0198c2f4-1c2d-7abc-8def-000000000002"
    async with sessions() as session:
        await record_error_report_from_inference_node(
            session, _report(older, moment, 1), inference_node_id
        )
        await record_error_report_from_inference_node(
            session, _report(newer, moment + timedelta(minutes=5), 2), inference_node_id
        )
        await session.commit()
    return engine, sessions, inference_node_id, older, newer


@pytest.mark.asyncio
async def test_a_failed_retrieval_waits_its_backoff_and_newer_packages_go_first(
    tmp_path,
) -> None:
    """A package that failed to arrive is not asked for again at once, and it does not
    block the node's newer packages; its reason stays on the row."""
    moment = datetime(2026, 11, 29, 22, 0, tzinfo=UTC)
    engine, sessions, inference_node_id, older, newer = await _two_reports(tmp_path, moment)
    async with sessions() as session:
        await mark_retrieval_failed(
            session,
            older,
            reason="The error report package that arrived does not match the checksum.",
            collected_package_state=PackageState.AVAILABLE,
            retrieval_failed_at=moment + timedelta(minutes=10),
        )
        await session.flush()
        # The failed one waits; the newer one, never tried, goes.
        assert (
            await next_package_to_retrieve(
                session, inference_node_id, now=moment + timedelta(minutes=11)
            )
            == newer
        )
        await mark_retrieval_failed(
            session,
            newer,
            reason="The inference node could not send this error report package.",
            collected_package_state=PackageState.AVAILABLE,
            retrieval_failed_at=moment + timedelta(minutes=12),
        )
        await session.flush()
        # Both failed a moment ago: nothing is asked for until the backoff passes.
        assert (
            await next_package_to_retrieve(
                session, inference_node_id, now=moment + timedelta(minutes=15)
            )
            is None
        )
        # After the backoff, the one that failed longest ago is tried again.
        assert (
            await next_package_to_retrieve(
                session,
                inference_node_id,
                now=moment + timedelta(minutes=10) + RETRIEVAL_RETRY_BACKOFF,
            )
            == older
        )
        row = await session.get(ErrorReportRow, older)
        assert row is not None
        assert row.package_state == PackageState.AVAILABLE.value
        assert "does not match the checksum" in (row.package_state_reason or "")
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_retrieved_package_forgets_its_failed_retrieval(tmp_path) -> None:
    moment = datetime(2026, 11, 29, 22, 0, tzinfo=UTC)
    engine, sessions, _, older, _ = await _two_reports(tmp_path, moment)
    async with sessions() as session:
        await mark_retrieval_failed(
            session,
            older,
            reason="Object storage could not be reached.",
            collected_package_state=PackageState.AVAILABLE,
            retrieval_failed_at=moment,
        )
        await mark_retrieved(
            session,
            older,
            package_size_bytes=1,
            package_files=[],
            retrieved_at=moment + timedelta(minutes=20),
        )
        await session.flush()
        row = await session.get(ErrorReportRow, older)
        assert row is not None
        assert row.retrieval_failed_at is None
    await engine.dispose()


async def _next_package_asked_after(*, package_retrieved: bool) -> list[uuid.UUID]:
    inference_node_id = uuid.uuid4()
    asked: list[uuid.UUID] = []

    class _CoordinatorStub:
        async def complete_file_transfer(
            self, node_id: uuid.UUID, completed: pb.FileTransferCompleted
        ) -> bool:
            return package_retrieved

        async def request_next_error_report_package(
            self, node_id: uuid.UUID
        ) -> pb.FileTransferRequest | None:
            asked.append(node_id)
            return None

    service = InferenceManagementService(
        inference_node_registry=AsyncMock(),
        desired_state_builder=_DesiredStateBuilderStub(),
        file_transfer_coordinator=_CoordinatorStub(),
    )
    service._connected_streams[inference_node_id] = object()  # type: ignore[assignment]
    await service._complete_file_transfer(
        pb.FileTransferCompleted(file_transfer_id="0198c2f4-1c2d-7abc-8def-0000000000aa"),
        inference_node_id,
    )
    return asked


@pytest.mark.asyncio
async def test_a_failed_transfer_does_not_ask_for_the_next_package_at_once() -> None:
    """A failed transfer returns its row to the node's keeping; asking again at once
    would pick the same package and upload it again and again."""
    assert await _next_package_asked_after(package_retrieved=False) == []


@pytest.mark.asyncio
async def test_a_retrieved_package_asks_for_the_next_one() -> None:
    assert len(await _next_package_asked_after(package_retrieved=True)) == 1


@pytest.mark.asyncio
async def test_a_second_claim_for_a_node_with_a_package_on_its_way_is_refused(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The one-package-per-node rule lives in the claim itself: a caller whose read of
    the node's packages went stale (another instance claimed one in between) claims
    nothing."""
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    moment = datetime(2026, 11, 29, 22, 0, tzinfo=UTC)
    engine, sessions, inference_node_id, _, newer = await _two_reports(tmp_path, moment)
    coordinator = FileTransferCoordinator(sessions, package_store=MemoryPackageStore())
    first = await coordinator.request_next_error_report_package(inference_node_id)
    assert first is not None

    async def stale_read(session, node_id, **_: object) -> str:
        # What a read taken before the first claim committed would have answered.
        return newer

    monkeypatch.setattr(coordinator_module, "next_package_to_retrieve", stale_read)
    assert await coordinator.request_next_error_report_package(inference_node_id) is None
    async with sessions() as session:
        row = await session.get(ErrorReportRow, newer)
        assert row is not None
        assert row.package_state == PackageState.AVAILABLE.value
    await engine.dispose()


@pytest.mark.asyncio
async def test_two_concurrent_automatic_retrievals_for_one_node_claim_one_package(
    tmp_path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    moment = datetime(2026, 11, 29, 22, 0, tzinfo=UTC)
    engine, sessions, inference_node_id, _, _ = await _two_reports(tmp_path, moment)
    coordinator = FileTransferCoordinator(sessions, package_store=MemoryPackageStore())
    outcomes = await asyncio.gather(
        coordinator.request_next_error_report_package(inference_node_id),
        coordinator.request_next_error_report_package(inference_node_id),
        return_exceptions=True,
    )
    async with sessions() as session:
        retrieving = (
            await session.scalars(
                select(ErrorReportRow.error_report_id).where(
                    ErrorReportRow.package_state == PackageState.RETRIEVING.value
                )
            )
        ).all()
    assert len(retrieving) == 1, outcomes
    await engine.dispose()
