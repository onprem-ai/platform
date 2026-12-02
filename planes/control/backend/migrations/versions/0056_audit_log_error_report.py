"""Audit records name the error report written for the attempt.

``error_report_id`` is set when a refused or failed command wrote an error report,
so the /audit page links the record to its report. It is a reference, not a
foreign key: reports are evicted to their cap while audit records stay. NULL for
every existing record -- the pairing was never stored, and matching reports to
records by time and node afterwards would be a guess.

Revision ID: 0056_audit_log_error_report
Revises: 0055_console_log_follows
Create Date: 2026-09-27
"""

from alembic import op
import sqlalchemy as sa

revision = "0056_audit_log_error_report"
down_revision = "0055_console_log_follows"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_audit_log",
        sa.Column("error_report_id", sa.String(length=64), nullable=True),
    )
    op.create_index(
        "ix_audit_log_error_report", "control_plane_audit_log", ["error_report_id"]
    )


def downgrade() -> None:
    op.drop_index("ix_audit_log_error_report", table_name="control_plane_audit_log")
    op.drop_column("control_plane_audit_log", "error_report_id")
