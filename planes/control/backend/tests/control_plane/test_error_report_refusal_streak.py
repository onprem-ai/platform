"""A refused request repeated by a polling client joins one report (issue #474).

A script that polled a removed replica once a minute met the same 404 every 60.3 s and
wrote a new report each time: the sixty-second coalescing window ended just before each
repeat. A refusal's repeats join one report while each comes within an hour of the last;
a failure of ours keeps the sixty-second window.
"""

from datetime import UTC, datetime, timedelta

import pytest

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    COALESCING_WINDOW_SECONDS,
    CONTROL_PLANE_PLANE,
    OPERATOR_COMMAND_REFUSED_CODE,
    REFUSAL_COALESCING_WINDOW_SECONDS,
    UNEXPECTED_EXCEPTION_CODE,
    ErrorReportRecord,
    PackageLocation,
    coalescing_window_seconds,
    new_error_report_id,
)
from control_plane.error_reports.store import (
    find_coalescing_candidate,
    get_error_report,
    increment_occurrence,
    insert_error_report,
)

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

REPLICA = "cf12ddd3-8881-4abd-8215-807d30ff8529"


def _refusal(occurred_at: datetime, code: str = "request-refused-404") -> ErrorReportRecord:
    return ErrorReportRecord(
        error_report_id=new_error_report_id(),
        occurred_at=occurred_at,
        plane=CONTROL_PLANE_PLANE,
        inference_node_id=None,
        domain="inference-services",
        operation="POST /api/v1/inference-services/replicas/benchmark/get",
        error=ErrorDetailView(
            code=code,
            message=f"Inference service replica {REPLICA} is not deployed.",
            retryable=False,
            context={},
        ),
        exception_class_name="",
        source_file="",
        source_function="",
        source_line=0,
        involved_object_ids={"inference_service_replica_id": REPLICA},
        correlation_id=None,
        username="api-key",
        client_ip="10.0.0.4",
        package_location=PackageLocation.CONTROL_PLANE,
    )


def test_a_refusal_coalesces_for_an_hour_and_a_failure_for_a_minute() -> None:
    assert coalescing_window_seconds("request-refused-404") == REFUSAL_COALESCING_WINDOW_SECONDS
    assert coalescing_window_seconds("request-refused-422") == REFUSAL_COALESCING_WINDOW_SECONDS
    assert coalescing_window_seconds(OPERATOR_COMMAND_REFUSED_CODE) == REFUSAL_COALESCING_WINDOW_SECONDS
    assert coalescing_window_seconds(UNEXPECTED_EXCEPTION_CODE) == COALESCING_WINDOW_SECONDS
    assert REFUSAL_COALESCING_WINDOW_SECONDS == 3600


@pytest.mark.asyncio
async def test_a_refusal_polled_every_minute_stays_one_report(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "refusal-streak.sqlite")
    start = datetime(2026, 12, 1, 12, 2, 8, tzinfo=UTC)
    first = _refusal(start)
    async with sessions() as session:
        await insert_error_report(session, first)
        await session.commit()

    # Ten polls, 60.3 s apart: each lies just outside sixty seconds of the last one.
    window = timedelta(seconds=coalescing_window_seconds(first.error.code))
    for poll in range(1, 11):
        occurred_at = start + timedelta(seconds=60.3 * poll)
        repeat = _refusal(occurred_at)
        assert repeat.coalescing_key == first.coalescing_key
        async with sessions() as session:
            candidate = await find_coalescing_candidate(
                session, repeat.coalescing_key, since=occurred_at, within=window
            )
            assert candidate == first.error_report_id, f"poll {poll} wrote a new report"
            await increment_occurrence(session, candidate, occurred_at=occurred_at)
            await session.commit()

    async with sessions() as session:
        stored = await get_error_report(session, first.error_report_id)
    assert stored.occurrence_count == 11

    # More than an hour after the streak's last repeat, the refusal is a new situation.
    later = start + timedelta(seconds=60.3 * 10 + REFUSAL_COALESCING_WINDOW_SECONDS + 1)
    async with sessions() as session:
        assert (
            await find_coalescing_candidate(session, first.coalescing_key, since=later, within=window)
            is None
        )
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failure_sixty_one_seconds_later_is_a_new_report(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "failure-window.sqlite")
    start = datetime(2026, 12, 1, 12, 0, tzinfo=UTC)
    first = _refusal(start, code=UNEXPECTED_EXCEPTION_CODE)
    async with sessions() as session:
        await insert_error_report(session, first)
        await session.commit()
    window = timedelta(seconds=coalescing_window_seconds(UNEXPECTED_EXCEPTION_CODE))
    async with sessions() as session:
        assert (
            await find_coalescing_candidate(
                session, first.coalescing_key, since=start + timedelta(seconds=61), within=window
            )
            is None
        )
    await engine.dispose()
