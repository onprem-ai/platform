"""A rolled-back software update is not sent again: the pin records the rollback.

``rolled_back_at`` on ``desired_inference_node_lifecycle_manager_releases``: when the
node went back to its previous release after it switched to the pinned one (its
``rolled-back`` notice). The pin is not sent while it is set; a new request clears it.
Every existing pin: NULL.

Revision ID: 0125_rolled_back_pin
Revises: 0124_update_maintenance
Create Date: 2026-11-15
"""

import sqlalchemy as sa
from alembic import op

revision = "0125_rolled_back_pin"
down_revision = "0124_update_maintenance"
branch_labels = None
depends_on = None

TABLE = "desired_inference_node_lifecycle_manager_releases"
COLUMN = "rolled_back_at"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.add_column(sa.Column(COLUMN, sa.DateTime(timezone=True), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_column(COLUMN)
