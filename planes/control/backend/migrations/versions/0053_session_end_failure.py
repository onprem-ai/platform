"""Inference node sessions record the failure that ended them.

``end_error_code`` and ``end_error_report_id`` are set when a failure ended a node's
management stream: the failure's error code and the error report written for it. The
Servers page shows them on a disconnected node's card. Both are NULL for every existing
session: none recorded a failure, and a session that ends normally never carries one.

Revision ID: 0053_session_end_failure
Revises: 0052_notice_event_stream
Create Date: 2026-09-27
"""

from alembic import op
import sqlalchemy as sa

revision = "0053_session_end_failure"
down_revision = "0052_notice_event_stream"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_node_sessions",
        sa.Column("end_error_code", sa.String(length=128), nullable=True),
    )
    op.add_column(
        "inference_node_sessions",
        sa.Column("end_error_report_id", sa.String(length=64), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("inference_node_sessions", "end_error_report_id")
    op.drop_column("inference_node_sessions", "end_error_code")
