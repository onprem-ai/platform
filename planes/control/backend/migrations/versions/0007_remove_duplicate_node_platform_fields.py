"""Remove duplicate inference-node platform fields.

Architecture and operating-system identity are authoritative in the structured
hardware inventory reported by each inference node.

Revision ID: 0007
Revises: 0006
"""

from alembic import op
import sqlalchemy as sa

revision = "0007"
down_revision = "0006"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.drop_column("inference_nodes", "architecture")
    op.drop_column("inference_nodes", "operating_system")


def downgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "operating_system",
            sa.String(length=512),
            nullable=False,
            server_default="",
        ),
    )
    op.add_column(
        "inference_nodes",
        sa.Column(
            "architecture",
            sa.String(length=64),
            nullable=False,
            server_default="",
        ),
    )
    op.alter_column("inference_nodes", "operating_system", server_default=None)
    op.alter_column("inference_nodes", "architecture", server_default=None)
