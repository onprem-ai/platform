"""Add encrypted control-plane configuration storage.

Revision ID: 0005
Revises: 0004
"""

from alembic import op
import sqlalchemy as sa

revision = "0005"
down_revision = "0004"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "control_plane_config",
        sa.Column("config_key", sa.String(length=128), nullable=False),
        sa.Column("encrypted_value", sa.Text(), nullable=False),
        sa.PrimaryKeyConstraint("config_key"),
    )


def downgrade() -> None:
    op.drop_table("control_plane_config")
