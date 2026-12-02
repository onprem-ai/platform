"""The model catalog a deployed inference service came from.

``desired_inference_services`` gains ``model_catalog_id``: a deploy profile id
is unique only within its model catalog, so the service's origin is the pair,
never a concatenated id. Existing rows predate model catalog sources and were
deployed from the built-in catalog, so they are backfilled to the default
catalog id and the column is then made NOT NULL.

Revision ID: 0027
Revises: 0026
"""

from alembic import op
import sqlalchemy as sa

revision = "0027"
down_revision = "0026"
branch_labels = None
depends_on = None

# The catalog every service deployed before model catalog sources existed came
# from: the built-in catalog, seeded as the default. Kept in step with
# control_plane.catalog_sources.DEFAULT_MODEL_CATALOG_ID by review, not import:
# a migration is a snapshot of one schema change, and importing today's constant
# from application code would let a later rename silently diverge history.
DEFAULT_MODEL_CATALOG_ID = "onprem-ai"


def upgrade() -> None:
    op.add_column(
        "desired_inference_services",
        sa.Column("model_catalog_id", sa.String(length=64), nullable=True),
    )
    op.execute(
        f"UPDATE desired_inference_services SET model_catalog_id = "
        f"'{DEFAULT_MODEL_CATALOG_ID}' WHERE model_catalog_id IS NULL"
    )
    op.alter_column(
        "desired_inference_services",
        "model_catalog_id",
        existing_type=sa.String(length=64),
        nullable=False,
    )


def downgrade() -> None:
    op.drop_column("desired_inference_services", "model_catalog_id")
