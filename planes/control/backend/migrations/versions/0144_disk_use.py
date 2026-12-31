"""What an inference node's container engine and console logs hold on disk, and the
machine id of a control plane node.

``observed_inference_node_disk_use``: one row per type the node measured (container
images, containers, container volumes, container build cache, console logs) with the
filesystem it is on, its size and the part nothing uses, as the node's latest
measurement reported it. Each snapshot replaces the node's rows.

``control_plane_nodes.machine_id``: the machine's ``/etc/machine-id``, the same id an
inference node reports for its machine, so one machine has one id whichever plane runs
on it. NULL until the control plane node reads it.

Revision ID: 0144_disk_use
Revises: 0143_last_used_at
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0144_disk_use"
down_revision = "0143_last_used_at"
branch_labels = None
depends_on = None

DISK_USE_TYPES = (
    "container-images",
    "containers",
    "container-volumes",
    "container-build-cache",
    "console-logs",
    "inference-node-data",
)


def upgrade() -> None:
    op.add_column("control_plane_nodes", sa.Column("machine_id", sa.String(length=64), nullable=True))
    types = ", ".join(f"'{disk_use_type}'" for disk_use_type in DISK_USE_TYPES)
    op.create_table(
        "observed_inference_node_disk_use",
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id", ondelete="CASCADE"),
            nullable=False,
        ),
        sa.Column("type", sa.String(length=32), nullable=False),
        sa.Column("device", sa.String(length=255), nullable=True),
        sa.Column("size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("reclaimable_bytes", sa.BigInteger(), nullable=False),
        sa.Column(
            "error",
            sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql"),
            nullable=True,
        ),
        sa.Column("measured_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint("inference_node_id", "type", name="pk_observed_inference_node_disk_use"),
        sa.CheckConstraint(f"type IN ({types})", name="ck_observed_inference_node_disk_use_type"),
    )


def downgrade() -> None:
    op.drop_table("observed_inference_node_disk_use")
    op.drop_column("control_plane_nodes", "machine_id")
