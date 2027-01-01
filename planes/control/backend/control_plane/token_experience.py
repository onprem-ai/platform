"""Measurements for the Traffic page, from the live API gateway traffic window.

Only the last observation of an open request at each gateway proves it is still running.
The earlier observations give the change in output activity over time. They are never
summed as requests or used in place of the engine's own output token count.
"""
from __future__ import annotations

import heapq
import logging
from bisect import bisect_right
from collections.abc import Iterator
from datetime import UTC, datetime, timedelta
from typing import Literal, TypeAlias

from pydantic import BaseModel, ConfigDict, Field, ValidationError

logger = logging.getLogger("uvicorn.error")
_STRICT = ConfigDict(strict=True, extra="forbid", allow_inf_nan=False)
MAX_REQUESTS = 5000
_MINIMUM_DECODE_MS = 200


Outcome: TypeAlias = Literal["running", "served", "failed", "aborted"]


class _Observation(BaseModel):
    model_config = _STRICT
    request_id: str = Field(pattern=r"^[0-9a-f]{32}$")
    routing_model_id: str | None = None
    inference_service_id: str | None = None
    inference_service_replica_id: str | None = None
    started_at_ms: int = Field(ge=0, le=32_503_680_000_000)
    first_token_ms: int | None = Field(default=None, ge=0)
    duration_ms: int | None = Field(default=None, ge=0, le=86_400_000_000)
    output_events: int = Field(ge=0)
    output_tokens: int | None = Field(default=None, ge=0)
    http_status: int | None = Field(default=None, ge=100, le=599)
    outcome: Outcome
    failure: str | None = Field(default=None, pattern=r"^[a-z0-9_]{1,80}$")


class _Batch(BaseModel):
    model_config = _STRICT
    observed_at_ms: int = Field(ge=0, le=32_503_680_000_000)
    requests: list[_Observation] = Field(max_length=1024)
    truncated: bool


class Percentiles(BaseModel):
    model_config = _STRICT
    p10: float
    p50: float
    p90: float


class RequestTiming(BaseModel):
    """HTTP status may be 200 even for a failed stream. Failure is a bounded category."""
    model_config = _STRICT
    request_id: str
    routing_model_id: str | None
    inference_service_id: str | None
    inference_service_replica_id: str | None
    started_at: datetime
    ended_at: datetime | None
    time_to_first_token_seconds: float | None
    output_tokens: int | None
    decode_tokens_per_second: float | None
    outcome: Outcome
    http_status: int | None
    failure: str | None


class RequestTrace(RequestTiming):
    # Pairs of observation time (Unix ms) and new output events, not token counts.
    progress: list[tuple[int, int]]


class ExperienceSummary(BaseModel):
    """Successful calls ending in the selected window with reported output and >200 ms
    of decode after the first text, reasoning or tool delta. Running is the latest
    observation per live gateway."""
    model_config = _STRICT
    as_of: datetime
    summary_seconds: int
    measured_requests: int
    decode_tokens_per_second: Percentiles | None
    time_to_first_token_seconds: Percentiles | None
    running_requests: int
    failed_requests: int
    aborted_requests: int
    truncated: bool = Field(description="Request detail hit a gateway or fleet limit or has gaps.")


class RollingMedian(BaseModel):
    model_config = _STRICT
    at: datetime
    decode_tokens_per_second: float
    time_to_first_token_seconds: float


class ExperienceSeries(ExperienceSummary):
    request_count: int
    medians: list[RollingMedian]


class TokenExperience(ExperienceSeries):
    requests: list[RequestTrace]
    by_service: dict[str, ExperienceSeries]
    by_replica: dict[str, ExperienceSeries]


def _medians(rows: list[RequestTrace], as_of: datetime, seconds: int) -> list[RollingMedian]:
    """Median of at least three observations in the 30 seconds before each step."""
    points = []
    # Index by completion time once instead of scanning the fleet for every five-second step.
    samples = sorted(
        (row.ended_at, row.decode_tokens_per_second, row.time_to_first_token_seconds)
        for row in rows if row.ended_at is not None
        and row.decode_tokens_per_second is not None and row.time_to_first_token_seconds is not None
    )
    if len(samples) < 3:
        return []
    ends = [end for end, _, _ in samples]
    for ago in range(seconds, -1, -5):
        at = as_of - timedelta(seconds=ago)
        start = at - timedelta(seconds=30)
        values = samples[bisect_right(ends, start):bisect_right(ends, at)]
        if len(values) >= 3:
            mid = len(values) // 2
            points.append(RollingMedian(
                at=at, decode_tokens_per_second=sorted(speed for _, speed, _ in values)[mid],
                time_to_first_token_seconds=sorted(wait for _, _, wait in values)[mid],
            ))
    return points


def _spread(values: list[float]) -> Percentiles | None:
    if not values:
        return None
    values.sort()
    return Percentiles(p10=values[len(values) // 10], p50=values[len(values) // 2],
                       p90=values[9 * len(values) // 10])


def _trace(row: _Observation, progress: list[tuple[int, int]]) -> RequestTrace:
    first, duration = row.first_token_ms, row.duration_ms
    started = datetime.fromtimestamp(row.started_at_ms / 1000, UTC)
    rate = None
    if (row.outcome == "served" and duration is not None and first is not None
            and duration - first > _MINIMUM_DECODE_MS and row.output_tokens):
        rate = row.output_tokens * 1000 / (duration - first)
    return RequestTrace(
        request_id=row.request_id, routing_model_id=row.routing_model_id, started_at=started,
        inference_service_id=row.inference_service_id,
        inference_service_replica_id=row.inference_service_replica_id,
        ended_at=started + timedelta(milliseconds=duration) if duration is not None else None,
        time_to_first_token_seconds=first / 1000 if first is not None else None,
        output_tokens=row.output_tokens, decode_tokens_per_second=rate,
        outcome=row.outcome, http_status=row.http_status, failure=row.failure, progress=progress,
    )


def _series(rows: list[RequestTrace], as_of: datetime, truncated: bool, seconds: int) -> ExperienceSeries:
    cutoff = as_of - timedelta(seconds=seconds)
    speeds, waits = [], []
    for row in rows:
        if (row.ended_at and cutoff < row.ended_at <= as_of
                and row.decode_tokens_per_second is not None
                and row.time_to_first_token_seconds is not None):
            speeds.append(row.decode_tokens_per_second)
            waits.append(row.time_to_first_token_seconds)
    return ExperienceSeries(
        as_of=as_of, summary_seconds=seconds, measured_requests=len(speeds),
        decode_tokens_per_second=_spread(speeds),
        time_to_first_token_seconds=_spread(waits),
        running_requests=sum(r.outcome == "running" for r in rows),
        failed_requests=sum(r.outcome == "failed" for r in rows),
        aborted_requests=sum(r.outcome == "aborted" for r in rows),
        truncated=truncated, request_count=len(rows), medians=_medians(rows, as_of, seconds),
    )


def _summarize(rows: list[RequestTrace], as_of: datetime, truncated: bool, seconds: int) -> TokenExperience:
    # One fleet snapshot serves all viewers. Never attribute an unrouted call by model
    # name: several services may serve that name, and a retry can change the replica.
    services: dict[str, list[RequestTrace]] = {}
    replicas: dict[str, list[RequestTrace]] = {}
    for row in rows:
        if row.inference_service_id:
            services.setdefault(row.inference_service_id, []).append(row)
        if row.inference_service_replica_id:
            replicas.setdefault(row.inference_service_replica_id, []).append(row)

    def series_for(groups: dict[str, list[RequestTrace]]) -> dict[str, ExperienceSeries]:
        return {key: _series(group, as_of, truncated, seconds) for key, group in groups.items()}

    return TokenExperience(
        **dict(_series(rows, as_of, truncated, seconds)), requests=rows,
        by_service=series_for(services), by_replica=series_for(replicas),
    )


class ExperienceWindow:
    """One read. Resolve observations newest first so the fleet limit keeps recent calls."""

    def __init__(self, window_minutes: int) -> None:
        self._seconds = window_minutes * 60
        self._gateways: list[Iterator[tuple[_Batch, bool]]] = []
        self._partial = False

    def add_gateway(self, entries: list[tuple]) -> None:
        # A busy gateway has many observations of the same calls. Decode only
        # one batch at a time per gateway as the fleet merge walks backwards.
        self._gateways.append(self._read(entries))

    def _read(self, entries: list[tuple]) -> Iterator[tuple[_Batch, bool]]:
        for i, (_, fields) in enumerate(reversed(entries)):
            value = fields.get(b"generations", fields.get("generations"))
            if value is None:
                self._partial = True
                continue
            try:
                batch = _Batch.model_validate_json(value)
            except ValidationError as error:
                self._partial = True
                logger.warning("Invalid gateway timing batch: %s", error.errors(include_input=False))
                continue
            self._partial |= batch.truncated
            yield batch, i == 0

    def build(self) -> TokenExperience | None:
        batches = heapq.merge(*self._gateways, key=lambda pair: pair[0].observed_at_ms, reverse=True)
        last: int | None = None
        rows: dict[str, RequestTrace] = {}
        counts: dict[str, tuple[int, int]] = {}
        for batch, latest in batches:
            at = batch.observed_at_ms
            if last is None:
                last = at
            if latest and last - at > 6000:
                self._partial = True
            for row in reversed(batch.requests):
                key = row.request_id
                if key not in rows:
                    if row.duration_ms is None and (not latest or last - at > 6000):
                        continue
                    if row.duration_ms is not None and row.started_at_ms + row.duration_ms <= last - self._seconds * 1000:
                        continue
                    if len(rows) >= MAX_REQUESTS:
                        self._partial = True
                        continue
                    rows[key] = _trace(row, [])
                if key in counts:
                    later, total = counts[key]
                    rows[key].progress.append((later, max(0, total - row.output_events)))
                counts[key] = at, row.output_events
        if last is None:
            return None
        for key, trace in rows.items():
            at, count = counts[key]
            if count and trace.started_at.timestamp() * 1000 >= at - 3000:
                trace.progress.append((at, count))
            trace.progress.reverse()
        return _summarize(
            sorted(rows.values(), key=lambda row: (row.started_at, row.request_id)),
            datetime.fromtimestamp(last / 1000, UTC), self._partial, self._seconds,
        )
