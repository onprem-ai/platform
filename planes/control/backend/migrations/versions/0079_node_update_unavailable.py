"""Why an inference node says a software update cannot run on it now.

``inference_nodes.software_update_unavailable_reason``: the node's own reason, in
operator words with the next step (a directory it cannot write, with the path, owner,
mode and the command that fixes it), as its hello reports it. Every hello replaces it,
so a fixed node clears it. NULL when the node reports nothing in the way, and for a
node whose release does not report it. The control plane disables the node's software
update action and refuses the update request with this reason.

Revision ID: 0079_node_update_unavailable
Revises: 0078_edge_minimum_tls_version
Create Date: 2026-10-06
"""

import sqlalchemy as sa
from alembic import op

revision = "0079_node_update_unavailable"
down_revision = "0078_edge_minimum_tls_version"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("software_update_unavailable_reason", sa.Text(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "software_update_unavailable_reason")
