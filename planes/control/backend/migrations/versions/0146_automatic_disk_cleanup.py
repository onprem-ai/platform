"""Whether the control plane cleans up an inference node's disk on its own.

``control_plane_settings.automatic_disk_cleanup_enabled``: when true, the control plane
prunes an inference node whose filesystem of cached filesets reached 90% down to 80%,
least recently used first (control_plane.disk_usage_prune). Off by default.

Revision ID: 0146_automatic_disk_cleanup
Revises: 0145_download_paused_at
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0146_automatic_disk_cleanup"
down_revision = "0145_download_paused_at"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "automatic_disk_cleanup_enabled",
            sa.Boolean(),
            nullable=False,
            server_default=sa.text("false"),
        ),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "automatic_disk_cleanup_enabled")
