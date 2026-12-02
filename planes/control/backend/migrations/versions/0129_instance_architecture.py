"""A control-plane backend instance records the processor architecture it runs on.

``control_plane_backend_instances.architecture`` is written when the instance registers,
in the release targets' spelling (amd64, arm64). The update API names each control-plane
machine with it. A process registered before this release has no recorded value, so the
column is NULL for it.

Revision ID: 0129_instance_architecture
Revises: 0128_deploy_profile_digest
Create Date: 2026-11-24
"""

import sqlalchemy as sa
from alembic import op

revision = "0129_instance_architecture"
down_revision = "0128_deploy_profile_digest"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("control_plane_backend_instances") as batch_op:
        batch_op.add_column(sa.Column("architecture", sa.String(32), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table("control_plane_backend_instances") as batch_op:
        batch_op.drop_column("architecture")
