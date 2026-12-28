"""Where each machine is, for the Locations page (docs/architecture/data-architecture.md).

``inference_nodes`` and ``control_plane_nodes`` gain the same location columns:

- ``ip_location_address``, ``ip_location_latitude``, ``ip_location_longitude``,
  ``ip_location_city``, ``ip_location_country_code``, ``ip_location_looked_up_at``: the
  license server's IP geolocation of the machine's observed public address, and the
  address it was for. Latitude and longitude are both set or both NULL.
- ``ip_location_unavailable_reason`` (operator words) and
  ``ip_location_error_report_id``: why there is none, and the report a failed lookup
  wrote.
- ``location_mode`` (``automatic`` or ``manual``, ``automatic`` by default) with
  ``manual_location_latitude`` and ``manual_location_longitude``: ``automatic`` stores
  no manual coordinates, ``manual`` stores both.

``control_plane_nodes`` also gains ``observed_public_address`` and
``observed_public_address_observed_at``, the two columns ``inference_nodes`` has: the
address the license server saw for the machine's outbound traffic.

Every existing row starts automatic, with no location: the lookup fills it in.

Revision ID: 0107_machine_locations
Revises: 0106_builtin_signing_identity
Create Date: 2026-11-02
"""

import sqlalchemy as sa
from alembic import op

revision = "0107_machine_locations"
down_revision = "0106_builtin_signing_identity"
branch_labels = None
depends_on = None

_TABLES = ("inference_nodes", "control_plane_nodes")


def _location_columns() -> list[sa.Column]:
    return [
        sa.Column("ip_location_address", sa.String(length=64)),
        sa.Column("ip_location_latitude", sa.Double()),
        sa.Column("ip_location_longitude", sa.Double()),
        sa.Column("ip_location_city", sa.String(length=255)),
        sa.Column("ip_location_country_code", sa.String(length=2)),
        sa.Column("ip_location_looked_up_at", sa.DateTime(timezone=True)),
        sa.Column("ip_location_unavailable_reason", sa.Text()),
        sa.Column("ip_location_error_report_id", sa.String(length=64)),
        sa.Column(
            "location_mode", sa.String(length=16), nullable=False, server_default="automatic"
        ),
        sa.Column("manual_location_latitude", sa.Double()),
        sa.Column("manual_location_longitude", sa.Double()),
    ]


def upgrade() -> None:
    op.add_column(
        "control_plane_nodes", sa.Column("observed_public_address", sa.String(length=64))
    )
    op.add_column(
        "control_plane_nodes",
        sa.Column("observed_public_address_observed_at", sa.DateTime(timezone=True)),
    )
    for table in _TABLES:
        for column in _location_columns():
            op.add_column(table, column)
        with op.batch_alter_table(table) as batch:
            batch.create_check_constraint(
                f"ck_{table}_ip_location_coordinates",
                "(ip_location_latitude IS NULL) = (ip_location_longitude IS NULL)",
            )
            batch.create_check_constraint(
                f"ck_{table}_location_mode",
                "location_mode IN ('automatic', 'manual')",
            )
            batch.create_check_constraint(
                f"ck_{table}_manual_location",
                "(location_mode = 'automatic' AND manual_location_latitude IS NULL "
                "AND manual_location_longitude IS NULL) OR (location_mode = 'manual' "
                "AND manual_location_latitude IS NOT NULL "
                "AND manual_location_longitude IS NOT NULL)",
            )


def downgrade() -> None:
    for table in _TABLES:
        with op.batch_alter_table(table) as batch:
            batch.drop_constraint(f"ck_{table}_manual_location", type_="check")
            batch.drop_constraint(f"ck_{table}_location_mode", type_="check")
            batch.drop_constraint(f"ck_{table}_ip_location_coordinates", type_="check")
            for column in reversed(_location_columns()):
                batch.drop_column(column.name)
    with op.batch_alter_table("control_plane_nodes") as batch:
        batch.drop_column("observed_public_address_observed_at")
        batch.drop_column("observed_public_address")
