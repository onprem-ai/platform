"""The audit log stops chaining record hashes.

``record_hash`` and ``previous_record_hash`` are dropped with the index on
``record_hash``. Nothing ever verified the chain, anyone able to write the table
could recompute it, and every write had to read the latest hash first, which
forks the chain under concurrent writers. Tamper protection is the database
permission and an off-host copy instead (GitHub issue #98).

The downgrade restores the two columns empty: the dropped hashes are gone, and
inventing values for them would put a chain on record that was never written.
``record_hash`` therefore comes back nullable.

Revision ID: 0054_audit_log_no_hash_chain
Revises: 0053_session_end_failure
Create Date: 2026-09-27
"""

from alembic import op
import sqlalchemy as sa

revision = "0054_audit_log_no_hash_chain"
down_revision = "0053_session_end_failure"
branch_labels = None
depends_on = None

_RECORD_HASH_INDEX = "ix_control_plane_audit_log_record_hash"


def upgrade() -> None:
    op.drop_index(_RECORD_HASH_INDEX, table_name="control_plane_audit_log")
    with op.batch_alter_table("control_plane_audit_log") as batch:
        batch.drop_column("record_hash")
        batch.drop_column("previous_record_hash")


def downgrade() -> None:
    with op.batch_alter_table("control_plane_audit_log") as batch:
        batch.add_column(sa.Column("previous_record_hash", sa.String(64), nullable=True))
        batch.add_column(sa.Column("record_hash", sa.String(64), nullable=True))
    op.create_index(_RECORD_HASH_INDEX, "control_plane_audit_log", ["record_hash"])
