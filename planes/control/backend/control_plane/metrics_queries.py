"""PromQL/MetricsQL queries against the control plane's metrics store, as they are asked.

Three reads under ``/api/v1/time-series``, for a caller that writes its own query -- the
DevOps agent, its chart cards on the agent page, a script, an agent on MCP:

- ``query``: one instant query, one sample per series, evaluated now or at ``time``.
- ``query-range``: one range query over ``start``..``end`` at ``step``.
- ``list-names``: the metric names the store holds, filtered by a substring, so a
  caller looks a name up instead of guessing it.

The answers are one shape, ``{"series": [{"labels": {...}, "points": [...]}]}``, the
same for an instant and a range query: an instant query answers one point per series.

A query VictoriaMetrics refuses (a syntax error, a window with too many points) is the
caller's mistake and answers 422 with VictoriaMetrics' own reason; a store that is
down or unreachable answers 502 with its reason, and a deployment without a metrics
store answers 503 (``victoria_metrics_or_503``). An empty ``series`` list is a genuine
"no such series" answer.
"""

import asyncio
import re
from datetime import UTC, datetime
from typing import Annotated, Any

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict, Field

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.metrics_usage import victoria_metrics_or_503
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, relative_moment
from control_plane.victoria_metrics import (
    SETTLED_DATA_LATENCY_OFFSET,
    USAGE_QUERY_TIMEOUT_SECONDS,
    MetricMetadata,
    VictoriaMetricsQueryRefused,
)

_STRICT = ConfigDict(extra="forbid", strict=True)

#: What a caller writing its own query is told. A counter's series begins with its first
#: event, and increase() takes that first value as the starting point
#: (metrics_segment_grid.py).
QUERY_DESCRIPTION = (
    "A PromQL/MetricsQL expression. Growth of a counter: increase_pure(m[1h]), not "
    "increase(): that one drops the first value of a new series, so the first event of "
    "a new replica, key or reason is missing. After a gap in the data the first point "
    "holds all events since the last one: check m itself when the time matters."
)

#: The most metrics one list answers; ``total_matching`` says how many matched.
METRICS_LIMIT = 500

#: Every metric the platform writes starts with this (contracts/metrics.md). The store
#: also holds its own metrics and those of the alerting programs.
PLATFORM_METRIC_PREFIX = "onprem_ai_"

#: The series a histogram or a counter is written as, beside its own name.
_HISTOGRAM_SUFFIXES = ("_bucket", "_sum", "_count")
_CREATED_SUFFIX = "_created"

router = APIRouter(prefix="/api/v1/time-series", tags=["time series"])


class MetricPoint(BaseModel):
    model_config = _STRICT

    #: Unix seconds.
    timestamp: float
    value: float


class MetricLabeledSeries(BaseModel):
    model_config = _STRICT

    labels: dict[str, str]
    points: list[MetricPoint]


class MetricQueryResponse(BaseModel):
    model_config = _STRICT

    series: list[MetricLabeledSeries]


class ListedMetric(BaseModel):
    model_config = _STRICT

    name: str
    type: str | None = Field(
        description="counter, gauge, histogram (query name_bucket, name_sum, name_count) "
        "or summary; null when its writer states none."
    )
    description: str | None = Field(
        default=None,
        description="What it measures, as its writer states it; null when it states nothing. "
        "Absent without name_filter."
    )


class MetricNamesResponse(BaseModel):
    model_config = _STRICT

    metrics: list[ListedMetric]
    #: How many metrics matched; more than ``metrics`` holds when the list was cut at its
    #: limit.
    total_matching: int = Field(ge=0)


def listed_metrics(names: list[str], metadata: dict[str, MetricMetadata]) -> list[ListedMetric]:
    """The stored series names as the metrics their writers define: a histogram's three
    series are one metric, and a ``_created`` series is no metric of its own."""
    listed: dict[str, ListedMetric] = {}
    for name in names:
        family = name
        for suffix in _HISTOGRAM_SUFFIXES:
            base = name.removesuffix(suffix)
            if base != name and base in metadata and metadata[base].type in ("histogram", "summary"):
                family = base
        created_of = name.removesuffix(_CREATED_SUFFIX)
        if created_of != name and (
            created_of in metadata or f"{created_of}_total" in metadata
        ):
            continue
        known = metadata.get(family)
        listed[family] = ListedMetric(
            name=family,
            type=known.type if known is not None else None,
            description=known.description if known is not None else None,
        )
    return [listed[name] for name in sorted(listed)]


def _point(raw: Any) -> MetricPoint | None:
    """One ``[timestamp, "value"]`` sample; None for a value that is not a number (NaN
    and infinities are numbers here, as VictoriaMetrics writes them)."""
    try:
        return MetricPoint(timestamp=float(raw[0]), value=float(raw[1]))
    except (TypeError, ValueError, IndexError):
        return None


def labeled_series(result: list[dict[str, Any]]) -> list[MetricLabeledSeries]:
    """VictoriaMetrics' result, instant or range, as labeled series of points."""
    series: list[MetricLabeledSeries] = []
    for item in result:
        raw_points = item.get("values")
        if raw_points is None:
            raw_points = [item["value"]] if "value" in item else []
        points = [point for point in (_point(raw) for raw in raw_points) if point is not None]
        series.append(
            MetricLabeledSeries(
                labels={str(key): str(value) for key, value in item.get("metric", {}).items()},
                points=points,
            )
        )
    return series


def _translated(error: Exception) -> HTTPException:
    """A failed query as the answer its caller reads: their query's mistake (422) or the
    store's failure (502), with the complete reason either way."""
    if isinstance(error, VictoriaMetricsQueryRefused):
        return HTTPException(
            status_code=422,
            detail=f"The metrics store refused the query. {error}",
        )
    return HTTPException(
        status_code=502,
        detail=f"The metrics store could not answer ({type(error).__name__}): {error}",
    )


_UNIX_SECONDS = re.compile(r"\d+(\.\d+)?")


def _time_of(name: str, value: float | str) -> datetime:
    """A window bound as a time: unix seconds, or an ISO 8601 time with its timezone."""
    if isinstance(value, float | int):
        return datetime.fromtimestamp(value, tz=UTC)
    if _UNIX_SECONDS.fullmatch(value.strip()):
        # A query string's number arrives as text.
        return datetime.fromtimestamp(float(value), tz=UTC)
    try:
        relative = relative_moment(value)
        if relative is not None:
            return relative
        parsed = datetime.fromisoformat(value)
    except ValueError as error:
        raise HTTPException(
            status_code=422,
            detail=(
                f"{name} {value!r} is neither unix seconds nor an ISO 8601 time "
                f"({error}); write it like 1797753600, '2026-12-20T08:00:00Z' or -15m."
            ),
        ) from error
    if parsed.tzinfo is None:
        raise HTTPException(
            status_code=422,
            detail=(
                f"{name} {value!r} names no timezone, so its moment is unclear; add one, "
                "like '2026-12-20T08:00:00Z' or '2026-12-20T09:00:00+01:00'."
            ),
        )
    return parsed.astimezone(UTC)


@router.get("/query", **admin_ui(shared_with_agents()))
async def query_metrics(
    request: Request,
    query: Annotated[str, Query(min_length=1, description=QUERY_DESCRIPTION)],
    time: Annotated[
        float | str | None,
        Query(
            description=(
                "The moment the query is evaluated at; m[2m] then reads the 2 minutes before "
                "it. Unix seconds, or an ISO 8601 time with its timezone "
                f"('2026-12-20T09:00:00Z'). {RELATIVE_MOMENT_HINT} Omitted: now."
            )
        ),
    ] = None,
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> MetricQueryResponse:
    """Run one instant PromQL/MetricsQL query against the metrics store, evaluated now or
    at time.

    Reads only; changes nothing. Answers one point per series, stamped with that moment. A query the store
    refuses answers 422 with the store's reason; list-names answers which metric
    names exist.
    """
    evaluated_at = _time_of("time", time) if time is not None else None
    queries = victoria_metrics_or_503(request)
    try:
        result = await queries.instant_query(
            query, at=evaluated_at, timeout=USAGE_QUERY_TIMEOUT_SECONDS
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    return MetricQueryResponse(series=labeled_series(result))


@router.get("/query-range", **admin_ui(shared_with_agents()))
async def query_metrics_range(
    request: Request,
    query: Annotated[str, Query(min_length=1, description=QUERY_DESCRIPTION)],
    start: Annotated[
        float | str,
        Query(
            description=(
                "The window's start: unix seconds, or an ISO 8601 time with its timezone "
                "('2026-12-20T08:00:00Z'); a time without one is refused (422). "
                f"{RELATIVE_MOMENT_HINT}"
            )
        ),
    ],
    end: Annotated[
        float | str,
        Query(
            description=(
                "The window's end: unix seconds, or an ISO 8601 time with its timezone "
                "('2026-12-20T09:00:00Z'); a time without one is refused (422). "
                f"{RELATIVE_MOMENT_HINT}"
            )
        ),
    ],
    step: Annotated[
        str,
        Query(
            min_length=1,
            description=(
                "The distance between points, like '30s', '5m' or '1h'. The store refuses "
                "more than 30000 points per series."
            ),
        ),
    ],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> MetricQueryResponse:
    """Run one PromQL/MetricsQL range query against the metrics store, from start to end
    at step.

    Reads only; changes nothing. The metrics store keeps 30 days of data. A query the
    store refuses (a wrong expression, too many points) answers 422 with the store's
    reason.
    """
    window_start = _time_of("start", start)
    window_end = _time_of("end", end)
    if window_end < window_start:
        raise HTTPException(
            status_code=422,
            detail=f"The window ends ({end}) before it starts ({start}); end must be after start.",
        )
    queries = victoria_metrics_or_503(request)
    try:
        result = await queries.query_range(
            query,
            start=window_start,
            end=window_end,
            step=step,
            latency_offset=SETTLED_DATA_LATENCY_OFFSET,
            timeout=USAGE_QUERY_TIMEOUT_SECONDS,
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    return MetricQueryResponse(series=labeled_series(result))


@router.get("/list-names", response_model_exclude_unset=True, **shared_with_agents())
async def list_time_series_names(
    request: Request,
    name_filter: Annotated[
        str | None,
        Query(
            description="A case-insensitive part of the name, like 'gpu' (descriptions are not "
            "searched). Answers type and description too. Omitted: names and types only."
        ),
    ] = None,
    include_internal: Annotated[
        bool,
        Query(
            description="true: also the metrics of the metrics store and the alerting "
            "programs themselves (hundreds)."
        ),
    ] = False,
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> MetricNamesResponse:
    """List the platform's metrics; with name_filter, also what each one measures.

    Reads only; changes nothing. name_filter is any part of a name, for example gpu,
    replica, backend (a model's engine: waiting and running requests, KV cache,
    preemptions) or api_gateway. Answers at most 500, sorted; total_matching says how many
    matched. A metric's labels: query it.
    """
    queries = victoria_metrics_or_503(request)
    try:
        names, metadata = await asyncio.gather(
            queries.metric_names(timeout=USAGE_QUERY_TIMEOUT_SECONDS),
            queries.metric_metadata(timeout=USAGE_QUERY_TIMEOUT_SECONDS),
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    if not include_internal:
        names = [name for name in names if name.startswith(PLATFORM_METRIC_PREFIX)]
    metrics = listed_metrics(names, metadata)
    if name_filter:
        wanted = name_filter.lower()
        metrics = [metric for metric in metrics if wanted in metric.name.lower()]
    else:
        metrics = [ListedMetric(name=metric.name, type=metric.type) for metric in metrics]
    return MetricNamesResponse(metrics=metrics[:METRICS_LIMIT], total_matching=len(metrics))
