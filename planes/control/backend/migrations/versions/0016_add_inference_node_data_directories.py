"""Where an inference node keeps its files, as it reported them.

An inference node's data directory, its database file, its model weights root and the
directory its error report packages are written to are installation settings: the
environment the node's service was installed with chooses them, and nothing in the
control plane changes them. The node reports them in every ``NodeSnapshot`` so an
operator can read them on the Configuration page instead of opening a shell on the node.

One JSON column rather than four text columns: the four paths are one reported object,
they are replaced together by every snapshot, and nothing queries or joins on an
individual path. NULL means no snapshot has carried them yet -- an inference node running
a release that predates the field, or one that has never connected.

Revision ID: 0016
Revises: 0015
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects.postgresql import JSONB

revision = "0016"
down_revision = "0015"
branch_labels = None
depends_on = None

TABLE = "inference_nodes"
COLUMN = "data_directories"


def upgrade() -> None:
    op.add_column(
        TABLE,
        sa.Column(
            COLUMN,
            sa.JSON().with_variant(JSONB, "postgresql"),
            nullable=True,
        ),
    )


def downgrade() -> None:
    op.drop_column(TABLE, COLUMN)
