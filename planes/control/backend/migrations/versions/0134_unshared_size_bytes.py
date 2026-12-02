"""The bytes of a cached file set that no other set shares.

``observed_inference_node_cached_file_sets.unshared_size_bytes``: the part of
``size_bytes`` whose files have no name in another cached file set on the node (sets
with the same files share them as hard links), so what removing the set frees. NULL
until the node reports it: a node of an earlier release does not measure it.

Revision ID: 0134_unshared_size_bytes
Revises: 0133_audit_trigger_kind_check
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0134_unshared_size_bytes"
down_revision = "0133_audit_trigger_kind_check"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "observed_inference_node_cached_file_sets",
        sa.Column("unshared_size_bytes", sa.BigInteger(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("observed_inference_node_cached_file_sets", "unshared_size_bytes")
