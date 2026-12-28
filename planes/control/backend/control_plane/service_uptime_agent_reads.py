"""The Status page's facts for agents (docs/proposals/mcp-and-api-reads.md, R3).

``overview`` answers "is it up, and when was it not": the page's cards without their
segments, each surface with the periods it was not operational. ``timeline_events`` answers
what happened: the page's events in short rows, filtered. Both read what the page reads
(``daily-uptime``, ``timeline``) and compute nothing the page does not show.
"""

from collections import Counter
from datetime import UTC, datetime, timedelta
from typing import Literal
from zoneinfo import ZoneInfo

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.service_uptime import (
    SEGMENT_MINUTES_BY_DAYS,
    ServiceUptimeModel,
    ServiceUptimeResponse,
    ServiceUptimeSurface,
    service_uptime_daily,
)
from control_plane.service_uptime_timeline import TimelineEvent, service_uptime_timeline

router = APIRouter(prefix="/api/v1/service-uptime", tags=["service uptime"])

_STRICT = ConfigDict(extra="forbid", strict=True)

OVERVIEW_MODELS = 8
#: The newest periods a surface carries; all of them when one model is asked for.
OVERVIEW_PERIODS = 3
EVENTS_DEFAULT_LIMIT = 12
EVENTS_MAXIMUM_LIMIT = 100
MESSAGE_CHARACTERS = 140
#: The segment statuses that are no period of trouble: it was up, or it was not there.
_UNEVENTFUL = frozenset({"operational", "not_deployed"})


def _cropped(text: str | None) -> str | None:
    if text is None or len(text) <= MESSAGE_CHARACTERS:
        return text
    return f"{text[: MESSAGE_CHARACTERS - 1].rstrip()}…"


class UptimePeriod(BaseModel):
    """Neighbouring segments of one status, exact to the segment (``segment_minutes``)."""

    model_config = _STRICT

    status: str
    started_at: datetime
    ended_at: datetime
    checks: int
    passed: int
    message: str | None


class UptimeOverviewSurface(BaseModel):
    model_config = _STRICT

    request_target: str
    uptime_percent: float | None
    #: Newest first; ``period_count`` says how many there are.
    periods_not_operational: list[UptimePeriod]
    period_count: int


class UptimeOverviewModel(BaseModel):
    model_config = _STRICT

    routing_model_id: str
    current_status: str
    uptime_percent: float | None
    average_latency_ms: float | None
    max_context_tokens: int | None
    kv_cache_capacity_tokens: int | None
    surfaces: list[UptimeOverviewSurface]


class UptimeOverviewResponse(BaseModel):
    model_config = _STRICT

    #: Those that need attention first, models no longer deployed last.
    models: list[UptimeOverviewModel]
    total: int
    segment_minutes: int
    #: Sources that could not be read, so facts above may be missing.
    unavailable_reasons: list[str]


def _periods(
    surface: ServiceUptimeSurface, segment_minutes: int, timezone: ZoneInfo
) -> list[UptimePeriod]:
    periods: list[UptimePeriod] = []
    previous: str | None = None
    for day in surface.days:
        midnight = datetime.fromisoformat(day.date).replace(tzinfo=timezone)
        for index, segment in enumerate(day.segments, start=day.start_segment):
            if segment.status not in _UNEVENTFUL:
                # Wall-clock arithmetic, as the grid's slots are counted.
                started_at = midnight + timedelta(minutes=index * segment_minutes)
                ended_at = (started_at + timedelta(minutes=segment_minutes)).astimezone(UTC)
                if segment.status == previous:
                    last = periods[-1]
                    last.ended_at = ended_at
                    last.checks += segment.checks
                    last.passed += segment.passed
                    last.message = _cropped(segment.message) or last.message
                else:
                    periods.append(
                        UptimePeriod(
                            status=segment.status,
                            started_at=started_at.astimezone(UTC),
                            ended_at=ended_at,
                            checks=segment.checks,
                            passed=segment.passed,
                            message=_cropped(segment.message),
                        )
                    )
            previous = segment.status
    return periods[::-1]


def uptime_overview(
    full: ServiceUptimeResponse, routing_model_id: str | None = None
) -> UptimeOverviewResponse:
    timezone = ZoneInfo(full.timezone)
    models = [
        model
        for model in full.models
        if routing_model_id is None or model.routing_model_id == routing_model_id
    ]

    def row(model: ServiceUptimeModel) -> UptimeOverviewModel:
        surfaces: list[UptimeOverviewSurface] = []
        for surface in model.surfaces:
            periods = _periods(surface, full.segment_minutes, timezone)
            surfaces.append(
                UptimeOverviewSurface(
                    request_target=surface.request_target,
                    uptime_percent=surface.uptime_percent,
                    periods_not_operational=periods
                    if routing_model_id is not None
                    else periods[:OVERVIEW_PERIODS],
                    period_count=len(periods),
                )
            )
        return UptimeOverviewModel(
            routing_model_id=model.routing_model_id,
            current_status=model.current_status,
            uptime_percent=model.uptime_percent,
            average_latency_ms=model.average_latency_ms,
            max_context_tokens=model.max_context_tokens,
            kv_cache_capacity_tokens=model.kv_cache_capacity_tokens,
            surfaces=surfaces,
        )

    return UptimeOverviewResponse(
        models=[row(model) for model in models[:OVERVIEW_MODELS]],
        total=len(models),
        segment_minutes=full.segment_minutes,
        unavailable_reasons=[
            reason
            for reason in (
                full.kv_cache_capacity_unavailable_reason,
                full.maintenance_unavailable_reason,
            )
            if reason is not None
        ],
    )


@router.get("/overview", **agents_only())
async def service_uptime_overview(
    request: Request,
    days: int = Query(default=3, description="The window, ending now: 1, 3 or 30 days."),
    routing_model_id: str | None = Query(
        default=None, description="Only this model, with every period."
    ),
    database_session: AsyncSession = Depends(get_session),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> UptimeOverviewResponse:
    """Uptime per model, removed models included: percent, latency, state now, and the
    periods it was not operational (outage, disrupted, saturated, deploying, maintenance).

    Measured by the control plane's own test requests. What happened then: timeline_events.
    """
    full = await service_uptime_daily(request, days, database_session, None)
    overview = uptime_overview(full, routing_model_id)
    if routing_model_id is not None and not overview.models:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No test request reached a model {routing_model_id!r} in the last {days} days. "
                f"Models: {', '.join(model.routing_model_id for model in full.models) or 'none'}."
            ),
        )
    return overview


class TimelineEventsRequest(BaseModel):
    model_config = _STRICT

    query: str | None = Field(
        default=None,
        max_length=200,
        description="Words in the title or message, all of them, e.g. 'connection lost'.",
    )
    severity: Literal["critical", "warning", "recovered", "action", "info"] | None = Field(
        default=None, description="action = an operator's deploy, redeploy, restart, undeploy."
    )
    routing_model_id: str | None = Field(default=None, description="Only this model's.")
    inference_node_id: str | None = Field(default=None, description="Only this inference node's.")
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=f"{RELATIVE_MOMENT_HINT} Default -3d, at most -30d (ISO 8601 with offset).",
    )
    occurred_before: RequestMoment | None = Field(
        default=None, strict=False, description="Only before this moment (ISO 8601 with offset)."
    )
    limit: int = Field(
        default=EVENTS_DEFAULT_LIMIT, ge=1, le=EVENTS_MAXIMUM_LIMIT, description="Rows per page."
    )
    cursor: str | None = Field(
        default=None, max_length=300, description="next_cursor of the previous page."
    )


class TimelineEventsRow(BaseModel):
    """One event under the timeline's names; the last three are in its ``audit``."""

    model_config = _STRICT

    occurred_at: datetime
    title: str
    severity: str
    message: str
    routing_model_id: str | None
    inference_node_id: str | None
    gpu_uuid: str | None
    error_report_id: str | None
    audit_log_id: str | None
    actor_username: str | None
    deploy_profile_path: str | None


class TimelineEventsResponse(BaseModel):
    model_config = _STRICT

    events: list[TimelineEventsRow]
    #: How many events match, on every page together.
    total: int
    #: The same matches counted by title, most frequent first.
    count_by_title: dict[str, int]
    next_cursor: str | None
    #: Sources that could not be read or were cut: events may be missing.
    unavailable_reasons: list[str]


#: The titles ``count_by_title`` names; a restart streak's title holds a count and a model.
COUNTED_TITLES = 20


def timeline_event_row(event: TimelineEvent) -> TimelineEventsRow:
    audit = event.audit
    return TimelineEventsRow(
        occurred_at=event.occurred_at,
        title=event.title,
        severity=event.severity,
        message=_cropped(event.message) or "",
        routing_model_id=event.routing_model_id,
        inference_node_id=event.inference_node_id,
        gpu_uuid=event.gpu_uuid,
        error_report_id=event.error_report_id,
        audit_log_id=audit.audit_log_id if audit is not None else None,
        actor_username=audit.actor_username if audit is not None else None,
        deploy_profile_path=audit.deploy_profile_path if audit is not None else None,
    )


def _days_covering(occurred_after: datetime | None) -> int:
    if occurred_after is None:
        return 3
    age = datetime.now(UTC) - occurred_after
    for days in sorted(SEGMENT_MINUTES_BY_DAYS):
        if age <= timedelta(days=days, minutes=1):
            return days
    raise HTTPException(
        status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
        detail="occurred_after reaches back at most 30 days: write -30d or a later moment.",
    )


@router.post("/timeline/events", **agents_only())
async def service_uptime_timeline_events(
    events_request: TimelineEventsRequest,
    request: Request,
    database_session: AsyncSession = Depends(get_session),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> TimelineEventsResponse:
    """What happened to models, inference nodes and GPUs: outages, model failures, lost
    connections, machine restarts, GPU alerts, deploys. Short rows, newest first.

    total and count_by_title = all matches; more pages while next_cursor is set.
    """
    if events_request.occurred_after is not None and events_request.occurred_after.tzinfo is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail="occurred_after names no time zone: add Z or an offset.",
        )
    days = _days_covering(events_request.occurred_after)
    full = await service_uptime_timeline(request, days, database_session, None)
    words = (events_request.query or "").lower().split()
    matching = [
        event
        for event in full.events
        if (events_request.severity in (None, event.severity))
        and (events_request.routing_model_id in (None, event.routing_model_id))
        and (events_request.inference_node_id in (None, event.inference_node_id))
        and (
            events_request.occurred_after is None
            or event.occurred_at > events_request.occurred_after
        )
        and (
            events_request.occurred_before is None
            or event.occurred_at < events_request.occurred_before
        )
        and all(word in f"{event.title} {event.message}".lower() for word in words)
    ]
    start = 0
    if events_request.cursor is not None:
        ids = [event.event_id for event in matching]
        if events_request.cursor not in ids:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The cursor {events_request.cursor!r} names no matching event. Keep the "
                    "filters of the previous page, or start again without a cursor."
                ),
            )
        start = ids.index(events_request.cursor) + 1
    page = matching[start : start + events_request.limit]
    reasons = [
        reason
        for lane in full.lanes
        for reason in (lane.unavailable_reason, lane.partial_reason)
        if reason is not None
    ]
    return TimelineEventsResponse(
        events=[timeline_event_row(event) for event in page],
        total=len(matching),
        count_by_title=dict(
            Counter(event.title for event in matching).most_common(COUNTED_TITLES)
        ),
        next_cursor=page[-1].event_id if start + len(page) < len(matching) else None,
        unavailable_reasons=list(dict.fromkeys(reasons)),
    )


__all__ = ["router", "timeline_event_row", "uptime_overview"]
