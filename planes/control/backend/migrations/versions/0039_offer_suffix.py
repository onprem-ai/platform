"""The software-update offer's suffix: an operator's runtime choice.

Revision ID: 0039_offer_suffix
Revises: 0038_node_installation
Create Date: 2026-09-19
"""

from alembic import op
import sqlalchemy as sa

revision = "0039_offer_suffix"
down_revision = "0038_node_installation"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "lifecycle_manager_offer_suffix",
            sa.String(length=32),
            nullable=False,
            server_default="",
        ),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "lifecycle_manager_offer_suffix")
