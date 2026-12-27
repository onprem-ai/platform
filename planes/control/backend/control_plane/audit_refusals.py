"""Refused operator commands leave an audit record linked to their error report.

A command route declares the audit action it records with ``audited(...)`` in its
decorator. The route itself audits only what succeeded: its refusals are raised as
409s, and the refusal's transaction rolls back. The one exception handler that turns
every 409 into an error report (``control_plane.error_reports.http``) then calls
``record_refused_command`` here, which writes the audit record of the refused attempt
in its own transaction, with the id of the error report it just wrote. The toast, the
/audit row and the report page therefore name the same report, and nothing is matched
afterwards by time.

The order matters, and it is resilient in both directions:
- the error report is started first, so the audit record can carry its id;
- the audit record is written whatever became of the report: a report that could not
  be started leaves the record with no link (NULL), never an invented one;
- a failure to write the audit record is logged with its complete reason and never
  turns the 409 into a 500: the operator still receives the refusal.
"""

import json
import logging
import uuid
from typing import Any

import sqlalchemy as sa
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from starlette.requests import Request

from control_plane.audit import (
    AUDIT_ACTIONS,
    Actor,
    AuditTarget,
    AuditTrigger,
    SystemActor,
    UserActor,
    record_audit,
)
from control_plane.request_identity import authenticated_identity, source_address_of
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    UserRow,
)

logger = logging.getLogger("uvicorn.error")

#: The route metadata key the action is declared under.
AUDIT_ACTION_KEY = "x-audit-action"

#: Request body keys that name what the command was about, and the audit target kind
#: each becomes. The same ids the route's own success record names.
_TARGET_KINDS_BY_BODY_KEY = {
    "inference_service_id": "inference-service",
    "inference_service_replica_id": "inference-service-replica",
    "model_weights_cache_key": "model-weight",
    "model_image_id": "model-image",
    "api_gateway_key_id": "api-gateway-key",
    "control_plane_api_key_id": "control-plane-api-key",
    "user_id": "user",
    "env_file_id": "env-file",
    "env_file_version_id": "env-file-version",
}

#: Request body keys that name several of one thing, and the key each id is filed under.
_LIST_BODY_KEYS = {
    "inference_service_replica_ids": "inference_service_replica_id",
    "leave_behind_inference_node_ids": "inference_node_id",
}


def audited(action: str) -> dict[str, Any]:
    """The decorator argument that declares a route's audit action.

    ``@router.post("/deploy", **audited("inference-service.deploy"))``. The action must
    be in the closed vocabulary; an unknown one fails at import, where the mistake is
    made, rather than at the first refusal.
    """
    if action not in AUDIT_ACTIONS:
        raise ValueError(f"{action!r} is not an audit action (control_plane.audit.AUDIT_ACTIONS)")
    return {"openapi_extra": {AUDIT_ACTION_KEY: action}}


def audit_ids_of(request: Request, body_bytes: bytes) -> dict[str, list[str]]:
    """The ids a refused command named, one or several per key: its path parameters and
    the body keys an audit target is made of. ``body_bytes`` is the body the capture middleware buffered; a
    body that is not JSON (or was truncated) names nothing beyond the path."""
    ids = {name: [str(value)] for name, value in (request.scope.get("path_params") or {}).items()}
    if not body_bytes:
        return ids
    try:
        body = json.loads(body_bytes.decode("utf-8", errors="replace"))
    except ValueError:
        return ids
    if not isinstance(body, dict):
        return ids
    for key in ("inference_node_id", *_TARGET_KINDS_BY_BODY_KEY):
        value = body.get(key)
        if isinstance(value, (str, int)) and str(value):
            ids.setdefault(key, [str(value)])
    for list_key, key in _LIST_BODY_KEYS.items():
        values = body.get(list_key)
        if isinstance(values, list):
            named = [value for value in values if isinstance(value, str) and value]
            if named:
                ids.setdefault(key, list(dict.fromkeys(named)))
    return ids


def audit_action_of(request: Request) -> str | None:
    """The audit action the matched route declared, or None when it declared none."""
    route = request.scope.get("route")
    extra = getattr(route, "openapi_extra", None) or {}
    action = extra.get(AUDIT_ACTION_KEY)
    return action if isinstance(action, str) else None


async def _actor_of(
    database_session: AsyncSession, request: Request
) -> Actor:
    """The account that was refused, by its real name, and the control plane API key
    it used when it used one.

    An audit record names a user by id and by name, both real: a session whose user
    row cannot be read yields the control plane as actor rather than an id stored where
    a name belongs (the no-invented-values rule). The request itself -- and so the
    session's user id -- is in the error report.
    """
    identity = authenticated_identity(request.scope)
    if identity is not None:
        user_id, username, control_plane_api_key_id = identity
        return UserActor(
            actor_user_id=uuid.UUID(user_id),
            actor_username=username,
            actor_control_plane_api_key_id=(
                uuid.UUID(control_plane_api_key_id) if control_plane_api_key_id else None
            ),
        )
    session = request.scope.get("session") or {}
    raw_user_id = session.get("user_id")
    if not raw_user_id:
        return SystemActor()
    try:
        user_id = uuid.UUID(str(raw_user_id))
    except ValueError:
        return SystemActor()
    row = await database_session.get(UserRow, user_id)
    if row is None:
        return SystemActor()
    return UserActor(actor_user_id=row.user_id, actor_username=row.username)


async def _routing_model_of(
    database_session: AsyncSession, involved_object_ids: dict[str, list[str]]
) -> str | None:
    """The routing model of the inference service the refused command named, directly
    or through its replicas; None when it named neither, the service is gone, or the
    replicas belong to several models.

    A refused deploy names no service yet (none was created), so its record carries no
    model: the deploy request's profile is in the error report, and nothing is guessed.
    A replica being removed still names its service: the refusal is about it.
    """
    inference_service_ids = list(involved_object_ids.get("inference_service_id", []))
    replica_ids = involved_object_ids.get("inference_service_replica_id", [])
    if not inference_service_ids and replica_ids:
        inference_service_ids = list(
            (
                await database_session.scalars(
                    sa.select(DesiredInferenceServiceReplicaRow.inference_service_id)
                    .where(
                        DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(
                            replica_ids
                        )
                    )
                    .distinct()
                )
            ).all()
        )
    if not inference_service_ids:
        return None
    routing_model_ids = (
        await database_session.scalars(
            sa.select(DesiredInferenceServiceRow.routing_model_id)
            .where(DesiredInferenceServiceRow.inference_service_id.in_(inference_service_ids))
            .distinct()
        )
    ).all()
    return routing_model_ids[0] if len(routing_model_ids) == 1 else None


def _targets_and_node(
    involved_object_ids: dict[str, list[str]],
) -> tuple[list[AuditTarget], uuid.UUID | None]:
    targets = [
        AuditTarget(kind=kind, id=object_id)
        for key, kind in _TARGET_KINDS_BY_BODY_KEY.items()
        for object_id in involved_object_ids.get(key, [])
        if object_id
    ]
    inference_node_id: uuid.UUID | None = None
    raw_node_id = next(iter(involved_object_ids.get("inference_node_id", [])), None)
    if raw_node_id:
        try:
            inference_node_id = uuid.UUID(raw_node_id)
        except ValueError:
            # The request named no valid node; the record names none rather than a
            # guess. The request itself is in the error report.
            inference_node_id = None
        else:
            targets.insert(0, AuditTarget(kind="inference-node", id=raw_node_id))
    return targets, inference_node_id


async def record_refused_command(
    database_sessions: async_sessionmaker[AsyncSession],
    request: Request,
    *,
    action: str,
    refusal: str,
    error_report_id: str | None,
    involved_object_ids: dict[str, list[str]],
    outcome: str = "refused",
) -> None:
    """Write the audit record of one refused (409) or failed (5xx) command, linked to
    its error report.

    Never raises: the refusal must reach the operator whatever happens here, and a
    record that could not be written is logged with the complete reason.
    """
    try:
        targets, inference_node_id = _targets_and_node(involved_object_ids)
        async with database_sessions() as database_session:
            actor = await _actor_of(database_session, request)
            routing_model_id = await _routing_model_of(database_session, involved_object_ids)
            await record_audit(
                database_session,
                action=action,
                trigger=AuditTrigger(
                    kind="api",
                    context={
                        "method": request.method,
                        "route": request.url.path,
                        # A route that sent a command under its own request id
                        # (an inference node maintenance command) names it, so
                        # the node's record and this one join.
                        "request_id": getattr(request.state, "audit_request_id", None)
                        or str(uuid.uuid4()),
                    },
                ),
                actor=actor,
                client_ip=source_address_of(request),
                inference_node_id=inference_node_id,
                routing_model_id=routing_model_id,
                targets=targets,
                outcome=outcome,
                outcome_reason=refusal,
                error_report_id=error_report_id,
            )
            await database_session.commit()
    except Exception as audit_exc:
        logger.exception(
            "The refused %s (%s %s) could not be recorded in the audit log (%s): %s; the "
            "operator still receives the refusal, and error report %s holds the attempt",
            action,
            request.method,
            request.url.path,
            type(audit_exc).__name__,
            audit_exc,
            error_report_id,
        )
