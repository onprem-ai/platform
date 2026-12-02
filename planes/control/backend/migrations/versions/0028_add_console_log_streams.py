"""The console log stream registry.

One row per console log stream the control plane has ingested a chunk from
(docs/proposals/console-log-streaming.md): identity, source, timestamps, outcome,
final sequence, and -- once the finished stream's upload completed -- the console log
archive's object key, size, and digest. The chunk text itself never enters
PostgreSQL; it lives minutes in the Redis replay window and forever in the archive.

Revision ID: 0028
Revises: 0027
"""

import sqlalchemy as sa
from alembic import op

revision = "0028"
down_revision = "0027"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "console_log_streams",
        sa.Column("console_log_stream_id", sa.String(36), nullable=False),
        sa.Column(
            "inference_node_id",
            sa.Uuid(),
            sa.ForeignKey("inference_nodes.inference_node_id"),
            nullable=False,
        ),
        sa.Column("console_log_source", sa.String(64), nullable=False),
        sa.Column("operation_reference", sa.String(255), nullable=False),
        sa.Column("started_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("finished_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("outcome", sa.String(64), nullable=True),
        sa.Column("final_sequence", sa.BigInteger(), nullable=True),
        sa.Column("archive_object_key", sa.String(512), nullable=True),
        sa.Column("archive_byte_size", sa.BigInteger(), nullable=True),
        sa.Column("archive_sha256", sa.String(64), nullable=True),
        sa.PrimaryKeyConstraint("console_log_stream_id", name="pk_console_log_streams"),
    )
    op.create_index(
        "ix_console_log_streams_inference_node_id",
        "console_log_streams",
        ["inference_node_id"],
    )
    op.create_index(
        "ix_console_log_streams_started_at",
        "console_log_streams",
        ["started_at"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_console_log_streams_started_at", table_name="console_log_streams"
    )
    op.drop_index(
        "ix_console_log_streams_inference_node_id", table_name="console_log_streams"
    )
    op.drop_table("console_log_streams")
