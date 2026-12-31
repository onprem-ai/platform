"""When a replica last used a cached fileset or a model image on an inference node.

``observed_inference_node_cached_file_sets.last_used_at`` and
``observed_inference_node_model_images.last_used_at``: the node's report of when a
replica that mounted the fileset or ran the image was last released, so an operator
sees what has not been used for long. NULL when none has been since the node records
it, for what the node did not create or pull, and for a node of an earlier release.

Revision ID: 0143_last_used_at
Revises: 0142_lan_url_certificate_name
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0143_last_used_at"
down_revision = "0142_lan_url_certificate_name"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "observed_inference_node_cached_file_sets",
        sa.Column("last_used_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.add_column(
        "observed_inference_node_model_images",
        sa.Column("last_used_at", sa.DateTime(timezone=True), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("observed_inference_node_model_images", "last_used_at")
    op.drop_column("observed_inference_node_cached_file_sets", "last_used_at")
