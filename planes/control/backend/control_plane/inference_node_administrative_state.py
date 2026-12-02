"""An inference node's administrative state, and the one transition that changes it.

``administrative_state`` has two values: ``active`` and ``removed``. An inference node's
maintenance is not an administrative state: the node owns it and reports it
(``control_plane.inference_node_maintenance``). Every path that changes the
administrative state -- the Servers page's Remove action,
an inference node leaving (``LeaveInferenceNode``), a removed node joining again with a
new join token, the hardware fingerprint's identity adoption of a removed record, and
the removal of the registration an identity adoption superseded --
runs ``transition_inference_node_administrative_state``, so removal ends the node's
sessions, revokes its certificates and deletes its desired inference service replicas
the same way on every path.

The replicas go with the removal because a removed node runs nothing the operator can
see, and a desired replica is what makes the control plane send a node its
configuration, its pinned env files (secrets) included: a record that comes back
(Add back..., or identity adoption) must start with nothing desired on it, never with
what was placed on it before it was removed. The inference services stay; the operator
places their replicas again.
docs/architecture/certificate-management.md, "Runtime".

A module of its own because both ``inference_nodes`` and ``hardware_fingerprint`` use
it, and ``inference_nodes`` imports ``hardware_fingerprint``.
"""

import uuid
from datetime import UTC, datetime
from enum import StrEnum

from sqlalchemy import delete, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import Actor, AuditTarget, AuditTrigger, record_audit
from control_plane.certificate_authority import revoke_inference_node_certificates
from control_plane.models import (
    DesiredInferenceServiceEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)


class InferenceNodeAdministrativeState(StrEnum):
    ACTIVE = "active"
    REMOVED = "removed"


#: The code of a removed inference node's refusal (PERMISSION_DENIED); its ErrorInfo
#: reason is ``INFERENCE_NODE_REMOVED``, on which the inference node stops retrying.
#: Contract vocabulary.
INFERENCE_NODE_REMOVED_CODE = "inference-node-removed"

#: Who asked, in the audit record of a transition a hardware fingerprint identity
#: adoption made: the adopted record set back to active when it was removed, and the
#: superseded registration removed once the machine renewed its certificate under the
#: adopted id.
IDENTITY_ADOPTION_REQUESTED_BY = "hardware fingerprint identity adoption"


def inference_node_removed_detail(inference_node_id: uuid.UUID) -> str:
    """What a removed inference node is told, in operator words: what happened and the
    way back."""
    return (
        f"This inference node ({inference_node_id}) was removed from the control plane. "
        "To add it again, open Servers in the control plane, choose List removed nodes in "
        "the page menu, then Add back... on it, and run the onprem-ai-node connect command "
        "shown there on this machine."
    )


#: The rows that belong to one desired replica, deleted before the replica itself: each
#: references it. The deployment plan stays (immutable, possibly shared), and the env
#: files and their versions stay: they are the operator's, not the replica's.
DESIRED_REPLICA_INDEX_ROWS = (
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaEnvFileAttachmentRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
)


async def delete_desired_inference_service_replicas(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> None:
    """Delete desired replicas and every row that points at them, joining the caller's
    transaction. The model weights and images stay on their nodes."""
    if not inference_service_replica_ids:
        return
    for index_row in DESIRED_REPLICA_INDEX_ROWS:
        await database_session.execute(
            delete(index_row).where(
                index_row.inference_service_replica_id.in_(inference_service_replica_ids)
            )
        )
    await database_session.execute(
        delete(DesiredInferenceServiceReplicaRow).where(
            DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(
                inference_service_replica_ids
            )
        )
    )


async def request_desired_inference_service_replica_removal(
    database_session: AsyncSession,
    inference_service_replica_ids: list[str],
    requested_at: datetime,
) -> None:
    """Mark replicas removed, joining the caller's transaction: the desired state leaves
    them out from now on, so their inference nodes stop them, and their rows (GPU
    bookings included) stay until the node's snapshot no longer contains them
    (``delete_confirmed_inference_service_replica_removals``). A replica already marked
    keeps its first removal moment."""
    if not inference_service_replica_ids:
        return
    await database_session.execute(
        update(DesiredInferenceServiceReplicaRow)
        .where(
            DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(
                inference_service_replica_ids
            ),
            DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
        )
        .values(removal_requested_at=requested_at)
    )


async def delete_confirmed_inference_service_replica_removals(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> list[str]:
    """Delete removed replicas whose stop is confirmed (or can never be), with every row
    that points at them, and each inference service left with no replica row: its
    service-level env file attachments go with it. Joins the caller's transaction and
    returns the ids of the services it deleted.

    Only replicas with ``removal_requested_at`` set are deleted; an id of a wanted
    replica is ignored, so a caller can pass every id it no longer sees on a node.
    """
    if not inference_service_replica_ids:
        return []
    removed = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaRow.inference_service_id,
            ).where(
                DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(
                    inference_service_replica_ids
                ),
                DesiredInferenceServiceReplicaRow.removal_requested_at.is_not(None),
            )
        )
    ).tuples().all()
    if not removed:
        return []
    await delete_desired_inference_service_replicas(
        database_session, [replica_id for replica_id, _service_id in removed]
    )
    return await delete_inference_services_without_replicas(
        database_session, sorted({service_id for _replica_id, service_id in removed})
    )


async def delete_inference_services_without_replicas(
    database_session: AsyncSession, inference_service_ids: list[str]
) -> list[str]:
    """Delete each named inference service that has no replica row left, with its
    service-level env file attachments; return the ids deleted. The service of an
    undeploy goes when its last removed replica is confirmed stopped."""
    if not inference_service_ids:
        return []
    still_held = set(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow.inference_service_id)
                .where(DesiredInferenceServiceReplicaRow.inference_service_id.in_(inference_service_ids))
                .distinct()
            )
        ).all()
    )
    empty = [service_id for service_id in inference_service_ids if service_id not in still_held]
    if not empty:
        return []
    await database_session.execute(
        delete(DesiredInferenceServiceEnvFileAttachmentRow).where(
            DesiredInferenceServiceEnvFileAttachmentRow.inference_service_id.in_(empty)
        )
    )
    await database_session.execute(
        delete(DesiredInferenceServiceRow).where(
            DesiredInferenceServiceRow.inference_service_id.in_(empty)
        )
    )
    return empty


async def transition_inference_node_administrative_state(
    database_session: AsyncSession,
    inference_node: InferenceNodeRow,
    administrative_state: InferenceNodeAdministrativeState,
    *,
    trigger: AuditTrigger,
    actor: Actor,
    requested_by: str | None = None,
    proof_method: str | None = None,
) -> None:
    """The one administrative-state transition, joining the caller's transaction.

    Every path that changes an inference node's administrative state comes through
    here: the Remove action and the maintenance toggle on the Servers page, an
    inference node leaving, a removed node joining again with a new join token, the
    hardware fingerprint's identity adoption of a removed record, and the removal of
    the registration an identity adoption superseded. Removal ends the
    node's open sessions, revokes its certificates and deletes its desired inference
    service replicas in the same transaction, so a removed node holds nothing it could
    connect with and nothing is desired on it, whichever path removed it. The audit
    record joins the transaction too and names the deleted replicas. The caller commits and announces the
    change; the caller also decides which transitions it offers (the Remove action
    refuses to change a removed node).
    """
    previous_administrative_state = inference_node.administrative_state
    current_time = datetime.now(UTC)
    deleted_replica_ids: list[str] = []
    inference_node.administrative_state = administrative_state.value
    inference_node.administrative_state_changed_at = current_time
    if administrative_state == InferenceNodeAdministrativeState.REMOVED:
        await database_session.execute(
            update(InferenceNodeSessionRow)
            .where(
                InferenceNodeSessionRow.inference_node_id == inference_node.inference_node_id,
                InferenceNodeSessionRow.ended_at.is_(None),
            )
            .values(ended_at=current_time, end_reason="inference_node_removed")
        )
        await revoke_inference_node_certificates(
            database_session, inference_node.inference_node_id
        )
        replica_rows = (
            await database_session.execute(
                select(
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                    DesiredInferenceServiceReplicaRow.inference_service_id,
                    DesiredInferenceServiceReplicaRow.removal_requested_at,
                ).where(
                    DesiredInferenceServiceReplicaRow.inference_node_id
                    == inference_node.inference_node_id
                )
            )
        ).tuples().all()
        deleted_replica_ids = sorted(replica_id for replica_id, _service_id, _removed in replica_rows)
        await delete_desired_inference_service_replicas(database_session, deleted_replica_ids)
        # A service that was being undeployed waited only for this node's stops; with
        # its last removed replica gone, the service goes too. A service with wanted
        # replicas stays, as before: the operator places them again.
        wanted_here = {
            service_id
            for _replica_id, service_id, removal_requested_at in replica_rows
            if removal_requested_at is None
        }
        await delete_inference_services_without_replicas(
            database_session,
            sorted(
                {
                    service_id
                    for _replica_id, service_id, removal_requested_at in replica_rows
                    if removal_requested_at is not None and service_id not in wanted_here
                }
            ),
        )
    parameters: dict[str, str | list[str]] = {
        "administrative_state": administrative_state.value,
        "previous_administrative_state": previous_administrative_state,
    }
    if administrative_state == InferenceNodeAdministrativeState.REMOVED:
        parameters["deleted_inference_service_replica_ids"] = deleted_replica_ids
    if requested_by is not None:
        parameters["requested_by"] = requested_by
    if proof_method is not None:
        # How the caller proved it may make this change: "previous-key" for a removed
        # node that came back by signing with its previous private key.
        parameters["proof_method"] = proof_method
    await record_audit(
        database_session,
        action="inference-node.set-administrative-state",
        trigger=trigger,
        actor=actor,
        inference_node_id=inference_node.inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node.inference_node_id))],
        parameters=parameters,
        outcome="succeeded",
    )
