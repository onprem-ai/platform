"""The lowest TLS version the edge accepts, one setting per port.

``control_plane_settings.inference_port_minimum_tls_version`` and
``control_plane_settings.control_plane_port_minimum_tls_version``: ``'1.2'`` or
``'1.3'``, set under Configuration, Security (or MINIMUM_TLS_VERSION_INFERENCE_PORT and
MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT in the deployment, which then apply instead).
NULL by default: TLS 1.2 is the minimum, so reverse proxies and clients that cannot
speak TLS 1.3 connect. Inference nodes speak TLS 1.3 whatever this says.

Revision ID: 0078_edge_minimum_tls_version
Revises: 0077_edge_terminates_node_tls
Create Date: 2026-10-05
"""

import sqlalchemy as sa
from alembic import op

revision = "0078_edge_minimum_tls_version"
down_revision = "0077_edge_terminates_node_tls"
branch_labels = None
depends_on = None

#: Each column and its check's name, shortened from the column's: PostgreSQL truncates
#: an identifier over 63 bytes.
_COLUMNS = (
    ("inference_port_minimum_tls_version", "ck_control_plane_settings_inference_port_min_tls"),
    (
        "control_plane_port_minimum_tls_version",
        "ck_control_plane_settings_control_plane_port_min_tls",
    ),
)


def upgrade() -> None:
    for column_name, constraint_name in _COLUMNS:
        op.add_column(
            "control_plane_settings",
            sa.Column(column_name, sa.String(length=3), nullable=True),
        )
        op.create_check_constraint(
            constraint_name,
            "control_plane_settings",
            f"{column_name} IN ('1.2', '1.3')",
        )


def downgrade() -> None:
    for column_name, constraint_name in _COLUMNS:
        op.drop_constraint(constraint_name, "control_plane_settings", type_="check")
        op.drop_column("control_plane_settings", column_name)
