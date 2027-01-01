"""Opt in to streamed engine responses for non-streaming clients."""

import sqlalchemy as sa
from alembic import op

revision = "0146_gateway_engine_streaming"
down_revision = "0145_download_paused_at"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("api_gateway_stream_for_non_streaming_clients", sa.Boolean(),
                  nullable=False, server_default=sa.false()),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "api_gateway_stream_for_non_streaming_clients")
