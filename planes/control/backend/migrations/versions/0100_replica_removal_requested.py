"""A removed replica stays until its inference node confirms the stop.

``desired_inference_service_replicas.removal_requested_at`` records that an operator
removed the replica (undeploy, or ``set-replicas`` without it) and the inference node
has not yet confirmed the stop. The desired state leaves such a replica out; the row
is deleted when the node's snapshot no longer contains it. NULL for every replica
that is wanted, which every existing row is.

A replica waiting for its stop keeps its GPU booking, so a new replica of the same
service may book the same GPU before the old row goes. The unique constraint
``uq_replica_gpu_assignments_service_gpu`` would refuse that; the rule it enforced
("a GPU runs at most one replica of a service") moves to the deploy code, which counts
only replicas that are not being removed.

Revision ID: 0100_replica_removal_requested
Revises: 0099_inference_gateway_routes
Create Date: 2026-10-26
"""

import sqlalchemy as sa
from alembic import op

revision = "0100_replica_removal_requested"
down_revision = "0099_inference_gateway_routes"
branch_labels = None
depends_on = None

_REPLICAS = "desired_inference_service_replicas"
_GPU_ASSIGNMENTS = "desired_inference_service_replica_gpu_assignments"
_UNIQUE = "uq_replica_gpu_assignments_service_gpu"


def upgrade() -> None:
    op.add_column(
        _REPLICAS,
        sa.Column("removal_requested_at", sa.DateTime(timezone=True), nullable=True),
    )
    with op.batch_alter_table(_GPU_ASSIGNMENTS) as batch:
        batch.drop_constraint(_UNIQUE, type_="unique")


def downgrade() -> None:
    # The constraint comes back only over rows that keep it: a removed replica that
    # still waits for its stop shares its GPU with the service's new replica, so the
    # removed replicas go first, with every row that points at them.
    removed = sa.select(sa.column("inference_service_replica_id")).select_from(
        sa.table(_REPLICAS)
    ).where(sa.column("removal_requested_at").is_not(None))
    for table in (
        _GPU_ASSIGNMENTS,
        "desired_inference_service_replica_model_weight_directories",
        "desired_inference_service_replica_model_images",
        "desired_inference_service_replica_env_file_attachments",
        "desired_inference_service_replica_pinned_env_files",
    ):
        op.execute(
            sa.table(table, sa.column("inference_service_replica_id"))
            .delete()
            .where(sa.column("inference_service_replica_id").in_(removed))
        )
    op.execute(
        sa.table(_REPLICAS, sa.column("removal_requested_at"))
        .delete()
        .where(sa.column("removal_requested_at").is_not(None))
    )
    # A service that was being undeployed waited only for those stops. Without the
    # column nothing would ever remove it, so it goes with its last replica, as an
    # undeploy without this revision removes it at once.
    services_with_replicas = sa.select(sa.column("inference_service_id")).select_from(
        sa.table(_REPLICAS)
    )
    for table in ("desired_inference_service_env_file_attachments", "desired_inference_services"):
        op.execute(
            sa.table(table, sa.column("inference_service_id"))
            .delete()
            .where(sa.column("inference_service_id").notin_(services_with_replicas))
        )
    with op.batch_alter_table(_GPU_ASSIGNMENTS) as batch:
        batch.create_unique_constraint(
            _UNIQUE, ["inference_service_id", "inference_node_id", "gpu_uuid"]
        )
    with op.batch_alter_table(_REPLICAS) as batch:
        batch.drop_column("removal_requested_at")
