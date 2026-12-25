"""Which model a replica ran, also after the replica is removed.

A removed replica's desired row is gone, and its events and its deployment log name only
its id. The audit record of the action that created it stays: a deploy, a redeploy (an
operator's or the upgrade's), or replicas added to a running service. It names the replica, its inference service and the
deploy profile; the service's deploy names the model.
"""

from __future__ import annotations

from collections.abc import Collection

from pydantic import BaseModel, ConfigDict
from sqlalchemy import Text, cast, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.models import ControlPlaneAuditLogRow

_DEPLOY_ACTION = "inference-service.deploy"
#: Every action that creates replicas (``inference_services._write_replicas``).
_CREATING_ACTIONS = (
    _DEPLOY_ACTION,
    "inference-service.redeploy",
    "inference-service.redeploy-renamed-model-weights",
    "inference-service.set-replicas",
)
_SERVICE_TARGET = "inference-service"
_REPLICA_TARGET = "inference-service-replica"


class DeployedModel(BaseModel):
    """The model of one replica, as the audit log names it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    routing_model_id: str | None
    deploy_profile_path: str | None
    #: The catalog and the commit the replica's profile came from; None when the record
    #: does not hold them.
    model_catalog_id: str | None = None
    model_catalog_revision_id: str | None = None


#: A replica no audit record names.
NO_DEPLOY_RECORD = DeployedModel(routing_model_id=None, deploy_profile_path=None)


def _target_ids(targets: list[dict], kind: str) -> list[str]:
    return [target["id"] for target in targets if target.get("kind") == kind]


async def _records_naming(
    database_session: AsyncSession, actions: Collection[str], ids: Collection[str]
) -> list[tuple[list[dict], str | None, dict | None]]:
    """Targets, model and parameters of the records of these actions that name one of the
    ids, the oldest first."""
    audit = ControlPlaneAuditLogRow
    targets_text = cast(audit.targets, Text)
    rows = await database_session.execute(
        select(audit.targets, audit.routing_model_id, audit.parameters)
        .where(audit.action.in_(actions), audit.outcome == "succeeded")
        .where(or_(*[targets_text.contains(each, autoescape=True) for each in sorted(ids)]))
        .order_by(audit.occurred_at)
    )
    return list(rows.tuples())


async def services_deployed_as(database_session: AsyncSession, query: str) -> set[str]:
    """The inference services, removed ones included, whose model or deploy profile holds
    every word of the query."""
    words = query.lower().split()
    audit = ControlPlaneAuditLogRow
    rows = await database_session.execute(
        select(audit.targets, audit.routing_model_id, audit.parameters).where(
            audit.action == _DEPLOY_ACTION, audit.outcome == "succeeded"
        )
    )
    return {
        service_id
        for targets, routing_model_id, parameters in rows.tuples()
        for service_id in _target_ids(targets, _SERVICE_TARGET)
        if all(
            word in f"{routing_model_id} {(parameters or {}).get('deploy_profile_path')}".lower()
            for word in words
        )
    }


async def deployed_models_of_replicas(
    database_session: AsyncSession, replica_ids: Collection[str]
) -> dict[str, DeployedModel]:
    """The model of each replica the audit log names, by replica id."""
    wanted = {replica_id for replica_id in replica_ids if replica_id}
    if not wanted:
        return {}
    service_of: dict[str, str] = {}
    created_with: dict[str, dict] = {}
    for targets, _, parameters in await _records_naming(database_session, _CREATING_ACTIONS, wanted):
        for replica_id in wanted.intersection(_target_ids(targets, _REPLICA_TARGET)):
            # The oldest record created the replica; a later one can name it as removed.
            created_with.setdefault(replica_id, parameters or {})
            for service_id in _target_ids(targets, _SERVICE_TARGET):
                service_of.setdefault(replica_id, service_id)
    if not service_of:
        return {}
    model_of_service: dict[str, str | None] = {}
    services = set(service_of.values())
    for targets, routing_model_id, _ in await _records_naming(database_session, (_DEPLOY_ACTION,), services):
        for service_id in services.intersection(_target_ids(targets, _SERVICE_TARGET)):
            model_of_service[service_id] = routing_model_id
    return {
        replica_id: DeployedModel(
            routing_model_id=model_of_service.get(service_id),
            deploy_profile_path=created_with[replica_id].get("deploy_profile_path"),
            model_catalog_id=created_with[replica_id].get("model_catalog_id"),
            model_catalog_revision_id=created_with[replica_id].get("model_catalog_revision_id"),
        )
        for replica_id, service_id in service_of.items()
    }
