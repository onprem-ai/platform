"""The import in progress, on the catalog's row: one import at a time, whichever
control-plane backend instance runs it.

``import_started_at`` is when the running import began; ``import_lease_expires_at`` is
when another instance may take it over if the one running it stops renewing (it died
or lost its database connection). Both NULL when no import runs. An instance claims an
import with one conditional UPDATE, so of any number of instances asked at once,
exactly one runs it, and every instance answers "importing since ..." from the row.

Revision ID: 0086_catalog_import_lease
Revises: 0085_catalog_pushed_source
Create Date: 2026-10-12
"""

import sqlalchemy as sa
from alembic import op

revision = "0086_catalog_import_lease"
down_revision = "0085_catalog_pushed_source"
branch_labels = None
depends_on = None

_CONSTRAINT = "ck_model_catalogs_import_lease"


def upgrade() -> None:
    op.add_column(
        "model_catalogs", sa.Column("import_started_at", sa.DateTime(timezone=True), nullable=True)
    )
    op.add_column(
        "model_catalogs",
        sa.Column("import_lease_expires_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.create_check_constraint(
        _CONSTRAINT,
        "model_catalogs",
        "(import_started_at IS NULL) = (import_lease_expires_at IS NULL)",
    )


def downgrade() -> None:
    op.drop_constraint(_CONSTRAINT, "model_catalogs", type_="check")
    op.drop_column("model_catalogs", "import_lease_expires_at")
    op.drop_column("model_catalogs", "import_started_at")
