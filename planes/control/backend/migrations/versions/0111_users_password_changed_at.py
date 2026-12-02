"""When an account's password was last set or changed.

``users.password_changed_at`` is written when a person changes their own password or an
administrator sets it, after the account was created; NULL while that never happened.
A browser session that started before it is signed out, so a password change ends the
account's other sessions.

Revision ID: 0111_users_password_changed_at
Revises: 0110_profile_display_subtitle
Create Date: 2026-11-05
"""

import sqlalchemy as sa
from alembic import op

revision = "0111_users_password_changed_at"
down_revision = "0110_profile_display_subtitle"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "users", sa.Column("password_changed_at", sa.DateTime(timezone=True), nullable=True)
    )


def downgrade() -> None:
    op.drop_column("users", "password_changed_at")
