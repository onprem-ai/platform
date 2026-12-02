"""Add the API gateway key table.

Revision ID: 0020
Revises: 0019
"""

from alembic import op
import sqlalchemy as sa

revision = "0020"
down_revision = "0019"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "api_gateway_keys",
        sa.Column("api_gateway_key_id", sa.Uuid(), nullable=False),
        sa.Column("name", sa.String(length=64), nullable=False),
        sa.Column("key_prefix", sa.String(length=16), nullable=False),
        sa.Column("key_digest", sa.String(length=64), nullable=False),
        sa.Column("created_by_user_id", sa.Uuid(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("revoked_at", sa.DateTime(timezone=True), nullable=True),
        sa.PrimaryKeyConstraint("api_gateway_key_id"),
        sa.UniqueConstraint("name"),
        sa.UniqueConstraint("key_digest"),
        sa.ForeignKeyConstraint(["created_by_user_id"], ["users.user_id"]),
    )
    op.create_index("ix_api_gateway_keys_key_digest", "api_gateway_keys", ["key_digest"])
    op.create_index("ix_api_gateway_keys_name", "api_gateway_keys", ["name"])


def downgrade() -> None:
    op.drop_index("ix_api_gateway_keys_name", table_name="api_gateway_keys")
    op.drop_index("ix_api_gateway_keys_key_digest", table_name="api_gateway_keys")
    op.drop_table("api_gateway_keys")
