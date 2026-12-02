"""Model catalog sources: registry, revisions, and the deploy-profile index.

An operator manages a list of model catalogs (a default one seeded from the
control plane's built-in content, git repositories, and directories under the
``model-catalogs/`` object-storage prefix). ``model_catalogs`` is the
registry; ``model_catalog_revisions`` records each successfully imported
revision (a git commit sha, or a ``tree-<sha256>`` content digest for
directory sources); ``model_catalog_deploy_profiles`` is the parsed index the
deploy-profile listing reads, so PostgreSQL stays authoritative and the
listing never touches object storage.

Revision ID: 0026
Revises: 0025
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects.postgresql import JSONB

revision = "0026"
down_revision = "0025"
branch_labels = None
depends_on = None

JSON_TYPE = sa.JSON().with_variant(JSONB(astext_type=sa.Text()), "postgresql")


def upgrade() -> None:
    op.create_table(
        "model_catalogs",
        sa.Column("model_catalog_id", sa.String(length=64), nullable=False),
        sa.Column("display_name", sa.String(length=128), nullable=False),
        sa.Column("source_type", sa.String(length=32), nullable=False),
        sa.Column("source_location", sa.String(length=2048), nullable=True),
        sa.Column("git_ref", sa.String(length=255), nullable=True),
        sa.Column("credential_secret_file", sa.String(length=1024), nullable=True),
        sa.Column("retained_revisions", sa.Integer(), nullable=False),
        sa.Column("enabled", sa.Boolean(), nullable=False),
        sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("created_by_user_id", sa.Uuid(), nullable=True),
        sa.Column("current_model_catalog_revision_id", sa.String(length=80), nullable=True),
        sa.Column("last_fetch_started_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("last_fetch_finished_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("last_fetch_status", sa.String(length=32), nullable=True),
        sa.Column("last_fetch_reason", sa.Text(), nullable=True),
        sa.PrimaryKeyConstraint("model_catalog_id"),
    )
    op.create_table(
        "model_catalog_revisions",
        sa.Column("model_catalog_id", sa.String(length=64), nullable=False),
        sa.Column("model_catalog_revision_id", sa.String(length=80), nullable=False),
        sa.Column("fetched_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("deploy_profile_count", sa.Integer(), nullable=False),
        sa.Column("invalid_deploy_profile_count", sa.Integer(), nullable=False),
        sa.ForeignKeyConstraint(
            ["model_catalog_id"],
            ["model_catalogs.model_catalog_id"],
        ),
        sa.PrimaryKeyConstraint(
            "model_catalog_id",
            "model_catalog_revision_id",
            name="pk_model_catalog_revisions",
        ),
    )
    op.create_table(
        "model_catalog_deploy_profiles",
        sa.Column("model_catalog_id", sa.String(length=64), nullable=False),
        sa.Column("deploy_profile_id", sa.String(length=255), nullable=False),
        sa.Column("marker_path", sa.String(length=1024), nullable=False),
        sa.Column("valid", sa.Boolean(), nullable=False),
        sa.Column("error", sa.Text(), nullable=True),
        sa.Column("summary", JSON_TYPE, nullable=True),
        sa.Column("model_catalog_revision_id", sa.String(length=80), nullable=False),
        sa.Column("imported_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["model_catalog_id"],
            ["model_catalogs.model_catalog_id"],
        ),
        sa.PrimaryKeyConstraint(
            "model_catalog_id",
            "deploy_profile_id",
            name="pk_model_catalog_deploy_profiles",
        ),
    )


def downgrade() -> None:
    op.drop_table("model_catalog_deploy_profiles")
    op.drop_table("model_catalog_revisions")
    op.drop_table("model_catalogs")
