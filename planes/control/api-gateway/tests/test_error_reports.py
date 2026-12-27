"""The API gateway's error reports: built redacted, coalesced per cause, kept in a
bounded in-memory outbox, and handed to the control plane with retries."""

import asyncio
import json
import uuid

import httpx
import pytest

from api_gateway import error_reports
from api_gateway.error_reports import (
    API_GATEWAY_PLANE,
    SUBMIT_PATH,
    ErrorReportOutbox,
    FailureStreak,
    build_report,
    configure_error_reports,
    new_error_report_id,
    redact_text,
    report_failure,
)

CONTROL_PLANE_URL = "http://control-plane.___probe___:8437"
GATEWAY_KEY = "onprem-cp-___probe___gatewaykey0123456789"
CLIENT_KEY = "sk-onprem-___probe___clientkey0123456789"


def _raised(message: str = "boom") -> RuntimeError:
    try:
        raise RuntimeError(message)
    except RuntimeError as error:
        return error


def _report(message: str = "boom", *, operation: str = "POST /v1/chat/completions"):
    return build_report(
        domain="inference-request",
        operation=operation,
        message=message,
        exception=_raised(message),
        involved_object_ids={"routing_model_id": "___probe___-model"},
    )


class _ControlPlane:
    """Answers the submit with the statuses queued, then 200; records every call."""

    def __init__(self, statuses: list[int] | None = None) -> None:
        self.statuses = list(statuses or [])
        self.calls: list[dict] = []
        self.arrived = asyncio.Event()

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.calls.append(
            {
                "path": request.url.path,
                "authorization": request.headers.get("authorization"),
                "body": json.loads(request.content),
            }
        )
        self.arrived.set()
        status = self.statuses.pop(0) if self.statuses else 200
        return httpx.Response(status, json={"detail": f"status {status}"})


def _outbox(control_plane: _ControlPlane, **kwargs) -> ErrorReportOutbox:
    async def no_wait(_seconds: float) -> None:
        await asyncio.sleep(0)

    return ErrorReportOutbox(
        control_plane_url=CONTROL_PLANE_URL,
        control_plane_api_key=GATEWAY_KEY,
        client=httpx.AsyncClient(transport=httpx.MockTransport(control_plane.handler)),
        sleep=no_wait,
        **kwargs,
    )


async def _until_submitted(outbox: ErrorReportOutbox, count: int) -> None:
    """Runs the outbox until it has submitted ``count`` reports (a join on its own record,
    not a timed wait)."""
    task = asyncio.create_task(outbox.run())
    try:
        while len(outbox.submitted) < count:
            await asyncio.sleep(0)
    finally:
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task


def test_an_id_is_a_uuid_version_7() -> None:
    parsed = uuid.UUID(new_error_report_id())
    assert parsed.version == 7
    assert parsed.variant == uuid.RFC_4122


def test_the_report_carries_the_frame_and_no_key() -> None:
    report = build_report(
        domain="inference-request",
        operation="POST /v1/chat/completions",
        message=f"forward failed: Authorization: Bearer {CLIENT_KEY}",
        exception=_raised(f"headers={{'authorization': 'Bearer {CLIENT_KEY}'}}"),
    )
    assert report.plane == API_GATEWAY_PLANE
    assert report.exception_class_name == "builtins.RuntimeError"
    # Raised outside the gateway's own code: the innermost frame there is.
    assert report.source_file == "test_error_reports.py"
    assert report.source_function == "_raised"
    dumped = report.model_dump_json()
    assert CLIENT_KEY not in dumped
    assert [package_file.name for package_file in report.files] == ["stack_trace.txt"]


@pytest.mark.parametrize(
    "text",
    [
        f"Authorization: Bearer {CLIENT_KEY}",
        f"x-api-key: {CLIENT_KEY}",
        f"{{'authorization': 'Bearer {CLIENT_KEY}'}}",
        f"key {GATEWAY_KEY} used",
        "postgresql://gateway:___probe___secret@postgres:5432/onprem_ai",
        "postgresql://gateway:a@___probe___secret@postgres:5432/onprem_ai",
        f"postgresql://gateway:{'a' * 600}___probe___secret@postgres:5432/onprem_ai",
        "password=___probe___secret&next=1",
    ],
)
def test_redaction_removes_every_credential_shape(text: str) -> None:
    redacted = redact_text(text)
    assert CLIENT_KEY not in redacted
    assert GATEWAY_KEY not in redacted
    assert "___probe___secret" not in redacted


async def test_a_report_reaches_the_control_plane_with_the_gateways_key() -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane)
    error_report_id = outbox.add(_report())
    await _until_submitted(outbox, 1)
    (call,) = control_plane.calls
    assert call["path"] == SUBMIT_PATH
    assert call["authorization"] == f"Bearer {GATEWAY_KEY}"
    assert call["body"]["error_report_id"] == error_report_id
    assert call["body"]["plane"] == "ERROR_REPORT_PLANE_API_GATEWAY"
    assert outbox.waiting_ids() == []


async def test_a_failed_submit_is_retried_until_the_control_plane_answers() -> None:
    control_plane = _ControlPlane(statuses=[503, 502])
    outbox = _outbox(control_plane)
    error_report_id = outbox.add(_report())
    await _until_submitted(outbox, 1)
    assert [call["body"]["error_report_id"] for call in control_plane.calls] == [error_report_id] * 3


async def test_a_refused_report_is_dropped_not_retried_forever() -> None:
    control_plane = _ControlPlane(statuses=[422])
    outbox = _outbox(control_plane)
    outbox.add(_report("first"))
    second = outbox.add(_report("second", operation="POST /v1/embeddings"))
    await _until_submitted(outbox, 1)
    assert outbox.submitted == [second]
    assert len(control_plane.calls) == 2


async def test_repeats_of_one_cause_join_one_report_with_their_count() -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane)
    first = outbox.add(_report())
    assert outbox.add(_report()) == first
    assert outbox.add(_report()) == first
    other = outbox.add(_report(operation="POST /v1/embeddings"))
    assert other != first
    await _until_submitted(outbox, 2)
    counts = {call["body"]["error_report_id"]: call["body"]["occurrence_count"] for call in control_plane.calls}
    assert counts == {first: 3, other: 1}


async def test_a_repeat_after_the_report_was_handed_over_sends_its_count_again() -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane)
    first = outbox.add(_report())
    await _until_submitted(outbox, 1)
    assert outbox.add(_report()) == first
    await _until_submitted(outbox, 2)
    assert [
        (call["body"]["error_report_id"], call["body"]["occurrence_count"])
        for call in control_plane.calls
    ] == [(first, 1), (first, 2)]


async def test_the_outbox_is_bounded_and_drops_the_oldest() -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane, maximum_waiting=2)
    first = outbox.add(_report(operation="POST /v1/a"))
    second = outbox.add(_report(operation="POST /v1/b"))
    third = outbox.add(_report(operation="POST /v1/c"))
    assert outbox.waiting_ids() == [second, third]
    assert first not in outbox.waiting_ids()


async def test_without_a_key_the_report_stays_in_the_log(caplog) -> None:
    outbox = ErrorReportOutbox(control_plane_url=CONTROL_PLANE_URL, control_plane_api_key=None)
    error_report_id = outbox.add(_report())
    assert outbox.waiting_ids() == []
    assert any(error_report_id in record.getMessage() for record in caplog.records)


async def test_report_failure_logs_and_queues_together(caplog) -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane)
    configure_error_reports(outbox)
    try:
        error_report_id = report_failure(
            domain="inference-request",
            operation="POST /v1/chat/completions",
            message=f"failed with Bearer {CLIENT_KEY}",
            exception=_raised(),
        )
    finally:
        configure_error_reports(None)
    assert outbox.waiting_ids() == [error_report_id]
    logged = [record for record in caplog.records if error_report_id in record.getMessage()]
    assert logged and all(CLIENT_KEY not in record.getMessage() for record in logged)


async def test_a_background_loop_writes_one_report_per_streak() -> None:
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane)
    configure_error_reports(outbox)
    try:
        streak = FailureStreak(domain="metrics-push", operation="push the gateway metrics")
        first = streak.failed("push failed", _raised("connection refused"))
        assert streak.failed("push failed", _raised("connection refused")) == first
        streak.succeeded()
        assert streak.error_report_id is None
    finally:
        configure_error_reports(None)
    assert outbox.waiting_ids() == [first]


async def test_a_streak_stays_one_report_past_the_coalescing_window() -> None:
    """A streak that outlasts the coalescing window (a component down for an hour, failing
    once a minute) is still one report: the window bounds repeats of unrelated failures,
    not the length of a streak."""
    control_plane = _ControlPlane()
    outbox = _outbox(control_plane, coalescing_window_seconds=0.0)
    configure_error_reports(outbox)
    try:
        streak = FailureStreak(domain="replica-selection", operation="ask the picker")
        first = streak.failed("picker unreachable", _raised("connection refused"))
        assert streak.failed("picker unreachable", _raised("connection refused")) == first
        streak.succeeded()
        assert streak.failed("picker unreachable", _raised("connection refused")) != first
    finally:
        configure_error_reports(None)


def test_the_module_is_importable_without_the_gateways_settings() -> None:
    assert error_reports.MAXIMUM_WAITING_REPORTS > 0
