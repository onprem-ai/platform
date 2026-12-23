"""The /usage page's charts: the gateway's and the inference plane's series, segmented.

Five reads, each answering one chart family from VictoriaMetrics, where the API
gateway pushes its own counters and the inference nodes push their compute device
series through vmagent:

- ``gateway/token-usage``: tokens the engines reported, by routing model and by API
  gateway key, as the page's LLM bars.
- ``gateway/passthrough-request-usage``: requests that did not travel the ``/v1`` inference
  APIs -- the passthrough paths and the debug paths -- by routing model and key, with a
  2xx/4xx/5xx split summed server-side so the page renders and aggregates nothing.
- ``gpu/power-usage``: Watt-hours per segment summed across every compute device in the
  inference plane, from the watt gauge each node's exposition carries.
- ``prefix-cache-hit-rate``: the share of prompt tokens the engines' prefix caches
  answered, from the engine counters the inference nodes read.
- ``gateway/kv-cache-utilization``: the KV cache utilization the API gateway polls from
  each replica's engine, averaged across replicas and per routing model.

All five share the window math: the day range a caller names maps to one segment size
(a range outside the map is refused, never silently re-segmented), days align to the
operator-configured timezone, and each segment carries the rollup over exactly its own
span, the still-running newest segment included (``metrics_segment_grid``). The unsuccessful requests timeline reads the same store and joins these in
``metrics_unsuccessful_requests.py``.
"""

import asyncio
from collections.abc import Callable
from datetime import UTC, datetime, tzinfo
from typing import Annotated
from zoneinfo import ZoneInfo

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.metrics_segment_grid import (
    SegmentGridDay,
    SegmentQueryWindow,
    build_empty_segment_grid,
    build_segment_query_window,
    copy_grid_with_empty_segments,
    fill_segment_grid,
)
from control_plane.settings_api import read_stored_timezone
from control_plane.victoria_metrics import (
    USAGE_QUERY_TIMEOUT_SECONDS,
    VictoriaMetricsQueries,
    get_victoria_metrics_queries,
)
from control_plane.admin_ui import admin_ui

router = APIRouter(prefix="/api/v1/usage", tags=["usage"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The day-range to segment-size map, the one source for these endpoints and the page's
#: 24h / 3d / 30d toggle. 24h draws 10-minute segments (144 a day); 3d draws 30-minute
#: segments (48 a day); 30d draws 6-hour segments (4 a day). A day range outside the map
#: is refused rather than silently defaulted to a segment size the caller did not ask
#: for -- the same rule the service-uptime endpoint applies to its own map.
USAGE_SEGMENT_MINUTES_BY_DAYS: dict[int, int] = {1: 10, 3: 30, 30: 360}

_NOT_CONFIGURED_DETAIL = (
    "Usage charts are not available because this control plane has no metrics store "
    "configured. The deployment must set VICTORIA_METRICS_QUERY_URL for the Usage page "
    "to show data."
)


def resolve_usage_segment_minutes_or_raise(days: int) -> int:
    """The segment size a day range maps to, or the 422 that names the supported ranges."""
    segment_minutes = USAGE_SEGMENT_MINUTES_BY_DAYS.get(days)
    if segment_minutes is None:
        raise HTTPException(
            status_code=422,
            detail=f"days must be one of {sorted(USAGE_SEGMENT_MINUTES_BY_DAYS)}",
        )
    return segment_minutes


async def usage_timezone(database_session: AsyncSession) -> ZoneInfo:
    """The operator-configured timezone the day and segment boundaries align to.

    Detected container-local time would be UTC in production, and would make the Usage
    page disagree with the Configuration page that states the timezone -- the stored
    setting is the single source.
    """
    return ZoneInfo(await read_stored_timezone(database_session))


def usage_query_window(days: int, segment_minutes: int, local_tz: tzinfo) -> SegmentQueryWindow:
    """The segment-aligned window a day range covers: from ``days`` ago to now."""
    return build_segment_query_window(datetime.now(UTC), days, segment_minutes, local_tz)


def build_usage_grid[DayT: SegmentGridDay](
    window: SegmentQueryWindow,
    local_tz: tzinfo,
    day_class: type[DayT],
    create_empty_segment: Callable[[], BaseModel],
) -> list[DayT]:
    """The empty day grid the window's segments fill."""
    return build_empty_segment_grid(
        window.grid_start_utc,
        window.grid_end_utc,
        window.segment_minutes,
        local_tz,
        day_class=day_class,
        create_empty_segment=create_empty_segment,
    )


def victoria_metrics_or_503(request: Request) -> VictoriaMetricsQueries:
    """The process's query pool, or the 503 that says the deployment named none.

    A control plane without a queryable VictoriaMetrics still manages keys, models and
    nodes; the Usage page's charts are the one thing it cannot serve, and the answer
    says that rather than failing as though the store were down.
    """
    queries = get_victoria_metrics_queries(request)
    if queries is None:
        raise HTTPException(status_code=503, detail=_NOT_CONFIGURED_DETAIL)
    return queries


async def query_victoria_metrics_or_502(
    queries: VictoriaMetricsQueries,
    query: str,
    window: SegmentQueryWindow,
) -> list[dict]:
    """One range query, with its failure translated whole into the 502 an operator reads.

    The points are asked at every segment end of the window, the running segment's
    included (``SegmentQueryWindow``). A VictoriaMetrics outage must surface as an
    error, not as an all-zero chart that would read as "no traffic"; the reason -- the
    status and body the store gave, or the transport error -- travels verbatim. An empty
    result is a genuinely successful "no data in the window" answer and is returned
    as-is.
    """
    try:
        return await queries.query_range(
            query,
            start=window.query_start_utc,
            end=window.query_end_utc,
            step=window.step,
            timeout=USAGE_QUERY_TIMEOUT_SECONDS,
            bypass_result_cache=window.query_needs_unaligned_steps,
        )
    except (RuntimeError, httpx.HTTPError) as error:
        raise HTTPException(status_code=502, detail=str(error)) from error


def extract_label_values(vm_result: list[dict], label_name: str) -> set[str]:
    """The non-empty values of a metric label across a range-query result."""
    return {
        label_value
        for series in vm_result
        if (label_value := series.get("metric", {}).get(label_name, ""))
    }


def filter_series_by_label(vm_result: list[dict], label_name: str, label_value: str) -> list[dict]:
    return [s for s in vm_result if s.get("metric", {}).get(label_name) == label_value]


# --- Token usage: the LLM bars ---


class TokenSegment(BaseModel):
    """Token counts the engines reported for one time segment."""

    model_config = _STRICT

    input_tokens: float
    output_tokens: float


class TokenDayData(SegmentGridDay[TokenSegment]):
    """One calendar day of token segments."""

    model_config = _STRICT


class RoutingModelTokenSeries(BaseModel):
    """Token usage time series for one routing model."""

    model_config = _STRICT

    routing_model_id: str
    days: list[TokenDayData]


class AggregateTokenSeries(BaseModel):
    """Aggregate input-vs-output token series, every routing model combined."""

    model_config = _STRICT

    days: list[TokenDayData]


class ApiGatewayKeyTokenSeries(BaseModel):
    """Token usage time series for one API gateway key."""

    model_config = _STRICT

    api_gateway_key_name: str
    days: list[TokenDayData]


class TokenUsageResponse(BaseModel):
    """The token-usage read: per-model and per-key series, the aggregate by token type,
    the view's segment size, and the timezone the days are aligned to."""

    model_config = _STRICT

    by_model: list[RoutingModelTokenSeries]
    by_api_gateway_key_name: list[ApiGatewayKeyTokenSeries]
    by_type: AggregateTokenSeries
    segment_minutes: int
    timezone: str


def _create_empty_token_segment() -> TokenSegment:
    return TokenSegment(input_tokens=0, output_tokens=0)


def _fill_token_segments(
    days: list[TokenDayData],
    vm_result: list[dict],
    token_type: str,
    local_tz: tzinfo,
    segment_minutes: int,
) -> None:
    """Fill segment data from a range-query result for one token type (input or output)."""
    matching_series = [
        series
        for series in vm_result
        if not token_type or series.get("metric", {}).get("token_type", "") == token_type
    ]

    def add_token_value(segment: TokenSegment, value: float) -> None:
        if token_type == "input":
            segment.input_tokens += value
        else:
            segment.output_tokens += value

    fill_segment_grid(days, matching_series, local_tz, segment_minutes, add_token_value)


@router.get("/gateway/token-usage", summary="Get gateway token usage by routing model and API gateway key", **admin_ui())
async def get_token_usage(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> TokenUsageResponse:
    """Tokens the engines reported, broken down by routing model and by API gateway key.

    The counts are the engines' own usage reports, which the gateway reads out of the
    responses it forwards; the series are grouped by the labels the gateway records
    (``routing_model_id``, ``api_gateway_key_name``, ``token_type``).
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    query_by_model_type = (
        f"sum by (routing_model_id, token_type) "
        f"(increase(onprem_ai_api_gateway_tokens_total[{segment_minutes}m]))"
    )
    query_by_key_type = (
        f"sum by (api_gateway_key_name, token_type) "
        f"(increase(onprem_ai_api_gateway_tokens_total[{segment_minutes}m]))"
    )
    vm_result, vm_key_result = await _gather_queries(
        queries, (query_by_model_type, query_by_key_type), window
    )

    aggregate_days = build_usage_grid(
        window, local_tz, TokenDayData, _create_empty_token_segment
    )

    by_model: list[RoutingModelTokenSeries] = []
    for routing_model_id in sorted(extract_label_values(vm_result, "routing_model_id")):
        model_days = copy_grid_with_empty_segments(
            aggregate_days, _create_empty_token_segment
        )
        model_series = filter_series_by_label(vm_result, "routing_model_id", routing_model_id)
        _fill_token_segments(model_days, model_series, "input", local_tz, segment_minutes)
        _fill_token_segments(model_days, model_series, "output", local_tz, segment_minutes)
        by_model.append(RoutingModelTokenSeries(routing_model_id=routing_model_id, days=model_days))

    by_api_gateway_key_name: list[ApiGatewayKeyTokenSeries] = []
    for key_name in sorted(extract_label_values(vm_key_result, "api_gateway_key_name")):
        key_days = copy_grid_with_empty_segments(aggregate_days, _create_empty_token_segment)
        key_series = filter_series_by_label(vm_key_result, "api_gateway_key_name", key_name)
        _fill_token_segments(key_days, key_series, "input", local_tz, segment_minutes)
        _fill_token_segments(key_days, key_series, "output", local_tz, segment_minutes)
        by_api_gateway_key_name.append(
            ApiGatewayKeyTokenSeries(api_gateway_key_name=key_name, days=key_days)
        )

    # Aggregate by token type (the page's top bar): input and output summed across every
    # model and key, on the same zeroed grid the per-model copies were built from.
    _fill_token_segments(aggregate_days, vm_result, "input", local_tz, segment_minutes)
    _fill_token_segments(aggregate_days, vm_result, "output", local_tz, segment_minutes)

    return TokenUsageResponse(
        by_model=by_model,
        by_api_gateway_key_name=by_api_gateway_key_name,
        by_type=AggregateTokenSeries(days=aggregate_days),
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


async def _gather_queries(
    queries: VictoriaMetricsQueries,
    query_texts: tuple[str, ...],
    window: SegmentQueryWindow,
) -> list[list[dict]]:
    """Run the window's range queries concurrently, fail on the first failure.

    ``asyncio.gather`` is fail-fast, which is the honest shape for one page read: a
    window where one series could not be asked is a window the charts cannot draw, and
    half an answer would render as "no traffic" for the missing half.
    """
    return await asyncio.gather(
        *(
            query_victoria_metrics_or_502(queries, query_text, window)
            for query_text in query_texts
        )
    )


# --- Passthrough (non-LLM) request usage ---


#: The gateway operations that are not the ``/v1`` inference APIs: the passthrough paths
#: (``passthrough_route``, a model's passthrough APIs routed by their path prefix) and the
#: debug paths (``debug``, ``/_debug/services/...`` and ``/_debug/replicas/...``). Every
#: other operation is a ``/v1`` one. The two spellings live in the gateway's own
#: operation vocabulary; the regex is the PromQL spelling of "either of those two".
PASSTHROUGH_OPERATION_SELECTOR = 'operation=~"passthrough_route|debug"'


class PassthroughRequestSegment(BaseModel):
    """Request count for one time segment."""

    model_config = _STRICT

    request_count: float


class PassthroughRequestDayData(SegmentGridDay[PassthroughRequestSegment]):
    """One calendar day of passthrough-request segments."""

    model_config = _STRICT


class RoutingModelPassthroughRequestSeries(BaseModel):
    """Non-LLM request series for one routing model, with status-class totals.

    A passthrough path addresses a model by its name at the head of the path, so
    the routing model is also the path prefix a client typed -- one name, one concept.
    """

    model_config = _STRICT

    routing_model_id: str
    days: list[PassthroughRequestDayData]
    status_2xx: float
    status_4xx: float
    status_5xx: float


class ApiGatewayKeyPassthroughRequestSeries(BaseModel):
    """Non-LLM request series for one API gateway key, with status-class totals."""

    model_config = _STRICT

    api_gateway_key_name: str
    days: list[PassthroughRequestDayData]
    status_2xx: float
    status_4xx: float
    status_5xx: float


class AggregatePassthroughRequestSeries(BaseModel):
    """Aggregate non-LLM request series, every routing model combined."""

    model_config = _STRICT

    days: list[PassthroughRequestDayData]
    status_2xx: float
    status_4xx: float
    status_5xx: float


class PassthroughRequestUsageResponse(BaseModel):
    """The non-LLM request read: per-model and per-key series with status-class totals,
    the aggregate, the view's segment size, and the timezone the days are aligned to."""

    model_config = _STRICT

    by_routing_model_id: list[RoutingModelPassthroughRequestSeries]
    by_api_gateway_key_name: list[ApiGatewayKeyPassthroughRequestSeries]
    by_status: AggregatePassthroughRequestSeries
    segment_minutes: int
    timezone: str


#: First digit of the ``status_class`` label -> response field. Classes outside
#: 2xx/4xx/5xx (a 3xx redirect, say) are not surfaced: the gateway's ingresses do not
#: redirect, and a fourth field would be a slot nothing ever fills.
STATUS_CLASS_FIELD_BY_FIRST_DIGIT: dict[str, str] = {
    "2": "status_2xx",
    "4": "status_4xx",
    "5": "status_5xx",
}


def _create_empty_passthrough_request_segment() -> PassthroughRequestSegment:
    return PassthroughRequestSegment(request_count=0)


def _add_request_count(segment: PassthroughRequestSegment, value: float) -> None:
    segment.request_count += value


def _sum_status_class_totals(vm_result: list[dict]) -> dict[str, float]:
    """Sum request counts per status class across a range-query result."""
    totals: dict[str, float] = {"status_2xx": 0.0, "status_4xx": 0.0, "status_5xx": 0.0}
    for series in vm_result:
        status_class = series.get("metric", {}).get("status_class", "")
        status_field = STATUS_CLASS_FIELD_BY_FIRST_DIGIT.get(status_class[:1])
        if status_field is None:
            continue
        for _timestamp, value_text in series.get("values", []):
            try:
                totals[status_field] += float(value_text)
            except (ValueError, TypeError):
                continue
    return totals


@router.get(
    "/gateway/passthrough-request-usage",
    summary="Get non-LLM gateway request usage by routing model and API gateway key", **admin_ui())
async def get_passthrough_request_usage(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> PassthroughRequestUsageResponse:
    """Non-LLM gateway request counts broken down by routing model and API gateway key.

    The same segment-based time series as the token-usage read, over the requests that
    did not travel the ``/v1`` inference APIs, with each grouping's requests summed into
    2xx/4xx/5xx status classes server-side -- the page renders, it does not aggregate.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    rollup_range = f"[{segment_minutes}m]"
    passthrough_requests = (
        f"onprem_ai_api_gateway_requests_total{{{PASSTHROUGH_OPERATION_SELECTOR}}}{rollup_range}"
    )
    query_by_model_status = (
        f"sum by (routing_model_id, status_class) (increase({passthrough_requests}))"
    )
    query_by_key_status = (
        f"sum by (api_gateway_key_name, status_class) (increase({passthrough_requests}))"
    )
    vm_model_result, vm_key_result = await _gather_queries(
        queries, (query_by_model_status, query_by_key_status), window
    )

    aggregate_days = build_usage_grid(
        window, local_tz, PassthroughRequestDayData, _create_empty_passthrough_request_segment
    )

    by_routing_model_id: list[RoutingModelPassthroughRequestSeries] = []
    for routing_model_id in sorted(extract_label_values(vm_model_result, "routing_model_id")):
        model_series = filter_series_by_label(
            vm_model_result, "routing_model_id", routing_model_id
        )
        model_days = copy_grid_with_empty_segments(
            aggregate_days, _create_empty_passthrough_request_segment
        )
        fill_segment_grid(
            model_days, model_series, local_tz, segment_minutes, _add_request_count
        )
        by_routing_model_id.append(
            RoutingModelPassthroughRequestSeries(
                routing_model_id=routing_model_id,
                days=model_days,
                **_sum_status_class_totals(model_series),
            )
        )

    by_api_gateway_key_name: list[ApiGatewayKeyPassthroughRequestSeries] = []
    for key_name in sorted(extract_label_values(vm_key_result, "api_gateway_key_name")):
        key_series = filter_series_by_label(vm_key_result, "api_gateway_key_name", key_name)
        key_days = copy_grid_with_empty_segments(
            aggregate_days, _create_empty_passthrough_request_segment
        )
        fill_segment_grid(key_days, key_series, local_tz, segment_minutes, _add_request_count)
        by_api_gateway_key_name.append(
            ApiGatewayKeyPassthroughRequestSeries(
                api_gateway_key_name=key_name,
                days=key_days,
                **_sum_status_class_totals(key_series),
            )
        )

    # Aggregate across routing models: the result is grouped by (routing_model_id,
    # status_class), so every request is counted in exactly one series.
    aggregate_request_days = copy_grid_with_empty_segments(
        aggregate_days, _create_empty_passthrough_request_segment
    )
    fill_segment_grid(
        aggregate_request_days, vm_model_result, local_tz, segment_minutes, _add_request_count
    )

    return PassthroughRequestUsageResponse(
        by_routing_model_id=by_routing_model_id,
        by_api_gateway_key_name=by_api_gateway_key_name,
        by_status=AggregatePassthroughRequestSeries(
            days=aggregate_request_days,
            **_sum_status_class_totals(vm_model_result),
        ),
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


# --- GPU power usage: the Energy bar ---


class GpuPowerSegment(BaseModel):
    """GPU energy (Watt-hours, summed across the inference plane) for one segment."""

    model_config = _STRICT

    watt_hours: float


class GpuPowerDayData(SegmentGridDay[GpuPowerSegment]):
    """One calendar day of GPU energy segments."""

    model_config = _STRICT


class GpuPowerUsageResponse(BaseModel):
    """The energy read: one aggregate series (no per-device breakdown), the view's
    segment size, and the timezone the days are aligned to."""

    model_config = _STRICT

    days: list[GpuPowerDayData]
    segment_minutes: int
    timezone: str


@router.get(
    "/gpu/power-usage",
    summary="Get GPU energy in Watt-hours, summed across the inference plane", **admin_ui())
async def get_gpu_power_usage(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> GpuPowerUsageResponse:
    """GPU energy in Watt-hours per segment, summed across every compute device.

    Power is additive, so the sum happens in the query: the watt gauge each inference
    node's exposition carries, averaged over the segment, multiplied by the segment's
    duration in hours -- which makes bars comparable across segment sizes. There is no
    per-device breakdown row, so no per-device series is fetched.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    vm_result = await query_victoria_metrics_or_502(
        queries,
        f"sum(avg_over_time(onprem_ai_gpu_power_usage_watts[{segment_minutes}m]))",
        window,
    )

    days_grid = build_usage_grid(
        window, local_tz, GpuPowerDayData, lambda: GpuPowerSegment(watt_hours=0)
    )

    def add_watt_hours(segment: GpuPowerSegment, value: float) -> None:
        segment.watt_hours += value * segment_minutes / 60.0

    fill_segment_grid(days_grid, vm_result, local_tz, segment_minutes, add_watt_hours)

    return GpuPowerUsageResponse(
        days=days_grid,
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


# --- KV cache utilization ---


class KvCacheSegment(BaseModel):
    """KV cache utilization (0..1) for one segment, averaged across replicas."""

    model_config = _STRICT

    utilization: float


class KvCacheDayData(SegmentGridDay[KvCacheSegment]):
    """One calendar day of KV cache utilization segments."""

    model_config = _STRICT


class RoutingModelKvCacheSeries(BaseModel):
    """Per-routing-model KV cache utilization series."""

    model_config = _STRICT

    routing_model_id: str
    days: list[KvCacheDayData]


class KvCacheUtilizationResponse(BaseModel):
    """The KV cache read: the aggregate series averaged across replicas, per-model
    breakdowns, the view's segment size, and the timezone the days are aligned to."""

    model_config = _STRICT

    days: list[KvCacheDayData]
    by_model: list[RoutingModelKvCacheSeries]
    segment_minutes: int
    timezone: str


@router.get(
    "/gateway/kv-cache-utilization",
    summary="Get KV cache utilization by routing model, averaged across replicas", **admin_ui())
async def get_kv_cache_utilization(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> KvCacheUtilizationResponse:
    """KV cache utilization per segment, averaged across replicas and per routing model.

    The readings are the API gateway's own polls of each replica's engine; a replica
    whose engine states no KV cache family or whose poll failed carries no series, so a
    model absent from the answer is a model whose caches are unknown, never empty.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    # Each replica's readings averaged over the segment, then across replicas: a single
    # gauge reading at the segment's edge would stand for the whole segment otherwise.
    segment_average = (
        f"avg_over_time(onprem_ai_api_gateway_backend_kv_cache_utilization[{segment_minutes}m])"
    )
    aggregate_result, model_result = await _gather_queries(
        queries,
        (
            f"avg({segment_average})",
            f"avg by (routing_model_id) ({segment_average})",
        ),
        window,
    )

    days_grid = build_usage_grid(
        window, local_tz, KvCacheDayData, lambda: KvCacheSegment(utilization=0)
    )

    def set_utilization(segment: KvCacheSegment, value: float) -> None:
        segment.utilization = value

    fill_segment_grid(days_grid, aggregate_result, local_tz, segment_minutes, set_utilization)

    by_model: list[RoutingModelKvCacheSeries] = []
    for series in model_result:
        routing_model_id = series.get("metric", {}).get("routing_model_id", "")
        if not routing_model_id:
            # A replica of an inference service with no routing model name: its
            # utilization is real but belongs to no model row the page can draw.
            continue
        model_days = build_usage_grid(
            window, local_tz, KvCacheDayData, lambda: KvCacheSegment(utilization=0)
        )
        fill_segment_grid(model_days, [series], local_tz, segment_minutes, set_utilization)
        by_model.append(RoutingModelKvCacheSeries(routing_model_id=routing_model_id, days=model_days))

    return KvCacheUtilizationResponse(
        days=days_grid,
        by_model=by_model,
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


# --- Prefix cache hit rate ---


class PrefixCacheFigures(BaseModel):
    """Prompt tokens in the window, and how many of them the prefix cache answered."""

    model_config = _STRICT

    prompt_tokens: float = Field(
        description="Prompt tokens the engine took in: computed and cached together."
    )
    cached_prompt_tokens: float = Field(
        description="The part of prompt_tokens the prefix cache answered."
    )
    hit_rate: float | None = Field(
        description="cached_prompt_tokens / prompt_tokens, 0 to 1; null without a prompt."
    )


class ReplicaPrefixCacheFigures(PrefixCacheFigures):
    """One replica's figures."""

    model_config = _STRICT

    inference_service_replica_id: str


class RoutingModelPrefixCacheFigures(PrefixCacheFigures):
    """One model's figures: its replicas' tokens added up, never their rates averaged."""

    model_config = _STRICT

    routing_model_id: str
    by_replica: list[ReplicaPrefixCacheFigures]


class PrefixCacheHitRateResponse(BaseModel):
    """The prefix cache hit rate of each model over the window."""

    model_config = _STRICT

    by_model: list[RoutingModelPrefixCacheFigures]


def _hit_rate(cached: float, computed: float) -> float | None:
    prompt_tokens = cached + computed
    return cached / prompt_tokens if prompt_tokens > 0 else None


@router.get(
    "/prefix-cache-hit-rate",
    summary="Get the prefix cache hit rate by routing model and replica",
    **admin_ui(),
)
async def get_prefix_cache_hit_rate(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> PrefixCacheHitRateResponse:
    """Share of prompt tokens the engines' prefix caches answered in the window.

    The engines' own counts, requests whose client gave up included. A model or replica
    absent from the answer has an engine that states no counts: unknown, not 0.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)
    series = await query_victoria_metrics_or_502(
        victoria_metrics_or_503(request),
        "sum by (routing_model_id, inference_service_replica_id, prompt_token_source) "
        "(increase(onprem_ai_inference_service_replica_engine_prompt_tokens_total"
        f"[{segment_minutes}m]))",
        window,
    )

    # Model, replica, source: the tokens of every segment of the window.
    tokens: dict[str, dict[str, dict[str, float]]] = {}
    for one in series:
        labels = one.get("metric", {})
        model, replica = (
            labels.get("routing_model_id", ""),
            labels.get("inference_service_replica_id", ""),
        )
        if not model or not replica:
            # Belongs to no model row the page can draw.
            continue
        sources = tokens.setdefault(model, {}).setdefault(replica, {"cached": 0.0, "computed": 0.0})
        source = labels.get("prompt_token_source", "")
        if source in sources:
            sources[source] += sum(float(value) for _moment, value in one.get("values", []))

    by_model: list[RoutingModelPrefixCacheFigures] = []
    for model, replicas in sorted(tokens.items()):
        cached = sum(sources["cached"] for sources in replicas.values())
        computed = sum(sources["computed"] for sources in replicas.values())
        by_model.append(
            RoutingModelPrefixCacheFigures(
                routing_model_id=model,
                prompt_tokens=cached + computed,
                cached_prompt_tokens=cached,
                hit_rate=_hit_rate(cached, computed),
                by_replica=[
                    ReplicaPrefixCacheFigures(
                        inference_service_replica_id=replica,
                        prompt_tokens=sources["cached"] + sources["computed"],
                        cached_prompt_tokens=sources["cached"],
                        hit_rate=_hit_rate(sources["cached"], sources["computed"]),
                    )
                    for replica, sources in sorted(replicas.items())
                ],
            )
        )
    return PrefixCacheHitRateResponse(by_model=by_model)
