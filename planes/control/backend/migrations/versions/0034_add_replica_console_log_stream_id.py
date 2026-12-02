"""The deployment console log stream id on the observed replica status.

The node mints one console log stream per inference service replica
deployment run and names it on the replica's status
(docs/proposals/console-log-streaming.md); the row carries the id to the
inventory, where the console log panel binds it. Empty when no stream
exists -- a direct-process replica, an adopted one, a node without the
console log seams wired.

Revision ID: 0034
Revises: 0033
"""

import sqlalchemy as sa
from alembic import op

revision = "0034"
down_revision = "0033"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "observed_inference_service_replica_statuses",
        sa.Column("console_log_stream_id", sa.String(length=36), nullable=False, server_default=""),
    )


def downgrade() -> None:
    op.drop_column("observed_inference_service_replica_statuses", "console_log_stream_id")
