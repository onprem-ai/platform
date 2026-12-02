"""The replica benchmark's load generator image, an operator setting.

``control_plane_settings.replica_benchmark_image``: the image a replica benchmark runs
as its job's one service, by digest. NULL means the release's own load generator,
whose digest the installed release's record names; an operator sets it only to run
another image, and resets it to NULL to return to the release's.

Revision ID: 0118_replica_benchmark_image
Revises: 0117_inference_node_logs_scope
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0118_replica_benchmark_image"
down_revision = "0117_inference_node_logs_scope"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("replica_benchmark_image", sa.String(512), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "replica_benchmark_image")
