"""The /usage page's charts: the gateway's and the inference plane's series, segmented.

Five reads, each answering one chart family from VictoriaMetrics, where the API
gateway pushes its own counters and the inference nodes push their compute device
series through vmagent:

- ``gateway/token-usage``: tokens the engines reported and the average and highest
  tokens per second, by routing model and by API gateway key, as the page's LLM bars.
- ``gateway/passthrough-request-usage``: requests that did not travel the ``/v1`` inference
  APIs -- the passthrough paths and the debug paths -- by routing model and key, with a
  2xx/4xx/5xx split summed server-side so the page renders and aggregates nothing.
- ``gpu/power-usage``: Watt-hours and the average and highest draw per segment, summed
  across every compute device in the inference plane, from the watt gauge each node's
  exposition carries.
- ``prefix-cache-hit-rate``: the share of prompt tokens the engines' prefix caches
  answered, from the engine counters the inference nodes read.
- ``gateway/kv-cache-utilization``: the KV cache utilization the inference nodes read from
  each replica's engine, averaged across replicas and per routing model.

All five share the window math: the day range a caller names maps to one segment size
(a range outside the map is refused, never silently re-segmented), days align to the
operator-configured timezone, and each segment carries the rollup over exactly its own
span, the still-running newest segment included (``metrics_segment_grid``). The unsuccessful requests timeline reads the same store and joins these in
``metrics_unsuccessful_requests.py``.
"""

import asyncio
import math
from collections.abc import Callable
from datetime import UTC, datetime, timedelta, tzinfo
from typing import Annotated
from zoneinfo import ZoneInfo

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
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
from control_plane.hardware_inventory import (
    ComputeDeviceKind,
    node_hardware_inventory_from_storage,
)
from control_plane.inference_node_administrative_state import (
    InferenceNodeAdministrativeState,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.models import InferenceNodeRow
from control_plane.settings_api import read_stored_timezone
from control_plane.telemetry import (
    InferenceNodeTelemetryCache,
    gpu_power_limit_enforced_watts,
    read_latest_telemetry,
)
from control_plane.victoria_metrics import (
    SETTLED_DATA_LATENCY_OFFSET,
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
            latency_offset=SETTLED_DATA_LATENCY_OFFSET,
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
    """Token counts the engines reported for one time segment, and how fast they came.

    The average is over the whole segment, idle time included (for the segment still
    running: over the minutes elapsed). The maximum is the segment's busiest minute. The
    gateway counts a request's tokens when its answer ends, so a long answer's tokens
    all fall into its last minute.

    ``total_requests`` counts every request, the refused ones included: the number the
    unsuccessful requests timeline takes its percentage of. For
    ``median_requests_in_flight_while_busy`` see ``_median_in_flight_query``; None when no sample
    found a request in flight, and in the series of one model or key, for which the
    gateway does not record it.
    """

    model_config = _STRICT

    total_requests: float
    median_requests_in_flight_while_busy: float | None
    input_tokens: float
    output_tokens: float
    average_input_tokens_per_second: float
    maximum_input_tokens_per_second: float
    average_output_tokens_per_second: float
    maximum_output_tokens_per_second: float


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
    return TokenSegment(
        total_requests=0,
        median_requests_in_flight_while_busy=None,
        input_tokens=0,
        output_tokens=0,
        average_input_tokens_per_second=0,
        maximum_input_tokens_per_second=0,
        average_output_tokens_per_second=0,
        maximum_output_tokens_per_second=0,
    )


def _elapsed_minutes(window: SegmentQueryWindow) -> int:
    """The minutes of the still-running newest segment so far, the current one counted
    whole: the maximum is read in whole minutes, so an average over the same minutes can
    never exceed it."""
    segment = timedelta(minutes=window.segment_minutes)
    elapsed = (window.grid_end_utc - window.grid_start_utc) % segment
    return max(1, math.ceil(elapsed / timedelta(minutes=1)))


def _fill_token_series(
    days: list[TokenDayData],
    token_counts: list[dict],
    busiest_minutes: list[dict],
    request_counts: list[dict],
    window: SegmentQueryWindow,
    local_tz: tzinfo,
) -> None:
    """Fill one row's grid: its counts, its busiest minutes, and the averages from the
    counts."""
    fill_segment_grid(
        days, request_counts, local_tz, window.segment_minutes, _add_total_requests
    )
    for token_type in ("input", "output"):
        _fill_token_segments(days, token_counts, token_type, local_tz, window.segment_minutes)

    def set_maximum(token_type: str) -> Callable[[TokenSegment, float], None]:
        field = f"maximum_{token_type}_tokens_per_second"
        return lambda segment, tokens: setattr(segment, field, tokens / 60)

    for token_type in ("input", "output"):
        fill_segment_grid(
            days,
            filter_series_by_label(busiest_minutes, "token_type", token_type),
            local_tz,
            window.segment_minutes,
            set_maximum(token_type),
        )

    segments = [segment for day in days for segment in day.segments]
    for index, segment in enumerate(segments):
        is_running = index == len(segments) - 1
        seconds = 60 * (_elapsed_minutes(window) if is_running else window.segment_minutes)
        segment.average_input_tokens_per_second = segment.input_tokens / seconds
        segment.average_output_tokens_per_second = segment.output_tokens / seconds


def _add_total_requests(segment: "TokenSegment | PassthroughRequestSegment", value: float) -> None:
    segment.total_requests += value


def _set_median_in_flight(
    segment: "TokenSegment | PassthroughRequestSegment", value: float
) -> None:
    segment.median_requests_in_flight_while_busy = value


def _total_requests_query(label: str, operations: str, segment_minutes: int) -> str:
    """Every request, answered or refused: the gateway counts the two in two series."""
    return (
        f"sum by ({label}) (increase_pure("
        '{__name__=~"onprem_ai_api_gateway_(requests|rejections)_total",'
        f"{operations}}}[{segment_minutes}m]))"
    )


def _median_in_flight_query(operations: str, segment_minutes: int) -> str:
    """The median number of requests in flight over the moments that had any.

    Idle moments are left out: with them the median of every segment that was busy for
    less than half its length is 0, whatever the load was. The gateway pushes the gauge
    every 15 seconds, so a request shorter than that may be in no sample. The 6-hour
    segments are read once a minute: at 15 seconds, 30 days are more points than
    VictoriaMetrics allows in one subquery.
    """
    sample_step = "15s" if segment_minutes <= 30 else "1m"
    return (
        f"median_over_time((sum(onprem_ai_api_gateway_in_flight_requests{{{operations}}}) > 0)"
        f"[{segment_minutes}m:{sample_step}])"
    )


def _busiest_minute_query(labels: str, segment_minutes: int) -> str:
    """The most tokens in one minute of each segment. Summed inside, over the row's own
    labels: the maxima of two models rarely fall into the same minute, so they cannot be
    added up afterwards."""
    return (
        f"max_over_time(sum by ({labels}) "
        f"(increase_pure(onprem_ai_api_gateway_tokens_total[1m]))[{segment_minutes}m:1m])"
    )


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


@router.get("/gateway/token-usage", summary="Get gateway token usage by routing model and API gateway key", **admin_ui(replaced_for_agents("usage.overview")))
async def get_token_usage(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> TokenUsageResponse:
    """Tokens the engines reported and the average and highest tokens per second, broken
    down by routing model and by API gateway key.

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
        f"(increase_pure(onprem_ai_api_gateway_tokens_total[{segment_minutes}m]))"
    )
    query_by_key_type = (
        f"sum by (api_gateway_key_name, token_type) "
        f"(increase_pure(onprem_ai_api_gateway_tokens_total[{segment_minutes}m]))"
    )
    (
        vm_result,
        vm_key_result,
        busiest_minutes,
        busiest_minutes_by_model,
        busiest_minutes_by_key,
        requests_by_model,
        requests_by_key,
        median_in_flight,
    ) = await _gather_queries(
        queries,
        (
            query_by_model_type,
            query_by_key_type,
            _busiest_minute_query("token_type", segment_minutes),
            _busiest_minute_query("routing_model_id, token_type", segment_minutes),
            _busiest_minute_query("api_gateway_key_name, token_type", segment_minutes),
            _total_requests_query("routing_model_id", LLM_OPERATION_SELECTOR, segment_minutes),
            _total_requests_query("api_gateway_key_name", LLM_OPERATION_SELECTOR, segment_minutes),
            _median_in_flight_query(LLM_OPERATION_SELECTOR, segment_minutes),
        ),
        window,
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
        model_maxima = filter_series_by_label(
            busiest_minutes_by_model, "routing_model_id", routing_model_id
        )
        model_requests = filter_series_by_label(
            requests_by_model, "routing_model_id", routing_model_id
        )
        _fill_token_series(
            model_days, model_series, model_maxima, model_requests, window, local_tz
        )
        by_model.append(RoutingModelTokenSeries(routing_model_id=routing_model_id, days=model_days))

    by_api_gateway_key_name: list[ApiGatewayKeyTokenSeries] = []
    for key_name in sorted(extract_label_values(vm_key_result, "api_gateway_key_name")):
        key_days = copy_grid_with_empty_segments(aggregate_days, _create_empty_token_segment)
        key_series = filter_series_by_label(vm_key_result, "api_gateway_key_name", key_name)
        key_maxima = filter_series_by_label(
            busiest_minutes_by_key, "api_gateway_key_name", key_name
        )
        key_requests = filter_series_by_label(requests_by_key, "api_gateway_key_name", key_name)
        _fill_token_series(key_days, key_series, key_maxima, key_requests, window, local_tz)
        by_api_gateway_key_name.append(
            ApiGatewayKeyTokenSeries(api_gateway_key_name=key_name, days=key_days)
        )

    # Aggregate by token type (the page's top bar): input and output summed across every
    # model and key, on the same zeroed grid the per-model copies were built from.
    _fill_token_series(
        aggregate_days, vm_result, busiest_minutes, requests_by_model, window, local_tz
    )
    fill_segment_grid(
        aggregate_days, median_in_flight, local_tz, segment_minutes, _set_median_in_flight
    )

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
LLM_OPERATION_SELECTOR = 'operation!~"passthrough_route|debug"'


class PassthroughRequestSegment(BaseModel):
    """Request counts for one time segment.

    ``answered_requests`` is the answered requests, ``total_requests`` every request, the
    refused ones included. ``median_requests_in_flight_while_busy`` as in ``TokenSegment``.
    """

    model_config = _STRICT

    answered_requests: float
    total_requests: float
    median_requests_in_flight_while_busy: float | None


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
    return PassthroughRequestSegment(
        answered_requests=0, total_requests=0, median_requests_in_flight_while_busy=None
    )


def _add_answered_requests(segment: PassthroughRequestSegment, value: float) -> None:
    segment.answered_requests += value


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
    summary="Get non-LLM gateway request usage by routing model and API gateway key", **admin_ui(replaced_for_agents("usage.overview")))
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
        f"sum by (routing_model_id, status_class) (increase_pure({passthrough_requests}))"
    )
    query_by_key_status = (
        f"sum by (api_gateway_key_name, status_class) (increase_pure({passthrough_requests}))"
    )
    (
        vm_model_result,
        vm_key_result,
        requests_by_model,
        requests_by_key,
        median_in_flight,
    ) = await _gather_queries(
        queries,
        (
            query_by_model_status,
            query_by_key_status,
            _total_requests_query(
                "routing_model_id", PASSTHROUGH_OPERATION_SELECTOR, segment_minutes
            ),
            _total_requests_query(
                "api_gateway_key_name", PASSTHROUGH_OPERATION_SELECTOR, segment_minutes
            ),
            _median_in_flight_query(PASSTHROUGH_OPERATION_SELECTOR, segment_minutes),
        ),
        window,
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
            model_days, model_series, local_tz, segment_minutes, _add_answered_requests
        )
        fill_segment_grid(
            model_days,
            filter_series_by_label(requests_by_model, "routing_model_id", routing_model_id),
            local_tz,
            segment_minutes,
            _add_total_requests,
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
        fill_segment_grid(key_days, key_series, local_tz, segment_minutes, _add_answered_requests)
        fill_segment_grid(
            key_days,
            filter_series_by_label(requests_by_key, "api_gateway_key_name", key_name),
            local_tz,
            segment_minutes,
            _add_total_requests,
        )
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
        aggregate_request_days, vm_model_result, local_tz, segment_minutes, _add_answered_requests
    )
    fill_segment_grid(
        aggregate_request_days, requests_by_model, local_tz, segment_minutes, _add_total_requests
    )
    fill_segment_grid(
        aggregate_request_days, median_in_flight, local_tz, segment_minutes, _set_median_in_flight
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
    """GPU energy and draw, summed across the inference plane, for one segment.

    The average covers the minutes the inference nodes reported, the maximum is the
    highest one-minute average. Each percent is of ``gpu_power_limit_watts``. A figure
    nobody measured is None, never 0 W.
    """

    model_config = _STRICT

    watt_hours: float
    average_watts: float | None
    maximum_watts: float | None
    average_percent_of_power_limit: float | None
    maximum_percent_of_power_limit: float | None


class GpuPowerDayData(SegmentGridDay[GpuPowerSegment]):
    """One calendar day of GPU energy segments."""

    model_config = _STRICT


class GpuPowerUsageResponse(BaseModel):
    """The energy read: one aggregate series (no per-device breakdown), the view's
    segment size, and the timezone the days are aligned to.

    ``gpu_power_limit_watts`` is the power limit of all GPUs together as it is now, not
    as it was in each segment; None when a GPU's limit is not known.
    """

    model_config = _STRICT

    days: list[GpuPowerDayData]
    gpu_power_limit_watts: float | None
    segment_minutes: int
    timezone: str


async def _latest_telemetry_or_empty(request: Request) -> list[dict]:
    """Every node's newest sample. Redis failing costs the chart nothing: the limits the
    GPUs start with stand in, and the failure is logged."""
    telemetry_cache: InferenceNodeTelemetryCache | None = getattr(
        request.app.state, "inference_node_telemetry_cache", None
    )
    try:
        return await read_latest_telemetry(telemetry_cache)
    except Exception as error:  # noqa: BLE001 -- logged with its reason; the default limits stand in
        log_expected_exception(
            "Could not read the inference nodes' latest telemetry from Redis (%s): %s; "
            "the Usage page's power percentages use the GPUs' default power limits",
            type(error).__name__,
            error,
        )
        return []


async def read_gpu_power_limit_watts(
    request: Request, database_session: AsyncSession
) -> float | None:
    """The power limit of every GPU in the inference plane, summed: what each node's
    driver enforces now, or for a node without a current sample the limits its GPUs
    start with. None without GPUs, or when one GPU's limit is in neither place."""
    enforced_by_node = {
        sample["inference_node_id"]: gpu_power_limit_enforced_watts(sample)
        for sample in await _latest_telemetry_or_empty(request)
    }
    inventories = (
        await database_session.execute(
            select(InferenceNodeRow.inference_node_id, InferenceNodeRow.hardware_inventory).where(
                InferenceNodeRow.administrative_state != InferenceNodeAdministrativeState.REMOVED,
                InferenceNodeRow.hardware_inventory.is_not(None),
            )
        )
    ).tuples()
    total = 0.0
    for inference_node_id, stored_inventory in inventories:
        # A JSON column can hold the JSON value null, which is not SQL NULL.
        if stored_inventory is None:
            continue
        enforced = enforced_by_node.get(str(inference_node_id))
        if enforced is not None:
            total += enforced
            continue
        for device in node_hardware_inventory_from_storage(stored_inventory).compute_devices:
            # A GPU partition draws from its parent's limit.
            if device.kind is not ComputeDeviceKind.GPU or device.parent_compute_device_id:
                continue
            if not device.power_limit_default_watts:
                return None
            total += device.power_limit_default_watts
    return total or None


@router.get(
    "/gpu/power-usage",
    summary="Get GPU energy and power draw, summed across the inference plane", **admin_ui(replaced_for_agents("usage.gpu_power_and_energy")))
async def get_gpu_power_usage(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> GpuPowerUsageResponse:
    """GPU energy in Watt-hours and the average and highest draw per segment, summed
    across every compute device.

    Power is additive, so the sum happens in the query: the watt gauge each inference
    node's exposition carries, averaged over each minute and summed. The energy adds up
    those minutes, so a minute nobody reported (a node that was off, the rest of the
    running segment) adds none. There is no per-device breakdown row, so no per-device
    series is fetched.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    vm_result = await query_victoria_metrics_or_502(
        queries,
        'aggr_over_time(("sum_over_time", "avg_over_time", "max_over_time"), '
        f"sum(avg_over_time(onprem_ai_gpu_power_usage_watts[1m]))[{segment_minutes}m:1m])",
        window,
    )
    gpu_power_limit_watts = await read_gpu_power_limit_watts(request, database_session)

    def percent_of_limit(watts: float) -> float | None:
        return None if gpu_power_limit_watts is None else 100 * watts / gpu_power_limit_watts

    days_grid = build_usage_grid(
        window,
        local_tz,
        GpuPowerDayData,
        lambda: GpuPowerSegment(
            watt_hours=0,
            average_watts=None,
            maximum_watts=None,
            average_percent_of_power_limit=None,
            maximum_percent_of_power_limit=None,
        ),
    )

    def set_watt_hours(segment: GpuPowerSegment, watt_minutes: float) -> None:
        segment.watt_hours = watt_minutes / 60

    def set_average(segment: GpuPowerSegment, watts: float) -> None:
        segment.average_watts = watts
        segment.average_percent_of_power_limit = percent_of_limit(watts)

    def set_maximum(segment: GpuPowerSegment, watts: float) -> None:
        segment.maximum_watts = watts
        segment.maximum_percent_of_power_limit = percent_of_limit(watts)

    for rollup, set_value in (
        ("sum_over_time", set_watt_hours),
        ("avg_over_time", set_average),
        ("max_over_time", set_maximum),
    ):
        fill_segment_grid(
            days_grid,
            filter_series_by_label(vm_result, "rollup", rollup),
            local_tz,
            segment_minutes,
            set_value,
        )

    return GpuPowerUsageResponse(
        days=days_grid,
        gpu_power_limit_watts=gpu_power_limit_watts,
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


# --- KV cache utilization ---


class KvCacheSegment(BaseModel):
    """KV cache utilization (0..1) for one segment, averaged across replicas."""

    model_config = _STRICT

    utilization: float | None = Field(
        description="NULL when no engine's KV cache was read in this segment, never 0."
    )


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
    summary="Get KV cache utilization by routing model, averaged across replicas", **admin_ui(replaced_for_agents("usage.overview")))
async def get_kv_cache_utilization(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
) -> KvCacheUtilizationResponse:
    """KV cache utilization per segment, averaged across replicas and per routing model.

    The readings are the inference nodes' own reads of each replica's engine; a replica
    whose engine states no KV cache use or whose read failed carries no series, so a
    model absent from the answer is a model whose caches are unknown, never empty.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    # Each replica's readings averaged over the segment, then across replicas: a single
    # gauge reading at the segment's edge would stand for the whole segment otherwise.
    segment_average = (
        f"avg_over_time(onprem_ai_inference_service_replica_engine_kv_cache_utilization[{segment_minutes}m])"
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
        window, local_tz, KvCacheDayData, lambda: KvCacheSegment(utilization=None)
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
            window, local_tz, KvCacheDayData, lambda: KvCacheSegment(utilization=None)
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
    **admin_ui(shared_with_agents()),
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
