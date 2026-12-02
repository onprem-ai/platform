"""The control-plane address for inference nodes becomes detected by default, manual by choice.

``control_plane_settings`` gains ``advertised_management_address_mode``, the same two
values as ``api_gateway_lan_base_url_mode``: 'automatic' (the host of the API gateway's
public base URL when one is set, otherwise this machine's own network address as the
machine-address-detector service detected it) or 'manual' (the operator's stored
``advertised_management_address``).

An operator who already stored an address keeps their statement: their row becomes
'manual'. Everyone else starts 'automatic', the default for new installations.

Revision ID: 0096_management_address_mode
Revises: 0095_hardware_capability_names
Create Date: 2026-10-19
"""

import sqlalchemy as sa
from alembic import op

revision = "0096_management_address_mode"
down_revision = "0095_hardware_capability_names"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "advertised_management_address_mode",
            sa.String(length=16),
            nullable=False,
            server_default="automatic",
        ),
    )
    op.create_check_constraint(
        "ck_control_plane_settings_management_address_mode",
        "control_plane_settings",
        "advertised_management_address_mode IN ('automatic', 'manual')",
    )
    # A stored address is an operator's manual statement -- keep it that way rather
    # than silently replacing a value they chose with a detection.
    op.execute(
        sa.text(
            "UPDATE control_plane_settings "
            "SET advertised_management_address_mode = 'manual' "
            "WHERE advertised_management_address IS NOT NULL"
        )
    )
    # After the update: 'automatic' stores no address, so a reader that skipped the
    # mode can never take a left-over value for the address in effect.
    op.create_check_constraint(
        "ck_control_plane_settings_management_address_manual",
        "control_plane_settings",
        "advertised_management_address_mode = 'manual' OR advertised_management_address IS NULL",
    )


def downgrade() -> None:
    # The previous release knows only the stored address: an automatic row has none,
    # which that release reads as not configured.
    op.drop_constraint(
        "ck_control_plane_settings_management_address_manual",
        "control_plane_settings",
        type_="check",
    )
    op.drop_constraint(
        "ck_control_plane_settings_management_address_mode",
        "control_plane_settings",
        type_="check",
    )
    op.drop_column("control_plane_settings", "advertised_management_address_mode")
