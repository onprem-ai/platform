"""The audit log's actor_username goes nullable: the control plane itself
acting with no specific user carries NULL, never an invented sentinel
string. The no-invented-values rule (CLAUDE.md) forbids the sentinel.

Revision ID: 0044_audit_actor_null
Revises: 0043_audit_log
Create Date: 2026-09-21
"""

from alembic import op
import sqlalchemy as sa

revision = "0044_audit_actor_null"
down_revision = "0043_audit_log"
branch_labels = None
depends_on = None


def upgrade() -> None:
    # The sentinel rows (actor_username = 'system' with no user id) become
    # NULL rows: the honest value for "no specific user".
    op.execute(
        "UPDATE control_plane_audit_log "
        "SET actor_username = NULL "
        "WHERE actor_kind = 'system' AND actor_user_id IS NULL "
        "AND actor_username = 'system'"
    )
    op.alter_column(
        "control_plane_audit_log",
        "actor_username",
        existing_type=sa.String(255),
        nullable=True,
    )


def downgrade() -> None:
    op.alter_column(
        "control_plane_audit_log",
        "actor_username",
        existing_type=sa.String(255),
        nullable=False,
    )
    op.execute(
        "UPDATE control_plane_audit_log "
        "SET actor_username = 'system' "
        "WHERE actor_kind = 'system' AND actor_user_id IS NULL "
        "AND actor_username IS NULL"
    )
