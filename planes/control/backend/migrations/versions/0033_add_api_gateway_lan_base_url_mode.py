"""The LAN base URL becomes detected by default, manual by choice.

``control_plane_settings`` gains ``api_gateway_lan_base_url_mode``: 'automatic'
(the browser that opens the control plane derives the LAN URL from the address
it already reached this host on and verifies it against the API gateway's
/healthz) or 'manual' (the operator's stored statement, unchanged behavior).

An operator who already entered a LAN URL keeps their statement: their rows
become 'manual'. Everyone else starts 'automatic', which is the default for
new installations.

Revision ID: 0033
Revises: 0032
"""

import sqlalchemy as sa
from alembic import op

revision = "0033"
down_revision = "0032"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "api_gateway_lan_base_url_mode",
            sa.String(length=16),
            nullable=False,
            server_default="automatic",
        ),
    )
    # A stored LAN URL is an operator's manual statement -- keep it that way
    # rather than silently replacing a value they chose with a detection.
    op.execute(
        sa.text(
            "UPDATE control_plane_settings "
            "SET api_gateway_lan_base_url_mode = 'manual' "
            "WHERE api_gateway_lan_base_url IS NOT NULL"
        )
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "api_gateway_lan_base_url_mode")
