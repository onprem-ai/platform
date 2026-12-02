"""Desired lifecycle manager releases: the software update pin per inference node.

Revision ID: 0035_desired_node_lifecycle_manager_releases
Revises: 0034_add_replica_console_log_stream_id
Create Date: 2026-09-18
"""

from alembic import op
import sqlalchemy as sa

revision = "0035"
down_revision = "0034"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "desired_inference_node_lifecycle_manager_releases",
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            primary_key=True,
        ),
        sa.Column("version", sa.String(length=32), nullable=False),
        sa.Column("manifest_sha256", sa.String(length=64), nullable=False),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
    )


def downgrade() -> None:
    op.drop_table("desired_inference_node_lifecycle_manager_releases")
