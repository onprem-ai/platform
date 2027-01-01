"""The control plane's audit recorder: every mutating command leaves a record.

One recorder, four trigger kinds (api, mcp, grpc, internal), one
closed action vocabulary. The disciplines
docs/architecture/audit-log.md describes:

- **Same-transaction on success**: the audit INSERT joins the endpoint's
  existing database session; the action and its record commit together or
  not at all.
- **Own-transaction on refusal**: a refused command's transaction rolls
  back (the refusal is the point), so the recorder commits the refusal
  record in its own short transaction before the refusal reaches the
  caller. The attempt survives even though nothing changed.
- **The closed vocabulary**: every action is a member of the enum; an
  unknown value fails the write loudly, so a new action is added to the
  vocabulary in the change that introduces it.
- **Written once**: a record is inserted and never updated or deleted. The
  database enforces it: triggers refuse every UPDATE, DELETE and TRUNCATE of
  the table (migration 0090). The table's owner could drop them; an
  insert-only role for the control plane and an off-host copy are the
  stronger answers. We do not chain record hashes: anyone
  who can write the table can recompute the chain, and every write would have
  to read the latest hash first, which forks the chain under concurrent
  writers.
- **Credential-named fields dropped, not redacted**: a redacted password
  field still confirms the field existed; an absent one says nothing.
"""

import json
import logging
import uuid
from collections.abc import Sequence
from datetime import UTC, datetime
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, model_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow
from control_plane.request_identity import came_through_mcp_endpoint
from control_plane.smoke_test_failures import (
    OPERATOR_MESSAGE_MAX_CHARACTERS,
    bounded_error_message,
)
from control_plane.schemas import User

logger = logging.getLogger("uvicorn.error")

#: The closed action vocabulary. Adding a value is a deliberate code change
#: -- that is the point: the audited actions correlate to the state machines
#: they drive. Where a command-oriented route already names the action, the
#: enum reuses that name (one concept, one name).
AUDIT_ACTIONS = frozenset({
    "inference-service.deploy",
    "inference-service.set-replicas",
    "inference-service.redeploy-renamed-model-weights",
    "inference-service.undeploy",
    "inference-service.redeploy",
    "model-catalog.commit-files",
    "model-catalog.create-draft",
    "model-catalog.publish-draft",
    "model-catalog.discard-draft",
    "deploy-profile.duplicate",
    "deploy-profile.save-running",
    "inference-service-replica.restart",
    "inference-service-replica.undeploy",
    "inference-service-replica.start-benchmark",
    "inference-service-replica.cancel-benchmark",
    "model-weight.request-download",
    "cached-file-set.remove",
    "cached-file-set.retry",
    "cached-file-set.pause",
    "cached-file-set.resume",
    "model-image.remove",
    "disk-usage.prune",
    "deploy-profile-artifacts.remove",
    "model-image.retry",
    "model-image.pause",
    "model-image.resume",
    "inference-node.set-administrative-state",
    "inference-node.create-join-token",
    "inference-node.set-nickname",
    "inference-node.change-cached-file-set-directory",
    "inference-node.restart",
    "inference-node.start-maintenance",
    "inference-node.end-maintenance",
    "api-gateway-key.create",
    "api-gateway-key.revoke",
    "api-gateway-key.regenerate",
    "api-gateway-key.reveal-secret",
    "control-plane-api-key.create",
    "control-plane-api-key.revoke",
    "control-plane-api-key.reveal-key",
    "user.deactivate",
    "user.reactivate",
    "user.add-role",
    "user.remove-role",
    "user.set-password",
    "user.change-own-password",
    "model-weight-provider.update-signing-policy",
    "model-weight-provider.set-access-token",
    "model-weight-provider.clear-access-token",
    "env-file.create",
    "env-file.create-version",
    "env-file.rename",
    "env-file.reveal",
    "env-file.delete-version",
    "settings.error-reports.update",
    "settings.beta-features.update",
    "settings.inference-node-endpoints.finish-change",
    "settings.network-settings.change",
    "settings.test-request-failures.update",
    "settings.replica-benchmark.update",
    "settings.replica-removal.update",
    "settings.automatic-disk-cleanup.update",
    "settings.api-gateway-retries.update",
    "settings.api-gateway-streaming.update",
    "settings.single-sign-on.update",
    "settings.error-trace-policy.update",
    "alerts.acknowledge",
    "alerts.silence",
    "alerts.end-silence",
    "alert-notifications.config.update",
    "alert-notifications.templates.update",
    "alert-notifications.secrets.reveal",
    "alert-notifications.secrets.update",
    "alert-notifications.send-test-notification",
    "certificate.rotate-root",
    "certificate.upload",
    "certificate.set-source",
    "certificate.set-additional-names",
    "certificate.set-minimum-tls-version",
    "control-plane.request-software-update",
    "auth.login",
    "auth.login-failed",
    "auth.recovery-link-issued",
    "auth.recovery-set-password",
    "auth.logout",
    "request.refused",
    "desired-state.revision-built",
})

#: Credential-shaped field names dropped entirely from parameters -- never
#: redacted in place, because a redacted field still confirms the field
#: existed and invites probing.
_CREDENTIAL_FIELD_NAMES = frozenset({
    "password", "secret", "token", "key", "license_key", "session_secret",
    "api_key", "secret_value", "bearer", "authorization", "credential",
    # Agent access by confirmation (control_plane.agent_access): the second half of a
    # two-part key, the digest of its first half, and the ticket.
    "key_second_half", "agent_key_half_digest", "agent_access_ticket",
})

#: The parameters snapshot's bound, mirroring the node's detail limits.
_PARAMETERS_MAXIMUM_BYTES = 16 * 1024

#: The truncation marker, mirroring the node's detail limits.
_TRUNCATION_MARKER = "…(truncated)"

#: The maximum number of targets a single record carries (a sanity bound;
#: no command touches more than a handful).
_TARGETS_MAXIMUM = 32


class UserActor(BaseModel):
    """An account acting: a person, or a service account through one of its keys.

    ``actor_control_plane_api_key_id`` names the control plane API key the action was
    taken with; None for a browser session. Build it from the request's ``User`` with
    ``UserActor.of(user)``, which carries the key along."""

    model_config = ConfigDict(extra="forbid", strict=True)

    actor_kind: Literal["user"] = "user"
    actor_user_id: uuid.UUID
    actor_username: str
    actor_control_plane_api_key_id: uuid.UUID | None = None

    @classmethod
    def of(cls, user: User) -> "UserActor":
        """The actor of a request: its account, and its key when a key authenticated it."""
        return cls(
            actor_user_id=user.user_id,
            actor_username=user.username,
            actor_control_plane_api_key_id=user.control_plane_api_key_id,
        )


class SystemActor(BaseModel):
    """The control plane acting autonomously.

    The seeded system user, when it acted, carries its real id and name --
    they join to the users table. The control plane itself acting
    with no specific user carries neither: both are NULL, never an
    invented sentinel string. The validator pins the invariant: the
    username is present exactly when the user id is.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    actor_kind: Literal["system"] = "system"
    actor_user_id: uuid.UUID | None = None
    actor_username: str | None = None

    @model_validator(mode="after")
    def username_present_iff_user_id_present(self) -> "SystemActor":
        if (self.actor_user_id is None) != (self.actor_username is None):
            raise ValueError(
                "a system actor carries its username exactly when it "
                "carries its user id: a system user has both, the control "
                "plane itself has neither"
            )
        return self


#: The actor of an audit record: a human operator or the control plane.
Actor = UserActor | SystemActor


class AuditTrigger(BaseModel):
    """What fired the action: the how-and-where, kept out of the action name."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # 'api' | 'mcp' | 'grpc' | 'internal' (the table's ck_audit_log_trigger_kind).
    # A writer names 'api' for an HTTP request; ``record_audit`` stores 'mcp' in its
    # place when the request is a tool call an agent made through the MCP endpoint.
    kind: str
    # The kind's context, shaped per kind:
    #   api: {"method", "route", "request_id"}
    #   mcp: as api; the route is the one the tool call ran
    #   grpc: {"service", "session_id"}
    #   internal: {"function"}
    context: dict[str, str]


class AuditTarget(BaseModel):
    """One thing the action touched."""

    model_config = ConfigDict(extra="forbid", strict=True)

    kind: str  # 'model-weight', 'inference-service', 'desired-state-revision', ...
    id: str


class AuditRecord(BaseModel):
    """One audit record in the shape the query API answers with."""

    model_config = ConfigDict(extra="forbid", strict=True)

    audit_log_id: uuid.UUID
    occurred_at: datetime
    actor_kind: str
    actor_user_id: uuid.UUID | None = None
    actor_username: str | None = None
    # The control plane API key the action was taken with; None for a browser session
    # and for the control plane acting on its own.
    actor_control_plane_api_key_id: uuid.UUID | None = None
    # That key's name, read from the key's own record when the audit log is listed, so
    # a reader need not look the key up. None exactly when no key is named, and in the
    # record ``record_audit`` returns, which does not read the key.
    actor_control_plane_api_key_name: str | None = None
    client_ip: str | None = None
    action: str
    # 'api' | 'mcp' | 'grpc' | 'internal'. 'mcp' is an action an agent took through the
    # MCP endpoint (/mcp, /mcp/flat); 'api' is every other HTTP request, a browser
    # session's and a script's alike.
    trigger_kind: str
    # Left out of the short rows ``audit-log/list`` answers by default.
    trigger: dict[str, str] | None = None
    inference_node_id: uuid.UUID | None = None
    # The routing model a deploy, restart, or undeploy touched; None for other actions.
    routing_model_id: str | None = None
    targets: list[AuditTarget]
    parameters: dict[str, Any] | None = None
    outcome: str
    outcome_reason: str | None = None
    # The error report written for this attempt; None when none was (see the column).
    error_report_id: str | None = None
    # Why a record carries no error report, in an operator's words; None when it carries
    # one. The /audit page shows it where the link would be.
    error_report_absent_reason: str | None = None


def _canonical_json(value: Any) -> str:
    """JSON with sorted keys and no whitespace: the same value always
    serializes to the same bytes, so the parameters bound is measured the
    same way every time."""
    return json.dumps(value, sort_keys=True, separators=(",", ":"))


def _redact_parameters(parameters: dict[str, Any] | None) -> dict[str, Any] | None:
    """Drop credential-shaped fields entirely and bound the snapshot.

    A redacted password field still confirms the field existed; an absent
    one says nothing. The 16 KiB bound keeps the trail from becoming a data
    leak or a DoS vector.
    """
    if parameters is None:
        return None
    redacted = _redact_value(parameters)
    serialized = _canonical_json(redacted)
    if len(serialized.encode()) > _PARAMETERS_MAXIMUM_BYTES:
        # The bound: truncate the serialization, not the structure, and
        # carry the marker so a reader knows the bound fired.
        return {"_truncated": serialized[:_PARAMETERS_MAXIMUM_BYTES] + _TRUNCATION_MARKER}
    return redacted


def _redact_value(value: Any) -> Any:
    """One value, credential-shaped fields dropped at every depth."""
    if isinstance(value, dict):
        return {
            key: _redact_value(nested)
            for key, nested in value.items()
            if key.lower() not in _CREDENTIAL_FIELD_NAMES
        }
    if isinstance(value, list):
        return [_redact_value(item) for item in value]
    return value


def stored_trigger_kind(trigger: AuditTrigger) -> str:
    """The trigger kind a record is stored with: ``mcp`` in place of ``api`` when this
    task runs a tool call an agent made through the MCP endpoint, the trigger's own
    kind otherwise.

    The route behind a tool is the route a page or a script calls, and it names its
    trigger ``api``; whether an agent called it through the MCP endpoint is a fact of
    the request, known here (``request_identity.came_through_mcp_endpoint``). The
    built-in DevOps agent's tool calls never pass the endpoint and stay ``api``. A
    ``grpc`` or ``internal`` trigger is never changed."""
    if trigger.kind == "api" and came_through_mcp_endpoint():
        return "mcp"
    return trigger.kind


def _bound_targets(targets: list[AuditTarget]) -> list[dict[str, str]]:
    """The targets as the row carries them, bounded to the sanity limit."""
    if len(targets) > _TARGETS_MAXIMUM:
        logger.warning(
            "An audit record carried %d targets, more than the %d bound; the "
            "first %d are kept and the rest are dropped",
            len(targets), _TARGETS_MAXIMUM, _TARGETS_MAXIMUM,
        )
        targets = targets[:_TARGETS_MAXIMUM]
    return [target.model_dump() for target in targets]


async def record_audit(
    database_session: AsyncSession,
    *,
    action: str,
    trigger: AuditTrigger,
    actor: Actor,
    client_ip: str | None = None,
    inference_node_id: uuid.UUID | None = None,
    routing_model_id: str | None = None,
    targets: list[AuditTarget] | None = None,
    parameters: dict[str, Any] | None = None,
    outcome: str,
    outcome_reason: str | None = None,
    error_report_id: str | None = None,
) -> AuditRecord:
    """Write one audit record, joining the caller's transaction.

    On success the caller commits; on refusal the caller rolls back, so the
    refusal path calls this with its own short session (the recorder cannot
    know which it is, and must not). An audit write failure fails the
    action loudly: the error propagates, never a silent gap in the trail.

    Every record passes through here, so this is the one place the ``mcp`` trigger
    kind is decided: a trigger a writer named ``api`` is stored as ``mcp`` when the
    action is a tool call an agent made through the MCP endpoint
    (``stored_trigger_kind``). No writer decides it for itself, except the error trace
    policy for a refusal at the endpoint's own gate, where no tool call runs yet.
    """
    if action not in AUDIT_ACTIONS:
        raise ValueError(
            f"the audit action {action!r} is not in the closed vocabulary; "
            "adding a value is a deliberate code change in the change that "
            "introduces it"
        )
    if outcome not in ("succeeded", "refused", "failed"):
        raise ValueError(
            f"the audit outcome {outcome!r} is not 'succeeded', 'refused', or 'failed'"
        )

    occurred_at = datetime.now(UTC)
    audit_log_id = uuid.uuid4()
    trigger_kind = stored_trigger_kind(trigger)
    actor_control_plane_api_key_id = (
        actor.actor_control_plane_api_key_id if isinstance(actor, UserActor) else None
    )

    trigger_dict = trigger.model_dump()["context"]
    redacted_parameters = _redact_parameters(parameters)
    # Cropped, never refused: the record keeps the reason's beginning and end.
    if outcome_reason is not None:
        outcome_reason = bounded_error_message(outcome_reason, OPERATOR_MESSAGE_MAX_CHARACTERS)
    targets_list = _bound_targets(targets or [])

    row = ControlPlaneAuditLogRow(
        audit_log_id=audit_log_id,
        occurred_at=occurred_at,
        actor_kind=actor.actor_kind,
        actor_user_id=actor.actor_user_id,
        actor_username=actor.actor_username,
        actor_control_plane_api_key_id=actor_control_plane_api_key_id,
        client_ip=client_ip,
        action=action,
        trigger_kind=trigger_kind,
        trigger=trigger_dict,
        inference_node_id=inference_node_id,
        routing_model_id=routing_model_id,
        targets=targets_list,
        parameters=redacted_parameters,
        outcome=outcome,
        outcome_reason=outcome_reason,
        error_report_id=error_report_id,
    )
    database_session.add(row)

    return AuditRecord(
        audit_log_id=audit_log_id,
        occurred_at=occurred_at,
        actor_kind=actor.actor_kind,
        actor_user_id=actor.actor_user_id,
        actor_username=actor.actor_username or "",
        actor_control_plane_api_key_id=actor_control_plane_api_key_id,
        client_ip=client_ip,
        action=action,
        trigger_kind=trigger_kind,
        trigger=trigger_dict,
        inference_node_id=inference_node_id,
        routing_model_id=routing_model_id,
        targets=targets or [],
        parameters=redacted_parameters,
        outcome=outcome,
        outcome_reason=outcome_reason,
        error_report_id=error_report_id,
    )


async def record_refusal(
    session_factory: async_sessionmaker[AsyncSession],
    **kwargs: Any,
) -> AuditRecord:
    """Write one audit record in its own short transaction.

    The refusal path: the endpoint's transaction is rolling back (the
    refusal is the point), so the record must survive in its own commit.
    The attempt is a fact even though nothing changed.
    """
    async with session_factory() as session:
        record = await record_audit(session, outcome="refused", **kwargs)
        await session.commit()
    return record


def _error_report_absent_reason(row: ControlPlaneAuditLogRow) -> str | None:
    """Why a record links no error report, or None when it links one."""
    if row.error_report_id is not None:
        return None
    if row.outcome == "succeeded":
        return "The command succeeded; no error report is written for a success."
    return (
        "No error report is linked: this refusal wrote none (a check of the operator's own "
        "input), the report could not be written, or the record predates linked reports."
    )


def audit_record_of_row(
    row: ControlPlaneAuditLogRow, actor_control_plane_api_key_name: str | None = None
) -> AuditRecord:
    """The row as the query API answers with it. ``actor_control_plane_api_key_name``
    is the name of the key the row names, read by the caller for its whole page of rows
    at once (``audit_records_of_rows``); the row itself holds the key's id only."""
    return AuditRecord(
        audit_log_id=row.audit_log_id,
        occurred_at=row.occurred_at,
        actor_kind=row.actor_kind,
        actor_user_id=row.actor_user_id,
        actor_username=row.actor_username,
        actor_control_plane_api_key_id=row.actor_control_plane_api_key_id,
        actor_control_plane_api_key_name=actor_control_plane_api_key_name,
        client_ip=row.client_ip,
        action=row.action,
        trigger_kind=row.trigger_kind,
        trigger=row.trigger,
        inference_node_id=row.inference_node_id,
        routing_model_id=row.routing_model_id,
        targets=[AuditTarget.model_validate(t) for t in (row.targets or [])],
        parameters=row.parameters,
        outcome=row.outcome,
        outcome_reason=row.outcome_reason,
        error_report_id=row.error_report_id,
        error_report_absent_reason=_error_report_absent_reason(row),
    )


async def audit_records_of_rows(
    database_session: AsyncSession, rows: Sequence[ControlPlaneAuditLogRow]
) -> list[AuditRecord]:
    """A page of rows as the query API answers with them, each with the name of the
    control plane API key it names. The names are read in one query for the whole page:
    a key's record is revoked, never deleted, so every id a row holds has a name."""
    control_plane_api_key_ids = {
        row.actor_control_plane_api_key_id
        for row in rows
        if row.actor_control_plane_api_key_id is not None
    }
    names_by_id: dict[uuid.UUID, str] = {}
    if control_plane_api_key_ids:
        named = await database_session.execute(
            select(
                ControlPlaneApiKeyRow.control_plane_api_key_id, ControlPlaneApiKeyRow.name
            ).where(
                ControlPlaneApiKeyRow.control_plane_api_key_id.in_(
                    sorted(control_plane_api_key_ids)
                )
            )
        )
        names_by_id = {
            control_plane_api_key_id: name
            for control_plane_api_key_id, name in named.tuples().all()
        }
    return [
        audit_record_of_row(
            row,
            names_by_id.get(row.actor_control_plane_api_key_id)
            if row.actor_control_plane_api_key_id is not None
            else None,
        )
        for row in rows
    ]
