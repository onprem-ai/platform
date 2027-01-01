"""Whether the control plane cleans up an inference node's disk on its own.

``control_plane_settings.automatic_disk_cleanup_*``: when enabled, the control plane
prunes an inference node whose filesystem of cached filesets reached
``start_at_used_percent`` (90) down to ``until_used_percent`` (80), least recently used
first (control_plane.disk_usage_prune); the directories the node does not track only
with ``untracked_cached_fileset_directories``. Off by default.

Revision ID: 0148_automatic_disk_cleanup
Revises: 0147_stream_from_engine_json
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0148_automatic_disk_cleanup"
down_revision = "0147_stream_from_engine_json"
branch_labels = None
depends_on = None


_PERCENTS = "ck_control_plane_settings_automatic_disk_cleanup_percents"


def upgrade() -> None:
    for column in (
        sa.Column("automatic_disk_cleanup_enabled", sa.Boolean(), nullable=False, server_default=sa.text("false")),
        sa.Column(
            "automatic_disk_cleanup_start_at_used_percent", sa.Double(), nullable=False, server_default=sa.text("90")
        ),
        sa.Column(
            "automatic_disk_cleanup_until_used_percent", sa.Double(), nullable=False, server_default=sa.text("80")
        ),
        sa.Column(
            "automatic_disk_cleanup_untracked_cached_fileset_directories",
            sa.Boolean(),
            nullable=False,
            server_default=sa.text("false"),
        ),
    ):
        op.add_column("control_plane_settings", column)
    op.create_check_constraint(
        _PERCENTS,
        "control_plane_settings",
        "automatic_disk_cleanup_until_used_percent > 0 "
        "AND automatic_disk_cleanup_until_used_percent < automatic_disk_cleanup_start_at_used_percent "
        "AND automatic_disk_cleanup_start_at_used_percent <= 100",
    )


def downgrade() -> None:
    op.drop_constraint(_PERCENTS, "control_plane_settings", type_="check")
    for column in (
        "automatic_disk_cleanup_untracked_cached_fileset_directories",
        "automatic_disk_cleanup_until_used_percent",
        "automatic_disk_cleanup_start_at_used_percent",
        "automatic_disk_cleanup_enabled",
    ):
        op.drop_column("control_plane_settings", column)
