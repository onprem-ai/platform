"""The in-process rings a seed copies (docs/architecture/error-reports.md, "Capture in two stages").

They exist in this process and nowhere else, which is why the seed copies them the moment
a failure happens rather than querying anything for them.
"""

import asyncio
import logging
import re
from datetime import UTC, datetime, timedelta

import pytest
from pydantic import ValidationError

from control_plane.error_reports import rings
from control_plane.error_reports.rings import (
    LOG_RING_MAXIMUM_LINES,
    RING_WINDOW_SECONDS,
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSample,
    MetricsSampleRing,
    MetricsSampler,
    render_prometheus_text,
)

LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"


def test_log_lines_are_redacted_at_emit_and_bounded_by_count() -> None:
    handler = LogRingHandler()
    handler.setFormatter(logging.Formatter("%(levelname)s %(message)s"))
    logger = logging.getLogger("test-log-ring")
    logger.addHandler(handler)
    logger.setLevel(logging.INFO)
    try:
        logger.error("license %s rejected for inference node gpu-1", LICENSE_KEY)
        for index in range(LOG_RING_MAXIMUM_LINES + 50):
            logger.info("line %d", index)
    finally:
        logger.removeHandler(handler)

    lines = handler.snapshot()
    assert len(lines) == LOG_RING_MAXIMUM_LINES
    texts = [line.text for line in lines]
    rendered = "\n".join(texts)
    assert LICENSE_KEY not in rendered
    # Exact-line match, not a substring check: "line 49" is a substring of the still-live
    # "line 490".."line 499", so a naive `in rendered` would pass even if line 49 survived.
    assert "INFO line 49" not in texts  # the oldest lines fell out
    assert "line %d" % (LOG_RING_MAXIMUM_LINES + 49) in rendered


def _log_record(message: str, *, created: datetime) -> logging.LogRecord:
    """A record as ``logging`` would build it, at a moment this test chooses."""
    record = logging.LogRecord(
        name="test-log-ring-window",
        level=logging.INFO,
        pathname=__file__,
        lineno=1,
        msg=message,
        args=(),
        exc_info=None,
    )
    record.created = created.timestamp()
    return record


def test_log_lines_older_than_the_window_are_dropped() -> None:
    handler = LogRingHandler()
    handler.setFormatter(logging.Formatter("%(message)s"))
    now = datetime.now(UTC)
    handler.emit(_log_record("ancient", created=now - timedelta(seconds=RING_WINDOW_SECONDS + 1)))
    handler.emit(_log_record("recent", created=now))
    texts = [line.text for line in handler.snapshot(now=now)]
    assert texts == ["recent"]


def test_a_log_line_that_cannot_be_formatted_says_so_and_does_not_raise() -> None:
    handler = LogRingHandler()
    handler.setFormatter(logging.Formatter("%(message)s"))
    logger = logging.getLogger("test-broken-log-ring")
    logger.addHandler(handler)
    logger.setLevel(logging.INFO)
    # Do not propagate to root: pytest's own log-capture handler deliberately raises
    # when a record fails to format (it wants such mistakes visible), and this test's
    # broken record is intentional -- only LogRingHandler's graceful handling is under
    # test here.
    logger.propagate = False
    try:
        logger.info("two placeholders %s %s", "only-one")
    finally:
        logger.removeHandler(handler)
        logger.propagate = True
    text = handler.snapshot()[0].text
    assert "could not be formatted" in text
    assert "TypeError" in text or "not enough arguments" in text


def test_a_log_line_whose_redaction_fails_is_recorded_with_the_reason_and_does_not_raise(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def _broken_redact_text(text: str) -> str:
        raise RuntimeError("redaction exploded")

    monkeypatch.setattr(rings, "redact_text", _broken_redact_text)

    handler = LogRingHandler()
    handler.setFormatter(logging.Formatter("%(message)s"))
    logger = logging.getLogger("test-unredactable-log-ring")
    logger.addHandler(handler)
    logger.setLevel(logging.INFO)
    logger.propagate = False
    try:
        logger.info("something perfectly ordinary")  # formatting succeeds; redaction fails
    finally:
        logger.removeHandler(handler)
        logger.propagate = True

    text = handler.snapshot()[0].text
    assert "log line could not be recorded" in text
    assert "RuntimeError" in text
    # The reason's text stays out: this is the one path where the ring cannot
    # redact what it records, so the exception's class is all that safely
    # enters -- an unredacted str(exc) in the ring is a secret with a
    # timestamp.
    assert "redaction exploded" not in text
    assert "redaction itself failed" in text


def test_ring_entries_are_frozen_and_cannot_be_mutated_after_snapshot() -> None:
    access = ApiAccessRing()
    now = datetime.now(UTC)
    access.record(
        occurred_at=now,
        method="POST",
        route_template="/api/v1/inference-services/deploy",
        status_code=500,
        duration_milliseconds=12.5,
        user_id=None,
    )
    entries = access.snapshot(now=now)
    with pytest.raises(ValidationError):
        entries[0].status_code = 200  # type: ignore[misc]

    # The mutation attempt did not touch the ring's own copy.
    assert access.snapshot(now=now)[0].status_code == 500


def test_the_api_access_and_connection_rings_are_bounded_and_copy_on_snapshot() -> None:
    access = ApiAccessRing()
    now = datetime.now(UTC)
    access.record(
        occurred_at=now,
        method="POST",
        route_template="/api/v1/inference-services/deploy",
        status_code=500,
        duration_milliseconds=12.5,
        user_id="1b9d4f2a-0000-0000-0000-000000000001",
    )
    access.record(
        occurred_at=now - timedelta(seconds=RING_WINDOW_SECONDS + 1),
        method="GET",
        route_template="/api/health",
        status_code=200,
        duration_milliseconds=1.0,
        user_id=None,
    )
    entries = access.snapshot(now=now)
    assert [entry.route_template for entry in entries] == [
        "/api/v1/inference-services/deploy"
    ]
    entries.clear()
    assert len(access.snapshot(now=now)) == 1  # snapshot returned a copy

    messages = ConnectionMessageRing()
    messages.record(
        occurred_at=now,
        inference_node_id="1b9d",
        direction="inbound",
        payload_type="snapshot",
        byte_size=4096,
    )
    assert messages.snapshot(now=now)[0].payload_type == "snapshot"


@pytest.mark.asyncio
async def test_the_sampler_fills_the_ring_and_renders_valid_prometheus_text() -> None:
    ring = MetricsSampleRing()
    sampler = MetricsSampler(
        ring,
        database_engine=None,
        redis_client=None,
        connected_inference_node_count=_zero,
        socketio_client_count=_zero,
        interval_seconds=0.01,
    )
    await sampler.start()
    try:
        for _attempt in range(200):
            if len(ring.snapshot()) >= 2:
                break
            await asyncio.sleep(0.01)
    finally:
        await sampler.stop()

    samples = ring.snapshot()
    assert len(samples) >= 2
    # The control plane runs on Linux, so /proc/self answers here.
    assert samples[0].resident_memory_bytes > 0
    assert samples[0].cpu_seconds_total >= 0
    assert samples[0].event_loop_lag_seconds >= 0
    assert samples[0].uptime_seconds >= 0

    rendered = render_prometheus_text(samples)
    lines = [line for line in rendered.splitlines() if line]
    # Prometheus text exposition (error-reports.md, "The package"): TYPE lines and one sample per line
    # with an integer millisecond timestamp. No OpenMetrics EOF marker.
    assert "# EOF" not in rendered
    assert "# TYPE onprem_ai_control_plane_resident_memory_bytes gauge" in lines
    sample_line = re.compile(
        r"^onprem_ai_control_plane_[a-z_]+ -?\d+(?:\.\d+)?(?:e[-+]?\d+)? (?P<milliseconds>\d{13})$"
    )
    for line in lines:
        if line.startswith("# TYPE "):
            assert line.endswith(" gauge") or line.endswith(" counter")
            continue
        match = sample_line.match(line)
        assert match is not None, line
        assert int(match.group("milliseconds")) > 1_600_000_000_000


async def _zero() -> int:
    return 0


def test_a_sample_that_could_not_be_taken_renders_without_that_metric() -> None:
    sample = MetricsSample(
        sampled_at=datetime(2026, 9, 6, 10, 0, tzinfo=UTC),
        resident_memory_bytes=1024,
        cpu_seconds_total=1.5,
        open_file_descriptors=None,
        event_loop_lag_seconds=0.001,
        database_pool_size=None,
        database_pool_checked_out=None,
        redis_round_trip_seconds=None,
        connected_inference_nodes=0,
        socketio_clients=0,
        uptime_seconds=42.0,
    )
    rendered = render_prometheus_text([sample])
    # A value that could not be taken is left out rather than written as a zero, which
    # would read as a measurement of zero open descriptors.
    assert "onprem_ai_control_plane_open_file_descriptors" not in rendered
    assert "onprem_ai_control_plane_resident_memory_bytes 1024" in rendered
