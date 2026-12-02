"""The API gateway's retry on another replica, an administrator's setting.

``control_plane_settings.api_gateway_retries_enabled``, ``api_gateway_retry_max_attempts``
and ``api_gateway_retry_backoff_milliseconds``: set with PUT
/api/config/api-gateway-retries and read by the API gateway (its role is granted the
three columns at the next start). NULL means the default of each.

Revision ID: 0121_api_gateway_retries
Revises: 0120_replica_removal_grace
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0121_api_gateway_retries"
down_revision = "0120_replica_removal_grace"
branch_labels = None
depends_on = None

COLUMNS = (
    ("api_gateway_retries_enabled", sa.Boolean()),
    ("api_gateway_retry_max_attempts", sa.Integer()),
    ("api_gateway_retry_backoff_milliseconds", sa.Integer()),
)


def upgrade() -> None:
    for name, column_type in COLUMNS:
        op.add_column("control_plane_settings", sa.Column(name, column_type, nullable=True))


def downgrade() -> None:
    for name, _column_type in reversed(COLUMNS):
        op.drop_column("control_plane_settings", name)
