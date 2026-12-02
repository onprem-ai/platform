"""The control-plane address for inference nodes is named control_plane_address.

``control_plane_settings`` renames ``advertised_management_address`` to
``control_plane_address`` and ``advertised_management_address_mode`` to
``control_plane_address_mode``, the name the setting has in the API, the configuration
(``CONTROL_PLANE_ADDRESS``) and the Configuration page. The two check constraints over
those columns are dropped and created again over the new names, as
``ck_control_plane_settings_cp_address_mode`` and
``ck_control_plane_settings_cp_address_manual``. Values stay as they are.

Revision ID: 0098_control_plane_address
Revises: 0097_file_transfers_connection
Create Date: 2026-10-21
"""

from alembic import op

revision = "0098_control_plane_address"
down_revision = "0097_file_transfers_connection"
branch_labels = None
depends_on = None

_TABLE = "control_plane_settings"


def upgrade() -> None:
    op.drop_constraint(
        "ck_control_plane_settings_management_address_manual", _TABLE, type_="check"
    )
    op.drop_constraint(
        "ck_control_plane_settings_management_address_mode", _TABLE, type_="check"
    )
    op.alter_column(
        _TABLE, "advertised_management_address", new_column_name="control_plane_address"
    )
    op.alter_column(
        _TABLE,
        "advertised_management_address_mode",
        new_column_name="control_plane_address_mode",
    )
    op.create_check_constraint(
        "ck_control_plane_settings_cp_address_mode",
        _TABLE,
        "control_plane_address_mode IN ('automatic', 'manual')",
    )
    op.create_check_constraint(
        "ck_control_plane_settings_cp_address_manual",
        _TABLE,
        "control_plane_address_mode = 'manual' OR control_plane_address IS NULL",
    )


def downgrade() -> None:
    op.drop_constraint("ck_control_plane_settings_cp_address_manual", _TABLE, type_="check")
    op.drop_constraint("ck_control_plane_settings_cp_address_mode", _TABLE, type_="check")
    op.alter_column(
        _TABLE, "control_plane_address", new_column_name="advertised_management_address"
    )
    op.alter_column(
        _TABLE,
        "control_plane_address_mode",
        new_column_name="advertised_management_address_mode",
    )
    op.create_check_constraint(
        "ck_control_plane_settings_management_address_mode",
        _TABLE,
        "advertised_management_address_mode IN ('automatic', 'manual')",
    )
    op.create_check_constraint(
        "ck_control_plane_settings_management_address_manual",
        _TABLE,
        "advertised_management_address_mode = 'manual' OR advertised_management_address IS NULL",
    )
