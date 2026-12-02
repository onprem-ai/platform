"""The control-plane version each backend process runs.

``control_plane_backend_instances.control_plane_version``: written when a process
registers, so the Updates page lists the version per control-plane machine. NULL for a
process that registered before it was recorded: not reported, never a guess.

Revision ID: 0074_backend_instance_version
Revises: 0073_extra_certificate_names
Create Date: 2026-10-04
"""

import sqlalchemy as sa
from alembic import op

revision = "0074_backend_instance_version"
down_revision = "0073_extra_certificate_names"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_backend_instances",
        sa.Column("control_plane_version", sa.String(length=64), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("control_plane_backend_instances", "control_plane_version")
