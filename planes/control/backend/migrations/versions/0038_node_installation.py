"""The node's installation state: installed or development.

Revision ID: 0038_node_installation
Revises: 0037_software_update_history
Create Date: 2026-09-18
"""

from alembic import op
import sqlalchemy as sa

revision = "0038_node_installation"
down_revision = "0037_software_update_history"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("installation", sa.String(length=32), nullable=False, server_default=""),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "installation")
