"""Where a person manages their own account at the identity provider.

``control_plane_settings.oidc_account_url``: set under Configuration, Access, Sign-in
(or OIDC_ACCOUNT_URL in the deployment, which then applies instead). Set, the user menu
of everyone signed in with single sign-on shows Account, which opens it. NULL by
default: no Account item. Never empty, like the other single sign-on settings.

Revision ID: 0075_oidc_account_url
Revises: 0074_backend_instance_version
Create Date: 2026-10-04
"""

import sqlalchemy as sa
from alembic import op

revision = "0075_oidc_account_url"
down_revision = "0074_backend_instance_version"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("oidc_account_url", sa.String(length=2048), nullable=True),
    )
    op.create_check_constraint(
        "ck_control_plane_settings_oidc_account_url_not_empty",
        "control_plane_settings",
        "oidc_account_url <> ''",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_control_plane_settings_oidc_account_url_not_empty",
        "control_plane_settings",
        type_="check",
    )
    op.drop_column("control_plane_settings", "oidc_account_url")
