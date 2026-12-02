"""Console log follows, and why a finished console log has no archive.

``console_log_follows`` is the authoritative record of one console log follow
(docs/proposals/console-log-follow.md): the followed stream's id (minted by the
control plane), the inference node, the followed replica, the requesting user, and
the lease. The instance holding the node's management stream reads it before it sends
the node a follow request or a stop.

``console_log_streams.archive_unavailable_reason`` says, in operator words, why a
finished stream has no archive. Existing rows gain NULL: nothing was recorded for
them, and inventing a reason would put one on record that never happened.

Revision ID: 0055_console_log_follows
Revises: 0054_audit_log_no_hash_chain
Create Date: 2026-09-27
"""

import sqlalchemy as sa
from alembic import op

revision = "0055_console_log_follows"
down_revision = "0054_audit_log_no_hash_chain"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("console_log_streams") as batch:
        batch.add_column(sa.Column("archive_unavailable_reason", sa.Text(), nullable=True))
    op.create_table(
        "console_log_follows",
        sa.Column("console_log_stream_id", sa.String(36), nullable=False),
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            nullable=False,
        ),
        sa.Column("inference_service_replica_id", sa.String(64), nullable=False),
        sa.Column(
            "requested_by_user_id",
            sa.Uuid(),
            sa.ForeignKey("users.user_id"),
            nullable=False,
        ),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("follow_until", sa.DateTime(timezone=True), nullable=False),
        sa.Column("stopped_at", sa.DateTime(timezone=True), nullable=True),
        sa.PrimaryKeyConstraint("console_log_stream_id", name="pk_console_log_follows"),
    )
    op.create_index(
        "ix_console_log_follows_inference_node_id",
        "console_log_follows",
        ["inference_node_id"],
    )
    op.create_index(
        "ix_console_log_follows_follow_until",
        "console_log_follows",
        ["follow_until"],
    )


def downgrade() -> None:
    op.drop_index("ix_console_log_follows_follow_until", table_name="console_log_follows")
    op.drop_index(
        "ix_console_log_follows_inference_node_id", table_name="console_log_follows"
    )
    op.drop_table("console_log_follows")
    with op.batch_alter_table("console_log_streams") as batch:
        batch.drop_column("archive_unavailable_reason")
