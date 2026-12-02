"""Single sign-on settings on the operator's settings row.

``login_methods`` is the list of ways a browser may sign in: ``local`` (a password
stored in the control plane) and ``oidc`` (single sign-on), at least one. With
``oidc`` alone, nobody signs in with a password, browsers go straight to the identity
provider, and the way back in is the recovery command on the machine.

The ``oidc_*`` columns name the identity provider; NULL means not configured, and for
the two claim names it means the default. None of them may be an empty string: no
value is NULL. The client secret is not a column here: it is the encrypted
``oidc_client_secret`` key of ``control_plane_config``.

Revision ID: 0065_single_sign_on_settings
Revises: 0064_single_sign_on_accounts
Create Date: 2026-10-01
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0065_single_sign_on_settings"
down_revision = "0064_single_sign_on_accounts"
branch_labels = None
depends_on = None

_OIDC_COLUMNS = (
    ("oidc_issuer_url", 2048),
    ("oidc_client_id", 255),
    ("oidc_display_name", 64),
    ("oidc_groups_claim", 64),
    ("oidc_username_claim", 64),
    ("oidc_allowed_group", 255),
    ("oidc_admin_group", 255),
)


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "login_methods",
            postgresql.ARRAY(sa.Text()),
            nullable=False,
            server_default=sa.text("ARRAY['local']::text[]"),
        ),
    )
    op.create_check_constraint(
        "ck_control_plane_settings_login_methods",
        "control_plane_settings",
        "cardinality(login_methods) >= 1 "
        "AND login_methods <@ ARRAY['local', 'oidc']::text[]",
    )
    for column_name, length in _OIDC_COLUMNS:
        op.add_column(
            "control_plane_settings",
            sa.Column(column_name, sa.String(length), nullable=True),
        )
        op.create_check_constraint(
            f"ck_control_plane_settings_{column_name}_not_empty",
            "control_plane_settings",
            f"{column_name} <> ''",
        )


def downgrade() -> None:
    for column_name, _length in reversed(_OIDC_COLUMNS):
        op.drop_constraint(
            f"ck_control_plane_settings_{column_name}_not_empty",
            "control_plane_settings",
            type_="check",
        )
        op.drop_column("control_plane_settings", column_name)
    op.drop_constraint(
        "ck_control_plane_settings_login_methods", "control_plane_settings", type_="check"
    )
    op.drop_column("control_plane_settings", "login_methods")
    # The encrypted client secret leaves with the settings that used it.
    op.execute(sa.text("DELETE FROM control_plane_config WHERE config_key = 'oidc_client_secret'"))
