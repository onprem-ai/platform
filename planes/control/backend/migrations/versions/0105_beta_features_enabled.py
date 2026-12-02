"""Beta features: which of them the operator switched on.

``control_plane_settings`` gains ``beta_features_enabled``, the names of the beta
features that are on (``control_plane.feature_flags``, availability ``beta``), each
switched on and off on its own under Configuration -> Beta features. A PostgreSQL text
array, empty by default, so an upgrade switches nothing on: the DevOps agent, which only
a development checkout offered before, stays off on an installed control plane until an
administrator switches it on.

Revision ID: 0105_beta_features_enabled
Revises: 0104_alert_notifications
Create Date: 2026-11-02
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0105_beta_features_enabled"
down_revision = "0104_alert_notifications"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "beta_features_enabled",
            postgresql.ARRAY(sa.Text()).with_variant(sa.JSON(), "sqlite"),
            nullable=False,
            server_default=sa.text("'{}'"),
        ),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "beta_features_enabled")
