"""Which model a replica ran, also after the replica is removed.

A removed replica's desired row is gone, and its events and its deployment log name only
its id. The audit record of its deploy stays: it names the model, the deploy profile and
every replica the deploy created.
"""

from __future__ import annotations

from collections.abc import Collection

from pydantic import BaseModel, ConfigDict
from sqlalchemy import Text, cast, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.models import ControlPlaneAuditLogRow

_DEPLOY_ACTION = "inference-service.deploy"
_REPLICA_TARGET = "inference-service-replica"


class DeployedModel(BaseModel):
    """The model of one replica, as the audit record of its deploy names it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    routing_model_id: str | None
    deploy_profile_path: str | None


#: A replica whose deploy no audit record names.
NO_DEPLOY_RECORD = DeployedModel(routing_model_id=None, deploy_profile_path=None)


async def deployed_models_of_replicas(
    database_session: AsyncSession, replica_ids: Collection[str]
) -> dict[str, DeployedModel]:
    """The model of each replica whose deploy the audit log holds, by replica id."""
    wanted = {replica_id for replica_id in replica_ids if replica_id}
    if not wanted:
        return {}
    audit = ControlPlaneAuditLogRow
    targets_text = cast(audit.targets, Text)
    rows = (
        await database_session.execute(
            select(audit.targets, audit.routing_model_id, audit.parameters)
            .where(audit.action == _DEPLOY_ACTION)
            .where(or_(*[targets_text.contains(each, autoescape=True) for each in sorted(wanted)]))
        )
    ).tuples()
    models: dict[str, DeployedModel] = {}
    for targets, routing_model_id, parameters in rows:
        path = (parameters or {}).get("deploy_profile_path")
        model = DeployedModel(
            routing_model_id=routing_model_id,
            deploy_profile_path=path if isinstance(path, str) else None,
        )
        for target in targets:
            if target.get("kind") == _REPLICA_TARGET and target.get("id") in wanted:
                models[target["id"]] = model
    return models
