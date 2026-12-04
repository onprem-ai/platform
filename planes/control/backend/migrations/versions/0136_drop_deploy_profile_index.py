"""The deploy profile index leaves PostgreSQL.

``model_catalog_deploy_profiles`` held one row per profile of a catalog's current
revision: its listing summary, whether it reads, its marker's path and its content
digest. Each control-plane backend instance now builds that state from the revision's
files once per revision, code version and hardware catalog, keeps it in memory, and
stores it as one file beside the revision in object storage
(``control_plane.model_catalog_built_state``,
``docs/proposals/model-catalog-built-state.md``). The rows were a cache of that build;
nothing else is lost with them.

The downgrade recreates the table empty, and nothing fills it on its own: the earlier
release lists no deploy profiles of a catalog, and reports no profile content digests
for its services, until that catalog is checked for updates under Configuration ->
Catalogs (or a new revision is imported), which writes its rows again.

Revision ID: 0136_drop_deploy_profile_index
Revises: 0135_replica_host_ram_allocated
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0136_drop_deploy_profile_index"
down_revision = "0135_replica_host_ram_allocated"
branch_labels = None
depends_on = None

TABLE = "model_catalog_deploy_profiles"


def upgrade() -> None:
    op.drop_table(TABLE)


def downgrade() -> None:
    op.create_table(
        TABLE,
        sa.Column(
            "model_catalog_id",
            sa.String(length=64),
            sa.ForeignKey("model_catalogs.model_catalog_id"),
            nullable=False,
        ),
        sa.Column("deploy_profile_path", sa.String(length=1024), nullable=False),
        sa.Column("marker_path", sa.String(length=1024), nullable=False),
        sa.Column("valid", sa.Boolean(), nullable=False),
        sa.Column("error", sa.Text(), nullable=True),
        sa.Column(
            "summary",
            sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql"),
            nullable=True,
        ),
        sa.Column("model_catalog_revision_id", sa.String(length=80), nullable=False),
        sa.Column("deploy_profile_digest", sa.String(length=80), nullable=False),
        sa.Column("imported_at", sa.DateTime(timezone=True), nullable=False),
        sa.PrimaryKeyConstraint(
            "model_catalog_id", "deploy_profile_path", name="pk_model_catalog_deploy_profiles"
        ),
    )
