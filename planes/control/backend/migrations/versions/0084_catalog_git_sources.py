"""Git model catalogs, and the revision a catalog's source offers.

A git catalog is fetched by the control plane: ``source_location`` holds its repository
and ``git_ref`` the branch, tag or commit it follows. A check constraint ties both to
``source_type = 'git'`` (they were refused for every other source by the API alone), and
``git_ref`` is required for a git catalog.

Every catalog's source is asked for its newest revision (``docs/architecture/catalogs.md``,
"Updates across control-plane backend instances"): ``available_model_catalog_revision_id``
is that revision, equal to the current one when there is nothing to apply;
``available_checked_at`` is when the source was asked; ``last_check_status`` and
``last_check_reason`` are the outcome, with the complete sanitized reason when the
check failed. All NULL until a check has run.

Revision ID: 0084_catalog_git_sources
Revises: 0083_user_roles
Create Date: 2026-10-12
"""

import sqlalchemy as sa
from alembic import op

revision = "0084_catalog_git_sources"
down_revision = "0083_user_roles"
branch_labels = None
depends_on = None

_GIT_FIELDS_CONSTRAINT = "ck_model_catalogs_git_fields"
_CHECK_STATUS_CONSTRAINT = "ck_model_catalogs_last_check_status"


def upgrade() -> None:
    op.add_column(
        "model_catalogs",
        sa.Column("available_model_catalog_revision_id", sa.String(length=80), nullable=True),
    )
    op.add_column(
        "model_catalogs",
        sa.Column("available_checked_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.add_column(
        "model_catalogs", sa.Column("last_check_status", sa.String(length=32), nullable=True)
    )
    op.add_column("model_catalogs", sa.Column("last_check_reason", sa.Text(), nullable=True))
    op.create_check_constraint(
        _CHECK_STATUS_CONSTRAINT,
        "model_catalogs",
        "last_check_status IS NULL OR last_check_status IN ('ok', 'failed')",
    )
    op.create_check_constraint(
        _GIT_FIELDS_CONSTRAINT,
        "model_catalogs",
        "(source_type = 'git' AND source_location IS NOT NULL AND git_ref IS NOT NULL) OR "
        "(source_type <> 'git' AND source_location IS NULL AND git_ref IS NULL "
        "AND credential_secret_file IS NULL)",
    )


def downgrade() -> None:
    op.drop_constraint(_GIT_FIELDS_CONSTRAINT, "model_catalogs", type_="check")
    op.drop_constraint(_CHECK_STATUS_CONSTRAINT, "model_catalogs", type_="check")
    op.drop_column("model_catalogs", "last_check_reason")
    op.drop_column("model_catalogs", "last_check_status")
    op.drop_column("model_catalogs", "available_checked_at")
    op.drop_column("model_catalogs", "available_model_catalog_revision_id")
