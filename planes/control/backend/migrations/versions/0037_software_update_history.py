"""The software update's durable history: who requested each pin, and every
phase the node reported.

Revision ID: 0037_software_update_history
Revises: 0036_container_runtime_probe
Create Date: 2026-09-18
"""

from alembic import op
import sqlalchemy as sa

revision = "0037_software_update_history"
down_revision = "0036_container_runtime_probe"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "inference_node_software_update_requests",
        sa.Column(
            "inference_node_software_update_request_id",
            sa.Uuid(),
            primary_key=True,
        ),
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            nullable=False,
            index=True,
        ),
        # The exact release in the two-shape vocabulary, as pinned.
        sa.Column("version", sa.String(length=64), nullable=False),
        sa.Column("manifest_sha256", sa.String(length=64), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
    )
    op.create_table(
        "software_update_notices",
        sa.Column("software_update_notice_id", sa.Uuid(), primary_key=True),
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            nullable=False,
            index=True,
        ),
        # The contract's stable phase vocabulary.
        sa.Column("phase", sa.String(length=32), nullable=False),
        sa.Column("message", sa.String(length=500), nullable=False),
        sa.Column("occurred_at", sa.DateTime(timezone=True), nullable=False, index=True),
    )


def downgrade() -> None:
    op.drop_table("software_update_notices")
    op.drop_table("inference_node_software_update_requests")
