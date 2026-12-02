"""Uploaded and provisioned certificates in issued_certificates.

An uploaded or provisioned certificate is stored like a server certificate, with its
source. Two constraints change for it:

- The serial number is unique only among the certificates our roots issued: an
  uploaded or provisioned certificate carries its own CA's serial, and one provisioned
  certificate is stored once per client-facing surface it serves.
- At most one uploaded or provisioned certificate per endpoint is in use (unrevoked):
  that row is the surface's certificate source; none means the one issued from our root.

docs/architecture/certificate-management.md, "Uploaded and provisioned
certificates".

Revision ID: 0072_public_certificate_source
Revises: 0071_derived_node_endpoints
Create Date: 2026-10-05
"""

import sqlalchemy as sa
from alembic import op

revision = "0072_public_certificate_source"
down_revision = "0071_derived_node_endpoints"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.drop_constraint(
        "issued_certificates_serial_number_key", "issued_certificates", type_="unique"
    )
    op.create_index(
        "uq_issued_certificates_issued_serial",
        "issued_certificates",
        ["serial_number"],
        unique=True,
        postgresql_where=sa.text("source = 'issued'"),
    )
    op.create_index(
        "uq_issued_certificates_one_public_in_use",
        "issued_certificates",
        ["endpoint"],
        unique=True,
        postgresql_where=sa.text(
            "source IN ('uploaded', 'provisioned') AND revoked_at IS NULL"
        ),
    )


def downgrade() -> None:
    # The rows of uploaded and provisioned certificates go with the constraint that
    # allows them: the revision before this one serves only certificates from our root.
    op.drop_index("uq_issued_certificates_one_public_in_use", table_name="issued_certificates")
    op.drop_index("uq_issued_certificates_issued_serial", table_name="issued_certificates")
    op.execute("DELETE FROM issued_certificates WHERE source IN ('uploaded', 'provisioned')")
    op.create_unique_constraint(
        "issued_certificates_serial_number_key", "issued_certificates", ["serial_number"]
    )
