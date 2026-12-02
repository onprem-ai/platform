"""Rows only an inference node on a release before 4.4.0 wrote are removed.

Every inference node this control plane accepts runs 4.4.0 or later, and two kinds of
stored row exist only because an earlier node wrote them:

- A software update notice without an ``event_id`` or an ``event_sequence``: a node
  before the software update event stream sent its notices without them. Every node
  since sends both (its outbox refuses an event without an id, and numbers each event
  from 1), so the columns become NOT NULL. The notices are deleted, not backfilled:
  an id or a sequence the node never sent cannot be made up.
- An inference node's ``data_directories`` report without ``model_weights_directory``:
  a node before that field reported only its data directory. The report is cleared to
  NULL ("not reported yet"), the state every node is in before its first snapshot,
  and the node's next snapshot writes it again whole; no path is inferred for it.

Revision ID: 0094_pre_4_4_0_node_rows
Revises: 0093_gateway_upstreams
Create Date: 2026-10-17
"""

import sqlalchemy as sa
from alembic import op

revision = "0094_pre_4_4_0_node_rows"
down_revision = "0093_gateway_upstreams"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute(
        "DELETE FROM software_update_notices "
        "WHERE event_id IS NULL OR event_sequence IS NULL"
    )
    with op.batch_alter_table("software_update_notices") as batch:
        batch.alter_column("event_id", existing_type=sa.String(length=64), nullable=False)
        batch.alter_column("event_sequence", existing_type=sa.BigInteger(), nullable=False)

    connection = op.get_bind()
    inference_nodes = sa.table(
        "inference_nodes",
        sa.column("inference_node_id"),
        sa.column("data_directories", sa.JSON()),
    )
    rows = connection.execute(
        sa.select(inference_nodes.c.inference_node_id, inference_nodes.c.data_directories).where(
            inference_nodes.c.data_directories.is_not(None)
        )
    ).all()
    for inference_node_id, directories in rows:
        if "model_weights_directory" in directories:
            continue
        connection.execute(
            sa.update(inference_nodes)
            .where(inference_nodes.c.inference_node_id == inference_node_id)
            # sa.null(): SQL NULL, the state of a node that never reported; None on a
            # JSON column would store the JSON value null instead.
            .values(data_directories=sa.null())
        )


def downgrade() -> None:
    # The columns may hold NULL again. The deleted notices and the cleared reports are
    # not restored: they named nothing a release this downgrades to needs, and each
    # node's next snapshot reports its directories again.
    with op.batch_alter_table("software_update_notices") as batch:
        batch.alter_column("event_sequence", existing_type=sa.BigInteger(), nullable=True)
        batch.alter_column("event_id", existing_type=sa.String(length=64), nullable=True)
