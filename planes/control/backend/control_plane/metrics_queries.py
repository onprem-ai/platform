"""PromQL/MetricsQL queries against the control plane's metrics store, as they are asked.

Three reads under ``/api/v1/time-series``, for a caller that writes its own query -- the
DevOps agent, its chart cards on the agent page, a script, an agent on MCP:

- ``query``: one instant query, one sample per series, evaluated now.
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

import re
from datetime import UTC, datetime
from typing import Annotated, Any

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict, Field

from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.metrics_usage import victoria_metrics_or_503
from control_plane.permissions import Permission
from control_plane.victoria_metrics import (
    USAGE_QUERY_TIMEOUT_SECONDS,
    VictoriaMetricsQueryRefused,
)

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The most metric names one list answers; ``total_matching`` says how many matched.
METRIC_NAMES_LIMIT = 500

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


class MetricNamesResponse(BaseModel):
    model_config = _STRICT

    metric_names: list[str]
    #: How many names matched the filter; more than ``metric_names`` holds when the list
    #: was cut at its limit.
    total_matching: int = Field(ge=0)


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


_UNIX_SECONDS = re.compile(r"-?\d+(\.\d+)?")


def _time_of(name: str, value: float | str) -> datetime:
    """A window bound as a time: unix seconds, or an ISO 8601 time with its timezone."""
    if isinstance(value, float | int):
        return datetime.fromtimestamp(value, tz=UTC)
    if _UNIX_SECONDS.fullmatch(value.strip()):
        # A query string's number arrives as text.
        return datetime.fromtimestamp(float(value), tz=UTC)
    try:
        parsed = datetime.fromisoformat(value)
    except ValueError as error:
        raise HTTPException(
            status_code=422,
            detail=(
                f"{name} {value!r} is neither unix seconds nor an ISO 8601 time "
                f"({error}); write it like 1797753600 or '2026-12-20T08:00:00Z'."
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


@router.get("/query", **admin_ui())
async def query_metrics(
    request: Request,
    query: Annotated[str, Query(min_length=1, description="A PromQL/MetricsQL expression.")],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> MetricQueryResponse:
    """Run one instant PromQL/MetricsQL query against the metrics store, evaluated now.

    Reads only; changes nothing. Answers one point per series. A query the store
    refuses answers 422 with the store's reason; list-names answers which metric
    names exist.
    """
    queries = victoria_metrics_or_503(request)
    try:
        result = await queries.instant_query(query, timeout=USAGE_QUERY_TIMEOUT_SECONDS)
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    return MetricQueryResponse(series=labeled_series(result))


@router.get("/query-range", **admin_ui())
async def query_metrics_range(
    request: Request,
    query: Annotated[str, Query(min_length=1, description="A PromQL/MetricsQL expression.")],
    start: Annotated[
        float | str,
        Query(
            description=(
                "The window's start: unix seconds, or an ISO 8601 time with its timezone "
                "('2026-12-20T08:00:00Z'); a time without one is refused (422)."
            )
        ),
    ],
    end: Annotated[
        float | str,
        Query(
            description=(
                "The window's end: unix seconds, or an ISO 8601 time with its timezone "
                "('2026-12-20T09:00:00Z'); a time without one is refused (422)."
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
            timeout=USAGE_QUERY_TIMEOUT_SECONDS,
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    return MetricQueryResponse(series=labeled_series(result))


@router.get("/list-names")
async def list_time_series_names(
    request: Request,
    name_filter: Annotated[
        str | None,
        Query(description="A case-insensitive part of the name, like 'gpu'. Omitted: every name."),
    ] = None,
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> MetricNamesResponse:
    """List the metric names the metrics store holds, optionally those containing a text.

    Reads only; changes nothing. Answers at most 500 names, sorted; total_matching says
    how many matched.
    """
    queries = victoria_metrics_or_503(request)
    try:
        names = await queries.metric_names(timeout=USAGE_QUERY_TIMEOUT_SECONDS)
    except (RuntimeError, httpx.HTTPError) as error:
        raise _translated(error) from error
    if name_filter:
        wanted = name_filter.lower()
        names = [name for name in names if wanted in name.lower()]
    return MetricNamesResponse(
        metric_names=names[:METRIC_NAMES_LIMIT], total_matching=len(names)
    )
