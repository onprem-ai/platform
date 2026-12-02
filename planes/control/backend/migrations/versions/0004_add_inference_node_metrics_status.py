"""Persist inference-node metrics connection and desired-state errors.

Revision ID: 0004
Revises: 0003
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0004"
down_revision = "0003"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "victoria_metrics_connection",
            postgresql.JSONB(astext_type=sa.Text()),
            nullable=True,
        ),
    )
    op.add_column(
        "inference_nodes",
        sa.Column(
            "desired_state_error",
            postgresql.JSONB(astext_type=sa.Text()),
            nullable=True,
        ),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "desired_state_error")
    op.drop_column("inference_nodes", "victoria_metrics_connection")
