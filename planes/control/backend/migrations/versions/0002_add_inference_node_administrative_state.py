"""Add inference-node administrative state.

Revision ID: 0002
Revises: 0001
"""

from alembic import op
import sqlalchemy as sa

revision = "0002"
down_revision = "0001"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "administrative_state",
            sa.String(length=32),
            nullable=False,
            server_default="active",
        ),
    )
    op.add_column(
        "inference_nodes",
        sa.Column(
            "administrative_state_changed_at",
            sa.DateTime(timezone=True),
            nullable=False,
            server_default=sa.text("CURRENT_TIMESTAMP"),
        ),
    )
    op.create_check_constraint(
        "ck_inference_nodes_administrative_state",
        "inference_nodes",
        "administrative_state IN ('active', 'maintenance', 'removed')",
    )
    op.create_index(
        "ix_inference_nodes_administrative_state",
        "inference_nodes",
        ["administrative_state"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_inference_nodes_administrative_state",
        table_name="inference_nodes",
    )
    op.drop_constraint(
        "ck_inference_nodes_administrative_state",
        "inference_nodes",
        type_="check",
    )
    op.drop_column("inference_nodes", "administrative_state_changed_at")
    op.drop_column("inference_nodes", "administrative_state")
