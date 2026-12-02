"""A deploy profile id may be as long as its marker path, and two text columns are Text.

- ``deploy_profile_id`` grows from 255 to 1024 characters in the four tables that hold
  it (``model_catalog_deploy_profiles``, ``desired_inference_services`` and both
  ``desired_inference_node_model_*_requests`` tables), the length of
  ``model_catalog_deploy_profiles.marker_path``: an id is the profile's directory path,
  so it is never longer than the path. The real bound is the object storage key a
  profile's files are stored under, which the deploy profile checker's path budget keeps
  (https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md,
  "The directory").
- ``software_update_notices.message`` (500 characters) and
  ``control_plane_audit_log.outcome_reason`` (255) become ``Text``: they hold operator
  text, which the code crops before it is written and never refuses for its length.

Values stay as they are. The downgrade narrows the columns again; a value longer than
the old limit makes it fail, and nothing is cut to fit.

Revision ID: 0114_longer_ids_and_text_reasons
Revises: 0113_catalog_git_subdirectory
Create Date: 2026-11-05
"""

import sqlalchemy as sa
from alembic import op

revision = "0114_longer_ids_and_text_reasons"
down_revision = "0113_catalog_git_subdirectory"
branch_labels = None
depends_on = None

DEPLOY_PROFILE_ID_TABLES = (
    "model_catalog_deploy_profiles",
    "desired_inference_services",
    "desired_inference_node_model_weight_requests",
    "desired_inference_node_model_image_requests",
)
#: (table, column, the old length) of each column that becomes Text.
TEXT_COLUMNS = (
    ("software_update_notices", "message", 500),
    ("control_plane_audit_log", "outcome_reason", 255),
)


def upgrade() -> None:
    for table in DEPLOY_PROFILE_ID_TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(
                "deploy_profile_id",
                existing_type=sa.String(length=255),
                type_=sa.String(length=1024),
            )
    for table, column, old_length in TEXT_COLUMNS:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(
                column, existing_type=sa.String(length=old_length), type_=sa.Text()
            )


def downgrade() -> None:
    for table, column, old_length in TEXT_COLUMNS:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(
                column, existing_type=sa.Text(), type_=sa.String(length=old_length)
            )
    for table in DEPLOY_PROFILE_ID_TABLES:
        with op.batch_alter_table(table) as batch_op:
            batch_op.alter_column(
                "deploy_profile_id",
                existing_type=sa.String(length=1024),
                type_=sa.String(length=255),
            )
