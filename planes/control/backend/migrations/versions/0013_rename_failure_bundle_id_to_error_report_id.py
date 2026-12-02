"""Rename ``failure_bundle_id`` to ``error_report_id`` on the replica events table.

The error report package (docs/architecture/error-reports.md, "Vocabulary") replaces the
"failure bundle"; the contract field
``InferenceServiceReplicaEvent.error_report_id`` names the report the node wrote for a
replica that ended FAILED. One concept, one name, so the column follows the contract.

``batch_alter_table`` makes the rename work on SQLite (table recreation) and PostgreSQL
(plain ALTER) alike. Values are kept; the downgrade is the exact reverse.

Revision ID: 0013
Revises: 0012
"""

from alembic import op

revision = "0013"
down_revision = "0012"
branch_labels = None
depends_on = None

TABLE = "observed_inference_service_replica_events"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch:
        batch.alter_column("failure_bundle_id", new_column_name="error_report_id")


def downgrade() -> None:
    with op.batch_alter_table(TABLE) as batch:
        batch.alter_column("error_report_id", new_column_name="failure_bundle_id")
