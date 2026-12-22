"""A control plane API key can be limited to the network ranges it works from.

``control_plane_api_keys.allowed_source_ranges``: the network ranges a request with the
key may come from, each one a CIDR range; one address is stored as its range (``/32``,
``/128``). NULL means the key works from any address, and every existing key starts
NULL, so every key keeps working from where it worked. Never an empty array: no limit is
NULL, and the check refuses the array that would read as "from nowhere".

The downgrade drops the column, and the limits with it: every key then works from any
address again.

Revision ID: 0138_api_key_source_ranges
Revises: 0137_agent_compaction_summary
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0138_api_key_source_ranges"
down_revision = "0137_agent_compaction_summary"
branch_labels = None
depends_on = None

TABLE = "control_plane_api_keys"
SOURCE_RANGES_CHECK = "ck_control_plane_api_keys_source_ranges_not_empty"


def upgrade() -> None:
    op.add_column(
        TABLE,
        sa.Column("allowed_source_ranges", postgresql.ARRAY(sa.Text()), nullable=True),
    )
    op.create_check_constraint(
        SOURCE_RANGES_CHECK, TABLE, "cardinality(allowed_source_ranges) >= 1"
    )


def downgrade() -> None:
    op.drop_constraint(SOURCE_RANGES_CHECK, TABLE, type_="check")
    op.drop_column(TABLE, "allowed_source_ranges")
