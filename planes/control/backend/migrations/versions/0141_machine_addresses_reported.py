"""Each control-plane machine reports the addresses and ports of its config file.

A machine's addresses are settings of its config file
(/etc/onprem-ai/control-plane/config.env). ``control_plane_nodes`` gains the ones the
machine runs with, written by the machine itself at every start: ``api_address``,
``api_https_port``, ``node_connect_https_port`` (the port inference nodes dial),
``admin_address`` and ``admin_https_port``, and
``other_lan_addresses_detected``, the IP addresses of its other network interfaces beside
``lan_address_detected``. ``api_http_port``, the port the API answers on over plain HTTP, is
reported while the machine runs, and is NULL while it allows only HTTPS. The address for
inference nodes keeps its columns.

``config_file_*`` and ``previous_admin_https_port`` are what the machine says of its config
file, and ``settings_change_*`` is the last change of these settings asked for in the UI, the
API or MCP, with what became of it.

Nothing is filled in here: an address that only the database holds
(``control_plane_settings.api_gateway_public_base_url`` and ``api_gateway_lan_base_url``, a
machine's ``control_plane_address``) is taken into that machine's config file by its own
update (``control_plane.addresses_for_config_file``). A machine whose ``api_https_port`` is
NULL has not started with this release yet, so its addresses are still to be taken. The old
settings columns stay for the previous release, which can still serve during an update.

Revision ID: 0141_machine_addresses_reported
Revises: 0140_service_of_no_catalog
"""

from __future__ import annotations

from typing import Any

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0141_machine_addresses_reported"
down_revision = "0140_service_of_no_catalog"
branch_labels = None
depends_on = None

TABLE = "control_plane_nodes"


def _text_list() -> sa.types.TypeEngine[list[str]]:
    return postgresql.ARRAY(sa.Text()).with_variant(sa.JSON(), "sqlite")


CHANGE_COLUMNS: dict[str, sa.types.TypeEngine[Any]] = {
    "config_file_reported_at": sa.DateTime(timezone=True),
    "config_file_lines": _text_list(),
    "config_file_mistakes": _text_list(),
    "config_file_edits_not_applied": _text_list(),
    "previous_admin_https_port": sa.Integer(),
    "previous_node_connect_https_port": sa.Integer(),
    "settings_change_id": sa.Uuid(),
    "settings_change_requested_at": sa.DateTime(timezone=True),
    "settings_change_lines": _text_list(),
    "settings_change_also_apply_edits": _text_list(),
    "settings_change_state": sa.String(16),
    "settings_change_message": sa.Text(),
    "settings_change_error_report_id": sa.String(64),
    "settings_change_ended_at": sa.DateTime(timezone=True),
}
CHANGE_STATE_CONSTRAINT = "ck_control_plane_nodes_settings_change_state"
CHANGE_STATES = (
    "settings_change_state IN ('requested', 'applying', 'applied', 'refused', "
    "'taken-back', 'not-taken')"
)


def upgrade() -> None:
    op.add_column(
        TABLE,
        sa.Column(
            "other_lan_addresses_detected",
            postgresql.ARRAY(sa.Text()).with_variant(sa.JSON(), "sqlite"),
        ),
    )
    op.add_column(TABLE, sa.Column("api_address", sa.String(255)))
    op.add_column(TABLE, sa.Column("api_https_port", sa.Integer()))
    op.add_column(TABLE, sa.Column("node_connect_https_port", sa.Integer()))
    op.add_column(TABLE, sa.Column("admin_address", sa.String(255)))
    op.add_column(TABLE, sa.Column("admin_https_port", sa.Integer()))
    op.add_column(TABLE, sa.Column("api_http_port", sa.Integer()))
    with op.batch_alter_table(TABLE) as batch_op:
        for name, kind in CHANGE_COLUMNS.items():
            batch_op.add_column(sa.Column(name, kind))
        batch_op.create_check_constraint(CHANGE_STATE_CONSTRAINT, CHANGE_STATES)


def downgrade() -> None:
    with op.batch_alter_table(TABLE) as batch_op:
        batch_op.drop_constraint(CHANGE_STATE_CONSTRAINT, type_="check")
        for column in reversed(CHANGE_COLUMNS):
            batch_op.drop_column(column)
    for column in (
        "api_http_port",
        "admin_https_port",
        "admin_address",
        "node_connect_https_port",
        "api_https_port",
        "api_address",
        "other_lan_addresses_detected",
    ):
        op.drop_column(TABLE, column)
