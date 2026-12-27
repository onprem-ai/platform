"""Each control-plane machine reports the addresses and ports of its config file.

A machine's addresses are settings of its config file
(/etc/onprem-ai/control-plane/config.env). ``control_plane_nodes`` gains the ones the
machine runs with, written by the machine itself at every start: ``api_address``,
``api_https_port``, ``node_connect_https_port`` (the port inference nodes dial),
``admin_address`` and ``admin_https_port``, and
``other_lan_addresses_detected``, the IP addresses of its other network interfaces beside
``lan_address_detected``. ``api_http_port``, the port the API answers on over plain HTTP, is
reported while the machine runs, and is NULL while it allows only HTTPS. The address for inference nodes keeps its columns.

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

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0141_machine_addresses_reported"
down_revision = "0140_service_of_no_catalog"
branch_labels = None
depends_on = None

TABLE = "control_plane_nodes"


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


def downgrade() -> None:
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
