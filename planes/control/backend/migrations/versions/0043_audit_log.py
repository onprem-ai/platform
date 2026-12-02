"""The control plane's audit log.

Revision ID: 0043_audit_log
Revises: 0042_console_log_start_observed
Create Date: 2026-09-21
"""

from alembic import op
import sqlalchemy as sa

revision = "0043_audit_log"
down_revision = "0042_console_log_start_observed"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "control_plane_audit_log",
        sa.Column("audit_log_id", sa.Uuid(), primary_key=True),
        sa.Column(
            "occurred_at", sa.DateTime(timezone=True), nullable=False, index=True
        ),
        sa.Column("actor_kind", sa.String(16), nullable=False),
        sa.CheckConstraint(
            "actor_kind IN ('user', 'system')", name="ck_audit_log_actor_kind"
        ),
        sa.Column("actor_user_id", sa.Uuid(), nullable=True),
        sa.Column("actor_username", sa.String(255), nullable=False),
        sa.Column("client_ip", sa.String(64), nullable=True),
        sa.Column("action", sa.String(64), nullable=False, index=True),
        sa.Column("trigger_kind", sa.String(16), nullable=False, index=True),
        sa.CheckConstraint(
            "trigger_kind IN ('api', 'grpc', 'scheduler', 'internal')",
            name="ck_audit_log_trigger_kind",
        ),
        sa.Column("trigger", sa.JSON(), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=True, index=True),
        sa.Column("targets", sa.JSON(), nullable=False, server_default="[]"),
        sa.Column("parameters", sa.JSON(), nullable=True),
        sa.Column("outcome", sa.String(16), nullable=False),
        sa.CheckConstraint(
            "outcome IN ('succeeded', 'refused', 'failed')",
            name="ck_audit_log_outcome",
        ),
        sa.Column("outcome_reason", sa.String(255), nullable=True),
        # The tamper-evident chain: each record carries the sha256 of the
        # previous record's canonical serialization. NULL on the first record
        # (the chain's root); rewriting any record breaks every link after it.
        sa.Column("previous_record_hash", sa.String(64), nullable=True),
        sa.Column("record_hash", sa.String(64), nullable=False, index=True),
    )
    op.create_index(
        "ix_audit_log_occurred_at",
        "control_plane_audit_log",
        ["occurred_at"],
        postgresql_concurrently=False,
    )
    op.create_index(
        "ix_audit_log_actor_user",
        "control_plane_audit_log",
        ["actor_user_id", "occurred_at"],
    )
    op.create_index(
        "ix_audit_log_node",
        "control_plane_audit_log",
        ["inference_node_id", "occurred_at"],
    )


def downgrade() -> None:
    op.drop_table("control_plane_audit_log")
