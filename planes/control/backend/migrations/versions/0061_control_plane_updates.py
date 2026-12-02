"""The control plane's own software updates: one row per operator request.

A request is recorded when an administrator starts an update of the control plane
from the Configuration page, with the release it ran, the release it was asked to
run, and that release manifest's sha256. The outcome columns stay NULL while the
update runs and are filled once from the update-job's final status. The table is
new, so the upgrade creates it empty and the downgrade drops it.

Revision ID: 0061_control_plane_updates
Revises: 0060_inference_node_nickname
Create Date: 2026-09-29
"""

from alembic import op
import sqlalchemy as sa

revision = "0061_control_plane_updates"
down_revision = "0060_inference_node_nickname"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "control_plane_software_update_requests",
        sa.Column("control_plane_software_update_request_id", sa.Uuid(), primary_key=True),
        sa.Column("from_version", sa.String(length=64), nullable=False),
        sa.Column("target_version", sa.String(length=64), nullable=False),
        sa.Column("manifest_sha256", sa.String(length=64), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("outcome", sa.String(length=32), nullable=True),
        sa.Column("outcome_message", sa.Text(), nullable=True),
        sa.Column("finished_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("error_report_id", sa.String(length=64), nullable=True),
    )


def downgrade() -> None:
    op.drop_table("control_plane_software_update_requests")
