"""The node's GPU health monitoring state, as its snapshots report it.

``inference_nodes.gpu_health_monitoring_state`` ("running", "not_applicable",
"failed"), with ``gpu_health_monitoring_failure_reason`` (the complete
operator-facing reason, including the exporter's own error) and
``gpu_health_monitoring_error_report_id`` (the report the failure wrote, opened
from the Servers page). NULL until a reporting release connects: a node that has
not reported one is not read as either, so a broken monitor never looks like a
node without one (#105).

Revision ID: 0076_gpu_health_monitoring
Revises: 0075_oidc_account_url
Create Date: 2026-10-04
"""

import sqlalchemy as sa
from alembic import op

revision = "0076_gpu_health_monitoring"
down_revision = "0075_oidc_account_url"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "inference_nodes",
        sa.Column("gpu_health_monitoring_state", sa.String(length=16), nullable=True),
    )
    op.add_column(
        "inference_nodes",
        sa.Column("gpu_health_monitoring_failure_reason", sa.Text(), nullable=True),
    )
    op.add_column(
        "inference_nodes",
        sa.Column("gpu_health_monitoring_error_report_id", sa.String(length=64), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("inference_nodes", "gpu_health_monitoring_error_report_id")
    op.drop_column("inference_nodes", "gpu_health_monitoring_failure_reason")
    op.drop_column("inference_nodes", "gpu_health_monitoring_state")
