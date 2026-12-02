"""Pushed model catalogs: a source whose content arrives by push.

``source_type`` gains ``pushed``: the catalog's revisions, stored in object storage, are
its only copy, written by ``POST /api/v1/model-catalog/catalogs/push-revision``. The
column had no check constraint; this adds one naming every source the control plane
knows, so a value nothing reads can never be stored.

Revision ID: 0085_catalog_pushed_source
Revises: 0084_catalog_git_sources
Create Date: 2026-10-12
"""

from alembic import op

revision = "0085_catalog_pushed_source"
down_revision = "0084_catalog_git_sources"
branch_labels = None
depends_on = None

_CONSTRAINT = "ck_model_catalogs_source_type"


def upgrade() -> None:
    op.create_check_constraint(
        _CONSTRAINT,
        "model_catalogs",
        "source_type IN ('builtin', 'git', 's3_directory', 'pushed')",
    )


def downgrade() -> None:
    # A pushed catalog has no source the previous release can read; it is removed with
    # its index and revision rows before the constraint goes, so the previous release
    # never meets a source type it does not know. Its files in object storage stay
    # until removed by hand.
    op.execute(
        "DELETE FROM model_catalog_deploy_profiles WHERE model_catalog_id IN "
        "(SELECT model_catalog_id FROM model_catalogs WHERE source_type = 'pushed')"
    )
    op.execute(
        "DELETE FROM model_catalog_revisions WHERE model_catalog_id IN "
        "(SELECT model_catalog_id FROM model_catalogs WHERE source_type = 'pushed')"
    )
    op.execute("DELETE FROM model_catalogs WHERE source_type = 'pushed'")
    op.drop_constraint(_CONSTRAINT, "model_catalogs", type_="check")
