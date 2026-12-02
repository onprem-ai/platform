"""The control plane keeps no error report package on a backend instance's disk.

Two columns named one: ``control_plane_settings.error_report_package_directory``, the
folder an operator could choose, and ``error_reports.package_path``, the folder one
report's files were written to. Packages live in object storage, which every
control-plane backend instance reaches equally, so a path on one instance's disk is a
value no other instance can obey and no code reads any more.

The inference node's own folder setting stays: a node is a single instance that owns its
state and still has a data directory.

The downgrade puts both columns back as NULL, which is what the release before this one
wrote for a package that was already in object storage.

Revision ID: 0017
Revises: 0016
"""

from alembic import op
import sqlalchemy as sa

revision = "0017"
down_revision = "0016"
branch_labels = None
depends_on = None

SETTINGS_TABLE = "control_plane_settings"
SETTINGS_COLUMN = "error_report_package_directory"
ERROR_REPORTS_TABLE = "error_reports"
ERROR_REPORTS_COLUMN = "package_path"


def upgrade() -> None:
    op.drop_column(SETTINGS_TABLE, SETTINGS_COLUMN)
    op.drop_column(ERROR_REPORTS_TABLE, ERROR_REPORTS_COLUMN)


def downgrade() -> None:
    op.add_column(
        ERROR_REPORTS_TABLE,
        sa.Column(ERROR_REPORTS_COLUMN, sa.String(length=1024), nullable=True),
    )
    op.add_column(
        SETTINGS_TABLE, sa.Column(SETTINGS_COLUMN, sa.String(length=1024), nullable=True)
    )
