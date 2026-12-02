"""The container-runtime probe's reason and evidence, per inference node.

Revision ID: 0036_container_runtime_probe
Revises: 0035
Create Date: 2026-09-18
"""

from alembic import op
import sqlalchemy as sa

revision = "0036_container_runtime_probe"
down_revision = "0035"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("container_runtime_probe", sa.JSON(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "container_runtime_probe")
