"""The audit log's trigger kinds gain ``mcp``: an action taken through the MCP endpoint.

``control_plane_audit_log.trigger_kind`` is checked against ``'api'``, ``'mcp'``,
``'grpc'`` and ``'internal'``: a command of the API, a command an agent sent through the
MCP endpoint, a call of an inference node, and the control plane's own code
(docs/architecture/audit-log.md, "Triggers"). Every existing record keeps its kind.

The downgrade restores the check without ``'mcp'``. An audit record is written once and
never changed or deleted, so the downgrade rewrites none: PostgreSQL validates every
existing row when the narrower check is added, and while a record with ``'mcp'`` exists
the downgrade fails loudly and changes nothing.

Revision ID: 0139_audit_trigger_kind_mcp
Revises: 0138_api_key_source_ranges
"""

from __future__ import annotations

from alembic import op

revision = "0139_audit_trigger_kind_mcp"
down_revision = "0138_api_key_source_ranges"
branch_labels = None
depends_on = None

TABLE = "control_plane_audit_log"
TRIGGER_KIND_CHECK = "ck_audit_log_trigger_kind"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(TRIGGER_KIND_CHECK, type_="check")
        batch_op.create_check_constraint(
            TRIGGER_KIND_CHECK, "trigger_kind IN ('api', 'mcp', 'grpc', 'internal')"
        )


def downgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(TRIGGER_KIND_CHECK, type_="check")
        batch_op.create_check_constraint(
            TRIGGER_KIND_CHECK, "trigger_kind IN ('api', 'grpc', 'internal')"
        )
