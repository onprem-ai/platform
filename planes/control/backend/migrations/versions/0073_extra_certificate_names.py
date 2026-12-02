"""The operator's additional certificate names.

``control_plane_settings.additional_certificate_names``: DNS names and IP addresses an
operator adds, under Configuration, Certificates, to the certificates browsers and API
clients see (``edge-control-plane``, ``edge-inference-api``) and to the management
server certificate, beside the machine's addresses and the control-plane address for
inference nodes. A text array, empty by default; the command that writes it validates
every entry (a hostname or an IP address), deduplicates and caps the list at 32.

docs/architecture/certificate-management.md, "The edge proxy's certificates".

Revision ID: 0073_extra_certificate_names
Revises: 0072_public_certificate_source
Create Date: 2026-10-05
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0073_extra_certificate_names"
down_revision = "0072_public_certificate_source"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column(
            "additional_certificate_names",
            postgresql.ARRAY(sa.Text()),
            nullable=False,
            server_default=sa.text("ARRAY[]::text[]"),
        ),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "additional_certificate_names")
