"""The audit log's trigger kinds are the three the control plane writes.

``control_plane_audit_log.trigger_kind`` is checked against ``'api'``, ``'grpc'`` and
``'internal'``: a command of the API, a call of an inference node, and the control
plane's own code. The check named a fourth kind, ``'scheduler'``, that no release ever
wrote, so no existing row holds it, and a vocabulary keeps only the values the code
uses (docs/architecture/audit-log.md, "Triggers"). PostgreSQL validates every existing
row when the narrowed check is added: a row with another kind fails the upgrade loudly
and changes nothing. The downgrade restores the wider check.

Revision ID: 0133_audit_trigger_kind_check
Revises: 0132_retrieval_failed_at
"""

from __future__ import annotations

from alembic import op

revision = "0133_audit_trigger_kind_check"
down_revision = "0132_retrieval_failed_at"
branch_labels = None
depends_on = None

TABLE = "control_plane_audit_log"
TRIGGER_KIND_CHECK = "ck_audit_log_trigger_kind"


def upgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(TRIGGER_KIND_CHECK, type_="check")
        batch_op.create_check_constraint(
            TRIGGER_KIND_CHECK, "trigger_kind IN ('api', 'grpc', 'internal')"
        )


def downgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(TRIGGER_KIND_CHECK, type_="check")
        batch_op.create_check_constraint(
            TRIGGER_KIND_CHECK, "trigger_kind IN ('api', 'grpc', 'scheduler', 'internal')"
        )
