"""Control plane API keys, owned by the user they act as; no service accounts.

The upgrade deletes every service account and drops ``users.is_service_account``,
drops ``access_tokens`` with every row in it, and creates
``control_plane_api_keys`` empty. Users create control plane API keys under
Settings -> MCP access, and may opt in to keeping an encrypted copy of each
(``encrypted_secret_value``).

An env file a service account created or changed is operator data the upgrade
will not delete, so the upgrade stops and names those env files instead.

Revision ID: 0062_control_plane_api_keys
Revises: 0061_control_plane_updates
Create Date: 2026-09-30
"""

from alembic import op
import sqlalchemy as sa

revision = "0062_control_plane_api_keys"
down_revision = "0061_control_plane_updates"
branch_labels = None
depends_on = None

_USER_ID_FK = "users.user_id"
_SERVICE_ACCOUNT_IDS = "SELECT user_id FROM users WHERE is_service_account"


def _refuse_env_files_created_by_service_accounts() -> None:
    connection = op.get_bind()
    names = connection.execute(
        sa.text(
            "SELECT DISTINCT env_files.env_file_name FROM env_files "
            "LEFT JOIN env_file_versions "
            "ON env_file_versions.env_file_id = env_files.env_file_id "
            f"WHERE env_files.created_by_user_id IN ({_SERVICE_ACCOUNT_IDS}) "
            f"OR env_file_versions.created_by_user_id IN ({_SERVICE_ACCOUNT_IDS}) "
            f"OR env_file_versions.deleted_by_user_id IN ({_SERVICE_ACCOUNT_IDS}) "
            "ORDER BY env_files.env_file_name"
        )
    ).scalars().all()
    if names:
        raise RuntimeError(
            "Service accounts are being removed, but a service account created these "
            f"env files, or created or deleted versions of them: {', '.join(names)}. "
            "Recreate them while signed in as a person and delete the originals, then "
            "run the upgrade again."
        )


def upgrade() -> None:
    _refuse_env_files_created_by_service_accounts()
    op.drop_table("access_tokens")
    op.execute(
        f"DELETE FROM console_log_follows WHERE requested_by_user_id IN ({_SERVICE_ACCOUNT_IDS})"
    )
    op.execute("DELETE FROM users WHERE is_service_account")
    op.drop_column("users", "is_service_account")

    op.create_table(
        "control_plane_api_keys",
        sa.Column("control_plane_api_key_id", sa.Uuid(), primary_key=True),
        sa.Column("user_id", sa.Uuid(), sa.ForeignKey(_USER_ID_FK), nullable=False),
        sa.Column("name", sa.String(length=64), nullable=False),
        sa.Column("key_prefix", sa.String(length=16), nullable=False),
        sa.Column("key_digest", sa.String(length=64), nullable=False),
        sa.Column("encrypted_secret_value", sa.Text(), nullable=True),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_used_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("revoked_at", sa.DateTime(timezone=True), nullable=True),
        sa.UniqueConstraint("user_id", "name", name="uq_control_plane_api_keys_user_id_name"),
    )
    op.create_index(
        "ix_control_plane_api_keys_user_id", "control_plane_api_keys", ["user_id"]
    )
    op.create_index(
        "ix_control_plane_api_keys_key_digest",
        "control_plane_api_keys",
        ["key_digest"],
        unique=True,
    )


def downgrade() -> None:
    op.drop_table("control_plane_api_keys")
    op.add_column(
        "users",
        sa.Column(
            "is_service_account",
            sa.Boolean(),
            nullable=False,
            server_default=sa.false(),
        ),
    )
    op.create_table(
        "access_tokens",
        sa.Column("access_token_id", sa.Uuid(), primary_key=True),
        sa.Column("user_id", sa.Uuid(), sa.ForeignKey(_USER_ID_FK), nullable=False),
        sa.Column("name", sa.String(length=64), nullable=False),
        sa.Column("token_prefix", sa.String(length=16), nullable=False),
        sa.Column("token_digest", sa.String(length=64), nullable=False),
        sa.Column(
            "created_by_user_id", sa.Uuid(), sa.ForeignKey(_USER_ID_FK), nullable=False
        ),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("last_used_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("revoked_at", sa.DateTime(timezone=True), nullable=True),
        sa.UniqueConstraint("user_id", "name", name="uq_access_tokens_user_id_name"),
    )
    op.create_index("ix_access_tokens_user_id", "access_tokens", ["user_id"])
    op.create_index(
        "ix_access_tokens_token_digest", "access_tokens", ["token_digest"], unique=True
    )
