"""The Usage page's facts for agents.

``overview`` answers "how much, by whom, when": the sums of the segments the page's charts
draw (tokens, requests, KV cache), per day, model and API gateway key;
``gpu_power_and_energy`` the GPUs' part, apart because an agent chooses by the operation's
name. Both read what the page reads; a finer course over time is a ``time_series`` query.
``live_traffic`` answers the APIs page's live charts as rates.
``gateway_unsuccessful_requests`` says which requests had no usable answer and when, to the
minute, where the page draws segments.
"""

from collections.abc import Iterable, Sequence
from datetime import UTC, datetime, timedelta
from typing import Annotated

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only
from control_plane.api_gateway_sparklines import (
    API_GATEWAY_CHART_WINDOWS,
    TOKEN_EXPERIENCE_WINDOW,
    ApiGatewaySparklinesSnapshot,
    MultiSeriesResponse,
)
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.live_channels import SNAPSHOT_CHANNELS
from control_plane.metrics_unsuccessful_requests import (
    PASSTHROUGH_OPERATIONS,
    UnsuccessfulRequestsFigures,
    get_unsuccessful_requests_timeline,
    unsuccessful_reason,
)
from control_plane.metrics_usage import (
    GpuPowerUsageResponse,
    KvCacheUtilizationResponse,
    PassthroughRequestDayData,
    PassthroughRequestUsageResponse,
    TokenDayData,
    TokenUsageResponse,
    get_gpu_power_usage,
    get_kv_cache_utilization,
    get_passthrough_request_usage,
    get_token_usage,
    victoria_metrics_or_503,
)
from control_plane.permissions import Permission
from control_plane.socketio_server import API_GATEWAY_SPARKLINES_CHANNEL
from control_plane.token_experience import ExperienceSummary, RequestTiming, TokenExperience
from control_plane.victoria_metrics import SETTLED_DATA_LATENCY_OFFSET

router = APIRouter(prefix="/api/v1/usage", tags=["usage"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The models and keys an overview names, most output tokens first.
OVERVIEW_ROWS = 10
LIVE_TRAFFIC_MODELS = 30


class UsageFigures(BaseModel):
    """``total_requests`` counts refused requests too; ``passthrough_requests`` are those
    outside the ``/v1`` inference APIs, not in ``total_requests``."""

    model_config = _STRICT

    input_tokens: int
    output_tokens: int
    total_requests: int
    passthrough_requests: int
    #: In the busiest minute.
    maximum_output_tokens_per_second: float


class _Day(BaseModel):
    date: str


class _Model(BaseModel):
    routing_model_id: str


class _ApiGatewayKey(BaseModel):
    api_gateway_key_name: str


# The last base's fields come first: a row starts with what it is about.
class UsageOfDay(UsageFigures, _Day):
    model_config = _STRICT


class UsageOfModel(UsageFigures, _Model):
    model_config = _STRICT

    #: 0 to 1, over the segments an engine reported; null when none did.
    kv_cache_utilization_average: float | None
    kv_cache_utilization_maximum: float | None


class UsageOfApiGatewayKey(UsageFigures, _ApiGatewayKey):
    model_config = _STRICT


class GpuEnergyOfDay(BaseModel):
    model_config = _STRICT

    date: str
    watt_hours: float
    #: The highest one-minute average of all GPUs together; null when nobody measured.
    maximum_watts: float | None


class UsageOverviewResponse(BaseModel):
    model_config = _STRICT

    #: The days' time zone. The first day is partial: the window ends now.
    timezone: str
    total: UsageFigures
    by_day: list[UsageOfDay]
    by_model: list[UsageOfModel]
    model_count: int
    by_api_gateway_key: list[UsageOfApiGatewayKey]
    api_gateway_key_count: int


def _figures(
    token_days: Iterable[TokenDayData], passthrough_days: Iterable[PassthroughRequestDayData]
) -> UsageFigures:
    tokens = [segment for day in token_days for segment in day.segments]
    return UsageFigures(
        input_tokens=round(sum(segment.input_tokens for segment in tokens)),
        output_tokens=round(sum(segment.output_tokens for segment in tokens)),
        total_requests=round(sum(segment.total_requests for segment in tokens)),
        passthrough_requests=round(
            sum(segment.total_requests for day in passthrough_days for segment in day.segments)
        ),
        maximum_output_tokens_per_second=round(
            max((segment.maximum_output_tokens_per_second for segment in tokens), default=0), 1
        ),
    )


def usage_overview(
    tokens: TokenUsageResponse,
    passthrough: PassthroughRequestUsageResponse,
    kv_cache: KvCacheUtilizationResponse,
    routing_model_id: str | None = None,
    api_gateway_key_name: str | None = None,
) -> UsageOverviewResponse:
    model_tokens = {each.routing_model_id: each.days for each in tokens.by_model}
    model_passthrough = {each.routing_model_id: each.days for each in passthrough.by_routing_model_id}
    key_tokens = {each.api_gateway_key_name: each.days for each in tokens.by_api_gateway_key_name}
    key_passthrough = {
        each.api_gateway_key_name: each.days for each in passthrough.by_api_gateway_key_name
    }
    utilization = {
        each.routing_model_id: [
            segment.utilization
            for day in each.days
            for segment in day.segments
            if segment.utilization is not None
        ]
        for each in kv_cache.by_model
    }
    # What was asked for; everything when nothing was.
    token_days: Sequence[TokenDayData] = tokens.by_type.days
    passthrough_days: Sequence[PassthroughRequestDayData] = passthrough.by_status.days
    models = sorted({*model_tokens, *model_passthrough, *utilization})
    keys = sorted({*key_tokens, *key_passthrough})
    if routing_model_id is not None:
        if routing_model_id not in models:
            raise LookupError(
                f"No usage of a model {routing_model_id!r} in this window. Models: "
                f"{', '.join(models) or 'none'}."
            )
        token_days = model_tokens.get(routing_model_id, [])
        passthrough_days = model_passthrough.get(routing_model_id, [])
        models, keys = [routing_model_id], []
    elif api_gateway_key_name is not None:
        if api_gateway_key_name not in keys:
            raise LookupError(
                f"No usage of an API gateway key {api_gateway_key_name!r} in this window. Keys: "
                f"{', '.join(keys[:50]) or 'none'}."
            )
        token_days = key_tokens.get(api_gateway_key_name, [])
        passthrough_days = key_passthrough.get(api_gateway_key_name, [])
        models, keys = [], [api_gateway_key_name]

    def kv_figures(model: str) -> tuple[float | None, float | None]:
        values = utilization.get(model)
        if not values:
            return None, None
        return round(sum(values) / len(values), 4), round(max(values), 4)

    by_model = [
        UsageOfModel(
            routing_model_id=model,
            kv_cache_utilization_average=kv_figures(model)[0],
            kv_cache_utilization_maximum=kv_figures(model)[1],
            **_figures(model_tokens.get(model, []), model_passthrough.get(model, [])).model_dump(),
        )
        for model in models
    ]
    by_key = [
        UsageOfApiGatewayKey(
            api_gateway_key_name=key,
            **_figures(key_tokens.get(key, []), key_passthrough.get(key, [])).model_dump(),
        )
        for key in keys
    ]

    def most_used(figures: UsageFigures) -> tuple[int, int]:
        return -figures.output_tokens, -(figures.total_requests + figures.passthrough_requests)

    dates = sorted({day.date for day in (*token_days, *passthrough_days)})
    return UsageOverviewResponse(
        timezone=tokens.timezone,
        total=_figures(token_days, passthrough_days),
        by_day=[
            UsageOfDay(
                date=date,
                **_figures(
                    [day for day in token_days if day.date == date],
                    [day for day in passthrough_days if day.date == date],
                ).model_dump(),
            )
            for date in dates
        ],
        by_model=sorted(by_model, key=most_used)[:OVERVIEW_ROWS],
        model_count=len(by_model),
        by_api_gateway_key=sorted(by_key, key=most_used)[:OVERVIEW_ROWS],
        api_gateway_key_count=len(by_key),
    )


@router.get("/overview", **agents_only())
async def get_usage_overview(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[int, Query(description="The window, ending now: 1, 3 or 30 days.")] = 3,
    routing_model_id: Annotated[
        str | None, Query(description="total and by_day of this model only.")
    ] = None,
    api_gateway_key_name: Annotated[
        str | None,
        Query(description="total and by_day of this API gateway key only, not with a model."),
    ] = None,
) -> UsageOverviewResponse:
    """Tokens and requests used, per day, per model and per API gateway key, and
    how full each model's KV cache was. The 10 most used models and keys.

    Requests that failed, by reason and when: gateway_unsuccessful_requests.
    """
    if routing_model_id is not None and api_gateway_key_name is not None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "Usage is not counted per model and key together: name routing_model_id or "
                "api_gateway_key_name, not both."
            ),
        )
    # One after the other: they share the database session.
    tokens = await get_token_usage(request, database_session, None, days)
    passthrough = await get_passthrough_request_usage(request, database_session, None, days)
    kv_cache = await get_kv_cache_utilization(request, database_session, None, days)
    try:
        return usage_overview(
            tokens, passthrough, kv_cache, routing_model_id, api_gateway_key_name
        )
    except LookupError as error:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND, detail=str(error.args[0])
        ) from error


class GpuPowerAndEnergyResponse(BaseModel):
    """All GPUs of the inference plane together."""

    model_config = _STRICT

    #: The days' time zone. The first day is partial: the window ends now.
    timezone: str
    by_day: list[GpuEnergyOfDay]
    all_gpus_power_limit_watts: float | None


def gpu_power_and_energy(power: GpuPowerUsageResponse) -> GpuPowerAndEnergyResponse:
    return GpuPowerAndEnergyResponse(
        timezone=power.timezone,
        by_day=[
            GpuEnergyOfDay(
                date=day.date,
                watt_hours=round(sum(segment.watt_hours for segment in day.segments), 1),
                maximum_watts=max(
                    (
                        round(segment.maximum_watts, 1)
                        for segment in day.segments
                        if segment.maximum_watts is not None
                    ),
                    default=None,
                ),
            )
            for day in power.days
        ],
        all_gpus_power_limit_watts=power.gpu_power_limit_watts,
    )


@router.get("/gpu-power-and-energy", **agents_only())
async def get_gpu_power_and_energy(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[int, Query(description="The window, ending now: 1, 3 or 30 days.")] = 3,
) -> GpuPowerAndEnergyResponse:
    """The energy all GPUs used per day, and the highest power they drew together. One GPU
    now: inference_nodes_read, operation live_use."""
    return gpu_power_and_energy(await get_gpu_power_usage(request, database_session, None, days))


class ModelTraffic(BaseModel):
    """Averages over the whole window; the maximum is the busiest step's."""

    model_config = _STRICT

    routing_model_id: str
    requests_per_minute: float
    #: Input and output tokens together.
    tokens_per_second: float
    tokens_per_second_maximum: float
    bytes_per_second: float


class RecentTokenExperience(ExperienceSummary):
    """Ten latest open or finished calls. Only model names, timings, counts and
    failure categories. No API keys, prompts, answer content or client identities."""
    recent_requests: list[RequestTiming]


def _recent(experience: TokenExperience) -> RecentTokenExperience:
    return RecentTokenExperience(
        **experience.model_dump(exclude={"requests", "medians"}),
        recent_requests=[
            RequestTiming.model_validate(row.model_dump(exclude={"progress"}))
            for row in sorted(
                experience.requests,
                key=lambda r: (r.ended_at or experience.as_of, r.started_at),
                reverse=True,
            )[:10]
        ],
    )


class LiveTrafficResponse(BaseModel):
    model_config = _STRICT

    window_minutes: int
    #: Most tokens first. A model without a finished request in the window is not here.
    models: list[ModelTraffic]
    model_count: int
    #: All traffic through the API gateways, whichever model.
    gateway_bytes_per_second: float
    token_experience: RecentTokenExperience | None = None


def live_traffic(snapshot: ApiGatewaySparklinesSnapshot) -> LiveTrafficResponse:
    steps = snapshot.window_minutes * 60 / snapshot.bucket_seconds

    def rates(series: MultiSeriesResponse) -> dict[str, tuple[float, float]]:
        """Each model's average over the window and its busiest step."""
        return {
            (each.labels or {}).get("model", ""): (
                sum(point.value for point in each.points) / steps,
                max((point.value for point in each.points), default=0.0),
            )
            for each in series.series
        }

    tokens = rates(snapshot.model_tokens)
    requests = rates(snapshot.model_requests)
    data = rates(snapshot.model_data_rate)
    models = [
        ModelTraffic(
            routing_model_id=model,
            requests_per_minute=round(requests[model][0], 2),
            tokens_per_second=round(tokens[model][0], 1),
            tokens_per_second_maximum=round(tokens[model][1], 1),
            bytes_per_second=round(data[model][0], 1),
        )
        for model in requests
        if requests[model][1] or tokens[model][1] or data[model][1]
    ]
    models.sort(key=lambda each: (-each.tokens_per_second, -each.requests_per_minute))
    return LiveTrafficResponse(
        token_experience=_recent(snapshot.token_experience) if snapshot.token_experience else None,
        window_minutes=snapshot.window_minutes,
        models=models[:LIVE_TRAFFIC_MODELS],
        model_count=len(models),
        gateway_bytes_per_second=round(rates(snapshot.gateway_data_rate).get("", (0.0, 0.0))[0], 1),
    )


@router.get("/live-traffic", **agents_only())
async def get_live_traffic(
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    window_minutes: Annotated[
        int, Query(description="The window, ending now: 3, 5, 10 or 15 minutes.")
    ] = 5,
    include_token_experience: Annotated[
        bool,
        Query(
            description="Five-minute window only. Add per-request speed and first-token wait "
            "over the last minute, plus ten recent calls. Sampled every two seconds."
        ),
    ] = False,
) -> LiveTrafficResponse:
    """Which models clients use right now: requests per minute and tokens per second, over
    the last minutes. Longer ago, or per API gateway key: overview."""
    window = API_GATEWAY_CHART_WINDOWS.find(window_minutes)
    if window is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=API_GATEWAY_CHART_WINDOWS.refusal(window_minutes),
        )
    if include_token_experience:
        if window != API_GATEWAY_CHART_WINDOWS.default():
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail="For Token experience set window_minutes to 5.",
            )
        window = TOKEN_EXPERIENCE_WINDOW
    snapshot = await SNAPSHOT_CHANNELS[API_GATEWAY_SPARKLINES_CHANNEL].snapshot(window)
    if snapshot is None:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail="No live API gateway traffic window. Check the API gateway on the APIs page, then retry.",
        )
    return live_traffic(ApiGatewaySparklinesSnapshot.model_validate(snapshot))


#: Minutes without a failed request that end a period.
QUIET_MINUTES = 2
#: The newest periods a row carries.
UNSUCCESSFUL_PERIODS = 5
#: The metrics store answers at most 30,000 points per series: 20 days of minutes.
_DAYS_PER_QUERY = 15


class UnsuccessfulPeriod(BaseModel):
    """Requests without a usable answer, at most ``QUIET_MINUTES`` apart. The API gateway's
    counters are read once a minute, so both moments are exact to a minute."""

    model_config = _STRICT

    started_at: datetime
    ended_at: datetime
    unsuccessful_requests: int
    reasons: list[str]


class UnsuccessfulRequestsRow(UnsuccessfulRequestsFigures):
    #: Newest first; ``period_count`` says how many there are.
    periods: list[UnsuccessfulPeriod]
    period_count: int


class UnsuccessfulRequestsOfModel(UnsuccessfulRequestsRow):
    routing_model_id: str


class UnsuccessfulRequestsOfKey(UnsuccessfulRequestsFigures):
    api_gateway_key_name: str


class UnsuccessfulRequestsOfFamily(BaseModel):
    model_config = _STRICT

    #: Requests that name no model or no key are counted here only.
    total: UnsuccessfulRequestsRow
    by_routing_model_id: list[UnsuccessfulRequestsOfModel]
    by_api_gateway_key_name: list[UnsuccessfulRequestsOfKey]


class UnsuccessfulRequestsResponse(BaseModel):
    model_config = _STRICT

    #: The /v1 inference APIs, and requests for a path the API gateway does not have.
    llm: UnsuccessfulRequestsOfFamily
    #: A model's own APIs under its path prefix, and the debug paths.
    passthrough: UnsuccessfulRequestsOfFamily


def _unsuccessful_periods(series: Iterable[dict]) -> list[UnsuccessfulPeriod]:
    """Newest first. A point stamped T counts the minute that ends at T; the current minute
    has not ended yet."""
    now = datetime.now(UTC)
    points = sorted(
        (float(timestamp), float(value), reason)
        for one in series
        if (reason := unsuccessful_reason(one.get("metric", {}))) is not None
        for timestamp, value in one.get("values", [])
        if float(value) > 0
    )
    periods: list[UnsuccessfulPeriod] = []
    requests = 0.0
    for timestamp, value, reason in points:
        minute_end = datetime.fromtimestamp(timestamp, tz=UTC)
        started_at, ended_at = minute_end - timedelta(minutes=1), min(minute_end, now)
        if not periods or started_at - periods[-1].ended_at > timedelta(minutes=QUIET_MINUTES):
            requests = 0.0
            periods.append(
                UnsuccessfulPeriod(
                    started_at=started_at, ended_at=ended_at, unsuccessful_requests=0, reasons=[]
                )
            )
        period = periods[-1]
        requests += value
        period.ended_at = ended_at
        period.unsuccessful_requests = round(requests)
        if reason not in period.reasons:
            period.reasons.append(reason)
    return periods[::-1]


async def _unsuccessful_minutes(request: Request, days: int) -> list[dict]:
    """The requests without a usable answer, per minute, model, operation and reason."""
    queries = victoria_metrics_or_503(request)
    refusals = "increase_pure(onprem_ai_api_gateway_rejections_total[1m])"
    failed = (
        "increase_pure(onprem_ai_api_gateway_requests_total"
        '{outcome=~"aborted|failed" or status_class=~"4xx|5xx"}[1m])'
    )
    now = datetime.now(UTC).replace(second=0, microsecond=0) + timedelta(minutes=1)
    series: list[dict] = []
    for first_day in range(0, days, _DAYS_PER_QUERY):
        end = now - timedelta(days=first_day)
        start = max(end - timedelta(days=_DAYS_PER_QUERY), now - timedelta(days=days))
        for query in (
            f"sum by (routing_model_id, operation, reason) ({refusals}) > 0",
            f"sum by (routing_model_id, operation, status_class, outcome) ({failed}) > 0",
        ):
            try:
                series += await queries.query_range(
                    query,
                    start=start + timedelta(minutes=1),
                    end=end,
                    step="1m",
                    latency_offset=SETTLED_DATA_LATENCY_OFFSET,
                    timeout=30.0,
                )
            except (RuntimeError, httpx.HTTPError) as error:
                raise HTTPException(
                    status_code=status.HTTP_502_BAD_GATEWAY,
                    detail=f"The failed requests could not be read from the metrics store: {error}",
                ) from error
    return series


@router.get("/gateway/unsuccessful-requests", **agents_only())
async def get_unsuccessful_requests(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
    days: Annotated[int, Query(description="The window, ending now: 1, 3 or 30 days.")] = 3,
) -> UnsuccessfulRequestsResponse:
    """Every request to the API gateway that got no usable answer, by reason, and from when
    until when, to the minute: refused (an unknown model name, a wrong key, no replica
    available), left by its client, or failed in the engine. In total, by routing model and
    by API gateway key, with the number of all requests and the percentage.

    A request that never reached the API gateway is not counted. A request for a name
    nobody deployed, or without a valid key, is in the total only.
    """
    page = await get_unsuccessful_requests_timeline(request, database_session, None, days)
    minutes = await _unsuccessful_minutes(request, days)

    def family(passthrough: bool) -> UnsuccessfulRequestsOfFamily:
        lanes = page.passthrough if passthrough else page.llm
        own = [
            one
            for one in minutes
            if (one.get("metric", {}).get("operation") in PASSTHROUGH_OPERATIONS) is passthrough
        ]

        def periods(routing_model_id: str | None = None) -> dict:
            found = _unsuccessful_periods(
                one
                for one in own
                if routing_model_id is None
                or one.get("metric", {}).get("routing_model_id") == routing_model_id
            )
            return {"periods": found[:UNSUCCESSFUL_PERIODS], "period_count": len(found)}

        return UnsuccessfulRequestsOfFamily(
            total=UnsuccessfulRequestsRow(**lanes.total.model_dump(exclude={"days"}), **periods()),
            by_routing_model_id=[
                UnsuccessfulRequestsOfModel(
                    **each.model_dump(exclude={"days"}), **periods(each.routing_model_id)
                )
                for each in lanes.by_routing_model_id
            ],
            by_api_gateway_key_name=[
                UnsuccessfulRequestsOfKey(**each.model_dump(exclude={"days"}))
                for each in lanes.by_api_gateway_key_name
            ],
        )

    return UnsuccessfulRequestsResponse(llm=family(False), passthrough=family(True))


__all__ = ["gpu_power_and_energy", "live_traffic", "router", "usage_overview"]
