"""The audit log refuses changes: a recorded action is never updated or deleted.

The control plane writes an audit record once and never acts on it again
(``control_plane/audit.py``). Until now that was a promise of the code only: the
control plane's database role may update and delete any row. Two triggers make the
table insert-only for every role that writes through PostgreSQL's ordinary paths:
an UPDATE or DELETE of a row, and a TRUNCATE of the table, raise an error naming the
table, so a defect, or an attacker with the control plane's database access, cannot
quietly rewrite who did what.

What it does not stop: the table's owner can drop the triggers. A separate,
insert-only database role for the control plane and an off-host copy of the audit
records are the stronger answers, tracked in issue #98. A migration that must change
existing audit rows (a backfill) disables the triggers for its own statements and
says so.

Revision ID: 0090_audit_log_insert_only
Revises: 0089_api_key_scopes
Create Date: 2026-10-14
"""

from alembic import op

revision = "0090_audit_log_insert_only"
down_revision = "0089_api_key_scopes"
branch_labels = None
depends_on = None

REFUSE_FUNCTION = "control_plane_audit_log_refuse_change"


def upgrade() -> None:
    op.execute(
        f"""
        CREATE FUNCTION {REFUSE_FUNCTION}() RETURNS trigger
        LANGUAGE plpgsql AS $$
        BEGIN
            RAISE EXCEPTION 'control_plane_audit_log is insert-only: % refused', TG_OP
                USING ERRCODE = 'insufficient_privilege',
                      HINT = 'An audit record is written once and never changed or deleted.';
        END;
        $$
        """
    )
    op.execute(
        f"""
        CREATE TRIGGER control_plane_audit_log_no_update_or_delete
        BEFORE UPDATE OR DELETE ON control_plane_audit_log
        FOR EACH ROW EXECUTE FUNCTION {REFUSE_FUNCTION}()
        """
    )
    op.execute(
        f"""
        CREATE TRIGGER control_plane_audit_log_no_truncate
        BEFORE TRUNCATE ON control_plane_audit_log
        FOR EACH STATEMENT EXECUTE FUNCTION {REFUSE_FUNCTION}()
        """
    )


def downgrade() -> None:
    op.execute("DROP TRIGGER control_plane_audit_log_no_truncate ON control_plane_audit_log")
    op.execute("DROP TRIGGER control_plane_audit_log_no_update_or_delete ON control_plane_audit_log")
    op.execute(f"DROP FUNCTION {REFUSE_FUNCTION}()")
