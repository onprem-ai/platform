"""Inference node addresses: the observed LAN address and the observed public address.

``inference_node_sessions.observed_lan_address`` is the source address of the
node's management stream as the control plane saw it when it admitted the
stream. ``inference_nodes.observed_public_address`` and
``observed_public_address_observed_at`` are the node's latest report of the
address the license server saw for its egress. All three are NULL until
observed: no existing row gains a value, because none was ever recorded.

Revision ID: 0051_inference_node_addresses
Revises: 0050_access_tokens
Create Date: 2026-09-26
"""

from alembic import op
import sqlalchemy as sa

revision = "0051_inference_node_addresses"
down_revision = "0050_access_tokens"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_node_sessions",
        sa.Column("observed_lan_address", sa.String(length=64), nullable=True),
    )
    op.add_column(
        "inference_nodes",
        sa.Column("observed_public_address", sa.String(length=64), nullable=True),
    )
    op.add_column(
        "inference_nodes",
        sa.Column(
            "observed_public_address_observed_at",
            sa.DateTime(timezone=True),
            nullable=True,
        ),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "observed_public_address_observed_at")
    op.drop_column("inference_nodes", "observed_public_address")
    op.drop_column("inference_node_sessions", "observed_lan_address")
