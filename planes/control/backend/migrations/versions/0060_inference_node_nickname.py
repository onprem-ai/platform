"""An inference node's name is its hostname, or the nickname an operator gives it.

``inference_nodes.display_name`` was copied from the hostname when a node first
registered and never updated, so a machine renamed afterwards kept showing its old name
beside the current hostname. The column becomes ``nickname``: the name an operator gives
the node, NULL when none was given, which is every node today. The name a surface shows
is derived (the nickname, or the hostname), never stored. The downgrade fills the old
column from the nickname or the hostname, as the application then expects.

Revision ID: 0060_inference_node_nickname
Revises: 0059_hardware_catalog
Create Date: 2026-09-28
"""

from alembic import op
import sqlalchemy as sa

revision = "0060_inference_node_nickname"
down_revision = "0059_hardware_catalog"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.alter_column(
        "inference_nodes",
        "display_name",
        new_column_name="nickname",
        existing_type=sa.String(length=255),
        nullable=True,
    )
    op.execute("UPDATE inference_nodes SET nickname = NULL")


def downgrade() -> None:
    op.execute("UPDATE inference_nodes SET nickname = COALESCE(nickname, hostname)")
    op.alter_column(
        "inference_nodes",
        "nickname",
        new_column_name="display_name",
        existing_type=sa.String(length=255),
        nullable=False,
    )
