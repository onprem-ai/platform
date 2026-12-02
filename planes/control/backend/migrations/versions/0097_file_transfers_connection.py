"""Inference nodes report their latest new connection to the control plane for a file transfer.

``inference_nodes`` gains ``file_transfers_connection``, the node's report echo of the
connection status of kind ``CONNECTION_KIND_FILE_TRANSFERS``, stored like
``inference_gateway_connection`` and ``management_connection``. A node whose held
connection to the control plane stays up can still fail every new connection (for
example when the control plane's certificate no longer names the address the node
dials); this column is where that report lands. NULL until the node reports one.

Revision ID: 0097_file_transfers_connection
Revises: 0096_management_address_mode
Create Date: 2026-10-20
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0097_file_transfers_connection"
down_revision = "0096_management_address_mode"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "file_transfers_connection",
            sa.JSON().with_variant(postgresql.JSONB(), "postgresql"),
            nullable=True,
        ),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "file_transfers_connection")
