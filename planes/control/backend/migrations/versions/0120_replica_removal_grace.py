"""The grace a removed replica's running requests get before its node stops it.

``control_plane_settings.replica_removal_request_grace_seconds``: set by an
administrator with PUT /api/config/replica-removal and sent to every inference node in
its desired state. NULL means the node default (30 seconds).

Revision ID: 0120_replica_removal_grace
Revises: 0119_replica_event_service_id
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0120_replica_removal_grace"
down_revision = "0119_replica_event_service_id"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("replica_removal_request_grace_seconds", sa.Integer(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "replica_removal_request_grace_seconds")
