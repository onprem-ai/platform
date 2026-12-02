"""The browser session's length, and when a control plane API key expires.

``control_plane_settings.session_max_age_seconds`` is how long a browser session lasts
after its sign-in, set on the Configuration page; NULL means the default of 24 hours.
The deployment's ``SESSION_MAX_AGE`` overrides it when set.

``control_plane_api_keys.expires_at`` is when a key stops working, chosen when it is
created (30 days by default); NULL means it never expires. Keys created before this
revision keep working: they get no expiry.

Revision ID: 0066_session_length_key_expiry
Revises: 0065_single_sign_on_settings
Create Date: 2026-10-02
"""

import sqlalchemy as sa
from alembic import op

revision = "0066_session_length_key_expiry"
down_revision = "0065_single_sign_on_settings"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("session_max_age_seconds", sa.Integer(), nullable=True),
    )
    op.create_check_constraint(
        "ck_control_plane_settings_session_max_age_seconds",
        "control_plane_settings",
        "session_max_age_seconds BETWEEN 300 AND 2592000",
    )
    op.add_column(
        "control_plane_api_keys",
        sa.Column("expires_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.create_check_constraint(
        "ck_control_plane_api_keys_expires_after_creation",
        "control_plane_api_keys",
        "expires_at > created_at",
    )


def downgrade() -> None:
    op.drop_constraint(
        "ck_control_plane_api_keys_expires_after_creation",
        "control_plane_api_keys",
        type_="check",
    )
    op.drop_column("control_plane_api_keys", "expires_at")
    op.drop_constraint(
        "ck_control_plane_settings_session_max_age_seconds",
        "control_plane_settings",
        type_="check",
    )
    op.drop_column("control_plane_settings", "session_max_age_seconds")
