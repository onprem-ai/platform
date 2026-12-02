"""The four rings a seed copies (docs/architecture/error-reports.md, "Capture in two stages").

Log lines, telemetry samples, API calls and management stream messages live in this
process and nowhere else. Fifteen minutes of each is what an error report package carries,
so every "what happened before" file lines up when read side by side (error-reports.md, "Design rules").

All four are bounded twice -- by the window and by a maximum length -- and every
``snapshot`` returns a copy, so a caller reading them during a failure never iterates a
structure another task is mutating. Nothing here touches the database, the network or the
disk; the sampler's Redis round trip is the one exception and it is guarded and optional.
"""

import asyncio
import logging
import os
import resource
import time
from collections import deque
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta

from pydantic import BaseModel, ConfigDict
from redis.asyncio import Redis
from sqlalchemy.ext.asyncio import AsyncEngine

from control_plane.redaction import redact_text
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)

RING_WINDOW_SECONDS = 900
LOG_RING_MAXIMUM_LINES = 5000
METRICS_SAMPLE_INTERVAL_SECONDS = 5.0
METRICS_RING_MAXIMUM_SAMPLES = int(RING_WINDOW_SECONDS / METRICS_SAMPLE_INTERVAL_SECONDS) + 2
API_ACCESS_RING_MAXIMUM_ENTRIES = 5000
CONNECTION_MESSAGE_RING_MAXIMUM_ENTRIES = 5000
_PROCESS_STARTED_AT_MONOTONIC = time.monotonic()


def _within_window(moment: datetime, now: datetime) -> bool:
    return moment >= now - timedelta(seconds=RING_WINDOW_SECONDS)


class LogLine(BaseModel):
    model_config = _STRICT

    occurred_at: datetime
    text: str


class LogRingHandler(logging.Handler):
    """The last fifteen minutes of this process's log, at most 5000 formatted lines.

    Redaction happens here, at emit, because a secret that reaches the deque has already
    outlived the cheapest moment to remove it. A line that cannot be formatted is recorded
    as such with the complete reason rather than dropped: a logging defect is a defect.
    """

    def __init__(self) -> None:
        super().__init__()
        self._lines: deque[LogLine] = deque(maxlen=LOG_RING_MAXIMUM_LINES)

    def emit(self, record: logging.LogRecord) -> None:
        try:
            text = self.format(record)
        except Exception as exc:  # a broken format string must not break logging
            text = (
                f"{record.name} {record.levelname}: a log line could not be formatted "
                f"({type(exc).__name__}): {exc}"
            )
        occurred_at = datetime.fromtimestamp(record.created, tz=UTC)
        try:
            self._lines.append(LogLine(occurred_at=occurred_at, text=redact_text(text)))
        except Exception as exc:  # redaction or model construction must not break logging
            # The reason's text stays out: this is the one path where the ring
            # cannot redact what it records (redaction itself is what failed),
            # so the exception's class is all that can safely enter -- an
            # unredacted str(exc) in the ring is a secret with a timestamp.
            self._lines.append(
                LogLine(
                    occurred_at=occurred_at,
                    text=(
                        f"<log line could not be recorded ({type(exc).__name__}); the "
                        "reason is left out because redaction itself failed>"
                    ),
                )
            )

    def snapshot(self, *, now: datetime | None = None) -> list[LogLine]:
        moment = now or datetime.now(UTC)
        return [line for line in list(self._lines) if _within_window(line.occurred_at, moment)]


class ApiAccessEntry(BaseModel):
    model_config = _STRICT

    occurred_at: datetime
    method: str
    route_template: str
    status_code: int
    duration_milliseconds: float
    # The session's user id, or None for an anonymous call. The middleware must not
    # query the database; stage 1 resolves the name for the row it writes.
    user_id: str | None


class ApiAccessRing:
    """The last API calls, for the timeline of a control-plane report (error-reports.md, "The package")."""

    def __init__(self) -> None:
        self._entries: deque[ApiAccessEntry] = deque(maxlen=API_ACCESS_RING_MAXIMUM_ENTRIES)

    def record(
        self,
        *,
        occurred_at: datetime,
        method: str,
        route_template: str,
        status_code: int,
        duration_milliseconds: float,
        user_id: str | None,
    ) -> None:
        self._entries.append(
            ApiAccessEntry(
                occurred_at=occurred_at,
                method=method,
                route_template=route_template,
                status_code=status_code,
                duration_milliseconds=duration_milliseconds,
                user_id=user_id,
            )
        )

    def snapshot(self, *, now: datetime | None = None) -> list[ApiAccessEntry]:
        moment = now or datetime.now(UTC)
        return [
            entry for entry in list(self._entries) if _within_window(entry.occurred_at, moment)
        ]


class ConnectionMessageEntry(BaseModel):
    """One message on an inference node's connection to the control plane.

    Type, direction and size only -- never a payload (error-reports.md, "The package").
    """

    model_config = _STRICT

    occurred_at: datetime
    inference_node_id: str
    direction: str  # "inbound" or "outbound"
    payload_type: str
    byte_size: int


class ConnectionMessageRing:
    def __init__(self) -> None:
        self._entries: deque[ConnectionMessageEntry] = deque(
            maxlen=CONNECTION_MESSAGE_RING_MAXIMUM_ENTRIES
        )

    def record(
        self,
        *,
        occurred_at: datetime,
        inference_node_id: str,
        direction: str,
        payload_type: str,
        byte_size: int,
    ) -> None:
        self._entries.append(
            ConnectionMessageEntry(
                occurred_at=occurred_at,
                inference_node_id=inference_node_id,
                direction=direction,
                payload_type=payload_type,
                byte_size=byte_size,
            )
        )

    def snapshot(self, *, now: datetime | None = None) -> list[ConnectionMessageEntry]:
        moment = now or datetime.now(UTC)
        return [
            entry for entry in list(self._entries) if _within_window(entry.occurred_at, moment)
        ]


class MetricsSample(BaseModel):
    """One sample of this backend instance's own telemetry.

    A value that could not be taken is ``None`` and is left out of the rendered file
    rather than rendered as a zero, which would read as a measurement.
    """

    model_config = _STRICT

    sampled_at: datetime
    resident_memory_bytes: int | None
    cpu_seconds_total: float
    open_file_descriptors: int | None
    event_loop_lag_seconds: float
    database_pool_size: int | None
    database_pool_checked_out: int | None
    redis_round_trip_seconds: float | None
    connected_inference_nodes: int
    socketio_clients: int
    uptime_seconds: float


class MetricsSampleRing:
    def __init__(self) -> None:
        self._samples: deque[MetricsSample] = deque(maxlen=METRICS_RING_MAXIMUM_SAMPLES)

    def record(self, sample: MetricsSample) -> None:
        self._samples.append(sample)

    def snapshot(self, *, now: datetime | None = None) -> list[MetricsSample]:
        moment = now or datetime.now(UTC)
        return [
            sample for sample in list(self._samples) if _within_window(sample.sampled_at, moment)
        ]


def _resident_memory_bytes() -> int | None:
    """Resident set size from ``/proc/self/status``; ``None`` where it cannot be read.

    ``/proc`` is kernel memory: reading it cannot block, so it is not offloaded
    (CLAUDE.md). An unreadable ``/proc`` is not an error worth an operator's attention --
    the control plane runs on Linux -- but the reason is logged rather than discarded, and
    the metric is left out of the file instead of being invented from ``ru_maxrss``, which
    is a high-water mark and not the current size.
    """
    try:
        with open("/proc/self/status", encoding="utf-8") as status_file:
            for line in status_file:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1]) * 1024
    except OSError as exc:
        logger.debug("Reading /proc/self/status failed (%s): %s", type(exc).__name__, exc)
        return None
    logger.debug("/proc/self/status has no VmRSS line; resident memory is unmeasured")
    return None


def _open_file_descriptors() -> int | None:
    """The count from ``/proc/self/fd``; ``None`` where that does not exist.

    The control plane runs on Linux, so this is a number in production; on a development
    machine without ``/proc/self/fd`` the metric is simply absent from the file rather
    than invented.
    """
    try:
        return len(os.listdir("/proc/self/fd"))
    except OSError as exc:
        logger.debug("Reading /proc/self/fd failed (%s): %s", type(exc).__name__, exc)
        return None


def _cpu_seconds_total() -> float:
    usage = resource.getrusage(resource.RUSAGE_SELF)
    return usage.ru_utime + usage.ru_stime


class MetricsSampler:
    """Samples this backend instance every five seconds into the ring (error-reports.md, "Capture in two stages").

    No new dependency: the process figures come from ``/proc/self`` and ``resource``, the
    pool figures from the SQLAlchemy engine, the Redis round trip from one ``PING``.
    One failed sample is logged with its complete reason and the loop continues; a
    sampler that dies would silently empty every future package.
    """

    def __init__(
        self,
        ring: MetricsSampleRing,
        *,
        database_engine: AsyncEngine | None,
        redis_client: Redis | None,
        connected_inference_node_count: Callable[[], Awaitable[int]],
        socketio_client_count: Callable[[], Awaitable[int]],
        interval_seconds: float = METRICS_SAMPLE_INTERVAL_SECONDS,
    ) -> None:
        self._ring = ring
        self._database_engine = database_engine
        self._redis_client = redis_client
        self._connected_inference_node_count = connected_inference_node_count
        self._socketio_client_count = socketio_client_count
        self._interval_seconds = interval_seconds
        self._task: asyncio.Task[None] | None = None
        self._pool_probe_gap_logged = False

    async def start(self) -> None:
        if self._task is None:
            self._task = asyncio.create_task(self._run(), name="error-report-metrics-sampler")

    async def stop(self) -> None:
        if self._task is not None:
            self._task.cancel()
            await asyncio.gather(self._task, return_exceptions=True)
            self._task = None

    async def _run(self) -> None:
        while True:
            slept_at = time.monotonic()
            await asyncio.sleep(self._interval_seconds)
            # What the loop overshot the sleep by is its lag.
            event_loop_lag_seconds = max(
                0.0, time.monotonic() - slept_at - self._interval_seconds
            )
            try:
                self._ring.record(await self._take_sample(event_loop_lag_seconds))
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                log_expected_exception(
                    "Could not sample control-plane metrics for error reports (%s): %s; "
                    "sampling continues",
                    type(exc).__name__,
                    exc,
                )

    async def _take_sample(self, event_loop_lag_seconds: float) -> MetricsSample:
        pool_size: int | None = None
        pool_checked_out: int | None = None
        if self._database_engine is not None:
            pool = self._database_engine.sync_engine.pool
            size_fn = getattr(pool, "size", None)
            checkedout_fn = getattr(pool, "checkedout", None)
            if size_fn is not None:
                pool_size = size_fn()
            if checkedout_fn is not None:
                pool_checked_out = checkedout_fn()
            if (size_fn is None or checkedout_fn is None) and not self._pool_probe_gap_logged:
                # Logged once per sampler instance, not every five seconds: some pool
                # implementations (e.g. SQLite's) do not expose these counters at all.
                logger.debug(
                    "Database connection pool %s does not expose size()/checkedout(); "
                    "pool metrics will be omitted from samples",
                    type(pool).__name__,
                )
                self._pool_probe_gap_logged = True
        redis_round_trip_seconds: float | None = None
        if self._redis_client is not None:
            started_at = time.monotonic()
            try:
                await self._redis_client.ping()
                redis_round_trip_seconds = time.monotonic() - started_at
            except Exception as exc:
                # Redis being down is exactly what a package should show; it is not a
                # sampler failure and the platform's own Redis health reporting lives
                # elsewhere, so this is diagnostics-level, logged at debug rather than
                # warning every five seconds while Redis is down.
                logger.debug(
                    "Redis did not answer the error report metrics ping (%s): %s",
                    type(exc).__name__,
                    exc,
                )
        return MetricsSample(
            sampled_at=datetime.now(UTC),
            resident_memory_bytes=_resident_memory_bytes(),
            cpu_seconds_total=_cpu_seconds_total(),
            open_file_descriptors=_open_file_descriptors(),
            event_loop_lag_seconds=event_loop_lag_seconds,
            database_pool_size=pool_size,
            database_pool_checked_out=pool_checked_out,
            redis_round_trip_seconds=redis_round_trip_seconds,
            connected_inference_nodes=await self._connected_inference_node_count(),
            socketio_clients=await self._socketio_client_count(),
            uptime_seconds=time.monotonic() - _PROCESS_STARTED_AT_MONOTONIC,
        )


_METRIC_FIELDS: tuple[tuple[str, str], ...] = (
    ("onprem_ai_control_plane_resident_memory_bytes", "resident_memory_bytes"),
    ("onprem_ai_control_plane_cpu_seconds_total", "cpu_seconds_total"),
    ("onprem_ai_control_plane_open_file_descriptors", "open_file_descriptors"),
    ("onprem_ai_control_plane_event_loop_lag_seconds", "event_loop_lag_seconds"),
    ("onprem_ai_control_plane_database_pool_size", "database_pool_size"),
    ("onprem_ai_control_plane_database_pool_checked_out", "database_pool_checked_out"),
    ("onprem_ai_control_plane_redis_round_trip_seconds", "redis_round_trip_seconds"),
    ("onprem_ai_control_plane_connected_inference_nodes", "connected_inference_nodes"),
    ("onprem_ai_control_plane_socketio_clients", "socketio_clients"),
    ("onprem_ai_control_plane_uptime_seconds", "uptime_seconds"),
)


def render_prometheus_text(samples: list[MetricsSample]) -> str:
    """Fifteen minutes of samples as Prometheus text exposition (error-reports.md, "The package").

    ``# TYPE`` lines and one ``name value timestamp_ms`` line per sample, with an integer
    millisecond timestamp: the form VictoriaMetrics imports through
    ``/api/v1/import/prometheus``. No OpenMetrics ``# EOF`` marker -- the two formats
    differ in their timestamp unit and this file is the Prometheus one on both planes.
    A metric whose value could not be taken is left out for that sample rather than
    written as a zero, which would read as a measurement.
    """
    lines: list[str] = []
    for metric_name, field_name in _METRIC_FIELDS:
        values = [
            (sample, getattr(sample, field_name))
            for sample in samples
            if getattr(sample, field_name) is not None
        ]
        if not values:
            continue
        lines.append(f"# TYPE {metric_name} gauge")
        for sample, value in values:
            timestamp_milliseconds = int(sample.sampled_at.timestamp() * 1000)
            lines.append(f"{metric_name} {value} {timestamp_milliseconds}")
    return "\n".join(lines) + "\n"
