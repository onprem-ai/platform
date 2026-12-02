"""An inference service records the catalog profile it was deployed from.

``desired_inference_services.deploy_profile_digest`` is the tree digest of the catalog's
deploy profile the deploy read, before the operator's file replacements. It differs from
``deployed_profile_snapshot_digest`` exactly when the service runs an edited profile. A
service deployed before this release ran its catalog profile unedited, so its value is
its snapshot digest.

Revision ID: 0128_deploy_profile_digest
Revises: 0127_cached_file_set_directory
Create Date: 2026-11-18
"""

import sqlalchemy as sa
from alembic import op

revision = "0128_deploy_profile_digest"
down_revision = "0127_cached_file_set_directory"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("desired_inference_services") as batch_op:
        batch_op.add_column(sa.Column("deploy_profile_digest", sa.String(80), nullable=True))
    op.execute(
        "UPDATE desired_inference_services SET deploy_profile_digest = deployed_profile_snapshot_digest"
    )
    with op.batch_alter_table("desired_inference_services") as batch_op:
        batch_op.alter_column("deploy_profile_digest", existing_type=sa.String(80), nullable=False)


def downgrade() -> None:
    with op.batch_alter_table("desired_inference_services") as batch_op:
        batch_op.drop_column("deploy_profile_digest")
