"""Which desired replicas still need one model weight directory or one model image.

Removing an artifact an inference node is asked to run a replica from would leave that
replica unable to start with a reason the operator could not have anticipated, so the
removal routes refuse it and name the replicas that hold it -- and the inference services
that own them, because undeploying an inference service is the action an operator has.
The lookup lives here rather than in either router so neither has to import the other.

A replica an operator removed counts until its node confirms the stop: its engine still
runs from the artifact, and removing it then would pull it from under a running process.
"""

import uuid

from pydantic import BaseModel, ConfigDict
from sqlalchemy import ColumnElement, select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import InstrumentedAttribute

from control_plane.models import (
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaRow,
)


class ReferencingInferenceServiceReplica(BaseModel):
    """One replica that still needs an artifact, and the service the operator undeploys."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_id: str
    inference_service_id: str
    # The replica was undeployed and its node has not confirmed the stop yet.
    being_removed: bool


async def _referencing(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    replica_id_column: InstrumentedAttribute[str],
    artifact_condition: ColumnElement[bool],
) -> list[ReferencingInferenceServiceReplica]:
    rows = await database_session.execute(
        select(
            DesiredInferenceServiceReplicaRow.inference_service_replica_id,
            DesiredInferenceServiceReplicaRow.inference_service_id,
            DesiredInferenceServiceReplicaRow.removal_requested_at,
        )
        .join(
            replica_id_column.class_,
            replica_id_column == DesiredInferenceServiceReplicaRow.inference_service_replica_id,
        )
        .where(
            DesiredInferenceServiceReplicaRow.inference_node_id == inference_node_id,
            artifact_condition,
        )
        .order_by(DesiredInferenceServiceReplicaRow.inference_service_replica_id)
    )
    return [
        ReferencingInferenceServiceReplica(
            inference_service_replica_id=inference_service_replica_id,
            inference_service_id=inference_service_id,
            being_removed=removal_requested_at is not None,
        )
        for inference_service_replica_id, inference_service_id, removal_requested_at in rows.tuples()
    ]


async def replicas_referencing_model_weight_directory(
    database_session: AsyncSession, inference_node_id: uuid.UUID, model_weight_directory: str
) -> list[ReferencingInferenceServiceReplica]:
    """Replicas on this node whose deployment plan mounts ``<provider>/<model_weights_cache_key>``."""
    return await _referencing(
        database_session,
        inference_node_id,
        DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
        DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path
        == model_weight_directory,
    )


async def replicas_referencing_model_image(
    database_session: AsyncSession, inference_node_id: uuid.UUID, model_image_id: str
) -> list[ReferencingInferenceServiceReplica]:
    """Replicas on this node one of whose deployment plan's services runs this image."""
    return await _referencing(
        database_session,
        inference_node_id,
        DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id,
        DesiredInferenceServiceReplicaModelImageRow.model_image_id == model_image_id,
    )
