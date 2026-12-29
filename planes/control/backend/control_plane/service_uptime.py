"""The /status page's data: smoke test uptime, per-model facts, and failure events.

The smoke test writes every check to the ``onprem_ai_control_plane_smoke_test_*`` series
(read back by ``smoke_test_checks``) and each distinct failure's error message to
``smoke_test_failures``; this module serves the reads the page's model cards need:

- ``daily-uptime``: per model, per smoke-test surface, per time segment, the
  check counts and the classified status -- the page's segment bars -- plus,
  per model, the response-time percentiles per segment, the model's current
  state, its uptime over the window, and its capacity facts. Models come in
  the order the page draws them: those that need attention first.
- ``events``: the ten most recent distinct failures in the window, newest first,
  each with its complete error message, how often it happened, and when first and
  last -- the page's failed-checks list, read from ``smoke_test_failures``. The
  newest failures are what an operator reads; a longer list is a wall they hide
  behind.

The events timeline (deploys, restarts, outages, GPU and inference node
alerts) is ``service_uptime_timeline.py``.

Segment statuses, and what each one means:

- ``operational`` -- every check in the segment passed.
- ``disrupted`` -- some checks passed; ``uptime_percent`` carries the share.
- ``outage`` -- no check passed, and the surface had passed a check before:
  this segment is a real failure, not a first start.
- ``deploying`` -- no check passed, and the model is being deployed: either the
  smoke test reported the check as not sent because the service had no replica
  ready yet (the ``deploying`` reason), or the surface has not passed a check since
  the model was last deployed (the engine is up but does not answer yet). The deploy
  moments are the services' records (``requested_at``) and the deploy samples of the
  operator-action series, which also cover models no longer deployed; a deploy
  before the window counts too, judged by the surface's last pass before the window.
  A restart is not a deploy here: its failures are planned maintenance, capped, so a
  model that does not come back after a restart surfaces as an outage. A model with
  no known deploy is never deploying by that rule: a failure is not hidden for want
  of a record. The page renders deploying segments with stripes, not red.
- ``saturated`` -- the segment's failed checks were all turned away or timed out for
  load (the API gateway's admission gate or first-token deadline, or the smoke test's
  own timeout), or fell inside planned maintenance, while clients got 2xx answers
  from the model in the same segment: the model was busy, not down. The failures count
  neither for nor against the uptime. Client answers are read from
  ``onprem_ai_api_gateway_requests_total`` (the smoke test's own key left out); when they cannot
  be read, the failures count as they are.
- ``maintenance`` -- the segment's failed checks all fall inside a planned
  maintenance window (below), or the smoke test did not send them because the
  model's inference node was in maintenance (the ``maintenance`` reason: the node
  stopped the model on purpose). The page renders it blue, and it counts neither
  for nor against the uptime.
- ``not_deployed`` -- no check ran in the segment: the smoke test only checks
  deployed models, so an empty segment is a model that was not there.

Planned maintenance. An operator's deploy, restart, or undeploy (one sample of the
``onprem_ai_control_plane_operator_action`` series in VictoriaMetrics, the same samples the
model test request rule suppresses on) makes the model's checks fail on purpose
while the engine loads or stops. A failed check is planned when it falls inside a
window that opens at the action and closes at the surface's first passing check
after it, or ``MAINTENANCE_WINDOW_CAP`` after it, whichever comes first. The cap
bounds the window so a model that never comes back surfaces as an outage: planned
work never masks an unbounded one. Checks inside a window are excluded from the
uptime share; ``maintenance_checks`` counts them per segment. A sample is written
after the action commits and may be lost (the series is a trend store, not the
record): a lost sample shows its action's failures as they are, never hides one.
"""

import asyncio
import bisect
import logging
import math
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from zoneinfo import ZoneInfo

import httpx
import sqlalchemy as sa
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.metrics_unsuccessful_requests import RECENT_TRAFFIC_WINDOW_MINUTES
from control_plane.models import (
    DesiredInferenceServiceRow,
    SmokeTestFailureRow,
)
from control_plane.operator_actions import ACTION_DEPLOY
from control_plane.replica_deploy_stages import (
    FIRST_TEST_REQUEST_LIMIT,
    LOAD_FAILURE_REASONS,
    ServiceTestRequestResult,
)
from control_plane.operator_actions import SERIES as OPERATOR_ACTION_SERIES_NAME
from control_plane.service_api_keys import service_api_key_name
from control_plane.settings_api import read_stored_timezone
from control_plane.smoke_test_checks import (
    NO_METRICS_STORE_REASON,
    SmokeTestCheck,
    SmokeTestChecksUnavailable,
    read_smoke_test_checks,
)
from control_plane.smoke_test_reasons import (
    REASON_DEPLOYING,
    REASON_MAINTENANCE,
    UNSENT_ON_PURPOSE_REASONS,
)
from control_plane.smoke_tests import SERIES_OK as SMOKE_TEST_OK_SERIES
from control_plane.stored_moments import as_utc
from control_plane.victoria_metrics import (
    SETTLED_DATA_LATENCY_OFFSET,
    VictoriaMetricsQueries,
    get_victoria_metrics_queries,
)
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/service-uptime", tags=["service uptime"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The day-range to segment-size map, the one source for every Status page read and
#: the page's 24h / 3d / 30d toggle (the same ranges the Usage page offers, so the
#: toggle is shared). 24h draws 10-minute segments (144 a day, grouped by hour); 3d
#: draws 30-minute segments (48 a day, grouped by day); 30d draws 6-hour segments (4 a
#: day, grouped by day). A day range outside the map is refused rather than silently
#: defaulted to a segment size the caller did not ask for.
SEGMENT_MINUTES_BY_DAYS: dict[int, int] = {1: 10, 3: 30, 30: 360}

#: The longest a planned maintenance window lasts after the action that opened it.
#: Thirty minutes covers an image pull plus a weight load; a model still failing after
#: that is an outage, whatever an operator did before it.
MAINTENANCE_WINDOW_CAP = timedelta(minutes=30)

#: Checks further apart are not one period: they are sent every minute.
LONGEST_GAP_IN_A_PERIOD = timedelta(minutes=10)

#: How each smoke-test surface renders on the page: the bar's label and the path
#: or surface it probes. The request target is the smoke test's own vocabulary
#: (``default:openai``, ``default:openai-embeddings``, ``default:anthropic``,
#: ``default:decisions``, ``declared:<path>``); the labels are the page's.
_SURFACE_LABELS: dict[str, tuple[str, str]] = {
    "default:openai": ("OpenAI API", "POST /v1/chat/completions"),
    "default:openai-embeddings": ("OpenAI API", "POST /v1/embeddings"),
    "default:anthropic": ("Anthropic API", "POST /v1/messages"),
    "default:decisions": ("Decisions API", "POST /v1/decisions"),
}

#: The label pair for a declared smoke test's surface, from its request target.
_DECLARED_TARGET_PREFIX = "declared:"


def _surface_label(request_target: str) -> tuple[str, str]:
    if request_target in _SURFACE_LABELS:
        return _SURFACE_LABELS[request_target]
    if request_target.startswith(_DECLARED_TARGET_PREFIX):
        return ("Declared smoke test", request_target[len(_DECLARED_TARGET_PREFIX) :])
    return ("Smoke test", request_target)


#: The widest window the events read accepts. The failures table keeps no more than
#: its retention anyway; the bound keeps the query parameter honest.
_MAX_WINDOW_DAYS = 365

#: How many distinct failures the events read returns. The list exists so an operator
#: sees the current failure and its reason, not the whole history; the failures table
#: and the series keep the rest within their retention.
_MAX_EVENTS = 10

#: How fresh a smoke check must be to count as a service's newest verdict: five
#: intervals of the runner's minute cadence, so a backend restart or a transient
#: runner gap does not mark every model at once. Older than this, the newest verdict
#: is unknown rather than failed, and the replica stage answers from its other
#: conditions.
SMOKE_VERDICT_FRESHNESS_SECONDS = 300.0

#: The model's current state, and the label the page shows for it. The state is the
#: newest checks' verdict (``_current_status``); ``unchecked`` is a deployed model with
#: no check inside the freshness bound -- the smoke test is not reaching it, which is
#: neither a pass nor a failure.
CURRENT_STATUS_LABELS: dict[str, str] = {
    "outage": "Outage",
    "disrupted": "Disrupted",
    "unchecked": "Not checked recently",
    "deploying": "Deploying",
    "saturated": "Saturated",
    "maintenance": "Planned maintenance",
    "operational": "Operational",
    "not_deployed": "Not deployed",
}

#: The page's card order: what needs attention first, then the healthy, then the gone.
_CURRENT_STATUS_ORDER: dict[str, int] = {
    "outage": 0,
    "disrupted": 0,
    "unchecked": 0,
    "deploying": 1,
    "saturated": 1,
    "maintenance": 1,
    "operational": 1,
    "not_deployed": 2,
}

#: The operator-action series: one sample per deploy, restart, or undeploy, written by
#: ``control_plane/operator_actions.py``. The page reads the samples where the smoke
#: outage rule reads them.
OPERATOR_ACTION_SERIES = OPERATOR_ACTION_SERIES_NAME

_OPERATOR_ACTIONS_NO_METRICS_STORE = (
    "This control plane has no metrics store configured, so deploys, restarts, and "
    "undeploys cannot be read and planned maintenance is not shown. The deployment must "
    "set VICTORIA_METRICS_QUERY_URL."
)

#: The KV cache capacity series the inference nodes write, one per replica.
KV_CACHE_CAPACITY_SERIES = "onprem_ai_inference_service_replica_engine_kv_cache_capacity_tokens"

_KV_CACHE_NO_METRICS_STORE = (
    "This control plane has no metrics store configured, so the KV cache size the "
    "inference node reads from each engine cannot be shown. The deployment must set "
    "VICTORIA_METRICS_QUERY_URL."
)


#: How far back the replica stage reads each service's test requests: past the first
#: test request limit, so "no pass since the replica became ready" is judged over every
#: check since then.
SERVICE_TEST_REQUEST_WINDOW = FIRST_TEST_REQUEST_LIMIT + timedelta(minutes=5)


async def service_test_request_results(
    queries: VictoriaMetricsQueries | None,
    routing_model_ids: list[str],
    now: datetime,
) -> dict[str, ServiceTestRequestResult]:
    """Per inference service: its newest fresh verdict and its newest pass.

    Judged per service, never per model name, so one service still deploying does not
    mark another service of the same name. A service's newest fresh verdict is the
    worst of its surfaces at their newest check inside ``SMOKE_VERDICT_FRESHNESS_SECONDS``;
    a ``deploying`` sample is a check not sent, so it is neither a pass nor a failure.
    A service with no sample in the window is absent: unknown, never a failure by
    absence. Checks that cannot be read are unknown the same way, and the reason is
    logged: the stage's other conditions still answer.
    """
    if not routing_model_ids:
        return {}
    window_start = now - SERVICE_TEST_REQUEST_WINDOW
    try:
        # ``now`` is the database's clock and the runner stamps checks with this
        # instance's clock: the end reaches one minute past ``now``, so the newest
        # check is read even when the two clocks differ by a few seconds.
        checks = await read_smoke_test_checks(
            queries,
            start=window_start,
            end=now + timedelta(minutes=1),
            routing_model_ids=routing_model_ids,
        )
    except SmokeTestChecksUnavailable as error:
        logger.warning(
            "The replica stages answer without the test requests' results: %s", error
        )
        return {}
    fresh_since = now - timedelta(seconds=SMOKE_VERDICT_FRESHNESS_SECONDS)
    last_pass_by_service: dict[str, datetime] = {}
    newest_by_surface: dict[tuple[str, str], SmokeTestCheck] = {}
    # The run of failed sent checks since the service's newest pass, oldest first: a
    # pass ends it, a ``deploying`` sample (a check not sent) neither adds nor ends.
    failure_streak_by_service: dict[str, list[SmokeTestCheck]] = {}
    services: set[str] = set()
    # Oldest first: the last check seen per service and surface is its newest.
    for check in checks:
        services.add(check.inference_service_id)
        if check.ok:
            last_pass_by_service[check.inference_service_id] = check.checked_at
            failure_streak_by_service[check.inference_service_id] = []
        elif check.reason not in UNSENT_ON_PURPOSE_REASONS:
            failure_streak_by_service.setdefault(check.inference_service_id, []).append(check)
        if check.reason in UNSENT_ON_PURPOSE_REASONS or check.checked_at < fresh_since:
            continue
        newest_by_surface[(check.inference_service_id, check.request_target)] = check
    newest_by_service: dict[str, list[SmokeTestCheck]] = {}
    for (inference_service_id, _target), check in newest_by_surface.items():
        newest_by_service.setdefault(inference_service_id, []).append(check)
    results: dict[str, ServiceTestRequestResult] = {}
    for inference_service_id in services:
        newest = newest_by_service.get(inference_service_id, [])
        failed = next((check for check in newest if not check.ok), None)
        streak = failure_streak_by_service.get(inference_service_id, []) if failed else []
        results[inference_service_id] = ServiceTestRequestResult(
            newest_passed=None if not newest else failed is None,
            newest_status_code=failed.status_code if failed is not None else None,
            last_pass_at=last_pass_by_service.get(inference_service_id),
            window_start=window_start,
            newest_failure_reason=failed.reason if failed is not None else None,
            consecutive_failures=len(streak),
        )
    return results


class ServiceUptimeSegment(BaseModel):
    """One time segment of one smoke-test surface, classified.

    ``uptime_percent`` is the passing share of the checks outside planned
    maintenance; NULL when the segment has none (no check ran, or every one fell
    inside a maintenance window)."""

    model_config = _STRICT

    status: str
    uptime_percent: float | None
    average_latency_ms: float | None
    checks: int
    passed: int
    maintenance_checks: int
    message: str | None


class ServiceUptimeDay(BaseModel):
    """One day of segments in the operator-configured timezone. ``start_segment`` is
    the index of the day's first carried segment from local midnight, in the view's
    segment size, so the page's hour and day group boundaries align to wall-clock time
    even for a partial first day."""

    model_config = _STRICT

    date: str
    start_segment: int
    segments: list[ServiceUptimeSegment]


class UptimePeriod(BaseModel):
    """Test requests in a row that did not pass, with the moments they were sent. The
    trouble began after the last one that passed before ``first_seen_at``, and ended
    between ``last_seen_at`` and ``passed_again_at``."""

    model_config = _STRICT

    status: str
    first_seen_at: datetime
    last_seen_at: datetime
    #: None: no test request has passed since.
    passed_again_at: datetime | None
    failed_checks: int
    message: str | None


class ServiceUptimeSurface(BaseModel):
    """One smoke-test surface of one model (one bar on the page), with its uptime over
    the window: the passing share of every check outside planned maintenance, NULL
    when there is none."""

    model_config = _STRICT

    request_target: str
    label: str
    sublabel: str
    uptime_percent: float | None
    days: list[ServiceUptimeDay]
    #: Oldest first. For the agents' overview; the page draws ``days``.
    periods_not_operational: list[UptimePeriod] = Field(default_factory=list, exclude=True)


class ServiceLatencySegment(BaseModel):
    """The response-time percentiles of one segment's answered checks, across the
    model's surfaces; NULL percentiles when no check in the segment answered with a
    measured time."""

    model_config = _STRICT

    p50_ms: float | None
    p80_ms: float | None
    p95_ms: float | None
    samples: int


class ServiceLatencyDay(BaseModel):
    model_config = _STRICT

    date: str
    start_segment: int
    segments: list[ServiceLatencySegment]


class ServiceUptimeModel(BaseModel):
    """One model's card: its surfaces' bars, its response times, its current state,
    and its capacity facts.

    ``max_context_tokens`` is the deploy profile's declared context length for the
    model's currently deployed services (the largest, when they differ); NULL when
    none of them declares one or the model is no longer deployed.
    ``kv_cache_capacity_tokens`` is the KV cache size the inference nodes last read
    from the model's engines (the smallest replica's, the one a request may land on);
    NULL when no engine reports one."""

    model_config = _STRICT

    routing_model_id: str
    inference_service_ids: list[str]
    current_status: str
    current_status_label: str
    uptime_percent: float | None
    average_latency_ms: float | None
    max_context_tokens: int | None
    kv_cache_capacity_tokens: int | None
    surfaces: list[ServiceUptimeSurface]
    latency_days: list[ServiceLatencyDay]


class ServiceUptimeResponse(BaseModel):
    """The daily-uptime read: every checked model in the page's order, the view's
    segment size, and the timezone the days and segments are aligned to.

    ``kv_cache_capacity_unavailable_reason`` says why no model can carry a KV cache
    size (no metrics store, or the store refused the query); NULL when the sizes
    were read. ``maintenance_unavailable_reason`` says why planned maintenance cannot
    be shown (the operator actions could not be read); failed checks then count as
    they are. NULL when the actions were read."""

    model_config = _STRICT

    models: list[ServiceUptimeModel]
    segment_minutes: int
    timezone: str
    kv_cache_capacity_unavailable_reason: str | None
    maintenance_unavailable_reason: str | None


class ServiceUptimeEvent(BaseModel):
    """One distinct failure: when it first and last happened, how often, its reason,
    and its complete error message (redacted, within the configured length)."""

    model_config = _STRICT

    occurred_at: datetime
    last_occurred_at: datetime
    occurrence_count: int
    routing_model_id: str
    inference_service_id: str
    request_target: str
    reason: str
    status_code: int | None
    error_message: str


class ServiceUptimeEventsResponse(BaseModel):
    """The events read: the ten most recent distinct failures, newest first."""

    model_config = _STRICT

    events: list[ServiceUptimeEvent]


def _window_start(days: int) -> datetime:
    return datetime.now(UTC) - timedelta(days=days)


def resolve_segment_minutes_or_raise(days: int) -> int:
    """The segment size a day range maps to, or the 422 that names the supported ranges."""
    segment_minutes = SEGMENT_MINUTES_BY_DAYS.get(days)
    if segment_minutes is None:
        raise HTTPException(
            status_code=422,
            detail=f"days must be one of {sorted(SEGMENT_MINUTES_BY_DAYS)}",
        )
    return segment_minutes


class SegmentGrid(BaseModel):
    """The window's day grid: every date from the window's start to now in the
    operator-configured timezone, each with the first and last segment slot the window
    includes. Every Status page read draws on this one grid, so the bars and lanes line
    up segment for segment.

    A slot is the wall-clock minute of the local day divided by the segment size, the
    same segmentation the Usage page draws, so the two pages' days and segments agree.
    """

    model_config = _STRICT

    segment_minutes: int
    timezone: str
    days: list[tuple[str, int, int]]

    def slot_of(self, moment: datetime) -> tuple[str, int]:
        """The (local date, segment index) a moment falls in."""
        return _local_slot(moment, ZoneInfo(self.timezone), self.segment_minutes)


def _local_slot(moment: datetime, local_tz: ZoneInfo, segment_minutes: int) -> tuple[str, int]:
    local = moment.astimezone(local_tz)
    return local.date().isoformat(), (local.hour * 60 + local.minute) // segment_minutes


def segment_grid(days: int, segment_minutes: int, now: datetime, timezone: str) -> SegmentGrid:
    """The grid from ``days`` before ``now`` to ``now``, in the named timezone's days."""
    local_tz = ZoneInfo(timezone)
    first_date, first_slot_of_window = _local_slot(
        now - timedelta(days=days), local_tz, segment_minutes
    )
    last_date, last_slot_of_window = _local_slot(now, local_tz, segment_minutes)
    slots_per_day = 24 * 60 // segment_minutes
    grid: list[tuple[str, int, int]] = []
    date = datetime.fromisoformat(first_date).date()
    end_date = datetime.fromisoformat(last_date).date()
    while date <= end_date:
        iso_date = date.isoformat()
        first_slot = first_slot_of_window if iso_date == first_date else 0
        last_slot = last_slot_of_window if iso_date == last_date else slots_per_day - 1
        grid.append((iso_date, first_slot, last_slot))
        date += timedelta(days=1)
    return SegmentGrid(segment_minutes=segment_minutes, timezone=timezone, days=grid)


class SurfaceStarts(BaseModel):
    """What decides whether a failing surface is deploying: its model's deploy moments
    and the surface's passing moments, both sorted. The passes include the last one
    before the window, so a deploy older than the window is judged by whether the
    surface served after it."""

    model_config = _STRICT

    starts: list[datetime]
    passes: list[datetime]

    def is_deploying(self, moment: datetime) -> bool:
        """No pass since the model's last deploy at or before ``moment``."""
        start_index = bisect.bisect_right(self.starts, moment)
        if start_index == 0:
            return False
        last_start = self.starts[start_index - 1]
        pass_index = bisect.bisect_right(self.passes, last_start)
        return not (pass_index < len(self.passes) and self.passes[pass_index] <= moment)


async def read_start_moments(
    database_session: AsyncSession, operator_actions: "OperatorActions"
) -> dict[str, list[datetime]]:
    """Every model's deploy moments, sorted: the deployed services' records and the
    deploy samples of the operator-action series (which also remember models no
    longer deployed)."""
    starts: dict[str, set[datetime]] = {}
    for routing_model_id, requested_at in (
        await database_session.execute(
            sa.select(
                DesiredInferenceServiceRow.routing_model_id,
                DesiredInferenceServiceRow.requested_at,
            ).where(DesiredInferenceServiceRow.routing_model_id.is_not(None))
        )
    ).tuples().all():
        moment = as_utc(requested_at)
        if moment is not None:
            starts.setdefault(str(routing_model_id), set()).add(moment)
    for action in operator_actions.actions:
        if action.action == ACTION_DEPLOY:
            starts.setdefault(action.routing_model_id, set()).add(action.occurred_at)
    return {model: sorted(moments) for model, moments in starts.items()}


#: How far back the last pass before a window is looked for: past the metrics store's
#: retention, so "no pass found" means none is held at all.
_LAST_PASS_LOOKBACK = "400d"


async def read_last_pass_before(
    queries: VictoriaMetricsQueries | None, moment: datetime
) -> dict[tuple[str, str], datetime]:
    """Per (routing model, request target): the last passing check before ``moment``.

    A passing check's samples carry no ``reason`` label and a failed one's always do,
    so the passes are the series with an empty ``reason``; ``request_target!=""``
    keeps out samples written before the request target label existed.
    """
    if queries is None:
        raise SmokeTestChecksUnavailable(NO_METRICS_STORE_REASON)
    query = (
        "max by (routing_model_id, request_target) (tlast_over_time("
        f'{SMOKE_TEST_OK_SERIES}{{reason="",request_target!=""}}[{_LAST_PASS_LOOKBACK}]))'
    )
    try:
        results = await queries.instant_query(query, at=moment, timeout=15.0)
    except (RuntimeError, httpx.HTTPError) as error:
        raise SmokeTestChecksUnavailable(
            f"The test requests' results could not be read from the metrics store: {error}"
        ) from error
    last_pass: dict[tuple[str, str], datetime] = {}
    for item in results:
        labels = item.get("metric", {})
        routing_model_id = labels.get("routing_model_id")
        request_target = labels.get("request_target")
        value = item.get("value", [])
        if not routing_model_id or not request_target or len(value) != 2:
            continue
        try:
            last_pass[(routing_model_id, request_target)] = datetime.fromtimestamp(
                float(value[1]), tz=UTC
            )
        except (TypeError, ValueError, OSError):
            logger.warning(
                "Ignoring an unparseable last pass for model %r on %r: %r",
                routing_model_id,
                request_target,
                value[1],
            )
    return last_pass


def maintenance_windows(
    action_moments: list[datetime], passing_checks: list[datetime]
) -> list[tuple[datetime, datetime]]:
    """Each action's planned window: from the action to the first passing check after
    it, capped at ``MAINTENANCE_WINDOW_CAP``. ``passing_checks`` must be sorted."""
    windows: list[tuple[datetime, datetime]] = []
    for started in sorted(action_moments):
        cap = started + MAINTENANCE_WINDOW_CAP
        index = bisect.bisect_right(passing_checks, started)
        first_pass = passing_checks[index] if index < len(passing_checks) else None
        windows.append((started, min(cap, first_pass) if first_pass is not None else cap))
    return windows


def _in_windows(moment: datetime, windows: list[tuple[datetime, datetime]]) -> bool:
    return any(start <= moment < end for start, end in windows)


def _percentile(sorted_values: list[int], fraction: float) -> float:
    """The nearest-rank percentile of an ascending list."""
    rank = max(1, math.ceil(fraction * len(sorted_values)))
    return float(sorted_values[rank - 1])


def _classify_segment(
    checks: list[SmokeTestCheck],
    windows: list[tuple[datetime, datetime]],
    surface_starts: SurfaceStarts,
    clients_answered: bool = False,
) -> ServiceUptimeSegment:
    """One segment's status from its checks.

    A ``deploying`` sample is a check not sent, because the service had no replica
    ready: it counts neither for nor against the uptime and is not in ``checks``. A
    segment holding only such samples is a deploying segment. A check that failed for a
    load reason while clients got 2xx answers in the segment (``clients_answered``) is
    saturation, not downtime: it is left out of the uptime like a planned failure.
    """
    sent = [check for check in checks if check.reason not in UNSENT_ON_PURPOSE_REASONS]
    if not sent:
        if any(check.reason == REASON_MAINTENANCE for check in checks):
            return ServiceUptimeSegment(
                status="maintenance",
                uptime_percent=None,
                average_latency_ms=None,
                checks=0,
                passed=0,
                # The checks were not sent: like a deploying segment's, they are
                # neither checks nor excused failures of the uptime.
                maintenance_checks=0,
                message=(
                    "planned maintenance: the inference node of the model was in "
                    "maintenance, so no replica could answer a test request"
                ),
            )
        return ServiceUptimeSegment(
            status="deploying" if checks else "not_deployed",
            uptime_percent=None,
            average_latency_ms=None,
            checks=0,
            passed=0,
            maintenance_checks=0,
            message=(
                "the model was being deployed: no replica was ready to answer a test "
                "request yet"
                if checks
                else None
            ),
        )
    passed = sum(1 for check in sent if check.ok)
    planned_failures = [
        check for check in sent if not check.ok and _in_windows(check.checked_at, windows)
    ]
    saturated_failures = [
        check
        for check in sent
        if not check.ok
        and clients_answered
        and check.reason in LOAD_FAILURE_REASONS
        and not _in_windows(check.checked_at, windows)
    ]
    excused = len(planned_failures) + len(saturated_failures)
    counted = len(sent) - excused
    latencies = [check.latency_ms for check in sent if check.latency_ms is not None]
    uptime_percent = round(passed / counted * 100, 2) if counted else None
    status: str
    message: str | None = None
    if passed == len(sent):
        status = "operational"
    elif passed == counted and saturated_failures:
        # Every failure in the segment was load while clients got answers, or planned.
        status = "saturated"
        message = (
            "the model was at its capacity: "
            f"{len(saturated_failures)} test request(s) were turned away or timed out "
            "for load while clients got answers"
        )
    elif passed == counted:
        # Every failure in the segment was planned.
        status = "maintenance"
        message = (
            "planned maintenance: a deploy, restart, or undeploy was in progress, "
            f"and {len(planned_failures)} check(s) failed while it ran"
        )
    elif passed > 0:
        status = "disrupted"
    elif surface_starts.is_deploying(max(check.checked_at for check in sent)):
        status = "deploying"
        message = "the model was being deployed: its engine did not answer yet"
    else:
        status = "outage"
    return ServiceUptimeSegment(
        status=status,
        uptime_percent=uptime_percent,
        average_latency_ms=round(sum(latencies) / len(latencies), 1) if latencies else None,
        checks=len(sent),
        passed=passed,
        maintenance_checks=excused,
        message=message,
    )


def _periods_not_operational(
    checks: list[SmokeTestCheck],
    windows: list[tuple[datetime, datetime]],
    surface_starts: SurfaceStarts,
    clients_answered: Callable[[datetime], bool],
) -> list[UptimePeriod]:
    """The runs of checks that did not pass. A run ends with a check that passed, with
    another service, when checks begin or stop to be sent, and at a gap: what happened
    while nobody checked is not known."""
    ordered = sorted(checks, key=lambda check: check.checked_at)
    runs: list[list[SmokeTestCheck]] = []
    previous: SmokeTestCheck | None = None
    for check in ordered:
        if not check.ok:
            if (
                previous is None
                or previous.ok
                or previous.inference_service_id != check.inference_service_id
                or _unsent_reason(previous) != _unsent_reason(check)
                or check.checked_at - previous.checked_at > LONGEST_GAP_IN_A_PERIOD
            ):
                runs.append([])
            runs[-1].append(check)
        previous = check
    passes = surface_starts.passes
    periods: list[UptimePeriod] = []
    for run in runs:
        segment = _classify_segment(
            run, windows, surface_starts, all(clients_answered(check.checked_at) for check in run)
        )
        next_pass = bisect.bisect_right(passes, run[-1].checked_at)
        periods.append(
            UptimePeriod(
                status=segment.status,
                first_seen_at=run[0].checked_at,
                last_seen_at=run[-1].checked_at,
                passed_again_at=passes[next_pass] if next_pass < len(passes) else None,
                failed_checks=segment.checks,
                message=segment.message,
            )
        )
    return periods


def _unsent_reason(check: SmokeTestCheck) -> str | None:
    return check.reason if check.reason in UNSENT_ON_PURPOSE_REASONS else None


def _current_status(
    surface_checks: dict[str, list[SmokeTestCheck]],
    windows: list[tuple[datetime, datetime]],
    starts_by_surface: dict[str, SurfaceStarts],
    deployed: bool,
    now: datetime,
    clients_answered: bool = False,
) -> str:
    """The model's state now: the worst of its surfaces' newest-check verdicts.

    A surface's verdict reads its checks in the freshness bound: all passed is
    operational, some passed is disrupted, none passed is an outage -- unless the
    newest failure is inside a planned window (maintenance), or it is a check not sent
    because the service is deploying, or the surface never passed since its last
    deploy (deploying), or it failed for a load reason while clients got 2xx answers in
    the last 5 minutes (saturated). A deployed model with no fresh check is unchecked; a
    model no longer deployed is not deployed.
    """
    if not deployed:
        return "not_deployed"
    fresh_since = now - timedelta(seconds=SMOKE_VERDICT_FRESHNESS_SECONDS)
    verdicts: list[str] = []
    for request_target, checks in surface_checks.items():
        fresh = [check for check in checks if check.checked_at >= fresh_since]
        if not fresh:
            continue
        newest = max(fresh, key=lambda check: check.checked_at)
        sent = [check for check in fresh if check.reason not in UNSENT_ON_PURPOSE_REASONS]
        passed = sum(1 for check in sent if check.ok)
        if newest.reason not in UNSENT_ON_PURPOSE_REASONS and passed == len(sent):
            verdicts.append("operational")
        elif newest.reason == REASON_MAINTENANCE or (
            not newest.ok and _in_windows(newest.checked_at, windows)
        ):
            verdicts.append("maintenance")
        elif clients_answered and newest.reason in LOAD_FAILURE_REASONS:
            verdicts.append("saturated")
        elif newest.reason == REASON_DEPLOYING or starts_by_surface[
            request_target
        ].is_deploying(newest.checked_at):
            verdicts.append("deploying")
        elif passed > 0:
            verdicts.append("disrupted")
        else:
            verdicts.append("outage")
    if not verdicts:
        return "unchecked"
    for status in ("outage", "disrupted", "saturated", "deploying", "maintenance"):
        if status in verdicts:
            return status
    return "operational"


async def _kv_cache_capacity_by_model(request: Request) -> tuple[dict[str, int], str | None]:
    """The KV cache size per routing model, as the inference nodes last read it.

    The smallest replica's size is the model's: a request may land on any replica,
    and the smallest cache is the one that bounds it. A missing metrics store or a
    failed query is not an empty answer: the reason comes back beside the empty
    map, and the page shows it where the size would be.
    """
    queries = get_victoria_metrics_queries(request)
    if queries is None:
        return {}, _KV_CACHE_NO_METRICS_STORE
    query = f"min by (routing_model_id) (last_over_time({KV_CACHE_CAPACITY_SERIES}[5m]))"
    try:
        results = await queries.instant_query(query)
    except (RuntimeError, httpx.HTTPError) as error:
        logger.warning(
            "Reading the KV cache sizes for the status page failed (%s): %s",
            type(error).__name__,
            error,
        )
        return {}, f"The KV cache size could not be read from the metrics store: {error}"
    capacities: dict[str, int] = {}
    for item in results:
        routing_model_id = item.get("metric", {}).get("routing_model_id")
        value = item.get("value", [])
        if not routing_model_id or not isinstance(value, list) or len(value) != 2:
            continue
        try:
            capacities[routing_model_id] = int(float(value[1]))
        except (TypeError, ValueError):
            logger.warning(
                "Ignoring an unparseable %s sample for model %r: %r",
                KV_CACHE_CAPACITY_SERIES,
                routing_model_id,
                value[1],
            )
    return capacities, None


async def deployed_model_context_lengths(
    database_session: AsyncSession,
) -> dict[str, int | None]:
    """Every routing model deployed now, with its largest declared context length (from
    its profile in the catalog's built state; none for a profile the catalog no longer
    lists, or whose catalog could not be built)."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    services = (
        await database_session.execute(
            sa.select(
                DesiredInferenceServiceRow.routing_model_id,
                DesiredInferenceServiceRow.model_catalog_id,
                DesiredInferenceServiceRow.deploy_profile_path,
            ).where(DesiredInferenceServiceRow.routing_model_id.is_not(None))
        )
    ).tuples().all()
    listed = await model_catalog_built_states.deploy_profiles_of(
        database_session, {model_catalog_id for _model, model_catalog_id, _path in services if model_catalog_id is not None}, skip_failed=True, wait_for_current=False
    )
    rows = [
        (
            routing_model_id,
            getattr(listed.get((model_catalog_id, deploy_profile_path)), "summary", None)
            if model_catalog_id is not None
            else None,
        )
        for routing_model_id, model_catalog_id, deploy_profile_path in services
    ]
    context_by_model: dict[str, int | None] = {}
    for routing_model_id, summary in rows:
        if routing_model_id is None:
            continue  # excluded by the where clause; narrows the column's type
        context = summary.get("context_length") if isinstance(summary, dict) else None
        current = context_by_model.get(routing_model_id)
        if isinstance(context, int) and (current is None or context > current):
            context_by_model[routing_model_id] = context
        else:
            context_by_model.setdefault(routing_model_id, current)
    return context_by_model


class OperatorAction(BaseModel):
    """One deploy, restart, or undeploy, as its ``onprem_ai_control_plane_operator_action`` sample
    recorded it: the action, the model it touched, and the moment it was written."""

    model_config = _STRICT

    action: str
    routing_model_id: str
    occurred_at: datetime


class OperatorActions(BaseModel):
    """The window's operator actions, or the reason they could not be read. An
    unreadable series is not "no actions": the page says so where it would have
    drawn maintenance, and failures stay counted as they are."""

    model_config = _STRICT

    actions: list[OperatorAction]
    unavailable_reason: str | None

    def moments_by_model(self) -> dict[str, list[datetime]]:
        moments: dict[str, list[datetime]] = {}
        for action in self.actions:
            moments.setdefault(action.routing_model_id, []).append(action.occurred_at)
        return moments


async def read_operator_actions(request: Request, since: datetime, until: datetime) -> OperatorActions:
    """Every operator action from one window's cap before ``since`` (so a window already
    open when the view starts counts) until ``until``.

    The actions are the samples of the ``onprem_ai_control_plane_operator_action`` series, the
    same ones the model test request rule suppresses on, so the page's planned maintenance and
    the rule's suppression read one set of facts. Each sample is one action; the raw
    export reads them as written rather than a range query's carried-forward points.
    """
    queries = get_victoria_metrics_queries(request)
    if queries is None:
        return OperatorActions(actions=[], unavailable_reason=_OPERATOR_ACTIONS_NO_METRICS_STORE)
    try:
        series = await queries.export_raw_samples(
            OPERATOR_ACTION_SERIES, start=since - MAINTENANCE_WINDOW_CAP, end=until
        )
    except (RuntimeError, httpx.HTTPError) as error:
        logger.warning(
            "Reading the operator actions for the status page failed (%s): %s",
            type(error).__name__,
            error,
        )
        return OperatorActions(
            actions=[],
            unavailable_reason=(
                "Deploys, restarts, and undeploys could not be read from the metrics "
                f"store, so planned maintenance is not shown: {error}"
            ),
        )
    actions: list[OperatorAction] = []
    for labels, moments in series:
        action = labels.get("action")
        routing_model_id = labels.get("routing_model_id")
        if not action or not routing_model_id:
            continue
        actions.extend(
            OperatorAction(action=action, routing_model_id=routing_model_id, occurred_at=moment)
            for moment in moments
        )
    actions.sort(key=lambda action: action.occurred_at)
    return OperatorActions(actions=actions, unavailable_reason=None)


class ClientAnswers(BaseModel):
    """Which segments of the grid saw client 2xx answers per model, and whether the
    last 5 minutes did. Unknown (not read) answers ``False`` everywhere: the failures
    then count as they are, never hidden by absence."""

    model_config = _STRICT

    slots_by_model: dict[str, set[tuple[str, int]]]
    recent_by_model: dict[str, bool]


async def read_client_answers(
    queries: VictoriaMetricsQueries | None, grid: SegmentGrid, since: datetime, now: datetime
) -> ClientAnswers:
    """Client 2xx answers per model, per segment of the grid and over the last 5
    minutes, the smoke test's own key left out. A read that fails is logged and answers
    no client answers anywhere: saturation is never claimed without its evidence."""
    empty = ClientAnswers(slots_by_model={}, recent_by_model={})
    if queries is None:
        return empty
    selector = (
        'onprem_ai_api_gateway_requests_total{status_class="2xx",'
        f'api_gateway_key_name!="{service_api_key_name("smoke-test")}"}}'
    )
    step = f"{grid.segment_minutes}m"
    try:
        per_segment, recent = await asyncio.gather(
            queries.query_range(
                f"sum by (routing_model_id) (increase({selector}[{step}]))",
                start=since + timedelta(minutes=grid.segment_minutes),
                end=now + timedelta(minutes=grid.segment_minutes),
                step=step,
                latency_offset=SETTLED_DATA_LATENCY_OFFSET,
                timeout=15.0,
                bypass_result_cache=True,
            ),
            queries.instant_query(
                f"sum by (routing_model_id) (increase({selector}"
                f"[{RECENT_TRAFFIC_WINDOW_MINUTES}m]))",
                timeout=15.0,
            ),
        )
    except (RuntimeError, httpx.HTTPError) as error:
        logger.warning(
            "The Status page shows load failures as failures: the client answers could "
            "not be read from the metrics store (%s): %s",
            type(error).__name__,
            error,
        )
        return empty
    segment = timedelta(minutes=grid.segment_minutes)
    slots_by_model: dict[str, set[tuple[str, int]]] = {}
    for series in per_segment:
        routing_model_id = series.get("metric", {}).get("routing_model_id", "")
        if not routing_model_id:
            continue
        for timestamp, value in series.get("values", []):
            try:
                if float(value) <= 0:
                    continue
                # A point stamped T carries the increase over the segment ending at T.
                moment = datetime.fromtimestamp(float(timestamp), tz=UTC) - segment
            except (TypeError, ValueError, OSError):
                continue
            slots_by_model.setdefault(routing_model_id, set()).add(grid.slot_of(moment))
    recent_by_model: dict[str, bool] = {}
    for item in recent:
        routing_model_id = item.get("metric", {}).get("routing_model_id", "")
        value = item.get("value", [])
        if not routing_model_id or len(value) != 2:
            continue
        try:
            recent_by_model[routing_model_id] = float(value[1]) > 0
        except (TypeError, ValueError):
            continue
    return ClientAnswers(slots_by_model=slots_by_model, recent_by_model=recent_by_model)


@router.get("/daily-uptime", **admin_ui(replaced_for_agents("service_uptime.overview")))
async def service_uptime_daily(
    request: Request,
    days: int = Query(
        default=3,
        description=(
            "Length of the window to report, in days, ending now. Allowed values and the "
            "segment each card's bars are split into: 1 (10-minute segments), 3 "
            "(30-minute segments, the default), 30 (6-hour segments); any other value is "
            "refused with 422."
        ),
    ),
    database_session: AsyncSession = Depends(get_session),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> ServiceUptimeResponse:
    """Every checked model's card, in the page's order, segmented per the view."""
    segment_minutes = resolve_segment_minutes_or_raise(days)
    now = datetime.now(UTC)
    since = now - timedelta(days=days)
    timezone = await read_stored_timezone(database_session)
    grid = segment_grid(days, segment_minutes, now, timezone)

    queries = get_victoria_metrics_queries(request)
    capacity_task = asyncio.create_task(_kv_cache_capacity_by_model(request))
    actions_task = asyncio.create_task(read_operator_actions(request, since, now))
    answers_task = asyncio.create_task(read_client_answers(queries, grid, since, now))
    try:
        try:
            checks = await read_smoke_test_checks(queries, start=since, end=now)
            last_pass_before = await read_last_pass_before(queries, since)
        except SmokeTestChecksUnavailable as error:
            # "Could not ask" is not "no checks": the page shows the reason where
            # the cards would be, never an empty list that reads as nothing deployed.
            raise HTTPException(
                status_code=503 if queries is None else 502, detail=str(error)
            ) from error
        deployed_models = await deployed_model_context_lengths(database_session)
        operator_actions = await actions_task
        start_moments = await read_start_moments(database_session, operator_actions)
        client_answers = await answers_task
    finally:
        capacities, capacity_unavailable_reason = await capacity_task
        if not actions_task.done():
            actions_task.cancel()
        if not answers_task.done():
            answers_task.cancel()
    actions_by_model = operator_actions.moments_by_model()

    checks_by_model: dict[str, dict[str, list[SmokeTestCheck]]] = {}
    service_ids: dict[str, set[str]] = {}
    for check in checks:
        service_ids.setdefault(check.routing_model_id, set()).add(check.inference_service_id)
        checks_by_model.setdefault(check.routing_model_id, {}).setdefault(
            check.request_target, []
        ).append(check)

    models: list[ServiceUptimeModel] = []
    for routing_model_id, surface_checks in checks_by_model.items():
        passing_moments = sorted(
            check.checked_at for checks in surface_checks.values() for check in checks if check.ok
        )
        windows = maintenance_windows(actions_by_model.get(routing_model_id, []), passing_moments)
        starts_by_surface = {
            request_target: SurfaceStarts(
                starts=start_moments.get(routing_model_id, []),
                passes=sorted(
                    [check.checked_at for check in surface_checks[request_target] if check.ok]
                    + [
                        moment
                        for moment in [last_pass_before.get((routing_model_id, request_target))]
                        if moment is not None
                    ]
                ),
            )
            for request_target in surface_checks
        }

        surfaces: list[ServiceUptimeSurface] = []
        model_passed = 0
        model_counted = 0
        latency_total = 0
        latency_count = 0
        latencies_by_slot: dict[tuple[str, int], list[int]] = {}
        for request_target in sorted(surface_checks):
            by_slot: dict[tuple[str, int], list[SmokeTestCheck]] = {}
            for check in surface_checks[request_target]:
                slot = grid.slot_of(check.checked_at)
                by_slot.setdefault(slot, []).append(check)
                if check.latency_ms is not None:
                    latencies_by_slot.setdefault(slot, []).append(check.latency_ms)
                    latency_total += check.latency_ms
                    latency_count += 1
            surface_passed = 0
            surface_counted = 0
            days_payload: list[ServiceUptimeDay] = []
            for date, first_slot, last_slot in grid.days:
                segments: list[ServiceUptimeSegment] = []
                for slot in range(first_slot, last_slot + 1):
                    segment = _classify_segment(
                        by_slot.get((date, slot), []),
                        windows,
                        starts_by_surface[request_target],
                        (date, slot) in client_answers.slots_by_model.get(routing_model_id, set()),
                    )
                    surface_passed += segment.passed
                    surface_counted += segment.checks - segment.maintenance_checks
                    segments.append(segment)
                days_payload.append(
                    ServiceUptimeDay(date=date, start_segment=first_slot, segments=segments)
                )
            answered_slots = client_answers.slots_by_model.get(routing_model_id, set())
            model_passed += surface_passed
            model_counted += surface_counted
            label, sublabel = _surface_label(request_target)
            surfaces.append(
                ServiceUptimeSurface(
                    request_target=request_target,
                    label=label,
                    sublabel=sublabel,
                    uptime_percent=(
                        round(surface_passed / surface_counted * 100, 2)
                        if surface_counted
                        else None
                    ),
                    days=days_payload,
                    periods_not_operational=_periods_not_operational(
                        surface_checks[request_target],
                        windows,
                        starts_by_surface[request_target],
                        lambda moment, slots=answered_slots: grid.slot_of(moment) in slots,
                    ),
                )
            )

        latency_days: list[ServiceLatencyDay] = []
        for date, first_slot, last_slot in grid.days:
            latency_segments: list[ServiceLatencySegment] = []
            for slot in range(first_slot, last_slot + 1):
                values = sorted(latencies_by_slot.get((date, slot), []))
                latency_segments.append(
                    ServiceLatencySegment(
                        p50_ms=_percentile(values, 0.5) if values else None,
                        p80_ms=_percentile(values, 0.8) if values else None,
                        p95_ms=_percentile(values, 0.95) if values else None,
                        samples=len(values),
                    )
                )
            latency_days.append(
                ServiceLatencyDay(date=date, start_segment=first_slot, segments=latency_segments)
            )

        current_status = _current_status(
            surface_checks,
            windows,
            starts_by_surface,
            routing_model_id in deployed_models,
            now,
            client_answers.recent_by_model.get(routing_model_id, False),
        )
        models.append(
            ServiceUptimeModel(
                routing_model_id=routing_model_id,
                inference_service_ids=sorted(service_ids.get(routing_model_id, set())),
                current_status=current_status,
                current_status_label=CURRENT_STATUS_LABELS[current_status],
                uptime_percent=(
                    round(model_passed / model_counted * 100, 2) if model_counted else None
                ),
                average_latency_ms=(
                    round(latency_total / latency_count, 1) if latency_count else None
                ),
                max_context_tokens=deployed_models.get(routing_model_id),
                kv_cache_capacity_tokens=capacities.get(routing_model_id),
                surfaces=surfaces,
                latency_days=latency_days,
            )
        )

    last_check_by_model = {
        routing_model_id: max(
            check.checked_at
            for surface_check_list in surface_checks.values()
            for check in surface_check_list
        )
        for routing_model_id, surface_checks in checks_by_model.items()
    }
    models.sort(
        key=lambda model: (
            _CURRENT_STATUS_ORDER[model.current_status],
            # Among the models no longer deployed, the most recently checked first.
            -last_check_by_model[model.routing_model_id].timestamp()
            if model.current_status == "not_deployed"
            else 0,
            model.routing_model_id,
        )
    )
    return ServiceUptimeResponse(
        models=models,
        segment_minutes=segment_minutes,
        timezone=timezone,
        kv_cache_capacity_unavailable_reason=capacity_unavailable_reason,
        maintenance_unavailable_reason=operator_actions.unavailable_reason,
    )


@router.get("/events", **admin_ui(shared_with_agents()))
async def service_uptime_events(
    days: int = Query(
        default=30,
        ge=1,
        le=_MAX_WINDOW_DAYS,
        description=(
            f"Length of the window to search for smoke-test failures, in days, ending now: "
            f"1 to {_MAX_WINDOW_DAYS}, default 30. A failure is included when it last "
            f"occurred inside the window."
        ),
    ),
    database_session: AsyncSession = Depends(get_session),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> ServiceUptimeEventsResponse:
    """The ten most recent distinct failures in the window, newest first, each with its
    complete error message."""
    since = _window_start(days)
    rows = (
        await database_session.scalars(
            sa.select(SmokeTestFailureRow)
            .where(SmokeTestFailureRow.last_occurred_at >= since)
            .order_by(SmokeTestFailureRow.last_occurred_at.desc())
            .limit(_MAX_EVENTS)
        )
    ).all()
    return ServiceUptimeEventsResponse(
        events=[
            ServiceUptimeEvent(
                occurred_at=_as_utc_or_raise(row.occurred_at),
                last_occurred_at=_as_utc_or_raise(row.last_occurred_at),
                occurrence_count=row.occurrence_count,
                routing_model_id=row.routing_model_id,
                inference_service_id=row.inference_service_id,
                request_target=row.request_target,
                reason=row.reason,
                status_code=row.status_code,
                error_message=row.error_message,
            )
            for row in rows
        ]
    )


def _as_utc_or_raise(moment: datetime) -> datetime:
    converted = as_utc(moment)
    assert converted is not None, "a stored failure moment is NOT NULL"
    return converted
