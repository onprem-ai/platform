"""Each control-plane machine has its own control-plane address for inference nodes.

``control_plane_nodes`` gains ``control_plane_address_mode`` and
``control_plane_address`` (the setting, per machine), and the machine's own report of
its detected LAN address: ``lan_address_detected``,
``lan_address_detection_unavailable_reason`` and ``lan_address_reported_at``. The
singleton ``control_plane_settings.control_plane_address`` and
``control_plane_address_mode`` are dropped: one address for every machine announced
the same address N times, which works only behind a virtual IP or a DNS name.

Every existing machine keeps the address its inference nodes use:

- a manual address is copied to every machine row as its manual address;
- an automatic address that was the host of the API gateway's public base URL (the
  default of an installer-run control plane) becomes that host as every machine's
  manual address, because 'automatic' now means only the machine's own detected LAN
  address, and moving the nodes away from the public host must be an operator's
  decision, not a side effect of the upgrade;
- an automatic address with no public base URL stays automatic: it was already the
  machine's own detected LAN address.

The downgrade copies the first machine's setting (by first registration) back into the
settings row: the previous release knows one address.

Revision ID: 0101_machine_cp_address
Revises: 0100_replica_removal_requested
Create Date: 2026-10-27
"""

from urllib.parse import urlsplit

import sqlalchemy as sa
from alembic import op

revision = "0101_machine_cp_address"
down_revision = "0100_replica_removal_requested"
branch_labels = None
depends_on = None

_NODES = "control_plane_nodes"
_SETTINGS = "control_plane_settings"


def _host_of(url: str | None) -> str | None:
    if not url:
        return None
    try:
        return urlsplit(url).hostname
    except ValueError:
        return None


def upgrade() -> None:
    op.add_column(
        _NODES,
        sa.Column(
            "control_plane_address_mode",
            sa.String(length=16),
            nullable=False,
            server_default="automatic",
        ),
    )
    op.add_column(_NODES, sa.Column("control_plane_address", sa.String(length=255)))
    op.add_column(_NODES, sa.Column("lan_address_detected", sa.String(length=255)))
    op.add_column(_NODES, sa.Column("lan_address_detection_unavailable_reason", sa.Text()))
    op.add_column(
        _NODES, sa.Column("lan_address_reported_at", sa.DateTime(timezone=True))
    )

    settings = sa.table(
        _SETTINGS,
        sa.column("singleton_key", sa.Integer()),
        sa.column("control_plane_address_mode", sa.String()),
        sa.column("control_plane_address", sa.String()),
        sa.column("api_gateway_public_base_url", sa.String()),
    )
    nodes = sa.table(
        _NODES,
        sa.column("control_plane_address_mode", sa.String()),
        sa.column("control_plane_address", sa.String()),
    )
    if not op.get_context().as_sql:
        row = (
            op.get_bind()
            .execute(
                sa.select(
                    settings.c.control_plane_address_mode,
                    settings.c.control_plane_address,
                    settings.c.api_gateway_public_base_url,
                ).where(settings.c.singleton_key == 1)
            )
            .one_or_none()
        )
        manual_address: str | None = None
        if row is not None:
            if row.control_plane_address_mode == "manual":
                manual_address = row.control_plane_address
            else:
                manual_address = _host_of(row.api_gateway_public_base_url)
        if manual_address is not None:
            op.execute(
                nodes.update().values(
                    control_plane_address_mode="manual",
                    control_plane_address=manual_address,
                )
            )

    with op.batch_alter_table(_NODES) as batch:
        batch.create_check_constraint(
            "ck_control_plane_nodes_cp_address_mode",
            "control_plane_address_mode IN ('automatic', 'manual')",
        )
        batch.create_check_constraint(
            "ck_control_plane_nodes_cp_address_manual",
            "control_plane_address_mode = 'manual' OR control_plane_address IS NULL",
        )
    with op.batch_alter_table(_SETTINGS) as batch:
        batch.drop_constraint("ck_control_plane_settings_cp_address_manual", type_="check")
        batch.drop_constraint("ck_control_plane_settings_cp_address_mode", type_="check")
        batch.drop_column("control_plane_address")
        batch.drop_column("control_plane_address_mode")


def downgrade() -> None:
    with op.batch_alter_table(_SETTINGS) as batch:
        batch.add_column(
            sa.Column(
                "control_plane_address_mode",
                sa.String(length=16),
                nullable=False,
                server_default="automatic",
            )
        )
        batch.add_column(sa.Column("control_plane_address", sa.String(length=255)))
    first_machine = (
        sa.select(
            sa.column("control_plane_address_mode"), sa.column("control_plane_address")
        )
        .select_from(sa.table(_NODES))
        .order_by(sa.column("first_registered_at"))
        .limit(1)
    )
    if not op.get_context().as_sql:
        row = op.get_bind().execute(first_machine).one_or_none()
        if row is not None and row.control_plane_address_mode == "manual":
            op.execute(
                sa.table(
                    _SETTINGS,
                    sa.column("control_plane_address_mode", sa.String()),
                    sa.column("control_plane_address", sa.String()),
                )
                .update()
                .values(
                    control_plane_address_mode="manual",
                    control_plane_address=row.control_plane_address,
                )
            )
    with op.batch_alter_table(_SETTINGS) as batch:
        batch.create_check_constraint(
            "ck_control_plane_settings_cp_address_mode",
            "control_plane_address_mode IN ('automatic', 'manual')",
        )
        batch.create_check_constraint(
            "ck_control_plane_settings_cp_address_manual",
            "control_plane_address_mode = 'manual' OR control_plane_address IS NULL",
        )
    with op.batch_alter_table(_NODES) as batch:
        batch.drop_constraint("ck_control_plane_nodes_cp_address_manual", type_="check")
        batch.drop_constraint("ck_control_plane_nodes_cp_address_mode", type_="check")
        for column in (
            "lan_address_reported_at",
            "lan_address_detection_unavailable_reason",
            "lan_address_detected",
            "control_plane_address",
            "control_plane_address_mode",
        ):
            batch.drop_column(column)
