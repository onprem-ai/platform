"""The system user becomes an explicit property of the row.

Identifying the system user by its username was a convention a reader had to
know; ``is_system`` says it on the row itself. The setup gate filters on the
property, so renaming the account -- or any future string -- cannot change
who counts as a human.
"""

import sqlalchemy as sa
from alembic import op

revision = "0032"
down_revision = "0031"
branch_labels = None
depends_on = None

SYSTEM_USER_ID = "00000000-0000-4000-8000-000000000001"


def upgrade() -> None:
    op.add_column(
        "users",
        sa.Column("is_system", sa.Boolean(), nullable=False, server_default=sa.false()),
    )
    op.execute(
        sa.text(
            "UPDATE users SET is_system = true WHERE user_id = CAST(:user_id AS uuid)"
        ).bindparams(user_id=SYSTEM_USER_ID)
    )


def downgrade() -> None:
    op.drop_column("users", "is_system")
