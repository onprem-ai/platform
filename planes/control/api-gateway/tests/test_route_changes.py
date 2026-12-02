"""The API gateway's route change history and the timeline file its reports carry."""

import json
from datetime import UTC, datetime, timedelta

import httpx

from api_gateway.error_reports import (
    MAXIMUM_FILE_BYTES,
    TIMELINE_FILE_NAME,
    ErrorReportOutbox,
    configure_error_reports,
    report_failure,
    timeline_file,
)
from api_gateway.route_changes import RouteChange, RouteChangeHistory

START = datetime(2026, 11, 9, 12, 58, 33, tzinfo=UTC)


class _Clock:
    def __init__(self) -> None:
        self.now = START

    def __call__(self) -> datetime:
        return self.now


def test_changes_older_than_the_window_are_forgotten() -> None:
    clock = _Clock()
    history = RouteChangeHistory(window_seconds=60, clock=clock)
    history.record("first")
    clock.now = START + timedelta(seconds=61)
    history.record("second")
    assert [change.summary for change in history.recent()] == ["second"]
    clock.now = START + timedelta(seconds=200)
    assert history.recent() == []


def test_the_history_is_bounded_by_count() -> None:
    history = RouteChangeHistory(maximum_changes=3)
    for index in range(5):
        history.record(f"change {index}")
    assert [change.summary for change in history.recent()] == ["change 2", "change 3", "change 4"]


def test_the_timeline_file_is_the_control_plane_s_entry_shape() -> None:
    change = RouteChange(occurred_at=START, summary="Replica r-1 stopped being routable")
    file = timeline_file([change])
    assert file.name == TIMELINE_FILE_NAME == "timeline.json"
    assert json.loads(file.text) == [
        {
            "occurred_at": "2026-11-09T12:58:33Z",
            "source": "api-gateway-route",
            "summary": "Replica r-1 stopped being routable",
        }
    ]


def test_a_timeline_too_large_for_one_file_keeps_its_newest_entries_and_says_so() -> None:
    changes = [
        RouteChange(occurred_at=START + timedelta(seconds=index), summary="x" * 1000 + str(index))
        for index in range(1000)
    ]
    file = timeline_file(changes)
    entries = json.loads(file.text)
    assert len(file.text.encode()) <= MAXIMUM_FILE_BYTES
    assert entries[-1]["summary"].endswith("999")
    assert "oldest" in file.description and "left out" in file.description


async def test_a_report_carries_the_route_changes_as_its_timeline() -> None:
    history = RouteChangeHistory()
    history.record("Replica r-1 stopped being routable with route set revision 7")
    outbox = ErrorReportOutbox(
        control_plane_url="http://control-plane.___probe___:8437",
        control_plane_api_key="onprem-cp-___probe___gatewaykey0123456789",
        client=httpx.AsyncClient(transport=httpx.MockTransport(lambda _r: httpx.Response(200))),
    )
    configure_error_reports(outbox, timeline=history.recent)
    try:
        error_report_id = report_failure(
            domain="inference-request",
            operation="POST /v1/chat/completions",
            message="broken pipe",
            exception=None,
        )
    finally:
        configure_error_reports(None)
    report = outbox._waiting[error_report_id]
    (timeline,) = [file for file in report.files if file.name == TIMELINE_FILE_NAME]
    assert "route set revision 7" in timeline.text


async def test_a_timeline_that_fails_costs_the_report_only_its_timeline(caplog) -> None:
    def broken() -> list[RouteChange]:
        raise RuntimeError("the history is broken")

    outbox = ErrorReportOutbox(
        control_plane_url="http://control-plane.___probe___:8437",
        control_plane_api_key="onprem-cp-___probe___gatewaykey0123456789",
        client=httpx.AsyncClient(transport=httpx.MockTransport(lambda _r: httpx.Response(200))),
    )
    configure_error_reports(outbox, timeline=broken)
    try:
        error_report_id = report_failure(
            domain="inference-request",
            operation="POST /v1/chat/completions",
            message="broken pipe",
            exception=None,
        )
    finally:
        configure_error_reports(None)
    assert error_report_id in outbox.waiting_ids()
    assert all(file.name != TIMELINE_FILE_NAME for file in outbox._waiting[error_report_id].files)
    assert any("the history is broken" in (record.exc_text or "") for record in caplog.records)
