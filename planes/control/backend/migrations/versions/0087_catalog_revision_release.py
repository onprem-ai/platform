"""The control plane release that imported a built-in catalog revision.

``model_catalog_revisions.imported_by_release`` is the release version of the
control-plane backend instance whose built-in content the revision is (the image's
catalog). During a rolling update instances of two releases run side by side, and each
imports its own image's built-in catalog at startup: an instance of an older release
must not move the catalog back to its older content. It reads this column and leaves a
newer release's revision current. NULL for every other source, whose content does not
come from an image, and for built-in revisions imported before this column existed.

Revision ID: 0087_catalog_revision_release
Revises: 0086_catalog_import_lease
Create Date: 2026-10-12
"""

import sqlalchemy as sa
from alembic import op

revision = "0087_catalog_revision_release"
down_revision = "0086_catalog_import_lease"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "model_catalog_revisions",
        sa.Column("imported_by_release", sa.String(length=64), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("model_catalog_revisions", "imported_by_release")
