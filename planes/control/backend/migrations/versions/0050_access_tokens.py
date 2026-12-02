"""Access tokens and service accounts: identities for automated clients.

The upgrade marks users that are service accounts (``users.is_service_account``:
no password, never an interactive sign-in) and adds ``access_tokens``: the
SHA-256 digest of each token, the identity it acts as, who created it, when it
was last used, and when it was revoked. Nothing is filled in: no service account
or token exists until an administrator creates one.

Revision ID: 0050_access_tokens
Revises: 0049_node_facing_endpoints
Create Date: 2026-09-26
"""

from alembic import op
import sqlalchemy as sa

revision = "0050_access_tokens"
down_revision = "0049_node_facing_endpoints"
branch_labels = None
depends_on = None

_USER_ID_FK = "users.user_id"


def upgrade() -> None:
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


def downgrade() -> None:
    op.drop_index("ix_access_tokens_token_digest", table_name="access_tokens")
    op.drop_index("ix_access_tokens_user_id", table_name="access_tokens")
    op.drop_table("access_tokens")
    op.drop_column("users", "is_service_account")
