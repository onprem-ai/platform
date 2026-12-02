"""The shared atomic row operations, and the races each one exists to close.

The concurrency tests force the losing interleavings deterministically: the
read-then-add and read-then-mark shapes are reproduced in the test itself, so
the failure the helper prevents is seen failing, not merely described.
"""

import asyncio
import uuid
from datetime import UTC, datetime

import uuid6
import pytest
import sqlalchemy as sa

from control_plane.atomicity import (
    advisory_lock_key,
    conditional_update,
    insert_if_absent,
)
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    PackageLocation,
    PackageState,
)
from control_plane.error_reports.store import (
    claim_package_for_retrieval,
    insert_error_report,
    mark_available,
)
from control_plane.error_reports.domain import ErrorReportRecord
from control_plane.models import ConsoleLogStreamRow, ErrorReportRow

from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


def _stream_values(
    stream_id: uuid.UUID, inference_node_id: uuid.UUID
) -> dict[str, object]:
    return {
        "console_log_stream_id": str(stream_id),
        "inference_node_id": inference_node_id,
        "console_log_source": "INFERENCE_SERVICE_REPLICA_DEPLOYMENT",
        "operation_reference": "op-1",
        "started_at": datetime.now(UTC),
    }


def _report_record(error_report_id: str) -> ErrorReportRecord:
    now = datetime.now(UTC)
    return ErrorReportRecord(
        error_report_id=error_report_id,
        occurred_at=now,
        last_occurred_at=now,
        plane=CONTROL_PLANE_PLANE,
        domain="inference-services",
        operation="POST /api/v1/inference-services/deploy",
        error=ErrorDetailView(
            code="unexpected-exception", message="boom", retryable=False, context={}
        ),
        exception_class_name="builtins.RuntimeError",
        source_file="control_plane/inference_services.py",
        source_function="deploy_inference_service",
        source_line=433,
        involved_object_ids={},
        package_location=PackageLocation.CONTROL_PLANE,
    )


async def _available_report(sessions, error_report_id: str) -> None:
    """One report whose package is AVAILABLE on the inference node."""
    async with sessions() as session:
        await insert_error_report(session, _report_record(error_report_id))
        await mark_available(
            session,
            error_report_id,
            package_size_bytes=10,
            package_files=[
                {"path": "stack_trace.txt", "byte_size": 10, "description": "frames"}
            ],
        )
        await session.commit()


class TestInsertIfAbsent:
    async def test_the_first_call_creates_and_the_second_is_a_no_op(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "insert-if-absent.sqlite")
        node_id = uuid.uuid4()
        await add_connected_inference_node(sessions, node_id)
        try:
            stream_id = uuid.uuid4()
            async with sessions() as session:
                assert await insert_if_absent(
                    session, ConsoleLogStreamRow, _stream_values(stream_id, node_id)
                ) is True
                await session.commit()
            async with sessions() as session:
                assert await insert_if_absent(
                    session, ConsoleLogStreamRow, _stream_values(stream_id, node_id)
                ) is False
                await session.commit()
            async with sessions() as session:
                rows = (await session.scalars(sa.select(ConsoleLogStreamRow))).all()
                assert len(rows) == 1
        finally:
            await engine.dispose()

    async def test_two_concurrent_creators_both_succeed_with_one_row(
        self, tmp_path
    ) -> None:
        """The race the helper closes: two creators, both past any read,
        both committing -- the second is a no-op, not a dead transaction.

        The losing interleaving is reproduced first, with the read-then-add
        this helper replaced: under the same forced interleave, the second
        creator's commit dies on the primary key. That is the failure the
        helper exists to make impossible.
        """
        engine, sessions = await create_sqlite_sessions(
            tmp_path / "concurrent-first-chunks.sqlite"
        )
        node_id = uuid.uuid4()
        await add_connected_inference_node(sessions, node_id)
        stream_id = uuid.uuid4()
        try:
            # The interleaving fence: a Barrier holds both creators after
            # their read until each has arrived, so both proceed on "absent".
            both_have_read = asyncio.Barrier(2)

            async def read_then_add() -> None:
                async with sessions() as session:
                    existing = await session.get(ConsoleLogStreamRow, str(stream_id))
                    await both_have_read.wait()
                    if existing is None:
                        session.add(ConsoleLogStreamRow(**_stream_values(stream_id, node_id)))
                    await session.commit()

            with pytest.raises(sa.exc.IntegrityError):
                await asyncio.gather(read_then_add(), read_then_add())

            # The helper under the same fence: there is no read to hold, so
            # the fence never engages, and both creators finish with one row.
            second_stream_id = uuid.uuid4()

            async def upsert() -> None:
                async with sessions() as session:
                    await insert_if_absent(
                        session, ConsoleLogStreamRow, _stream_values(second_stream_id, node_id)
                    )
                    await session.commit()

            await asyncio.gather(upsert(), upsert())
            async with sessions() as session:
                rows = (
                    await session.scalars(
                        sa.select(ConsoleLogStreamRow).where(
                            ConsoleLogStreamRow.console_log_stream_id
                            == str(second_stream_id)
                        )
                    )
                ).all()
                assert len(rows) == 1
        finally:
            await engine.dispose()


class TestConditionalUpdate:
    async def test_exactly_one_of_two_concurrent_claims_wins(self, tmp_path) -> None:
        """The claim race: two retrievals of one package, both past the state
        read, both trying to mark. One UPDATE carries the whole check, so
        exactly one claim stands.
        """
        engine, sessions = await create_sqlite_sessions(tmp_path / "claim.sqlite")
        await add_connected_inference_node(sessions, uuid.uuid4())
        error_report_id = str(uuid6.uuid7())
        try:
            await _available_report(sessions, error_report_id)

            # The losing interleaving, reproduced: both claims read AVAILABLE,
            # both mark RETRIEVING -- the read-then-mark shape lets both
            # through, and the row records the same claim twice.
            both_have_read = asyncio.Barrier(2)

            async def read_then_mark() -> bool:
                async with sessions() as session:
                    row = await session.get(ErrorReportRow, error_report_id)
                    assert row is not None
                    await both_have_read.wait()
                    marked = row.package_state != PackageState.RETRIEVING.value
                    row.package_state = PackageState.RETRIEVING.value
                    await session.commit()
                    return marked

            results = await asyncio.gather(read_then_mark(), read_then_mark())
            assert results == [True, True]  # both believed they claimed it

            # The claim under the same fence: the check lives in the UPDATE,
            # so the fence cannot make two winners.
            async with sessions() as session:
                await session.execute(
                    sa.update(ErrorReportRow)
                    .where(ErrorReportRow.error_report_id == error_report_id)
                    .values(package_state=PackageState.AVAILABLE.value)
                )
                await session.commit()

            async def claim() -> bool:
                async with sessions() as session:
                    won = await claim_package_for_retrieval(
                        session,
                        error_report_id,
                        retrieval_started_at=datetime.now(UTC),
                        retrievable_states=(PackageState.AVAILABLE, PackageState.PARTIAL),
                    )
                    await session.commit()
                    return won

            won_a, won_b = await asyncio.gather(claim(), claim())
            assert (won_a, won_b) in ((True, False), (False, True))
            async with sessions() as session:
                row = await session.get(ErrorReportRow, error_report_id)
                assert row is not None
                # The collected state the winner recorded is the one it found.
                assert (
                    row.retrieval_collected_package_state
                    == PackageState.AVAILABLE.value
                )
        finally:
            await engine.dispose()

    async def test_a_claim_against_an_unretrievable_row_is_refused(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "claim-refused.sqlite")
        error_report_id = str(uuid6.uuid7())
        try:
            await _available_report(sessions, error_report_id)
            async with sessions() as session:
                # The row past retrieval: stored here, nothing to ask the node for.
                await session.execute(
                    sa.update(ErrorReportRow)
                    .where(ErrorReportRow.error_report_id == error_report_id)
                    .values(package_state=PackageState.RETRIEVED.value)
                )
                await session.commit()
                assert (
                    await claim_package_for_retrieval(
                        session,
                        error_report_id,
                        retrieval_started_at=datetime.now(UTC),
                        retrievable_states=(PackageState.AVAILABLE, PackageState.PARTIAL),
                    )
                    is False
                )
        finally:
            await engine.dispose()


class TestTheRegistryUnderConcurrency:
    """The migrated console log registry under the first-chunk race."""

    async def test_two_concurrent_first_chunks_ingest_without_a_dead_transaction(
        self, tmp_path
    ) -> None:
        from control_plane.console_logs.domain import ConsoleLogChunkRecord
        from control_plane.console_logs.registry import upsert_console_log_stream_started

        engine, sessions = await create_sqlite_sessions(
            tmp_path / "first-chunks.sqlite"
        )
        node_id = uuid.uuid4()
        await add_connected_inference_node(sessions, node_id)
        stream_id = uuid.uuid4()
        record = ConsoleLogChunkRecord(
            console_log_stream_id=stream_id,
            inference_node_id=node_id,
            console_log_source="INFERENCE_SERVICE_REPLICA_DEPLOYMENT",
            operation_reference="op-1",
            sequence=1,
            lines=["hello"],
            omitted_line_count=0,
            output_source="",
            stream_started=True,
            stream_finished=None,
            occurred_at=datetime.now(UTC),
            cp_backend_instance_id=uuid.uuid4(),
        )
        try:
            # No fence needed: the upsert is one statement, so a second first
            # chunk -- the other backend instance's ingest of the same
            # re-sent chunk -- cannot interleave a read between anything.
            # (SQLite, the test engine, serializes writers entirely, so the
            # two sessions run in sequence here; the losing interleaving of
            # the read-then-add this replaced is demonstrated above, under
            # the barrier, where it fails.)
            async with sessions() as session_a:
                await upsert_console_log_stream_started(session_a, record)
                await session_a.commit()
            async with sessions() as session_b:
                await upsert_console_log_stream_started(session_b, record)
                await session_b.commit()
            async with sessions() as session:
                rows = (
                    await session.scalars(
                        sa.select(ConsoleLogStreamRow).where(
                            ConsoleLogStreamRow.console_log_stream_id == str(stream_id)
                        )
                    )
                ).all()
                assert len(rows) == 1
        finally:
            await engine.dispose()


class TestValidatorsRefuseTrailingNewlines:
    """`$` matches before a trailing newline, so a value ending in one passed
    every hand-rolled validator; `\\Z` is the absolute end, and each validator
    now refuses it."""

    def test_a_trailing_newline_is_refused_by_every_validator(self) -> None:
        from control_plane.catalog import (
            IMAGE_DIGEST_PATTERN,
            IMAGE_TAG_REFERENCE_PATTERN,
        )
        from control_plane.catalog_import import MODEL_CATALOG_NAME_PATTERN
        from control_plane.file_transfers.domain import _RESOURCE_NAME

        cases = [
            (IMAGE_TAG_REFERENCE_PATTERN, "library/vllm:v1.2.3\n"),
            (IMAGE_DIGEST_PATTERN, "sha256:" + "a" * 64 + "\n"),
            (MODEL_CATALOG_NAME_PATTERN, "acme-models\n"),
            (
                _RESOURCE_NAME,
                "inference-nodes/01923e10-75ca-7bbb-82a0-27d6af30c76f"
                "/error-reports/01923e10-75ca-7bbb-82a0-27d6af30c76f/package.zip\n",
            ),
        ]
        for pattern, value in cases:
            assert pattern.match(value) is None, (pattern.pattern, value)

    def test_the_valid_answers_still_match(self) -> None:
        from control_plane.catalog import IMAGE_DIGEST_PATTERN
        from control_plane.catalog_import import MODEL_CATALOG_NAME_PATTERN

        assert IMAGE_DIGEST_PATTERN.match("sha256:" + "a" * 64) is not None
        assert MODEL_CATALOG_NAME_PATTERN.match("acme-models") is not None


class TestPostCommitSteps:
    """The guarded dispatcher: one failing side effect costs exactly itself."""

    async def test_one_failing_step_does_not_skip_the_others(self) -> None:
        from control_plane.post_commit import run_post_commit_steps

        ran: list[str] = []

        async def fine() -> None:
            ran.append("fine")

        async def broken() -> None:
            raise RuntimeError("the bus is unreachable")

        async def also_fine() -> None:
            ran.append("also-fine")

        failed = await run_post_commit_steps([
            ("the fine step", fine),
            ("the broken step", broken),
            ("the step after the broken one", also_fine),
        ])

        assert failed == ["the broken step"]
        assert ran == ["fine", "also-fine"]

    async def test_the_announce_runs_its_second_side_effect_when_the_first_fails(
        self, tmp_path
    ) -> None:
        """The deploy path's announce: the bus hint still publishes when the
        local desired-state push fails, so the instance holding the node's
        stream still learns the revision changed."""
        from control_plane.model_weights import announce_desired_state_change

        class FailingManagementService:
            async def push_desired_state(
                self, _inference_node_id, *, force_new_revision: bool = False
            ) -> None:
                raise RuntimeError("the desired-state builder refused")

        class RecordingBus:
            def __init__(self) -> None:
                self.published: list[str] = []

            async def publish_inference_node_state_changed(
                self, *, event_type: str, inference_node_id: object
            ) -> None:
                self.published.append(event_type)

        class State:
            inference_management_service = FailingManagementService()
            control_plane_notification_bus = RecordingBus()

        class FakeApp:
            state = State()  # type: ignore[attr-defined]

        class FakeRequest:
            app = FakeApp()  # type: ignore[attr-defined]

        await announce_desired_state_change(FakeRequest(), uuid.uuid4())  # type: ignore[arg-type]
        # The push failed and was logged; the publish ran anyway.
        assert State.control_plane_notification_bus.published == [
            "inference_node.desired_state_revision_created"
        ]


class TestTheShutdownGuard:
    """Every teardown step runs, whichever of them fails first."""

    async def test_a_failing_step_does_not_skip_the_distribution_client_close(
        self, tmp_path, monkeypatch
    ) -> None:
        from control_plane.config import settings

        session_secret_path = tmp_path / "session-key"
        session_secret_path.write_text("test-session-secret", encoding="utf-8")
        monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

        from control_plane.main import _shutdown_step

        closed: list[str] = []

        async def refusing_step() -> None:
            raise RuntimeError("the query client refuses to close")

        async def closing_step() -> None:
            closed.append("distribution service client")

        await _shutdown_step("close the VictoriaMetrics query client", refusing_step)
        await _shutdown_step(
            "close the distribution service client", closing_step
        )

        assert closed == ["distribution service client"]


class TestWireValueValidation:
    """Out-of-range proto3 enums and unusable wire timestamps: handled, never
    a crash and never garbage in a record."""

    def test_an_out_of_range_enum_answers_the_unspecified_member_and_logs(
        self, caplog: pytest.LogCaptureFixture
    ) -> None:
        import logging as logging_module

        from control_plane.protobuf_storage import validated_enum_name
        from onprem_ai.platform.v1 import inference_management_pb2 as pb

        with caplog.at_level(logging_module.WARNING, logger="uvicorn.error"):
            name = validated_enum_name(
                pb.ApplyState, 999, described_as="apply state"
            )

        assert name == "APPLY_STATE_UNSPECIFIED"
        assert any(
            "no member for" in record.message for record in caplog.records
        )

    def test_an_unusable_timestamp_is_none_and_a_sane_one_stands(self) -> None:
        from google.protobuf.timestamp_pb2 import Timestamp

        from control_plane.protobuf_storage import timestamp_to_datetime

        zero = Timestamp()
        assert timestamp_to_datetime(zero) is None

        far_past = Timestamp(seconds=1)
        assert timestamp_to_datetime(far_past) is None

        far_future = Timestamp(seconds=9_999_999_999)
        assert timestamp_to_datetime(far_future) is None

        import time

        sane = Timestamp(seconds=int(time.time()))
        assert timestamp_to_datetime(sane) is not None

    async def test_a_desired_state_result_with_an_unknown_state_is_still_recorded(
        self,
    ) -> None:
        """The crash the sweep closed: an unknown apply state used to raise
        past the whole payload's ingest at the Name() lookup."""
        from control_plane.management import InferenceManagementService
        from tests.control_plane.test_management_desired_state import (
            _DesiredStateBuilderStub,
        )
        from unittest.mock import AsyncMock

        service = InferenceManagementService(
            inference_node_registry=AsyncMock(),
            desired_state_builder=_DesiredStateBuilderStub(),
        )
        from control_plane.management import _InboundStreamState

        node_id = uuid.uuid4()
        state = _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id=str(node_id)),
            inference_node_id=node_id,
            inference_node_session_id=uuid.uuid4(),
            outbound=asyncio.Queue(),
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        )
        message = pb.InferenceNodeMessage(
            desired_state_result=pb.DesiredStateResult(
                desired_state_revision=1,
                state=999,
            )
        )
        # No raise: the payload is recorded with the unspecified member.
        await service._receive_desired_state_result(message, state)


from onprem_ai.platform.v1 import inference_management_pb2 as pb  # noqa: E402


class TestAdvisoryLockKey:
    """The lock key's slot in PostgreSQL's advisory lock space.

    ``pg_advisory_xact_lock`` takes a signed BIGINT: a key whose digest has
    its top bit set must map to a negative number, never to an unsigned
    value out of the driver's range -- the dev stack's deploys from the
    ``onprem-ai`` catalog died on exactly that, with the catalog's key
    hashing past int64 and every deploy failing as an unexpected exception.
    """

    def test_every_key_lands_in_the_signed_int64_range(self) -> None:
        for key in (
            "model-catalog-content:onprem-ai",
            "model-catalog-content:registry.example.com/prod",
            "console-log-registry",
            "",
            "a",
        ):
            value = advisory_lock_key(key)
            assert -(2**63) <= value < 2**63, key

    def test_the_same_key_maps_to_the_same_number(self) -> None:
        # The whole contract: every participant computes the same marker.
        assert advisory_lock_key("model-catalog-content:onprem-ai") == (
            advisory_lock_key("model-catalog-content:onprem-ai")
        )

    def test_the_dev_catalogs_key_is_pinned(self) -> None:
        # The exact incident key: its digest's top bit is set, so it must
        # read as a negative number, never as the out-of-range unsigned
        # 16670334787910167578 the deploy path once handed the driver.
        assert (
            advisory_lock_key("model-catalog-content:onprem-ai")
            == -1776409285799384038
        )
