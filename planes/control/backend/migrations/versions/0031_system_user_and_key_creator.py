"""The system user and key attribution by creator.

``api_gateway_keys`` drops ``purpose`` -- the key's unique ``name`` already
carries the service identity, and a second spelling of it could disagree.
Attribution moves to ``created_by_user_id``, tightened back to NOT NULL: a
seeded, non-loginable **system user** is the creator of the control plane's
own service keys, so every key row has a real actor and "who created this"
is answered by the same join everywhere.
"""

import sqlalchemy as sa
from alembic import op

revision = "0031"
down_revision = "0030"
branch_labels = None
depends_on = None

#: The system user's fixed id: stable across environments so the code and the
#: migration reference the same actor without a lookup.
SYSTEM_USER_ID = "00000000-0000-4000-8000-000000000001"


def upgrade() -> None:
    # The system user: no password (login is impossible), not an admin.
    op.execute(
        sa.text(
            """
            INSERT INTO users (user_id, username, email, password_hash, is_admin, is_active, created_at)
            VALUES (
                CAST(:user_id AS uuid), 'system', NULL, '', false, true, now()
            )
            ON CONFLICT (username) DO NOTHING
            """
        ).bindparams(user_id=SYSTEM_USER_ID)
    )
    # Existing service keys (created with no user) become the system user's.
    op.execute(
        sa.text(
            "UPDATE api_gateway_keys SET created_by_user_id = CAST(:user_id AS uuid) "
            "WHERE created_by_user_id IS NULL"
        ).bindparams(user_id=SYSTEM_USER_ID)
    )
    # Attribution is mandatory: every key has a creator.
    op.alter_column("api_gateway_keys", "created_by_user_id", nullable=False)
    op.drop_index("ix_api_gateway_keys_purpose", table_name="api_gateway_keys")
    op.drop_column("api_gateway_keys", "purpose")


def downgrade() -> None:
    op.add_column(
        "api_gateway_keys",
        sa.Column("purpose", sa.Text(), nullable=True),
    )
    op.create_index(
        "ix_api_gateway_keys_purpose",
        "api_gateway_keys",
        ["purpose"],
        unique=False,
    )
    op.alter_column("api_gateway_keys", "created_by_user_id", nullable=True)
    op.execute(
        sa.text(
            "UPDATE api_gateway_keys SET created_by_user_id = NULL "
            "WHERE created_by_user_id = CAST(:user_id AS uuid)"
        ).bindparams(user_id=SYSTEM_USER_ID)
    )
    op.execute(
        sa.text("DELETE FROM users WHERE user_id = CAST(:user_id AS uuid)").bindparams(
            user_id=SYSTEM_USER_ID
        )
    )
