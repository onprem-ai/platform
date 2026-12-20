"""The /usage page's rejections: refused work, attributed and split by remediation.

One read answers every Rejections row the page draws, from the API gateway's
``onprem_ai_api_gateway_rejections_total`` and ``onprem_ai_api_gateway_requests_total`` series:

- Per routing model and per API gateway key, with the attribution the gateway could
  honestly make: a refusal after a route matched names the model, a refusal after
  authentication names the key, and a refusal before either stays unattributed.
- Split by remediation, never merged: concurrency-budget rejections (the admission
  gate), KV-cache-utilization rejections (the KV guard), and first-token deadline
  timeouts are separate series, because each one tells an operator a different thing
  to do next.
- Split by traffic family: the ``/v1`` inference APIs on one side, the passthrough
  paths (a model's passthrough APIs, routed by their path prefix) and the debug paths
  (``/_debug/services/...`` and ``/_debug/replicas/...``) on the other, because the page
  draws an aggregate lane for each and the two families' rejections have different
  meanings. The deadline series is structurally absent from the passthrough family --
  the first-token deadline exists only in the translated-Messages path -- so its totals
  there stay provably zero.

The ``total_requests`` each segment carries is the same window's request count, the
denominator of the rejection share a tooltip can state.
"""

import asyncio
import logging
from collections.abc import Callable, Sequence
from datetime import datetime, tzinfo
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

#: The rejection reason vocabulary, as the gateway's ``RejectionReason`` metrics labels
#: spell it. Queries filter on EXACT reason values: any future reason is deliberately
#: EXCLUDED rather than silently folded into an existing series -- a new reason must get
#: its own series and UI treatment, the same rule the gateway's own label set follows.
GATE_REJECTION_REASON = "concurrency_budget"
KV_GUARD_REJECTION_REASON = "kv_cache_utilization"
DEADLINE_REJECTION_REASON = "ttft_deadline"

#: The operation label values that make a series part of the passthrough (non-``/v1``)
#: family: the passthrough paths (``passthrough_route``) and the debug paths (``debug``).
#: The PromQL spelling of "either of those two" is ``PASSTHROUGH_OPERATION_SELECTOR`` in
#: ``metrics_usage``; this set is the client-side spelling of the same concept, for
#: splitting results the query grouped by operation.
PASSTHROUGH_OPERATIONS = frozenset({"passthrough_route", "debug"})


class RejectionSegment(BaseModel):
    """Rejection counts (gate, deadline, KV guard) and the request count for one segment."""

    model_config = _STRICT

    gate_rejections: float
    deadline_rejections: float
    kv_guard_rejections: float
    total_requests: float = 0


class RejectionDayData(SegmentGridDay[RejectionSegment]):
    """One calendar day of rejection segments."""

    model_config = _STRICT


class RoutingModelRejectionSeries(BaseModel):
    """Rejection time series for one routing model, all ingresses it is reachable by."""

    model_config = _STRICT

    routing_model_id: str
    days: list[RejectionDayData]
    gate_total: int
    deadline_total: int
    kv_guard_total: int


class ApiGatewayKeyRejectionSeries(BaseModel):
    """Gate/KV-guard/deadline rejection series for one API gateway key.

    Per-key deadline attribution covers only refusals the gateway recorded after the
    key authenticated; a refusal recorded before authentication carries no key and is
    counted in the unattributed aggregate lanes only.
    """

    model_config = _STRICT

    api_gateway_key_name: str
    days: list[RejectionDayData]
    gate_total: int
    deadline_total: int
    kv_guard_total: int


class RoutingModelPassthroughRejectionSeries(BaseModel):
    """Rejection series for one routing model's non-``/v1`` ingresses.

    No ``deadline_total`` field: the first-token deadline exists only in the
    translated-Messages path, so the passthrough family structurally never records one --
    the absence is the honest shape, not a missing field.
    """

    model_config = _STRICT

    routing_model_id: str
    days: list[RejectionDayData]
    gate_total: int
    kv_guard_total: int


class AggregateRejectionSeries(BaseModel):
    """Rejections summed across one traffic family (the ``/v1`` APIs, or the proxies).

    Always present, with an all-zero grid when nothing was rejected: the page renders
    the aggregate lanes unconditionally, and zero must be provable, not assumed.
    """

    model_config = _STRICT

    days: list[RejectionDayData]
    gate_total: int
    deadline_total: int
    kv_guard_total: int


class RejectionReasonTotal(BaseModel):
    """How many requests the API gateway refused for one reason in the window."""

    model_config = _STRICT

    reason: str
    total: int


class RejectionsTimelineResponse(BaseModel):
    """The rejections read: every refusal by its reason, per-model and per-key series
    for both traffic families, the two aggregate lanes, the view's segment size, and the
    timezone the days align to."""

    model_config = _STRICT

    rejections_by_reason: list[RejectionReasonTotal] = Field(
        description=(
            "Every request the API gateway refused in the window, by reason: its error "
            "codes as the metrics spell them (missing_api_key, invalid_api_key, "
            "no_such_route, model_not_available, ...), the most refused first. Empty when "
            "it refused nothing. A request that never reached the gateway is not counted."
        )
    )
    by_model: list[RoutingModelRejectionSeries]
    by_api_gateway_key_name: list[ApiGatewayKeyRejectionSeries]
    by_routing_model_id: list[RoutingModelPassthroughRejectionSeries]
    passthrough_by_api_gateway_key_name: list[ApiGatewayKeyRejectionSeries]
    llm_total: AggregateRejectionSeries
    passthrough_total: AggregateRejectionSeries
    segment_minutes: int
    timezone: str


def _create_empty_rejection_segment() -> RejectionSegment:
    return RejectionSegment(
        gate_rejections=0,
        deadline_rejections=0,
        kv_guard_rejections=0,
        total_requests=0,
    )


def _add_gate_rejection_value(segment: RejectionSegment, value: float) -> None:
    segment.gate_rejections += value


def _add_deadline_rejection_value(segment: RejectionSegment, value: float) -> None:
    segment.deadline_rejections += value


def _add_kv_guard_rejection_value(segment: RejectionSegment, value: float) -> None:
    segment.kv_guard_rejections += value


def _add_total_requests_value(segment: RejectionSegment, value: float) -> None:
    segment.total_requests += value


def _sum_segment_values(
    days: Sequence[RejectionDayData],
    read_segment_value: Callable[[RejectionSegment], float],
) -> float:
    total = 0.0
    for day in days:
        for segment in day.segments:
            total += read_segment_value(segment)
    return total


def _split_by_operation(vm_result: list[dict]) -> tuple[list[dict], list[dict]]:
    """Split operation-grouped series into (``/v1`` series, passthrough-family series)."""
    llm_series = [
        series
        for series in vm_result
        if series.get("metric", {}).get("operation") not in PASSTHROUGH_OPERATIONS
    ]
    passthrough_series = [
        series
        for series in vm_result
        if series.get("metric", {}).get("operation") in PASSTHROUGH_OPERATIONS
    ]
    return llm_series, passthrough_series


def _build_rejection_grid(
    *,
    gate_series: list[dict],
    kv_guard_series: list[dict],
    deadline_series: list[dict],
    total_requests_series: list[dict],
    grid_template_days: list[RejectionDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> list[RejectionDayData]:
    """One rejection grid: the four series families accumulated onto one day shape.

    The template grid is read, never filled: the copies carry the values, so every
    breakdown builds from the same pristine shape.
    """
    days = copy_grid_with_empty_segments(grid_template_days, _create_empty_rejection_segment)
    fill_segment_grid(days, gate_series, local_tz, segment_minutes, _add_gate_rejection_value)
    fill_segment_grid(
        days, kv_guard_series, local_tz, segment_minutes, _add_kv_guard_rejection_value
    )
    fill_segment_grid(
        days, deadline_series, local_tz, segment_minutes, _add_deadline_rejection_value
    )
    fill_segment_grid(
        days, total_requests_series, local_tz, segment_minutes, _add_total_requests_value
    )
    return days


def _build_routing_model_rejection_series(
    gate_model_result: list[dict],
    kv_guard_model_result: list[dict],
    deadline_model_result: list[dict],
    total_requests_model_result: list[dict],
    grid_template_days: list[RejectionDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> list[RoutingModelRejectionSeries]:
    """Per-model series: every model any rejection or request series names, all ingresses.

    The model set is the union of all four results: a model that only ever hit deadline
    timeouts (or only the KV guard) must still be listed, with zero segments for the
    other kinds.
    """
    model_ids = (
        extract_label_values(gate_model_result, "routing_model_id")
        | extract_label_values(kv_guard_model_result, "routing_model_id")
        | extract_label_values(deadline_model_result, "routing_model_id")
        | extract_label_values(total_requests_model_result, "routing_model_id")
    )
    series_by_model: list[RoutingModelRejectionSeries] = []
    for routing_model_id in sorted(model_ids):
        days = _build_rejection_grid(
            gate_series=filter_series_by_label(
                gate_model_result, "routing_model_id", routing_model_id
            ),
            kv_guard_series=filter_series_by_label(
                kv_guard_model_result, "routing_model_id", routing_model_id
            ),
            deadline_series=filter_series_by_label(
                deadline_model_result, "routing_model_id", routing_model_id
            ),
            total_requests_series=filter_series_by_label(
                total_requests_model_result, "routing_model_id", routing_model_id
            ),
            grid_template_days=grid_template_days,
            local_tz=local_tz,
            segment_minutes=segment_minutes,
        )
        series_by_model.append(
            RoutingModelRejectionSeries(
                routing_model_id=routing_model_id,
                days=days,
                gate_total=round(_sum_segment_values(days, lambda s: s.gate_rejections)),
                deadline_total=round(
                    _sum_segment_values(days, lambda s: s.deadline_rejections)
                ),
                kv_guard_total=round(
                    _sum_segment_values(days, lambda s: s.kv_guard_rejections)
                ),
            )
        )
    return series_by_model


def _build_api_gateway_key_rejection_series(
    gate_key_result: list[dict],
    kv_guard_key_result: list[dict],
    deadline_key_result: list[dict],
    grid_template_days: list[RejectionDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> list[ApiGatewayKeyRejectionSeries]:
    """Per-key series from operation-grouped results, one traffic family at a time.

    The caller hands in one family's series (``/v1`` or passthrough); the key set is that
    family's keys alone, so a key that only ever used the passthrough family never grows
    a ``/v1`` row of zeros.
    """
    key_names = (
        extract_label_values(gate_key_result, "api_gateway_key_name")
        | extract_label_values(kv_guard_key_result, "api_gateway_key_name")
        | extract_label_values(deadline_key_result, "api_gateway_key_name")
    )
    series_by_key: list[ApiGatewayKeyRejectionSeries] = []
    for key_name in sorted(key_names):
        days = _build_rejection_grid(
            gate_series=filter_series_by_label(
                gate_key_result, "api_gateway_key_name", key_name
            ),
            kv_guard_series=filter_series_by_label(
                kv_guard_key_result, "api_gateway_key_name", key_name
            ),
            deadline_series=filter_series_by_label(
                deadline_key_result, "api_gateway_key_name", key_name
            ),
            total_requests_series=[],
            grid_template_days=grid_template_days,
            local_tz=local_tz,
            segment_minutes=segment_minutes,
        )
        series_by_key.append(
            ApiGatewayKeyRejectionSeries(
                api_gateway_key_name=key_name,
                days=days,
                gate_total=round(_sum_segment_values(days, lambda s: s.gate_rejections)),
                deadline_total=round(
                    _sum_segment_values(days, lambda s: s.deadline_rejections)
                ),
                kv_guard_total=round(
                    _sum_segment_values(days, lambda s: s.kv_guard_rejections)
                ),
            )
        )
    return series_by_key


def _build_aggregate_rejection_series(
    gate_series: list[dict],
    kv_guard_series: list[dict],
    deadline_series: list[dict],
    total_requests_series: list[dict],
    grid_template_days: list[RejectionDayData],
    local_tz: tzinfo,
    segment_minutes: int,
) -> AggregateRejectionSeries:
    """One family's aggregate lane: every series of the family onto one grid."""
    days = _build_rejection_grid(
        gate_series=gate_series,
        kv_guard_series=kv_guard_series,
        deadline_series=deadline_series,
        total_requests_series=total_requests_series,
        grid_template_days=grid_template_days,
        local_tz=local_tz,
        segment_minutes=segment_minutes,
    )
    return AggregateRejectionSeries(
        days=days,
        gate_total=round(_sum_segment_values(days, lambda s: s.gate_rejections)),
        deadline_total=round(_sum_segment_values(days, lambda s: s.deadline_rejections)),
        kv_guard_total=round(_sum_segment_values(days, lambda s: s.kv_guard_rejections)),
    )


def _build_rejection_range_queries(segment_minutes: int) -> tuple[str, ...]:
    """The window's range queries, grouped so one answer serves every breakdown.

    Grouping by ``operation`` as well as the breakdown key is what keeps the query
    count at seven for the three reasons the page draws: the ``/v1``/passthrough family
    split, the per-model rows, and both aggregate lanes all read the same results, split
    client-side. The eighth counts every reason. Order matters for unpacking:
    gate/kv-guard/deadline by model, then by key, then requests by model, then every
    reason.
    """
    window = f"[{segment_minutes}m]"
    rejected_total = "increase(onprem_ai_api_gateway_rejections_total"
    requests_total = "increase(onprem_ai_api_gateway_requests_total"

    def by_model(reason: str) -> str:
        return (
            f"sum by (routing_model_id, operation) "
            f"({rejected_total}{{reason=\"{reason}\"}}{window}))"
        )

    def by_key(reason: str) -> str:
        return (
            f"sum by (api_gateway_key_name, operation) "
            f"({rejected_total}{{reason=\"{reason}\"}}{window}))"
        )

    return (
        by_model(GATE_REJECTION_REASON),
        by_model(KV_GUARD_REJECTION_REASON),
        by_model(DEADLINE_REJECTION_REASON),
        by_key(GATE_REJECTION_REASON),
        by_key(KV_GUARD_REJECTION_REASON),
        by_key(DEADLINE_REJECTION_REASON),
        f"sum by (routing_model_id, operation) ({requests_total}{window}))",
        f"sum by (reason) ({rejected_total}{window}))",
    )


def _totals_by_reason(series: list[dict]) -> list[RejectionReasonTotal]:
    """Each reason's refusals over the window: the sum of its segments' increases."""
    totals: dict[str, float] = {}
    for item in series:
        reason = str(item.get("metric", {}).get("reason", ""))
        if not reason:
            continue
        totals[reason] = totals.get(reason, 0.0) + sum(
            float(value) for _timestamp, value in item.get("values", [])
        )
    return sorted(
        (
            RejectionReasonTotal(reason=reason, total=round(total))
            for reason, total in totals.items()
            if round(total) > 0
        ),
        key=lambda each: (-each.total, each.reason),
    )


@router.get(
    "/gateway/rejections-timeline",
    summary="Get gateway rejections by routing model and API gateway key", **admin_ui())
async def get_rejections_timeline(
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
) -> RejectionsTimelineResponse:
    """Requests the API gateway refused: every refusal by its reason (a missing key, an
    unknown model name), and three reasons (concurrency budget, KV guard, first-token
    deadline) by routing model, API gateway key and traffic family: totals, and with
    include_segments the Usage page's grid (long).

    Per model: concurrency-budget (gate) rejections, KV-cache-utilization (KV guard)
    rejections, and first-token deadline timeouts as separate series, split by
    remediation, summed across every ingress the model is reachable by. Per key: the
    same three, within each traffic family. The two aggregate lanes carry each family's
    totals with a provable zero grid when nothing was rejected.
    """
    segment_minutes = resolve_usage_segment_minutes_or_raise(days)
    local_tz = await usage_timezone(database_session)
    window = usage_query_window(days, segment_minutes, local_tz)

    queries = victoria_metrics_or_503(request)
    range_queries = _build_rejection_range_queries(segment_minutes)
    (
        gate_model_result,
        kv_guard_model_result,
        deadline_model_result,
        gate_key_result,
        kv_guard_key_result,
        deadline_key_result,
        requests_model_result,
        reasons_result,
    ) = await asyncio.gather(
        *(
            query_victoria_metrics_or_502(queries, range_query, window)
            for range_query in range_queries
        )
    )

    grid_template_days = build_usage_grid(
        window, local_tz, RejectionDayData, _create_empty_rejection_segment
    )

    # Every split the breakdowns read, taken once: the /v1 family and the passthrough family
    # of each result, by model and by key.
    llm_gate_models, passthrough_gate_models = _split_by_operation(gate_model_result)
    llm_kv_guard_models, passthrough_kv_guard_models = _split_by_operation(kv_guard_model_result)
    llm_deadline_models, _passthrough_deadline_models = _split_by_operation(deadline_model_result)
    llm_gate_keys, passthrough_gate_keys = _split_by_operation(gate_key_result)
    llm_kv_guard_keys, passthrough_kv_guard_keys = _split_by_operation(kv_guard_key_result)
    llm_deadline_keys, _passthrough_deadline_keys = _split_by_operation(deadline_key_result)
    llm_requests_models, passthrough_requests_models = _split_by_operation(requests_model_result)

    by_model = _build_routing_model_rejection_series(
        gate_model_result,
        kv_guard_model_result,
        deadline_model_result,
        requests_model_result,
        grid_template_days,
        local_tz,
        segment_minutes,
    )

    # Per-key rows are per traffic family: the page draws "LLM: <key>" and
    # "Non-LLM: <key>" rows, and one merged row would blur the two families' meanings.
    by_api_gateway_key_name = _build_api_gateway_key_rejection_series(
        llm_gate_keys,
        llm_kv_guard_keys,
        llm_deadline_keys,
        grid_template_days,
        local_tz,
        segment_minutes,
    )
    # No deadline series for the passthrough family: the first-token deadline exists only in
    # the translated-Messages path, so the per-key passthrough deadline stays provably zero.
    passthrough_by_api_gateway_key_name = _build_api_gateway_key_rejection_series(
        passthrough_gate_keys,
        passthrough_kv_guard_keys,
        [],
        grid_template_days,
        local_tz,
        segment_minutes,
    )

    # The passthrough-family per-model rows: the non-``/v1`` paths' rejections only.
    by_routing_model_id: list[RoutingModelPassthroughRejectionSeries] = []
    for routing_model_id in sorted(
        extract_label_values(passthrough_gate_models, "routing_model_id")
        | extract_label_values(passthrough_kv_guard_models, "routing_model_id")
    ):
        model_days = _build_rejection_grid(
            gate_series=filter_series_by_label(
                passthrough_gate_models, "routing_model_id", routing_model_id
            ),
            kv_guard_series=filter_series_by_label(
                passthrough_kv_guard_models, "routing_model_id", routing_model_id
            ),
            deadline_series=[],
            total_requests_series=[],
            grid_template_days=grid_template_days,
            local_tz=local_tz,
            segment_minutes=segment_minutes,
        )
        by_routing_model_id.append(
            RoutingModelPassthroughRejectionSeries(
                routing_model_id=routing_model_id,
                days=model_days,
                gate_total=round(
                    _sum_segment_values(model_days, lambda s: s.gate_rejections)
                ),
                kv_guard_total=round(
                    _sum_segment_values(model_days, lambda s: s.kv_guard_rejections)
                ),
            )
        )

    # The aggregate lanes: each traffic family's series onto its own grid. The passthrough
    # lane carries no deadline series for the same structural reason as its per-key
    # rows above.
    llm_total = _build_aggregate_rejection_series(
        llm_gate_models,
        llm_kv_guard_models,
        llm_deadline_models,
        llm_requests_models,
        grid_template_days,
        local_tz,
        segment_minutes,
    )
    passthrough_total = _build_aggregate_rejection_series(
        passthrough_gate_models,
        passthrough_kv_guard_models,
        [],
        passthrough_requests_models,
        grid_template_days,
        local_tz,
        segment_minutes,
    )

    response = RejectionsTimelineResponse(
        rejections_by_reason=_totals_by_reason(reasons_result),
        by_model=by_model,
        by_api_gateway_key_name=by_api_gateway_key_name,
        by_routing_model_id=by_routing_model_id,
        passthrough_by_api_gateway_key_name=passthrough_by_api_gateway_key_name,
        llm_total=llm_total,
        passthrough_total=passthrough_total,
        segment_minutes=segment_minutes,
        timezone=local_tz.key,
    )
    return response if include_segments else _totals_only(response)


def _totals_only(response: RejectionsTimelineResponse) -> RejectionsTimelineResponse:
    """The read without its segments: every series keeps its totals, its days empty. A
    fresh agent read 29,000 characters of zero segments to learn that nothing was
    refused; the totals answer that in a few hundred."""

    def without_days[Series: BaseModel](series: Series) -> Series:
        return series.model_copy(update={"days": []})

    return response.model_copy(
        update={
            "by_model": [without_days(each) for each in response.by_model],
            "by_api_gateway_key_name": [
                without_days(each) for each in response.by_api_gateway_key_name
            ],
            "by_routing_model_id": [without_days(each) for each in response.by_routing_model_id],
            "passthrough_by_api_gateway_key_name": [
                without_days(each) for each in response.passthrough_by_api_gateway_key_name
            ],
            "llm_total": without_days(response.llm_total),
            "passthrough_total": without_days(response.passthrough_total),
        }
    )


# --- The recent client traffic the replica stages read -----------------------------

#: The window the replica stages read client traffic over: the same 5 minutes the
#: ModelTestRequestsFailing rule judges the test requests over.
RECENT_TRAFFIC_WINDOW_MINUTES = 5

#: The refusal reasons that say "busy", not "broken": the admission gate and the
#: first-token deadline. A model refused for these while it answers other clients is
#: at its capacity.
LOAD_REJECTION_REASONS = (GATE_REJECTION_REASON, DEADLINE_REJECTION_REASON)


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
