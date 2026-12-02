"""Add timezone and API gateway endpoint settings.

Revision ID: 0006
Revises: 0005
"""

from alembic import op
import sqlalchemy as sa

revision = "0006"
down_revision = "0005"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "control_plane_settings",
        sa.Column("singleton_key", sa.Integer(), nullable=False),
        sa.Column("timezone", sa.String(length=128), nullable=False),
        sa.Column("api_gateway_public_base_url", sa.String(length=2048), nullable=True),
        sa.Column("api_gateway_lan_base_url", sa.String(length=2048), nullable=True),
        sa.PrimaryKeyConstraint("singleton_key"),
    )


def downgrade() -> None:
    op.drop_table("control_plane_settings")
