"""The hardware fingerprint's storage: one row per node registration.

Revision ID: 0040_hardware_identity
Revises: 0039_offer_suffix
Create Date: 2026-09-20
"""

from alembic import op
import sqlalchemy as sa

revision = "0040_hardware_identity"
down_revision = "0039_offer_suffix"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "inference_node_hardware_identity",
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            primary_key=True,
        ),
        sa.Column("signals", sa.JSON(), nullable=False),
        sa.Column("tpm_ek_public_key", sa.String(length=4096), nullable=True),
        sa.Column("product_uuid", sa.String(length=128), nullable=True),
        sa.Column("system_serial", sa.String(length=256), nullable=True),
        sa.Column("board_serial", sa.String(length=256), nullable=True),
        sa.Column("chassis_serial", sa.String(length=256), nullable=True),
        sa.Column("machine_id", sa.String(length=128), nullable=True),
        sa.Column("answered_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("match_status", sa.String(length=32), nullable=True),
        sa.Column("matched_tier", sa.String(length=64), nullable=True),
        sa.Column("candidate_inference_node_ids", sa.JSON(), nullable=True),
        sa.Column("matched_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("resolution", sa.String(length=16), nullable=True),
        sa.Column("resolved_at", sa.DateTime(timezone=True), nullable=True),
    )


def downgrade() -> None:
    op.drop_table("inference_node_hardware_identity")
