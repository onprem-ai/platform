"""Smoke test failures replace the per-check smoke test results.

Every smoke test check is a sample of the ``onprem_ai_control_plane_smoke_test_*`` series in
VictoriaMetrics, the one home of the checks. PostgreSQL keeps only what a metric
cannot hold: the error message of a failed check, coalesced per distinct failure
(``smoke_test_failures``), and the operator's retention of those messages (four
columns on ``control_plane_settings``; NULL means the default).

The upgrade drops ``smoke_test_results`` with every check in it: the checks are
already in the series, and the messages of the failures among them are not
carried over, because the new table's coalesced shape cannot be derived from
them honestly (no reason label was recorded). The downgrade recreates the old
table empty.

Revision ID: 0063_smoke_test_failures
Revises: 0062_control_plane_api_keys
Create Date: 2026-09-30
"""

import sqlalchemy as sa
from alembic import op

revision = "0063_smoke_test_failures"
down_revision = "0062_control_plane_api_keys"
branch_labels = None
depends_on = None

_RETENTION_COLUMNS = (
    "smoke_test_failure_retention_days",
    "smoke_test_failure_error_message_max_characters",
    "smoke_test_failure_max_count",
    "smoke_test_failure_max_count_per_routing_model",
)


def upgrade() -> None:
    op.create_table(
        "smoke_test_failures",
        sa.Column("smoke_test_failure_id", sa.Uuid(), primary_key=True),
        sa.Column("inference_service_id", sa.String(64), nullable=False),
        sa.Column("routing_model_id", sa.String(255), nullable=False),
        sa.Column("request_target", sa.Text(), nullable=False),
        sa.Column("reason", sa.String(64), nullable=False),
        sa.Column("status_code", sa.Integer(), nullable=True),
        sa.Column("error_message", sa.Text(), nullable=False),
        sa.Column("occurred_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_occurred_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("occurrence_count", sa.Integer(), nullable=False),
        sa.Column("coalescing_key", sa.String(64), nullable=False),
    )
    op.create_index(
        "ix_smoke_test_failures_last_occurred_at",
        "smoke_test_failures",
        ["last_occurred_at"],
    )
    op.create_index(
        "ix_smoke_test_failures_routing_model_id_last_occurred_at",
        "smoke_test_failures",
        ["routing_model_id", "last_occurred_at"],
    )
    op.create_index(
        "ix_smoke_test_failures_coalescing_key",
        "smoke_test_failures",
        ["coalescing_key"],
    )
    for column_name in _RETENTION_COLUMNS:
        op.add_column(
            "control_plane_settings", sa.Column(column_name, sa.Integer(), nullable=True)
        )
    op.drop_table("smoke_test_results")


def downgrade() -> None:
    op.create_table(
        "smoke_test_results",
        sa.Column("smoke_test_result_id", sa.Uuid(), primary_key=True),
        sa.Column("inference_service_id", sa.String(64), nullable=False, index=True),
        sa.Column("routing_model_id", sa.String(128), nullable=False, index=True),
        sa.Column("checked_at", sa.DateTime(timezone=True), nullable=False, index=True),
        sa.Column("ok", sa.Boolean(), nullable=False),
        sa.Column("status_code", sa.Integer(), nullable=True),
        sa.Column("latency_ms", sa.Integer(), nullable=True),
        sa.Column("error_detail", sa.Text(), nullable=True),
        sa.Column("request_target", sa.Text(), nullable=False),
    )
    for column_name in reversed(_RETENTION_COLUMNS):
        op.drop_column("control_plane_settings", column_name)
    op.drop_table("smoke_test_failures")
