"""The adoption resolution's acting administrator.

Revision ID: 0041_adoption_resolved_by
Revises: 0040_hardware_identity
Create Date: 2026-09-20
"""

from alembic import op
import sqlalchemy as sa

revision = "0041_adoption_resolved_by"
down_revision = "0040_hardware_identity"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_node_hardware_identity",
        sa.Column("resolved_by_username", sa.String(length=255), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("inference_node_hardware_identity", "resolved_by_username")
