"""The software update channel, beside the offer suffix it replaces.

``control_plane_settings.software_update_channel`` is the channel the control plane asks
the release server's update API on (docs/architecture/updates.md, "The request and the
answer"): ``stable``, or a release candidate suffix (``rc``). It is filled from
``lifecycle_manager_offer_suffix``:
the empty suffix, stable releases only, becomes ``stable``; a suffix stays.

The old column stays. The update runs this migration while the previous release still
serves, and that release reads the old column until the switch; a migration that runs
while the previous release serves only adds. A later release, whose previous release no
longer reads the old column, removes it.

Revision ID: 0130_software_update_channel
Revises: 0129_instance_architecture
Create Date: 2026-11-24
"""

import sqlalchemy as sa
from alembic import op

revision = "0130_software_update_channel"
down_revision = "0129_instance_architecture"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("control_plane_settings") as batch_op:
        batch_op.add_column(
            sa.Column("software_update_channel", sa.String(32), nullable=False, server_default="stable")
        )
    op.execute(
        "UPDATE control_plane_settings SET software_update_channel = "
        "CASE WHEN lifecycle_manager_offer_suffix = '' THEN 'stable' ELSE lifecycle_manager_offer_suffix END"
    )


def downgrade() -> None:
    with op.batch_alter_table("control_plane_settings") as batch_op:
        batch_op.drop_column("software_update_channel")
