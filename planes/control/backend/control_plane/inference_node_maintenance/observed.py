"""The maintenance each inference node last reported: recorded from its snapshots, read
for its list entry."""

import logging
import uuid
from datetime import datetime

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.inference_node_maintenance.domain import (
    InferenceNodeMaintenanceView,
    MaintenanceRequesterView,
    maintenance_from_protobuf,
)
from control_plane.models import ObservedInferenceNodeMaintenanceRow
from control_plane.stored_moments import as_utc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger(__name__)


async def record_observed_maintenance(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    maintenance: pb.NodeMaintenance,
    observed_at: datetime,
) -> None:
    """Replace the node's row with what it reported. A phase this control plane cannot
    name keeps the row as it is, and says so in the log."""
    view = maintenance_from_protobuf(maintenance)
    if view is None:
        logger.warning(
            "Inference node %s reported a maintenance phase this control plane cannot name (%s); "
            "its recorded maintenance stays as it was",
            inference_node_id,
            maintenance.phase,
        )
        return
    await record_maintenance_view(database_session, inference_node_id, view, observed_at)


async def record_maintenance_view(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    view: InferenceNodeMaintenanceView,
    observed_at: datetime,
) -> None:
    """Replace the node's row with a maintenance the node answered or reported, unless
    the row holds a newer one. The node's clock orders them (a command's answer and a
    snapshot can arrive in either order): a maintenance by when its phase changed; a
    node that takes work reports no such time, so its report counts from when the node
    observed it (``observed_at``, the snapshot's own time)."""
    row = await database_session.get(
        ObservedInferenceNodeMaintenanceRow, inference_node_id, with_for_update=True
    )
    reported_at = view.changed_at or observed_at
    if (
        row is not None
        and row.changed_at is not None
        and _utc(row.changed_at) > _utc(reported_at)
    ):
        return
    if row is None:
        row = ObservedInferenceNodeMaintenanceRow(inference_node_id=inference_node_id)
        database_session.add(row)
    row.phase = view.phase
    row.reason = view.reason
    row.note = view.note
    row.requester_kind = view.requester.kind if view.requester is not None else None
    row.requester_value = (
        (view.requester.request_id or view.requester.node_command_user) if view.requester is not None else None
    )
    row.grace_period_ends_at = view.grace_period_ends_at
    row.changed_at = view.changed_at or observed_at
    row.observed_at = observed_at


def maintenance_view_of(row: ObservedInferenceNodeMaintenanceRow) -> InferenceNodeMaintenanceView:
    """The stored report as the API answers it."""
    requester: MaintenanceRequesterView | None = None
    if row.requester_kind == "control-plane-request":
        requester = MaintenanceRequesterView(kind="control-plane-request", request_id=row.requester_value)
    elif row.requester_kind == "node-command-user":
        requester = MaintenanceRequesterView(kind="node-command-user", node_command_user=row.requester_value)
    elif row.requester_kind == "node-automatic":
        requester = MaintenanceRequesterView(kind="node-automatic")
    return InferenceNodeMaintenanceView.model_validate(
        {
            "phase": row.phase,
            "reason": row.reason,
            "note": row.note,
            "requester": requester,
            "grace_period_ends_at": row.grace_period_ends_at,
            "changed_at": row.changed_at,
            "observed_at": row.observed_at,
        }
    )


async def observed_maintenance_by_node(
    database_session: AsyncSession, inference_node_ids: list[uuid.UUID]
) -> dict[uuid.UUID, InferenceNodeMaintenanceView]:
    """Every listed node's reported maintenance; a node without a report is absent."""
    rows = (
        await database_session.scalars(
            select(ObservedInferenceNodeMaintenanceRow).where(
                ObservedInferenceNodeMaintenanceRow.inference_node_id.in_(inference_node_ids)
            )
        )
    ).all()
    return {row.inference_node_id: maintenance_view_of(row) for row in rows}


async def forget_observed_maintenance(database_session: AsyncSession, inference_node_id: uuid.UUID) -> None:
    """The node reports no maintenance (it runs a release without one, after a rollback
    say): its recorded maintenance no longer holds, and the row goes."""
    row = await database_session.get(ObservedInferenceNodeMaintenanceRow, inference_node_id)
    if row is not None:
        await database_session.delete(row)


def _utc(moment: datetime) -> datetime:
    """A stored or reported moment as an aware UTC datetime (SQLite returns naive ones)."""
    return as_utc(moment) or moment
