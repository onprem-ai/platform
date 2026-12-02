"""Persist inference API tunnel and per-replica route status.

Revision ID: 0019
Revises: 0018
"""

from alembic import op
import sqlalchemy as sa

revision = "0019"
down_revision = "0018"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("inference_gateway_connection", sa.JSON(), nullable=True),
    )
    op.add_column(
        "observed_inference_service_replica_statuses",
        sa.Column("inference_gateway_route", sa.JSON(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column(
        "observed_inference_service_replica_statuses", "inference_gateway_route"
    )
    op.drop_column("inference_nodes", "inference_gateway_connection")
