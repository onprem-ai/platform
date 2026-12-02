"""Software update notices join the node's event streams: event id and sequence.

An inference node delivers its software update notices on their own event stream,
at least once, each carrying the node's ``event_id`` and its ``event_sequence`` in that
stream. ``event_id`` makes a replayed notice harmless (unique; the second arrival is
ignored); ``event_sequence`` is what ``ControlHello`` hands back so the node resumes the
stream where the control plane got to. Both are NULL for every notice stored before
this revision: none was ever recorded, and a notice from a node that predates the
stream carries neither.

Revision ID: 0052_notice_event_stream
Revises: 0051_inference_node_addresses
Create Date: 2026-09-26
"""

from alembic import op
import sqlalchemy as sa

revision = "0052_notice_event_stream"
down_revision = "0051_inference_node_addresses"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("software_update_notices") as batch:
        batch.add_column(sa.Column("event_id", sa.String(length=64), nullable=True))
        batch.add_column(sa.Column("event_sequence", sa.BigInteger(), nullable=True))
        batch.create_unique_constraint("uq_software_update_notices_event_id", ["event_id"])
    op.create_index(
        "ix_software_update_notices_node_sequence",
        "software_update_notices",
        ["inference_node_id", "event_sequence"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_software_update_notices_node_sequence", table_name="software_update_notices"
    )
    with op.batch_alter_table("software_update_notices") as batch:
        batch.drop_constraint("uq_software_update_notices_event_id", type_="unique")
        batch.drop_column("event_sequence")
        batch.drop_column("event_id")
