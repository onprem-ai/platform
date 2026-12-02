"""Accounts without a password, linked to an identity provider, with their last sign-in.

``users.password_hash`` becomes nullable: NULL means the account has no password and
password sign-in refuses it. The seeded system user's empty string, which meant the
same thing by convention, becomes NULL here, so one spelling remains.

``oidc_issuer`` and ``oidc_subject`` link a single sign-on account to the identity
provider that vouches for it (docs/architecture/authentication.md): both set or
both NULL, and the pair is unique. ``last_sign_in_at`` is when the account last
signed in, NULL until it first does.

Revision ID: 0064_single_sign_on_accounts
Revises: 0063_smoke_test_failures
Create Date: 2026-10-01
"""

import sqlalchemy as sa
from alembic import op

revision = "0064_single_sign_on_accounts"
down_revision = "0063_smoke_test_failures"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.alter_column(
        "users", "password_hash", existing_type=sa.String(length=512), nullable=True
    )
    op.execute(sa.text("UPDATE users SET password_hash = NULL WHERE password_hash = ''"))
    op.add_column("users", sa.Column("oidc_issuer", sa.String(length=2048), nullable=True))
    op.add_column("users", sa.Column("oidc_subject", sa.String(length=255), nullable=True))
    op.add_column(
        "users", sa.Column("last_sign_in_at", sa.DateTime(timezone=True), nullable=True)
    )
    op.create_unique_constraint(
        "uq_users_oidc_issuer_oidc_subject", "users", ["oidc_issuer", "oidc_subject"]
    )
    op.create_check_constraint(
        "ck_users_oidc_identity_complete",
        "users",
        "(oidc_issuer IS NULL) = (oidc_subject IS NULL)",
    )


def downgrade() -> None:
    op.drop_constraint("ck_users_oidc_identity_complete", "users", type_="check")
    op.drop_constraint("uq_users_oidc_issuer_oidc_subject", "users", type_="unique")
    op.drop_column("users", "last_sign_in_at")
    op.drop_column("users", "oidc_subject")
    op.drop_column("users", "oidc_issuer")
    op.execute(sa.text("UPDATE users SET password_hash = '' WHERE password_hash IS NULL"))
    op.alter_column(
        "users", "password_hash", existing_type=sa.String(length=512), nullable=False
    )
