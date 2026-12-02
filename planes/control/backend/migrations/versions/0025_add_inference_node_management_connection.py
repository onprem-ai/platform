"""The inference node's own management-stream connection report.

The lifecycle managers now report the management connection the contract
has always reserved (CONNECTION_KIND_MANAGEMENT): the control-plane
management address the node dialed and the phase at reporting time. The
report names the endpoint; the session-lease view in ``connection_status``
remains the authoritative liveness signal, because a node cannot report
over a stream that is down.

Revision ID: 0025
Revises: 0024
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects.postgresql import JSONB

revision = "0025"
down_revision = "0024"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column(
            "management_connection",
            sa.JSON().with_variant(JSONB, "postgresql"),
            nullable=True,
        ),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "management_connection")
