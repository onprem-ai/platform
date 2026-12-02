"""The hardware catalog's index: its products and the driver names that resolve to them.

``hardware_products`` holds one row per product: its kind, vendor and memory, and a
vendor's own facts in columns prefixed by the vendor (NVIDIA's CUDA compute capability
as two integers, NULL for every other vendor). ``hardware_product_driver_names`` holds
one row per name a GPU driver reports, pointing at the product it resolves to. Both are a derived index of the
catalog files, which live in object storage; startup imports the catalog that ships in
the image, so the upgrade creates the tables empty and the downgrade drops them.

Revision ID: 0059_hardware_catalog
Revises: 0058_model_artifact_requests
Create Date: 2026-09-28
"""

from alembic import op
import sqlalchemy as sa

revision = "0059_hardware_catalog"
down_revision = "0058_model_artifact_requests"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "hardware_products",
        sa.Column("hardware_product_id", sa.String(length=128), primary_key=True),
        sa.Column("kind", sa.String(length=32), nullable=False),
        sa.Column("vendor", sa.String(length=32), nullable=False),
        sa.Column("display_name", sa.String(length=255), nullable=False),
        sa.Column("memory_bytes", sa.BigInteger(), nullable=False),
        sa.Column("nvidia_cuda_compute_capability_major", sa.Integer(), nullable=True),
        sa.Column("nvidia_cuda_compute_capability_minor", sa.Integer(), nullable=True),
        sa.Column("hardware_catalog_revision_id", sa.String(length=80), nullable=False),
        sa.Column("imported_at", sa.DateTime(timezone=True), nullable=False),
    )
    op.create_table(
        "hardware_product_driver_names",
        sa.Column("driver_name", sa.String(length=255), primary_key=True),
        sa.Column(
            "hardware_product_id",
            sa.String(length=128),
            sa.ForeignKey("hardware_products.hardware_product_id"),
            nullable=False,
        ),
    )
    op.create_index(
        "ix_hardware_product_driver_names_hardware_product_id",
        "hardware_product_driver_names",
        ["hardware_product_id"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_hardware_product_driver_names_hardware_product_id",
        table_name="hardware_product_driver_names",
    )
    op.drop_table("hardware_product_driver_names")
    op.drop_table("hardware_products")
