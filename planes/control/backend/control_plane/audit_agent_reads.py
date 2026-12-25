"""The audit log reads made for agents (docs/proposals/mcp-and-api-reads.md, R3).

``search`` answers who changed what, in short rows: the records ``list`` answers the pages
and scripts, each with the deploy profile it deployed. ``detail`` answers one record in full.
"""

import uuid
from datetime import datetime
from typing import Literal

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import ColumnElement, String, and_, cast, func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only
from control_plane.audit import AuditRecord, AuditTarget, audit_records_of_rows
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.schemas import User

router = APIRouter(prefix="/api/v1/audit-log", tags=["audit log"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The action of a request the control plane refused: it changed nothing.
REFUSED_REQUEST_ACTION = "request.refused"

SEARCH_DEFAULT_LIMIT = 10
SEARCH_MAXIMUM_LIMIT = 100
SEARCH_REASON_CHARACTERS = 140
#: The targets a row carries; ``target_count`` says how many the record has.
SEARCH_TARGETS = 2


class AuditLogSearchRequest(BaseModel):
    model_config = _STRICT

    query: str | None = Field(
        default=None,
        max_length=200,
        description=(
            "Words in the action, model, deploy profile, target or reason, all of them, "
            "e.g. 'deploy qwen'."
        ),
    )
    action: str | None = Field(
        default=None, description="One action, e.g. inference-service.deploy (all: list_actions)."
    )
    outcome: Literal["succeeded", "refused", "failed"] | None = Field(
        default=None, description="Omit for all."
    )
    actor_username: str | None = Field(default=None, description="Only this user's actions.")
    routing_model_id: str | None = Field(default=None, description="Only this model's.")
    inference_node_id: uuid.UUID | None = Field(
        default=None, strict=False, description="Only this inference node's."
    )
    target_id: str | None = Field(
        default=None,
        min_length=8,
        max_length=128,
        description="Only records that touched this id: an inference service, replica or key.",
    )
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=f"{RELATIVE_MOMENT_HINT} Only after this moment (ISO 8601 with offset).",
    )
    occurred_before: RequestMoment | None = Field(
        default=None, strict=False, description="Only before this moment (ISO 8601 with offset)."
    )
    include_refused_requests: bool = Field(
        default=False,
        description="true: also requests that were refused before they changed anything.",
    )
    limit: int = Field(
        default=SEARCH_DEFAULT_LIMIT, ge=1, le=SEARCH_MAXIMUM_LIMIT, description="Rows per page."
    )
    cursor: uuid.UUID | None = Field(
        default=None, strict=False, description="next_cursor of the previous page."
    )


class AuditLogSearchRow(BaseModel):
    """One record under the full record's names; ``deploy_profile_path`` is the one in its
    parameters."""

    model_config = _STRICT

    audit_log_id: uuid.UUID
    occurred_at: datetime
    action: str
    outcome: str
    outcome_reason: str | None
    actor_kind: str
    actor_username: str | None
    actor_control_plane_api_key_name: str | None
    trigger_kind: str
    client_ip: str | None
    routing_model_id: str | None
    deploy_profile_path: str | None
    inference_node_id: uuid.UUID | None
    targets: list[AuditTarget]
    target_count: int
    error_report_id: str | None


class AuditLogSearchResponse(BaseModel):
    model_config = _STRICT

    records: list[AuditLogSearchRow]
    #: How many records match, on every page together.
    total: int
    #: Refused requests that match too and are not in ``records`` or ``total``.
    refused_requests_left_out: int
    next_cursor: uuid.UUID | None


def audit_log_search_row(record: AuditRecord) -> AuditLogSearchRow:
    reason = record.outcome_reason
    if reason is not None and len(reason) > SEARCH_REASON_CHARACTERS:
        reason = f"{reason[: SEARCH_REASON_CHARACTERS - 1].rstrip()}…"
    path = (record.parameters or {}).get("deploy_profile_path")
    same = set(AuditLogSearchRow.model_fields) & set(AuditRecord.model_fields)
    facts = {name: getattr(record, name) for name in same}
    return AuditLogSearchRow(
        **facts
        | {
            "outcome_reason": reason,
            "targets": record.targets[:SEARCH_TARGETS],
            "target_count": len(record.targets),
            "deploy_profile_path": path if isinstance(path, str) else None,
        }
    )


def _matching(search_request: AuditLogSearchRequest) -> list[ColumnElement[bool]]:
    record = ControlPlaneAuditLogRow
    matching: list[ColumnElement[bool]] = []
    for word in (search_request.query or "").split():
        matching.append(
            or_(
                *(
                    cast(column, String).icontains(word, autoescape=True)
                    for column in (
                        record.action,
                        record.routing_model_id,
                        record.outcome_reason,
                        record.targets,
                        record.parameters,
                    )
                )
            )
        )
    for column, wanted in (
        (record.action, search_request.action),
        (record.outcome, search_request.outcome),
        (record.actor_username, search_request.actor_username),
        (record.routing_model_id, search_request.routing_model_id),
        (record.inference_node_id, search_request.inference_node_id),
    ):
        if wanted is not None:
            matching.append(column == wanted)
    if search_request.target_id is not None:
        matching.append(
            cast(record.targets, String).contains(search_request.target_id, autoescape=True)
        )
    if search_request.occurred_after is not None:
        matching.append(record.occurred_at > search_request.occurred_after)
    if search_request.occurred_before is not None:
        matching.append(record.occurred_at < search_request.occurred_before)
    return matching


@router.post("/search", **agents_only())
async def search_audit_log(
    search_request: AuditLogSearchRequest,
    _administrator: User = Depends(require_permission(Permission.AUDIT_LOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> AuditLogSearchResponse:
    """Who changed what and when (deploy, undeploy, restart, keys, settings), and with which
    deploy profile, removed models included: one short row per action, newest first.

    total = all matches; more pages while next_cursor is set. Refused requests changed
    nothing: only counted, unless include_refused_requests. One record in full: detail.
    """
    record = ControlPlaneAuditLogRow
    matching = _matching(search_request)
    refused = record.action == REFUSED_REQUEST_ACTION
    left_out = 0
    if not search_request.include_refused_requests and search_request.action is None:
        left_out = (
            await database_session.scalar(select(func.count()).where(*matching, refused)) or 0
        )
        matching.append(~refused)
    total = await database_session.scalar(select(func.count(record.audit_log_id)).where(*matching))
    query = select(record).where(*matching)
    if search_request.cursor is not None:
        last = await database_session.get(record, search_request.cursor)
        if last is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The cursor {search_request.cursor} names no audit record. "
                    "Start again without a cursor."
                ),
            )
        query = query.where(
            or_(
                record.occurred_at < last.occurred_at,
                and_(
                    record.occurred_at == last.occurred_at,
                    record.audit_log_id > last.audit_log_id,
                ),
            )
        )
    rows = (
        await database_session.scalars(
            query.order_by(record.occurred_at.desc(), record.audit_log_id).limit(
                search_request.limit + 1
            )
        )
    ).all()
    page = rows[: search_request.limit]
    return AuditLogSearchResponse(
        records=[
            audit_log_search_row(each)
            for each in await audit_records_of_rows(database_session, page)
        ],
        total=total or 0,
        refused_requests_left_out=left_out,
        next_cursor=page[-1].audit_log_id if len(rows) > len(page) else None,
    )


class AuditLogDetailRequest(BaseModel):
    model_config = _STRICT

    audit_log_id: uuid.UUID = Field(strict=False, description="From search.")


@router.post("/detail", **agents_only())
async def audit_log_detail(
    detail_request: AuditLogDetailRequest,
    _administrator: User = Depends(require_permission(Permission.AUDIT_LOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> AuditRecord:
    """One audit record in full: the action's parameters, every target, what triggered it."""
    row = await database_session.get(ControlPlaneAuditLogRow, detail_request.audit_log_id)
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No audit record {detail_request.audit_log_id}. Find one with search.",
        )
    return (await audit_records_of_rows(database_session, [row]))[0]


__all__ = ["audit_log_search_row", "router"]
