"""The error trace policy's stored rules.

``error_trace_rules``: the rules an administrator stored, matched in ``position``
order before the shipped defaults (which are code, not rows), deciding which traces a
failed request leaves -- an error report, an audit event, a log line, a count in the
refused-request series (docs/architecture/error-trace-policy.md). Every field is a
typed column with a check constraint; the table starts empty, so the shipped defaults
alone apply until an administrator stores a rule.

Revision ID: 0080_error_trace_rules
Revises: 0079_node_update_unavailable
Create Date: 2026-10-08
"""

import sqlalchemy as sa
from alembic import op

revision = "0080_error_trace_rules"
down_revision = "0079_node_update_unavailable"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "error_trace_rules",
        sa.Column("error_trace_rule_id", sa.Uuid(), primary_key=True),
        sa.Column("position", sa.Integer(), nullable=False),
        sa.Column("caller", sa.String(16), nullable=False),
        sa.Column("authentication", sa.String(32), nullable=False),
        sa.Column("status", sa.String(255), nullable=False),
        sa.Column("path", sa.String(1024), nullable=False),
        sa.Column("error_report", sa.Boolean(), nullable=False),
        sa.Column("audit", sa.Boolean(), nullable=False),
        sa.Column("metric", sa.Boolean(), nullable=False),
        sa.Column("log_level", sa.String(16), nullable=False),
        sa.UniqueConstraint("position", name="uq_error_trace_rules_position"),
        sa.CheckConstraint("position >= 1", name="ck_error_trace_rules_position"),
        sa.CheckConstraint(
            "caller IN ('ui', 'api', 'mcp', '*')", name="ck_error_trace_rules_caller"
        ),
        sa.CheckConstraint(
            "authentication IN ('authenticated', 'unauthenticated', 'rejected', '*')",
            name="ck_error_trace_rules_authentication",
        ),
        sa.CheckConstraint("status <> ''", name="ck_error_trace_rules_status_not_empty"),
        sa.CheckConstraint("path <> ''", name="ck_error_trace_rules_path_not_empty"),
        sa.CheckConstraint(
            "log_level IN ('off', 'info', 'warning', 'error')",
            name="ck_error_trace_rules_log_level",
        ),
    )


def downgrade() -> None:
    op.drop_table("error_trace_rules")
