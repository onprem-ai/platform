"""Retire the directory synced to object storage as a catalog source.

A catalog whose content its owner synced to ``model-catalogs/<id>/source/`` becomes a
``pushed`` catalog: its content is now its stored revisions, and the next change arrives
by ``onprem-ai-ctl catalog push``. A pushed catalog reads its current
revision, which every import already stored, so nothing is lost. A catalog that never
imported (no current revision) is pushed to like a new one; until then it lists no
deploy profiles, as before. The ``source/`` objects are no longer read; they are
removed with the catalog or by hand.

The source type's constraint then names only the three sources the code knows.

Revision ID: 0088_catalog_directory_retired
Revises: 0087_catalog_revision_release
Create Date: 2026-10-12
"""

from alembic import op

revision = "0088_catalog_directory_retired"
down_revision = "0087_catalog_revision_release"
branch_labels = None
depends_on = None

_CONSTRAINT = "ck_model_catalogs_source_type"


def upgrade() -> None:
    op.drop_constraint(_CONSTRAINT, "model_catalogs", type_="check")
    op.execute("UPDATE model_catalogs SET source_type = 'pushed' WHERE source_type = 's3_directory'")
    op.create_check_constraint(
        _CONSTRAINT, "model_catalogs", "source_type IN ('builtin', 'git', 'pushed')"
    )


def downgrade() -> None:
    # A pushed catalog stays pushed: whether it was a directory catalog before is not
    # recorded, and the previous release reads pushed catalogs (0085).
    op.drop_constraint(_CONSTRAINT, "model_catalogs", type_="check")
    op.create_check_constraint(
        _CONSTRAINT,
        "model_catalogs",
        "source_type IN ('builtin', 'git', 's3_directory', 'pushed')",
    )
