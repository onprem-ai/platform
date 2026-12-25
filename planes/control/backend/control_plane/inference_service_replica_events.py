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

from fastapi import APIRouter, Depends
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import and_, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.models import ObservedInferenceServiceReplicaEventRow
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.schemas import User
from control_plane.stored_moments import as_utc

router = APIRouter(
    prefix="/api/v1/inference-services/replica-events", tags=["inference services"]
)

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The most events one answer carries; a longer history is read page by page.
LIST_MAXIMUM_PAGE_SIZE = 1000


class ListInferenceServiceReplicaEventsRequest(BaseModel):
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
        default=50,
        ge=1,
        le=LIST_MAXIMUM_PAGE_SIZE,
        description=(
            f"Maximum number of events to return, newest first: 1 to "
            f"{LIST_MAXIMUM_PAGE_SIZE}, default 50."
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


@router.post("/list", **shared_with_agents())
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
    query = select(ObservedInferenceServiceReplicaEventRow)
    if list_request.inference_service_replica_id is not None:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_service_replica_id
            == list_request.inference_service_replica_id
        )
    if list_request.inference_service_id is not None:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_service_id
            == list_request.inference_service_id
        )
    if list_request.inference_node_id is not None:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.inference_node_id
            == list_request.inference_node_id
        )
    if list_request.occurred_after is not None:
        query = query.where(
            ObservedInferenceServiceReplicaEventRow.occurred_at > list_request.occurred_after
        )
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
