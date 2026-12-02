"""A git catalog may name a subdirectory of its repository as the catalog's root.

``model_catalogs.git_subdirectory`` holds the directory inside the repository, for
example ``profiles/rtx6k``: only the files below it are imported, and the deploy profile
ids are their paths relative to it. One repository can then be registered several times,
each registration with its own ref and subdirectory. NULL means the whole repository,
which every git catalog registered before this migration keeps. The check constraint
that ties the git fields to ``source_type = 'git'`` now names it too.

Revision ID: 0113_catalog_git_subdirectory
Revises: 0112_env_file_usage_and_mounts
Create Date: 2026-11-05
"""

import sqlalchemy as sa
from alembic import op

revision = "0113_catalog_git_subdirectory"
down_revision = "0112_env_file_usage_and_mounts"
branch_labels = None
depends_on = None

_GIT_FIELDS_CONSTRAINT = "ck_model_catalogs_git_fields"
_GIT_FIELDS_WITH_SUBDIRECTORY = (
    "(source_type = 'git' AND source_location IS NOT NULL AND git_ref IS NOT NULL) OR "
    "(source_type <> 'git' AND source_location IS NULL AND git_ref IS NULL "
    "AND git_subdirectory IS NULL AND credential_secret_file IS NULL)"
)
_GIT_FIELDS_WITHOUT_SUBDIRECTORY = (
    "(source_type = 'git' AND source_location IS NOT NULL AND git_ref IS NOT NULL) OR "
    "(source_type <> 'git' AND source_location IS NULL AND git_ref IS NULL "
    "AND credential_secret_file IS NULL)"
)


def upgrade() -> None:
    with op.batch_alter_table("model_catalogs") as batch_op:
        batch_op.add_column(sa.Column("git_subdirectory", sa.String(length=1024), nullable=True))
        batch_op.drop_constraint(_GIT_FIELDS_CONSTRAINT, type_="check")
        batch_op.create_check_constraint(_GIT_FIELDS_CONSTRAINT, _GIT_FIELDS_WITH_SUBDIRECTORY)


def downgrade() -> None:
    with op.batch_alter_table("model_catalogs") as batch_op:
        batch_op.drop_constraint(_GIT_FIELDS_CONSTRAINT, type_="check")
        batch_op.create_check_constraint(
            _GIT_FIELDS_CONSTRAINT, _GIT_FIELDS_WITHOUT_SUBDIRECTORY
        )
        batch_op.drop_column("git_subdirectory")
