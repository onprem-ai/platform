"""An inference node's software update can need its maintenance: the pin records it.

``desired_inference_node_lifecycle_manager_releases.enter_maintenance_before_switch``:
true when the update to the pinned release matched a ``maintenance_for_update`` rule
(release/update-paths.json) and the operator consented; the desired state sends it as
``LifecycleManagerReleaseSpec.enter_maintenance_before_switch``. The same column on
``inference_node_software_update_requests`` keeps it in each request's history. Every
existing pin and request was made without it: false.

Revision ID: 0124_update_maintenance
Revises: 0123_inference_node_maintenance
Create Date: 2026-11-14
"""

import sqlalchemy as sa
from alembic import op

revision = "0124_update_maintenance"
down_revision = "0123_inference_node_maintenance"
branch_labels = None
depends_on = None

TABLES = ("desired_inference_node_lifecycle_manager_releases", "inference_node_software_update_requests")
COLUMN = "enter_maintenance_before_switch"


def upgrade() -> None:
    for table in TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.add_column(sa.Column(COLUMN, sa.Boolean(), nullable=False, server_default=sa.false()))


def downgrade() -> None:
    for table in TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.drop_column(COLUMN)
