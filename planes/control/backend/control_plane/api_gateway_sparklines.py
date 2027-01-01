"""Reading the API gateway's live traffic windows out of Redis, for the APIs page.

Each API gateway instance appends its traffic to its own Redis Stream,
`onprem_ai:api_gateway_sparklines:<instance>`: one entry per closed 2-second bucket, the
entry id the bucket's start time, the raw request, token and byte counts per model and
for the whole gateway, trimmed to 15 minutes by time as it is appended, with a TTL so a
dead gateway stops feeding charts on its own (``api_gateway/sparklines.py``). This
module is the control-plane half: read every live stream for the window an operator
picked, sum the buckets across instances (two gateways are two streams, and a chart of
the fleet must show both), and turn the counts into the charts' rates.

No smoothing: each chart point is the rate over its own step and nothing else, so a
request shows up in the step it finished in and leaves the chart with it. A step wider
than a bucket (the longer windows) sums its buckets. A step no gateway wrote a bucket
for is left without a point, because nothing was measured there; a step a gateway
measured as quiet is a zero.

Redis here is a cache and nothing else: every count exists because a counter was
incremented in a gateway process, and the durable record of those counters is
VictoriaMetrics, which the gateways push to on their own interval. Nothing
authoritative is read or written here.
"""

from __future__ import annotations

import json
import logging
from datetime import UTC, datetime
from typing import Any

from pydantic import BaseModel, ConfigDict
from redis.asyncio import Redis
from redis.exceptions import RedisError

from control_plane.config import settings
from control_plane.live_chart_windows import LiveChartWindow, LiveChartWindowChoices
from control_plane.log_expectations import log_expected_exception
from control_plane.token_experience import ExperienceWindow, TokenExperience

logger = logging.getLogger("uvicorn.error")

#: Where gateway instances append. The pattern is scanned, so any instance that starts
#: publishing is picked up without configuration, and the TTL removes the stopped ones.
SPARKLINE_KEY_PREFIX = "onprem_ai:api_gateway_sparklines"
_BUCKET_FIELD = "bucket"

#: The gateway counts in 2-second buckets; every step is a whole multiple of it.
API_GATEWAY_BUCKET_SECONDS = 2
TOKEN_EXPERIENCE_WINDOWS = LiveChartWindowChoices(
    windows=tuple(
        LiveChartWindow(window_minutes=minutes, step_seconds=API_GATEWAY_BUCKET_SECONDS,
                        include_token_experience=True)
        for minutes in (15, 10, 5)
    )
)
API_GATEWAY_CHART_WINDOWS = LiveChartWindowChoices(
    token_experience=TOKEN_EXPERIENCE_WINDOWS,
    windows=(
        LiveChartWindow(window_minutes=3, step_seconds=2),
        LiveChartWindow(window_minutes=5, step_seconds=2),
        LiveChartWindow(window_minutes=10, step_seconds=4),
        LiveChartWindow(window_minutes=15, step_seconds=6),
    )
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class TimeSeriesPoint(BaseModel):
    """One point of one series: a unix timestamp and the value at it."""

    model_config = _STRICT

    timestamp: int
    value: float


class TimeSeriesResponse(BaseModel):
    """One labelled series. `labels` is how a chart finds its series (by model name)."""

    model_config = _STRICT

    metric_name: str
    labels: dict[str, str] | None = None
    points: list[TimeSeriesPoint]


class MultiSeriesResponse(BaseModel):
    model_config = _STRICT

    series: list[TimeSeriesResponse]


class ApiGatewaySparklinesSnapshot(BaseModel):
    """The API gateway's live traffic over one window, merged across instances.

    This is the present, not the record: VictoriaMetrics holds the durable series, and
    this snapshot exists so an operator watching a deployment sees movement in seconds
    instead of after an ingest interval plus a query.
    """

    model_config = _STRICT

    generated_at: datetime
    window_minutes: int
    #: The windows the page offers and the one it shows when none is picked.
    window_minutes_choices: list[int]
    default_window_minutes: int
    #: The window's time extent (unix seconds) and its step. A chart spans the whole
    #: window with bars one step wide, however little of it the points cover -- a
    #: gateway that started a minute ago charts one minute of the window. Each point's
    #: timestamp is the start of its step.
    window_start_timestamp: int
    window_end_timestamp: int
    bucket_seconds: int
    model_tokens: MultiSeriesResponse
    model_requests: MultiSeriesResponse
    model_data_rate: MultiSeriesResponse
    gateway_data_rate: MultiSeriesResponse
    token_experience: TokenExperience | None = None


class _StepTotals(BaseModel):
    """Every gateway's counts summed over one step."""

    model_config = ConfigDict(extra="forbid")

    gateway_bytes: int = 0
    #: model -> [requests, tokens, bytes]
    models: dict[str, list[int]] = {}


def window_extent(now: datetime, window: LiveChartWindow) -> tuple[int, int]:
    """The window's start and end, unix seconds, the end on the last closed step's end:
    a step still open would draw a partial count as if it were the whole step."""
    step = window.step_seconds
    end = int(now.timestamp()) // step * step
    return end - window.window_minutes * 60, end


class ApiGatewaySparklineReader:
    """Reads every live gateway stream and merges them into one snapshot."""

    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def read_snapshot(
        self, window: LiveChartWindow, now: datetime | None = None
    ) -> ApiGatewaySparklinesSnapshot | None:
        """The merged window, or None when no gateway is publishing.

        None rather than an all-zero snapshot: "no gateway is live" and "gateways are
        live but quiet" are different states, and a chart that cannot tell them apart
        shows a flat line for a dead fleet.
        """
        generated_at = now or datetime.now(UTC)
        window_start, window_end = window_extent(generated_at, window)
        experience = ExperienceWindow(window.window_minutes) if window.include_token_experience else None
        try:
            # scan_iter is an async generator in redis-py, not a coroutine that
            # resolves to a list; it is iterated, not awaited.
            keys: list[bytes | str] = []
            async for key in self._redis_client.scan_iter(
                match=f"{SPARKLINE_KEY_PREFIX}:*", count=100, _type="stream"
            ):
                keys.append(key)
            buckets: list[tuple[int, dict[str, Any]]] = []
            publishing = False
            for key in keys:
                entries = await self._redis_client.xrange(
                    key, min=f"{window_start * 1000}-0", max=f"{window_end * 1000 - 1}"
                )
                # A stream that exists is a gateway that appended within its TTL: it
                # is live, even if nothing of it falls in the window yet.
                publishing = True
                if experience is not None:
                    experience.add_gateway(entries)
                for entry in entries:
                    bucket = _decode_entry(key, entry)
                    if bucket is not None:
                        buckets.append(bucket)
        except RedisError as error:
            log_expected_exception(
                "Could not read the API gateway traffic windows from Redis (%s): %s -- "
                "the durable metrics in VictoriaMetrics are unaffected",
                type(error).__name__,
                error,
            )
            return None

        if not publishing:
            return None
        snapshot = _snapshot_of(buckets, window, generated_at, window_start, window_end)
        if experience is not None:
            snapshot.token_experience = experience.build()
        return snapshot


def _decode_entry(key: bytes | str, entry: tuple) -> tuple[int, dict[str, Any]] | None:
    """One stream entry as (bucket start, unix seconds; its counts), or None (logged)
    when it cannot be read."""
    entry_id, fields = entry
    if isinstance(entry_id, bytes):
        entry_id = entry_id.decode("utf-8")
    raw = fields.get(_BUCKET_FIELD.encode("utf-8"), fields.get(_BUCKET_FIELD))
    key_text = key if isinstance(key, str) else key.decode("utf-8", "replace")
    try:
        document = json.loads(raw)
        if not isinstance(document, dict):
            raise ValueError(f"the bucket is a {type(document).__name__}, not an object")
    except (TypeError, ValueError) as error:
        logger.warning(
            "Ignoring an unreadable API gateway traffic bucket %s at %s (%s): %s",
            entry_id,
            key_text,
            type(error).__name__,
            error,
        )
        return None
    return int(entry_id.split("-", 1)[0]) // 1000, document


def _snapshot_of(
    buckets: list[tuple[int, dict[str, Any]]],
    window: LiveChartWindow,
    generated_at: datetime,
    window_start: int,
    window_end: int,
) -> ApiGatewaySparklinesSnapshot:
    """Sum the buckets per step, across gateway instances, and rate each step.

    Instances bucket on the same wall clock, so their buckets align on the same start
    times and a step's sum is simply every bucket that starts inside it.
    """
    step = window.step_seconds
    totals: dict[int, _StepTotals] = {}
    for bucket_start, document in buckets:
        step_start = bucket_start // step * step
        step_totals = totals.setdefault(step_start, _StepTotals())
        step_totals.gateway_bytes += _count(document.get("gateway_bytes"))
        models = document.get("models")
        if not isinstance(models, dict):
            continue
        for model, counts in models.items():
            if not isinstance(counts, dict):
                continue
            model_totals = step_totals.models.setdefault(str(model), [0, 0, 0])
            model_totals[0] += _count(counts.get("requests"))
            model_totals[1] += _count(counts.get("tokens"))
            model_totals[2] += _count(counts.get("bytes"))

    measured_steps = sorted(totals)
    per_second = 1.0 / step
    per_minute = 60.0 / step

    def model_bundle(position: int, scale: float) -> MultiSeriesResponse:
        # A model gets a series from the first step it had traffic in; every measured
        # step after that carries a point, zero when it was quiet there.
        first_step: dict[str, int] = {}
        for step_start in measured_steps:
            for model in totals[step_start].models:
                first_step.setdefault(model, step_start)
        return MultiSeriesResponse(
            series=[
                TimeSeriesResponse(
                    metric_name="model",
                    labels={"model": model},
                    points=[
                        TimeSeriesPoint(
                            timestamp=step_start,
                            value=_rounded(
                                totals[step_start].models.get(model, [0, 0, 0])[position] * scale
                            ),
                        )
                        for step_start in measured_steps
                        if step_start >= first_step[model]
                    ],
                )
                for model in sorted(first_step)
            ]
        )

    choices = TOKEN_EXPERIENCE_WINDOWS if window.include_token_experience else API_GATEWAY_CHART_WINDOWS
    return ApiGatewaySparklinesSnapshot(
        generated_at=generated_at,
        window_minutes=window.window_minutes,
        window_minutes_choices=choices.window_minutes_choices,
        default_window_minutes=choices.default_window_minutes,
        window_start_timestamp=window_start,
        window_end_timestamp=window_end,
        bucket_seconds=step,
        model_requests=model_bundle(0, per_minute),
        model_tokens=model_bundle(1, per_second),
        model_data_rate=model_bundle(2, per_second),
        gateway_data_rate=MultiSeriesResponse(
            series=[
                TimeSeriesResponse(
                    metric_name="gateway",
                    labels=None,
                    points=[
                        TimeSeriesPoint(
                            timestamp=step_start,
                            value=_rounded(totals[step_start].gateway_bytes * per_second),
                        )
                        for step_start in measured_steps
                    ],
                )
            ]
        ),
    )


def _count(value: object) -> int:
    """A count from a bucket document; anything else counts nothing."""
    return value if isinstance(value, int) and not isinstance(value, bool) and value > 0 else 0


def _rounded(value: float) -> float:
    return round(value, 3)


def create_api_gateway_sparkline_reader() -> ApiGatewaySparklineReader:
    """A reader on the control plane's own Redis, from its own settings."""
    return ApiGatewaySparklineReader(Redis.from_url(settings.redis_url))
