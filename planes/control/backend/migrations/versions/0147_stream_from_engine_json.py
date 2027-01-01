"""Name both sides of the API gateway's optional stream-to-JSON conversion."""

from alembic import op

revision = "0147_stream_from_engine_json"
down_revision = "0146_gateway_engine_streaming"
branch_labels = None
depends_on = None

_TABLE = "control_plane_settings"
_OLD = "api_gateway_stream_for_non_streaming_clients"
_NEW = "api_gateway_stream_from_engine_return_json"


def upgrade() -> None:
    op.alter_column(_TABLE, _OLD, new_column_name=_NEW)


def downgrade() -> None:
    op.alter_column(_TABLE, _NEW, new_column_name=_OLD)
