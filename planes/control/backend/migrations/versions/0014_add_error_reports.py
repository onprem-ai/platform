"""Error reports: one row per unexpected failure on either plane, and the package settings.

Design: ``docs/architecture/error-reports.md``, "Storage on the control plane". One table holds the
rows of both planes; the package itself stays where it was written until an operator
retrieves it, which is why ``package_location``, ``package_path`` and ``package_state``
are columns rather than assumptions.

``coalescing_key`` is stored, not computed at query time: the key covers eight columns
plus a hash of ``involved_object_ids``, and indexing a stored sha256 hex digest is one
narrow index instead of an eight-column one. The writer computes it (control_plane/
error_reports/domain.py) so PostgreSQL and SQLite agree without a database function.

``event_sequence`` is NULL for control-plane reports and carries the inference node's
per-node sequence for node reports, so ``ControlHello.last_received_event_sequence``
resumes replica events and error reports from one cursor.

Rows are never evicted; only packages are. The four settings columns are nullable and
NULL means "the default" (``<data directory>/error-reports`` and 2 GiB).

Revision ID: 0014
Revises: 0013
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0014"
down_revision = "0013"
branch_labels = None
depends_on = None

JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")

# (name, type) pairs rather than sa.Column instances: a Column object cannot be added to
# two tables, and Column.copy() is deprecated on this SQLAlchemy version.
SETTINGS_COLUMNS: tuple[tuple[str, sa.types.TypeEngine], ...] = (
    ("error_report_package_directory", sa.String(length=1024)),
    ("error_report_package_cap_bytes", sa.BigInteger()),
    ("inference_node_error_report_package_directory", sa.String(length=1024)),
    ("inference_node_error_report_package_cap_bytes", sa.BigInteger()),
)


def upgrade() -> None:
    op.create_table(
        "error_reports",
        sa.Column("error_report_id", sa.String(length=36), nullable=False),
        sa.Column("occurred_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_occurred_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("occurrence_count", sa.Integer(), nullable=False),
        sa.Column("plane", sa.String(length=48), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=True),
        sa.Column("domain", sa.String(length=64), nullable=False),
        sa.Column("operation", sa.String(length=255), nullable=False),
        sa.Column("error_code", sa.String(length=64), nullable=False),
        sa.Column("error_message", sa.Text(), nullable=False),
        sa.Column("error_retryable", sa.Boolean(), nullable=False),
        sa.Column("error_context", JSON_TYPE, nullable=False),
        sa.Column("exception_class_name", sa.String(length=255), nullable=False),
        sa.Column("source_file", sa.String(length=512), nullable=False),
        sa.Column("source_function", sa.String(length=255), nullable=False),
        sa.Column("source_line", sa.Integer(), nullable=False),
        sa.Column("involved_object_ids", JSON_TYPE, nullable=False),
        sa.Column("correlation_id", sa.String(length=64), nullable=True),
        sa.Column("username", sa.String(length=128), nullable=True),
        sa.Column("client_ip", sa.String(length=64), nullable=True),
        sa.Column("package_location", sa.String(length=32), nullable=False),
        sa.Column("package_state", sa.String(length=32), nullable=False),
        sa.Column("package_state_reason", sa.Text(), nullable=True),
        sa.Column("package_path", sa.String(length=1024), nullable=True),
        sa.Column("package_size_bytes", sa.BigInteger(), nullable=False),
        sa.Column("package_files", JSON_TYPE, nullable=False),
        sa.Column("retrieved_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("event_sequence", sa.BigInteger(), nullable=True),
        sa.Column("coalescing_key", sa.String(length=64), nullable=False),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint("error_report_id", name="pk_error_reports"),
    )
    op.create_index("ix_error_reports_occurred_at", "error_reports", ["occurred_at"])
    op.create_index("ix_error_reports_plane", "error_reports", ["plane"])
    op.create_index("ix_error_reports_inference_node_id", "error_reports", ["inference_node_id"])
    op.create_index("ix_error_reports_coalescing_key", "error_reports", ["coalescing_key"])

    with op.batch_alter_table("control_plane_settings") as batch:
        for name, type_ in SETTINGS_COLUMNS:
            batch.add_column(sa.Column(name, type_, nullable=True))


def downgrade() -> None:
    with op.batch_alter_table("control_plane_settings") as batch:
        batch.drop_column("error_report_package_directory")
        batch.drop_column("error_report_package_cap_bytes")
        batch.drop_column("inference_node_error_report_package_directory")
        batch.drop_column("inference_node_error_report_package_cap_bytes")

    op.drop_index("ix_error_reports_coalescing_key", table_name="error_reports")
    op.drop_index("ix_error_reports_inference_node_id", table_name="error_reports")
    op.drop_index("ix_error_reports_plane", table_name="error_reports")
    op.drop_index("ix_error_reports_occurred_at", table_name="error_reports")
    op.drop_table("error_reports")
