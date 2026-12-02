"""What a retrieval from an inference node needs on the error report row.

Design: ``docs/architecture/error-reports.md``, "Retrieving a package". A row moves to
RETRIEVING when the request goes down the node's connection, and back out of it when the
package arrives, when the node reports it cannot send it, or when the transfer runs out of
time. The transfer that would do the last of those lives in one backend instance's memory,
so an instance that stops mid-retrieval leaves a row RETRIEVING that nothing can end.

``retrieval_started_at`` is the moment the deadline is measured from, and it is the only
thing that lets any backend instance tell a retrieval that is still running from one whose
instance is gone. ``retrieval_collected_package_state`` and its reason are what the row
said before the retrieval overwrote it with RETRIEVING -- the state the package must
return to, which cannot be inferred afterwards because a failed attempt leaves its own
reason on an AVAILABLE row. All three are NULL when no retrieval is running.

Revision ID: 0015
Revises: 0014
"""

from alembic import op
import sqlalchemy as sa

revision = "0015"
down_revision = "0014"
branch_labels = None
depends_on = None

COLUMNS = {
    "retrieval_started_at": lambda: sa.DateTime(timezone=True),
    "retrieval_collected_package_state": lambda: sa.String(32),
    "retrieval_collected_package_state_reason": lambda: sa.Text(),
}


def upgrade() -> None:
    with op.batch_alter_table("error_reports") as batch:
        for name, column_type in COLUMNS.items():
            batch.add_column(sa.Column(name, column_type(), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table("error_reports") as batch:
        for name in COLUMNS:
            batch.drop_column(name)
