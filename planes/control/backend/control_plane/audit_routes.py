"""The audit log's query API: the trail, filtered and newest-first."""

import uuid

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.audit import AUDIT_ACTIONS, AuditRecord, audit_records_of_rows
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

router = APIRouter(prefix="/api/v1/audit-log", tags=["audit log"])

#: The page's default and maximum page size: the trail is one row per
#: command, and an answer to "what happened" needs the newest few, not the
#: whole history in one response.
_DEFAULT_LIMIT = 25

#: The fields of a record only its investigation needs, most of a page's size: a short
#: row leaves them out (absent, never null).
_DETAIL_FIELDS = frozenset({"trigger", "parameters", "error_report_absent_reason"})
_MAXIMUM_LIMIT = 500


class AuditLogListRequest(BaseModel):
    """The trail's filters: every dimension the question in docs/architecture/audit-log.md needs.

    "Show me everything that touched node 487be2ba today, newest first,
    with who did it" is one request with ``inference_node_id`` and
    ``occurred_from`` set.
    """

    #: Strict, but a date-time or an id reaches this model as a JSON string (JSON has
    #: no other form for either), so each such field accepts its string form with
    #: ``strict=False``. tests/control_plane/test_route_contract.py holds every request
    #: body to that.
    model_config = ConfigDict(extra="forbid", strict=True)

    actor_user_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only records of actions by this user: a user id (UUID) as carried in the "
            "actor_user_id field of the records this operation returns. Omit for every "
            "actor."
        ),
    )
    actor_kind: str | None = Field(
        default=None,
        description=(
            "Only records by this kind of actor: 'user' for a human operator, 'system' for "
            "the control plane acting on its own. Omit for both."
        ),
    )
    trigger_kind: str | None = Field(
        default=None,
        description=(
            "Only records fired this way: 'api' (an HTTP API request, from a browser "
            "session or a script), 'mcp' (a tool call an agent made through the MCP "
            "endpoint, /mcp or /mcp/flat), 'grpc' (a message from an inference node), or "
            "'internal' (the control plane's own code). Omit for every kind."
        ),
    )
    action: str | None = Field(
        default=None,
        description=(
            "Only records of this action, one of the names returned by GET "
            "/api/v1/audit-log/list-actions. Omit for every action."
        ),
    )
    exclude_actions: list[str] = Field(
        default_factory=list,
        max_length=50,
        description=(
            "Leave out records of these actions. Pass ['request.refused'] to find what "
            "people and agents changed: refused requests can fill whole pages."
        ),
    )
    include_details: bool = Field(
        default=False,
        description=(
            "true: each record also carries trigger, parameters and "
            "error_report_absent_reason (long). false: these fields are absent."
        ),
    )
    inference_node_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only records that touched this inference node: its id (UUID) from GET "
            "/api/v1/inference-nodes/list. Omit for every inference node."
        ),
    )
    occurred_from: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only records that occurred at or after this moment (ISO 8601 date-time, "
            f"include the time zone). {RELATIVE_MOMENT_HINT} Omit for no lower bound."
        ),
    )
    occurred_until: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only records that occurred at or before this moment (ISO 8601 date-time, "
            f"include the time zone). {RELATIVE_MOMENT_HINT} Omit for no upper bound."
        ),
    )
    #: Any trigger kind's pointer value (a request id, a session id, a
    #: function name): the trail's follow-the-thread dimension.
    trigger_ref: str | None = Field(
        default=None,
        description=(
            "Only records whose trigger carries this value: a request id, a session id, or a "
            "function name, as seen in the trigger field of a returned record. Use it to "
            "follow one request or session through the trail."
        ),
    )
    audit_log_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only this one record: its audit_log_id (UUID), as carried by a record this "
            "operation returns or by a Status page timeline event. Omit for every record."
        ),
    )
    limit: int = Field(
        default=_DEFAULT_LIMIT,
        ge=1,
        le=_MAXIMUM_LIMIT,
        description=(
            f"Maximum number of records in this page, 1 to {_MAXIMUM_LIMIT}; defaults to "
            f"{_DEFAULT_LIMIT}."
        ),
    )
    cursor: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "The next_cursor value from the previous page's response, to fetch the "
            "records older than that page. Omit for the newest page; a cursor naming no "
            "record (for example one aged past retention) is refused with 422."
        ),
    )


class AuditLogListResponse(BaseModel):
    """Records newest-first, plus the cursor for the next page."""

    model_config = ConfigDict(extra="forbid", strict=True)

    records: list[AuditRecord]
    next_cursor: uuid.UUID | None = None


@router.post(
    "/list",
    response_model=AuditLogListResponse,
    response_model_exclude_unset=True,
    **admin_ui(replaced_for_agents("audit_log.search")),
)
async def list_audit_log(
    list_request: AuditLogListRequest,
    request: Request,
    _administrator: User = Depends(require_permission(Permission.AUDIT_LOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> AuditLogListResponse:
    """The audit trail, filtered, newest first: short rows, 25 a page; next_cursor is set
    when older ones exist. For one record in full, pass its audit_log_id together with
    include_details true.

    Admin-only: the trail names users; reading it is an admin capability.
    The filters compose (actor + node + time window + action + trigger
    kind), the cursor is the oldest record's id from the previous page, and
    the response carries the full record shape. A record of an action taken with a
    control plane API key names the key by id and by name, and one an agent took
    through the MCP endpoint carries the trigger kind 'mcp'.
    """
    query = select(ControlPlaneAuditLogRow).order_by(
        ControlPlaneAuditLogRow.occurred_at.desc()
    )
    if list_request.audit_log_id is not None:
        query = query.where(
            ControlPlaneAuditLogRow.audit_log_id == list_request.audit_log_id
        )
    if list_request.actor_user_id is not None:
        query = query.where(
            ControlPlaneAuditLogRow.actor_user_id == list_request.actor_user_id
        )
    if list_request.actor_kind is not None:
        query = query.where(
            ControlPlaneAuditLogRow.actor_kind == list_request.actor_kind
        )
    if list_request.trigger_kind is not None:
        query = query.where(
            ControlPlaneAuditLogRow.trigger_kind == list_request.trigger_kind
        )
    if list_request.action is not None:
        query = query.where(ControlPlaneAuditLogRow.action == list_request.action)
    if list_request.exclude_actions:
        query = query.where(
            ControlPlaneAuditLogRow.action.not_in(list_request.exclude_actions)
        )
    if list_request.inference_node_id is not None:
        query = query.where(
            ControlPlaneAuditLogRow.inference_node_id
            == list_request.inference_node_id
        )
    if list_request.occurred_from is not None:
        query = query.where(
            ControlPlaneAuditLogRow.occurred_at >= list_request.occurred_from
        )
    if list_request.occurred_until is not None:
        query = query.where(
            ControlPlaneAuditLogRow.occurred_at <= list_request.occurred_until
        )
    if list_request.trigger_ref is not None:
        # The pointer value lives inside the trigger JSON; the filter
        # matches any record whose trigger carries it (a request id, a
        # session id, a function name -- the thread you follow).
        query = query.where(
            ControlPlaneAuditLogRow.trigger.contains(list_request.trigger_ref)
        )
    if list_request.cursor is not None:
        # The cursor is the oldest record's id from the previous page; the
        # next page is everything older.
        cursor_row = await database_session.get(
            ControlPlaneAuditLogRow, list_request.cursor
        )
        if cursor_row is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"the cursor {list_request.cursor} names no audit record; "
                    "the page it came from may have aged past retention"
                ),
            )
        query = query.where(
            ControlPlaneAuditLogRow.occurred_at < cursor_row.occurred_at
        )

    rows = (
        (
            await database_session.execute(
                query.limit(list_request.limit + 1)
            )
        )
        .scalars()
        .all()
    )
    next_cursor = None
    if len(rows) > list_request.limit:
        rows = rows[: list_request.limit]
        next_cursor = rows[-1].audit_log_id

    records = await audit_records_of_rows(database_session, rows)
    if not list_request.include_details:
        # Built without the detail fields, so they are unset and the answer omits them.
        records = [
            AuditRecord(
                **{
                    name: getattr(record, name)
                    for name in AuditRecord.model_fields
                    if name not in _DETAIL_FIELDS
                }
            )
            for record in records
        ]
    return AuditLogListResponse(
        records=records,
        next_cursor=next_cursor,
    )


class AuditActionListResponse(BaseModel):
    """Every action the audit log records, sorted: the action filter's choices."""

    model_config = ConfigDict(extra="forbid", strict=True)

    actions: list[str]


@router.get("/list-actions", **admin_ui(shared_with_agents()))
async def list_audit_actions(
    _administrator: User = Depends(require_permission(Permission.AUDIT_LOG_READ)),
) -> AuditActionListResponse:
    """Every action the audit log records, from the closed vocabulary the writers
    are checked against -- so the filter offers exactly what can be found."""
    return AuditActionListResponse(actions=sorted(AUDIT_ACTIONS))
