"""When an operator paused a download on an inference node.

A cached file set or a model image an operator paused keeps the time of the pause in
``paused_at`` on its desired row; NULL while it is not paused. The desired state tells
the node, which stops the download and keeps what it has (CachedFileSetSpec.paused,
ModelImageSpec.paused).

Revision ID: 0143_download_paused_at
Revises: 0142_lan_url_certificate_name
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0143_download_paused_at"
down_revision = "0142_lan_url_certificate_name"
branch_labels = None
depends_on = None

_TABLES = ("desired_inference_node_cached_file_sets", "desired_inference_node_model_images")


def upgrade() -> None:
    for table in _TABLES:
        op.add_column(table, sa.Column("paused_at", sa.DateTime(timezone=True), nullable=True))


def downgrade() -> None:
    for table in _TABLES:
        op.drop_column(table, "paused_at")
