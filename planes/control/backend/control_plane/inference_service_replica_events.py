"""``POST /api/v1/inference-services/replica-events/list``: what happened to replicas.

Every event an inference node reported for its replicas -- each phase change (READY to
STOPPING, STOPPING to STOPPED, STARTING to FAILED), each cancellation by a newer desired
state -- is stored in ``observed_inference_service_replica_events`` and kept after the
replica is removed. This route reads them back, filtered by replica, inference service,
inference node and time, so an investigation can tell when a replica stopped although
``inference-services/get`` no longer lists it.

A read only; the events are the inference nodes' reports and nothing here changes them.
"""

import uuid
from datetime import datetime

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import Select, and_, func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only, replaced_for_agents
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.models import ObservedInferenceServiceReplicaEventRow
from control_plane.permissions import Permission
from control_plane.replica_deploy_records import (
    NO_DEPLOY_RECORD,
    DeployedModel,
    deployed_models_of_replicas,
    services_deployed_as,
)
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.schemas import User
from control_plane.stored_moments import as_utc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

router = APIRouter(
    prefix="/api/v1/inference-services/replica-events", tags=["inference services"]
)

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The most events one answer carries; a longer history is read page by page.
LIST_MAXIMUM_PAGE_SIZE = 1000


class ReplicaEventFilters(BaseModel):
    """The filters every read of replica events shares."""

    model_config = _STRICT

    inference_service_replica_id: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "Only events of this replica: its id, as an entry of "
            "POST /api/v1/inference-services/get, an error report's "
            "involved_object_ids.inference_service_replica_id, or the "
            "X-Onprem-Ai-Inference-Service-Replica-Id header of an API gateway answer. "
            "A removed replica's events are kept. Omit for every replica."
        ),
    )
    inference_service_id: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "Only events of the replicas of this inference service, removed replicas "
            "included: its id from GET /api/v1/inference-services/list. An event that "
            "names no inference service (inference_service_id null: an events-lost event, "
            "which says the history of its inference node has a gap) is not matched; read "
            "those by inference_node_id. Omit for every inference service."
        ),
    )
    inference_node_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only events this inference node reported: its id (UUID) from GET "
            "/api/v1/inference-nodes/list. Omit for every inference node."
        ),
    )
    # Not strict: JSON carries a moment as an ISO 8601 string.
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only events that occurred strictly after this moment (ISO 8601 date-time "
            f"with its UTC offset). {RELATIVE_MOMENT_HINT} Omit for no lower bound."
        ),
    )


class ListInferenceServiceReplicaEventsRequest(ReplicaEventFilters):
    occurred_before: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only events that occurred before this moment (ISO 8601 date-time with its "
            "UTC offset). Paging cursor, with before_event_id: pass the occurred_at and the "
            "event_id of the last event of the previous page for the next page. Omit for "
            "the newest events."
        ),
    )
    before_event_id: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "Paging cursor, with occurred_before: the event_id of the last event of the "
            "previous page. Events at exactly occurred_before are then kept when their "
            "event_id sorts after this one, so a page that ends between events of the same "
            "moment skips none. Without it, occurred_before alone excludes its own moment."
        ),
    )
    page_size: int = Field(
        default=200,
        ge=1,
        le=LIST_MAXIMUM_PAGE_SIZE,
        description=(
            f"Maximum number of events to return, newest first: 1 to "
            f"{LIST_MAXIMUM_PAGE_SIZE}, default 200."
        ),
    )


class InferenceServiceReplicaEventView(BaseModel):
    """One thing that happened to one replica, as its inference node reported it."""

    model_config = _STRICT

    event_id: str
    occurred_at: datetime
    inference_node_id: str
    # Null when the event names no inference service: an ``events-lost`` event, or an
    # event stored before the service was recorded whose replica was already removed.
    inference_service_id: str | None
    # Empty on an ``events-lost`` event, which is about the inference node's reports.
    inference_service_replica_id: str
    # phase-changed, cancelled-by-newer-revision, events-lost.
    kind: str
    # InferenceServiceReplicaPhase enum names, as the replica's ``phase`` in
    # POST /api/v1/inference-services/get.
    phase_from: str
    phase_to: str
    # Why the replica failed; null when nothing failed.
    error: ErrorDetailView | None
    # The error report the inference node wrote for this event; null when it wrote none.
    error_report_id: str | None
    desired_state_revision: int
    # One id per attempt to bring the replica to its desired phase; the inference node's
    # log lines about the attempt carry it too.
    transition_id: str


class ListInferenceServiceReplicaEventsResponse(BaseModel):
    model_config = _STRICT

    inference_service_replica_events: list[InferenceServiceReplicaEventView]


def _view_of(row: ObservedInferenceServiceReplicaEventRow) -> InferenceServiceReplicaEventView:
    occurred_at = as_utc(row.occurred_at)
    assert occurred_at is not None, "occurred_at is NOT NULL"
    return InferenceServiceReplicaEventView(
        event_id=row.event_id,
        occurred_at=occurred_at,
        inference_node_id=str(row.inference_node_id),
        inference_service_id=row.inference_service_id,
        inference_service_replica_id=row.inference_service_replica_id,
        kind=row.kind,
        phase_from=row.phase_from,
        phase_to=row.phase_to,
        error=ErrorDetailView.model_validate(row.error) if row.error is not None else None,
        error_report_id=row.error_report_id,
        desired_state_revision=row.desired_state_revision,
        transition_id=row.transition_id,
    )


def _matching_events(filters: ReplicaEventFilters) -> Select[tuple[ObservedInferenceServiceReplicaEventRow]]:
    """The events the filters both reads share match, the upper bound in time aside: the
    list pages with it."""
    event = ObservedInferenceServiceReplicaEventRow
    query = select(event)
    if filters.inference_service_replica_id is not None:
        query = query.where(event.inference_service_replica_id == filters.inference_service_replica_id)
    if filters.inference_service_id is not None:
        query = query.where(event.inference_service_id == filters.inference_service_id)
    if filters.inference_node_id is not None:
        query = query.where(event.inference_node_id == filters.inference_node_id)
    if filters.occurred_after is not None:
        query = query.where(event.occurred_at > filters.occurred_after)
    return query


@router.post("/list", **replaced_for_agents("inference_services.replica_events_search"))
async def list_inference_service_replica_events(
    list_request: ListInferenceServiceReplicaEventsRequest,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ListInferenceServiceReplicaEventsResponse:
    """The events inference nodes reported for their replicas, newest first: every phase
    change (for example READY to STOPPING when a replica is removed) with its moment, its
    reason and its error report. Removed replicas' events are kept, so this answers when a
    replica stopped after inference-services/get no longer lists it. Only reads. Every
    filter given must match (they combine with AND); page with occurred_before and
    before_event_id. occurred_at is the moment on the inference node's clock. An
    events-lost event says the node could not keep some of its events: the history of
    that node has a gap there, which nothing recovers."""
    query = _matching_events(list_request)
    if list_request.occurred_before is not None:
        before = ObservedInferenceServiceReplicaEventRow.occurred_at < list_request.occurred_before
        if list_request.before_event_id is not None:
            # The order is (occurred_at descending, event_id ascending): the rest of the
            # previous page's last moment comes next.
            before = or_(
                before,
                and_(
                    ObservedInferenceServiceReplicaEventRow.occurred_at
                    == list_request.occurred_before,
                    ObservedInferenceServiceReplicaEventRow.event_id
                    > list_request.before_event_id,
                ),
            )
        query = query.where(before)
    rows = (
        await database_session.scalars(
            query.order_by(
                ObservedInferenceServiceReplicaEventRow.occurred_at.desc(),
                ObservedInferenceServiceReplicaEventRow.event_id,
            ).limit(list_request.page_size)
        )
    ).all()
    return ListInferenceServiceReplicaEventsResponse(
        inference_service_replica_events=[_view_of(row) for row in rows]
    )


#: What agents read (docs/proposals/mcp-and-api-reads.md, R3).
SEARCH_DEFAULT_LIMIT = 10
SEARCH_MAXIMUM_LIMIT = 100
SEARCH_MESSAGE_CHARACTERS = 230
_PHASE_PREFIX = "INFERENCE_SERVICE_REPLICA_PHASE_"


class SearchReplicaEventsRequest(ReplicaEventFilters):
    query: str | None = Field(
        default=None,
        min_length=1,
        max_length=200,
        description="Words in the model or deploy profile, all of them, e.g. 'qwen'.",
    )
    occurred_before: RequestMoment | None = Field(
        default=None, strict=False, description="Only before this moment (ISO 8601 with offset)."
    )
    phase_to: str | None = Field(
        default=None, max_length=64, description="Only changes to this phase, e.g. FAILED, READY, STOPPED."
    )
    limit: int = Field(
        default=SEARCH_DEFAULT_LIMIT, ge=1, le=SEARCH_MAXIMUM_LIMIT, description="Rows per page."
    )
    cursor: str | None = Field(
        default=None, max_length=64, description="next_cursor of the previous page."
    )


class ReplicaEventSearchRow(BaseModel):
    """One event under the full event's names (``error_code`` and ``error_message`` are
    ``error.code`` and ``error.message``), with the model its replica ran."""

    model_config = _STRICT

    occurred_at: datetime
    #: Both null when no audit record names the replica's deploy.
    routing_model_id: str | None
    deploy_profile_path: str | None
    inference_service_id: str | None
    inference_service_replica_id: str
    inference_node_id: str
    kind: str
    phase_from: str
    phase_to: str
    error_code: str | None
    error_message: str | None
    error_report_id: str | None


class SearchReplicaEventsResponse(BaseModel):
    model_config = _STRICT

    replica_events: list[ReplicaEventSearchRow]
    #: How many events match, on every page together.
    total: int
    next_cursor: str | None


def replica_event_search_row(
    event: InferenceServiceReplicaEventView, model: DeployedModel
) -> ReplicaEventSearchRow:
    message = event.error.message if event.error is not None else None
    if message is not None and len(message) > SEARCH_MESSAGE_CHARACTERS:
        message = f"{message[: SEARCH_MESSAGE_CHARACTERS - 1].rstrip()}…"
    return ReplicaEventSearchRow(
        **event.model_dump(include=set(ReplicaEventSearchRow.model_fields) & set(InferenceServiceReplicaEventView.model_fields)),
        routing_model_id=model.routing_model_id,
        deploy_profile_path=model.deploy_profile_path,
        error_code=event.error.code if event.error is not None else None,
        error_message=message,
    )


def _phase_name(phase: str) -> str:
    """The stored name of a phase, given with or without its prefix."""
    name = _PHASE_PREFIX + phase.strip().upper().removeprefix(_PHASE_PREFIX)
    known = [each for each in pb.InferenceServiceReplicaPhase.keys() if not each.endswith("_UNSPECIFIED")]
    if name not in known:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"No replica phase {phase!r}. Known: {', '.join(each.removeprefix(_PHASE_PREFIX) for each in known)}.",
        )
    return name


@router.post("/search", **agents_only())
async def search_replica_events(
    search_request: SearchReplicaEventsRequest,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_SERVICES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> SearchReplicaEventsResponse:
    """When replicas started, became ready, failed or stopped, removed replicas included:
    one short row per phase change, newest first, with the model, also of a removed one.

    total = all matches; more pages while next_cursor is set. kind events-lost: the node's
    history has a gap there. Why one failed: error_reports.detail with its error_report_id.
    The files it ran: deployed_profiles_get with its inference_service_replica_id.
    """
    event = ObservedInferenceServiceReplicaEventRow
    query = _matching_events(search_request)
    if search_request.query is not None:
        services = await services_deployed_as(database_session, search_request.query)
        query = query.where(event.inference_service_id.in_(services))
    if search_request.occurred_before is not None:
        query = query.where(event.occurred_at < search_request.occurred_before)
    if search_request.phase_to is not None:
        query = query.where(event.phase_to == _phase_name(search_request.phase_to))
    total = await database_session.scalar(select(func.count()).select_from(query.subquery())) or 0
    if search_request.cursor is not None:
        last = await database_session.get(event, search_request.cursor)
        if last is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=f"The cursor {search_request.cursor!r} names no replica event. Start again without a cursor.",
            )
        query = query.where(
            or_(
                event.occurred_at < last.occurred_at,
                and_(event.occurred_at == last.occurred_at, event.event_id > last.event_id),
            )
        )
    rows = (
        await database_session.scalars(
            query.order_by(event.occurred_at.desc(), event.event_id).limit(search_request.limit + 1)
        )
    ).all()
    page = rows[: search_request.limit]
    models = await deployed_models_of_replicas(
        database_session, {row.inference_service_replica_id for row in page}
    )
    return SearchReplicaEventsResponse(
        replica_events=[
            replica_event_search_row(
                _view_of(row), models.get(row.inference_service_replica_id, NO_DEPLOY_RECORD)
            )
            for row in page
        ],
        total=total,
        next_cursor=page[-1].event_id if len(rows) > len(page) else None,
    )
