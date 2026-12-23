"""The /usage page's unsuccessful requests: every request without a usable answer, by reason.

One read answers every "unsuccessful" lane the page draws, from the API gateway's two
request counters. They count different requests, so neither is enough alone:

- ``onprem_ai_api_gateway_rejections_total``: requests the API gateway refused, or that
  ended before the client got an answer, with the reason.
- ``onprem_ai_api_gateway_requests_total``: requests a replica answered. Some of these are
  unsuccessful too: the client left during the answer, the answer broke off, or the
  engine answered with an error status.

A request is in one of the two, so all requests are their sum: that sum is what the
percentage divides by. The one exception is a stream that fails after its response
started (a missed first-token deadline or an engine failure sent inside the stream): the
API gateway counts it in both, so it is one request too many in the total.

The answer is split by traffic family: the ``/v1`` inference APIs on one side, the
passthrough paths (a model's passthrough APIs, routed by their path prefix) and the debug
paths (``/_debug/services/...`` and ``/_debug/replicas/...``) on the other, because the page
draws a lane for each. A path that belongs to neither (an unknown path) counts with the
``/v1`` family.

A request names its model once the API gateway knows that the requested name is a deployed
model's, and its API gateway key once it authenticated. One without them counts in the
family's total only.
"""

import asyncio
import logging
from collections.abc import Sequence
from datetime import tzinfo
from typing import Annotated

import httpx
from fastapi import APIRouter, Depends, Query, Request
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.metrics_segment_grid import (
    SegmentGridDay,
    copy_grid_with_empty_segments,
    fill_segment_grid,
)
from control_plane.metrics_usage import (
    build_usage_grid,
    extract_label_values,
    filter_series_by_label,
    query_victoria_metrics_or_502,
    resolve_usage_segment_minutes_or_raise,
    usage_query_window,
    usage_timezone,
    victoria_metrics_or_503,
)
from control_plane.admin_ui import admin_ui
from control_plane.log_expectations import log_expected_exception
from control_plane.victoria_metrics import VictoriaMetricsQueries

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/usage", tags=["usage"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: Two of the gateway's own reasons (its ``RejectionReason`` metrics labels), named here
#: because the replica stages read them.
CONCURRENCY_BUDGET_REASON = "concurrency_budget"
FIRST_TOKEN_DEADLINE_REASON = "ttft_deadline"

#: The reasons of a request a replica answered without success, read from the labels of
#: ``onprem_ai_api_gateway_requests_total``. The API gateway's refusal reasons keep their
#: own spelling beside them.
CLIENT_DISCONNECTED_DURING_ANSWER_REASON = "client_disconnected_during_answer"
ANSWER_BROKE_OFF_REASON = "answer_broke_off"
ENGINE_ANSWERED_4XX_REASON = "engine_answered_4xx"
ENGINE_ANSWERED_5XX_REASON = "engine_answered_5xx"

#: The operation label values that make a series part of the passthrough (non-``/v1``)
#: family: the passthrough paths (``passthrough_route``) and the debug paths (``debug``).
#: The PromQL spelling of "either of those two" is ``PASSTHROUGH_OPERATION_SELECTOR`` in
#: ``metrics_usage``; this set is the client-side spelling of the same concept, for
#: splitting results the query grouped by operation.
PASSTHROUGH_OPERATIONS = frozenset({"passthrough_route", "debug"})


class UnsuccessfulRequestsSegment(BaseModel):
    """One time segment: its requests, and those without a usable answer by reason."""

    model_config = _STRICT

    total_requests: float = 0
    unsuccessful_requests: float = 0
    unsuccessful_percent: float | None = None
    unsuccessful_requests_by_reason: dict[str, float] = Field(default_factory=dict)


class UnsuccessfulRequestsDayData(SegmentGridDay[UnsuccessfulRequestsSegment]):
    """One calendar day of segments."""

    model_config = _STRICT


class UnsuccessfulRequestsReasonTotal(BaseModel):
    """How many requests ended without a usable answer for one reason in the window."""

    model_config = _STRICT

    reason: str
    total: int


class UnsuccessfulRequestsSeries(BaseModel):
    """All requests of one lane and those without a usable answer, over the window."""

    model_config = _STRICT

    total_requests: int = Field(
        description="All requests, the successful and the unsuccessful ones."
    )
    unsuccessful_requests: int = Field(
        description="Requests without a usable answer, whatever the reason."
    )
    unsuccessful_percent: float | None = Field(
        description="unsuccessful_requests of total_requests in percent; null without requests."
    )
    unsuccessful_requests_by_reason: list[UnsuccessfulRequestsReasonTotal] = Field(
        description=(
            "The unsuccessful requests by reason, the most frequent first. The API "
            "gateway's refusals under its error codes (model_not_available, no_such_route, "
            "missing_api_key, ttft_deadline, ...); client_disconnected: the client left "
            "before the answer started; client_disconnected_during_answer: it stopped reading; "
            "answer_broke_off: the engine's answer ended early; engine_answered_4xx and "
            "engine_answered_5xx: the engine answered with that status."
        )
    )
    days: list[UnsuccessfulRequestsDayData]


class RoutingModelUnsuccessfulRequestsSeries(UnsuccessfulRequestsSeries):
    """One routing model's requests in one traffic family."""

    routing_model_id: str


class ApiGatewayKeyUnsuccessfulRequestsSeries(UnsuccessfulRequestsSeries):
    """One API gateway key's requests in one traffic family."""

    api_gateway_key_name: str


class TrafficFamilyUnsuccessfulRequests(BaseModel):
    """One traffic family: its total, and the same by model and by key.

    ``total`` is always present, with a zero grid when nothing arrived. It also counts
    the requests that name no model or no key, so it can be more than the sum of either
    breakdown.
    """

    model_config = _STRICT

    total: UnsuccessfulRequestsSeries
    by_routing_model_id: list[RoutingModelUnsuccessfulRequestsSeries]
    by_api_gateway_key_name: list[ApiGatewayKeyUnsuccessfulRequestsSeries]


class UnsuccessfulRequestsTimelineResponse(BaseModel):
    """Both traffic families, the view's segment size, and the timezone the days align to."""

    model_config = _STRICT

    llm: TrafficFamilyUnsuccessfulRequests = Field(
        description="The /v1 inference APIs, and requests for a path the API gateway does not have."
    )
    passthrough: TrafficFamilyUnsuccessfulRequests = Field(
        description="A model's own APIs under its path prefix, and the debug paths."
    )
    segment_minutes: int
    timezone: str


def _unsuccessful_reason(metric: dict[str, str]) -> str | None:
    """Why the requests of one series had no usable answer; None when they had one.

    A series of ``onprem_ai_api_gateway_rejections_total`` carries its reason. A series of
    ``onprem_ai_api_gateway_requests_total`` says how the answer ended, which comes before
    its status: a client that leaves during an error answer is counted once, as having left.
    """
    if "reason" in metric:
        return metric["reason"]
    outcome = metric.get("outcome")
    if outcome == "aborted":
        return CLIENT_DISCONNECTED_DURING_ANSWER_REASON
    if outcome == "failed":
        return ANSWER_BROKE_OFF_REASON
    status_class = metric.get("status_class")
    if status_class == "4xx":
        return ENGINE_ANSWERED_4XX_REASON
    if status_class == "5xx":
        return ENGINE_ANSWERED_5XX_REASON
    return None


def _percent(unsuccessful: float, total: float) -> float | None:
    return round(unsuccessful / total * 100, 2) if total > 0 else None


def _build_series(
    request_series: list[dict],
    grid_template_days: Sequence[UnsuccessfulRequestsDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> UnsuccessfulRequestsSeries:
    """One lane from its series of both counters, on its own copy of the grid."""
    days = copy_grid_with_empty_segments(grid_template_days, UnsuccessfulRequestsSegment)
    for series in request_series:
        reason = _unsuccessful_reason(series.get("metric", {}))

        def add(
            segment: UnsuccessfulRequestsSegment, value: float, reason: str | None = reason
        ) -> None:
            segment.total_requests += value
            if reason is None or value <= 0:
                return
            segment.unsuccessful_requests += value
            by_reason = segment.unsuccessful_requests_by_reason
            by_reason[reason] = by_reason.get(reason, 0.0) + value

        fill_segment_grid(days, [series], local_tz, segment_minutes, add)

    total = 0.0
    unsuccessful = 0.0
    totals_by_reason: dict[str, float] = {}
    for day in days:
        for segment in day.segments:
            segment.unsuccessful_percent = _percent(
                segment.unsuccessful_requests, segment.total_requests
            )
            total += segment.total_requests
            unsuccessful += segment.unsuccessful_requests
            for reason, value in segment.unsuccessful_requests_by_reason.items():
                totals_by_reason[reason] = totals_by_reason.get(reason, 0.0) + value
    return UnsuccessfulRequestsSeries(
        total_requests=round(total),
        unsuccessful_requests=round(unsuccessful),
        unsuccessful_percent=_percent(unsuccessful, total),
        unsuccessful_requests_by_reason=sorted(
            (
                UnsuccessfulRequestsReasonTotal(reason=reason, total=round(value))
                for reason, value in totals_by_reason.items()
                if round(value) > 0
            ),
            key=lambda each: (-each.total, each.reason),
        ),
        days=days,
    )


def _of_family(vm_result: list[dict], *, passthrough: bool) -> list[dict]:
    return [
        series
        for series in vm_result
        if (series.get("metric", {}).get("operation") in PASSTHROUGH_OPERATIONS) is passthrough
    ]


def _build_family(
    model_series: list[dict],
    key_series: list[dict],
    grid_template_days: Sequence[UnsuccessfulRequestsDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> TrafficFamilyUnsuccessfulRequests:
    """One family's lanes. The total reads the series grouped by model, those with an
    empty model name included."""

    def build(series: list[dict]) -> UnsuccessfulRequestsSeries:
        return _build_series(series, grid_template_days, local_tz, segment_minutes)

    return TrafficFamilyUnsuccessfulRequests(
        total=build(model_series),
        by_routing_model_id=[
            RoutingModelUnsuccessfulRequestsSeries(
                routing_model_id=name,
                **dict(build(filter_series_by_label(model_series, "routing_model_id", name))),
            )
            for name in sorted(extract_label_values(model_series, "routing_model_id"))
        ],
        by_api_gateway_key_name=[
            ApiGatewayKeyUnsuccessfulRequestsSeries(
                api_gateway_key_name=name,
                **dict(build(filter_series_by_label(key_series, "api_gateway_key_name", name))),
            )
            for name in sorted(extract_label_values(key_series, "api_gateway_key_name"))
        ],
    )


def _build_range_queries(segment_minutes: int) -> tuple[str, str, str, str]:
    """The window's range queries: the refusals and the answered requests, each by model
    and by key. Grouping by ``operation`` too lets one answer serve both families."""
    window = f"[{segment_minutes}m]"
    refusals = f"(increase_pure(onprem_ai_api_gateway_rejections_total{window}))"
    answered = f"(increase_pure(onprem_ai_api_gateway_requests_total{window}))"
    return (
        f"sum by (routing_model_id, operation, reason) {refusals}",
        f"sum by (routing_model_id, operation, status_class, outcome) {answered}",
        f"sum by (api_gateway_key_name, operation, reason) {refusals}",
        f"sum by (api_gateway_key_name, operation, status_class, outcome) {answered}",
    )


@router.get(
    "/gateway/unsuccessful-requests-timeline",
    summary="Get requests without a usable answer, by reason, model and API gateway key",
    **admin_ui(),
)
async def get_unsuccessful_requests_timeline(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[
        int, Query(ge=1, le=30, description="Time range in days (1, 3, or 30)")
    ] = 3,
    include_segments: Annotated[
        bool,
        Query(
            description=(
                "true: every series also answers its segments, the grid the Usage page "
                "draws (long). false: each series answers its totals only, with days "
                "empty."
            )
        ),
    ] = False,
) -> UnsuccessfulRequestsTimelineResponse:
    """Every request to the API gateway that got no usable answer, by reason: refused (an
    unknown model name, a wrong key, no replica available), left by its client, or failed
    in the engine. In total, by routing model and by API gateway key, with the number of
    all requests and the percentage; with include_segments also over time, the Usage
    page's grid (long).

    A request that never reached the API gateway is not counted. A request for a name
    nobody deployed, or without a valid key, is in the total only.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    refusals_by_model, answered_by_model, refusals_by_key, answered_by_key = await asyncio.gather(
        *(
            query_victoria_metrics_or_502(queries, range_query, window)
            for range_query in _build_range_queries(segment_minutes)
        )
    )
    model_series = refusals_by_model + answered_by_model
    key_series = refusals_by_key + answered_by_key

    grid_template_days = build_usage_grid(
        window, local_tz, UnsuccessfulRequestsDayData, UnsuccessfulRequestsSegment
    )
    llm, passthrough = (
        _build_family(
            _of_family(model_series, passthrough=is_passthrough),
            _of_family(key_series, passthrough=is_passthrough),
            grid_template_days,
            local_tz,
            segment_minutes,
        )
        for is_passthrough in (False, True)
    )
    return UnsuccessfulRequestsTimelineResponse(
        llm=llm if include_segments else _totals_only(llm),
        passthrough=passthrough if include_segments else _totals_only(passthrough),
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )


def _totals_only(family: TrafficFamilyUnsuccessfulRequests) -> TrafficFamilyUnsuccessfulRequests:
    """The family without its segments: every series keeps its totals, its days empty. A
    fresh agent read 29,000 characters of zero segments to learn that nothing was
    refused; the totals answer that in a few hundred."""

    def without_days[Series: BaseModel](series: Series) -> Series:
        return series.model_copy(update={"days": []})

    return TrafficFamilyUnsuccessfulRequests(
        total=without_days(family.total),
        by_routing_model_id=[without_days(each) for each in family.by_routing_model_id],
        by_api_gateway_key_name=[without_days(each) for each in family.by_api_gateway_key_name],
    )


# --- The recent client traffic the replica stages read -----------------------------

#: The window the replica stages read client traffic over: the same 5 minutes the
#: ModelTestRequestsFailing rule judges the test requests over.
RECENT_TRAFFIC_WINDOW_MINUTES = 5

#: The refusal reasons that say "busy", not "broken": the admission gate and the
#: first-token deadline. A model refused for these while it answers other clients is
#: at its capacity.
LOAD_REJECTION_REASONS = (CONCURRENCY_BUDGET_REASON, FIRST_TOKEN_DEADLINE_REASON)


class RecentClientTraffic(BaseModel):
    """The API gateway's client traffic over the last ``RECENT_TRAFFIC_WINDOW_MINUTES``,
    the smoke test's own key left out.

    ``successful_responses_by_model`` and ``..._by_replica`` count 2xx answers;
    ``load_rejections_by_model`` counts refusals for a load reason;
    ``requests_by_model`` counts every answered request (every status class). A model or
    replica absent from a map had none in the window.
    """

    model_config = _STRICT

    successful_responses_by_model: dict[str, float]
    successful_responses_by_replica: dict[str, float]
    load_rejections_by_model: dict[str, float]
    requests_by_model: dict[str, float]


def recent_client_traffic_queries(excluded_api_gateway_key_name: str) -> tuple[str, str, str, str]:
    """The four instant queries of ``read_recent_client_traffic``, in its order."""
    window = f"[{RECENT_TRAFFIC_WINDOW_MINUTES}m]"
    key = f'api_gateway_key_name!="{excluded_api_gateway_key_name}"'
    reasons = "|".join(LOAD_REJECTION_REASONS)
    return (
        "sum by (routing_model_id) "
        f'(increase(onprem_ai_api_gateway_requests_total{{status_class="2xx",{key}}}{window}))',
        "sum by (inference_service_replica_id) "
        f'(increase(onprem_ai_api_gateway_requests_total{{status_class="2xx",{key}}}{window}))',
        "sum by (routing_model_id) "
        f'(increase(onprem_ai_api_gateway_rejections_total{{reason=~"{reasons}",{key}}}{window}))',
        f"sum by (routing_model_id) (increase(onprem_ai_api_gateway_requests_total{{{key}}}{window}))",
    )


def _value_by_label(result: list[dict], label_name: str) -> dict[str, float]:
    values: dict[str, float] = {}
    for item in result:
        label_value = item.get("metric", {}).get(label_name, "")
        value = item.get("value", [])
        if not label_value or len(value) != 2:
            continue
        try:
            values[label_value] = values.get(label_value, 0.0) + float(value[1])
        except (TypeError, ValueError):
            continue
    return values


async def read_recent_client_traffic(
    queries: VictoriaMetricsQueries | None, excluded_api_gateway_key_name: str
) -> RecentClientTraffic | None:
    """The recent client traffic, or None when it cannot be read.

    None is "unknown", never "no traffic": a deployment without a metrics store, or a
    read the store refused, leaves the replica stages to their other facts, and the
    reason is logged. The four queries run in parallel; one failure makes the whole
    answer unknown, because a partial answer (2xx without the refusals) would judge
    saturation on half the facts.
    """
    if queries is None:
        logger.warning(
            "The replica stages answer without the client traffic: this control plane "
            "has no metrics store configured (VICTORIA_METRICS_QUERY_URL)"
        )
        return None
    try:
        by_model_2xx, by_replica_2xx, load_rejections, requests = await asyncio.gather(
            *(
                queries.instant_query(query)
                for query in recent_client_traffic_queries(excluded_api_gateway_key_name)
            )
        )
    except (RuntimeError, httpx.HTTPError) as error:
        log_expected_exception(
            "The replica stages answer without the client traffic, which could not be "
            "read from the metrics store (%s): %s",
            type(error).__name__,
            error,
        )
        return None
    return RecentClientTraffic(
        successful_responses_by_model=_value_by_label(by_model_2xx, "routing_model_id"),
        successful_responses_by_replica=_value_by_label(
            by_replica_2xx, "inference_service_replica_id"
        ),
        load_rejections_by_model=_value_by_label(load_rejections, "routing_model_id"),
        requests_by_model=_value_by_label(requests, "routing_model_id"),
    )
