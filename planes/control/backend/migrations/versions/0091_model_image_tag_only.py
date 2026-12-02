"""A desired model image may be named by its tag only: its expected digest is NULL.

A deploy profile may name a container image without a digest; each inference node then
resolves the tag at its first pull and pins the image it got (issue #187). The desired
image's ``expected_digest`` is NULL for such an image -- what the catalog asked for is
"no digest", which is not a value to invent -- and the digest the node resolved arrives
in its report, as for a pinned image.

Revision ID: 0091_model_image_tag_only
Revises: 0090_audit_log_insert_only
Create Date: 2026-10-14
"""

import sqlalchemy as sa
from alembic import op

revision = "0091_model_image_tag_only"
down_revision = "0090_audit_log_insert_only"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.alter_column(
        "desired_inference_node_model_images",
        "expected_digest",
        existing_type=sa.String(80),
        nullable=True,
    )


def downgrade() -> None:
    # A tag-only image has no digest to put back, so a downgrade is refused while one is
    # desired, naming how many; remove those deployments first.
    tag_only = op.get_bind().scalar(
        sa.text(
            "SELECT count(*) FROM desired_inference_node_model_images "
            "WHERE expected_digest IS NULL"
        )
    )
    if tag_only:
        raise RuntimeError(
            f"{tag_only} desired model image(s) are named by their tag only and have no "
            "digest; undeploy the models that use them before downgrading"
        )
    op.alter_column(
        "desired_inference_node_model_images",
        "expected_digest",
        existing_type=sa.String(80),
        nullable=False,
    )
