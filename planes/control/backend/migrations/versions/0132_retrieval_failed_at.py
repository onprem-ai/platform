"""When the last retrieval of an error report package failed.

``error_reports.retrieval_failed_at``: set when a retrieval from an inference node fails
(the node refused, the checksum or the unpacking failed, object storage could not take
the package, the transfer ran out of time), cleared when the package is retrieved. The
automatic retrieval waits a backoff after it and tries the node's packages that never
failed first, so a package that always fails is not uploaded again and again and does
not hold back every newer package on the node. Why it failed stays in
``package_state_reason``. NULL for every existing row: no failure time was recorded
before this column.

Revision ID: 0132_retrieval_failed_at
Revises: 0131_replica_ocr_benchmark_image
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0132_retrieval_failed_at"
down_revision = "0131_replica_ocr_benchmark_image"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "error_reports",
        sa.Column("retrieval_failed_at", sa.DateTime(timezone=True), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("error_reports", "retrieval_failed_at")
