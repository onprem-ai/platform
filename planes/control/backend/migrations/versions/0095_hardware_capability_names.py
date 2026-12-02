"""A hardware product's CUDA compute capabilities as names, and its MIG profile names.

``hardware_products`` is the index of the hardware catalog files, rebuilt at every
import. A CUDA compute capability names a GPU architecture, not a version: code built for
one (``sm_100a``) may not run on a "higher" one. The two integer columns invited "this or
higher" comparisons; they become one ``TEXT[]`` of the capabilities as the driver prints
them (``{"12.0"}``), compared for equality only. ``nvidia_mig_profiles`` holds the names
of the MIG profiles the product offers.

The index is rebuilt from the catalog files at the next start, so the upgrade carries the
existing values over and the next import writes the MIG profile names.

Revision ID: 0095_hardware_capability_names
Revises: 0094_pre_4_4_0_node_rows
Create Date: 2026-10-13
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0095_hardware_capability_names"
down_revision = "0094_pre_4_4_0_node_rows"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "hardware_products",
        sa.Column("nvidia_cuda_compute_capabilities", postgresql.ARRAY(sa.Text()), nullable=True),
    )
    op.add_column(
        "hardware_products",
        sa.Column("nvidia_mig_profiles", postgresql.ARRAY(sa.Text()), nullable=True),
    )
    op.execute(
        "UPDATE hardware_products SET nvidia_cuda_compute_capabilities = "
        "ARRAY[nvidia_cuda_compute_capability_major::text || '.' || "
        "nvidia_cuda_compute_capability_minor::text], nvidia_mig_profiles = ARRAY[]::text[] "
        "WHERE nvidia_cuda_compute_capability_major IS NOT NULL "
        "AND nvidia_cuda_compute_capability_minor IS NOT NULL"
    )
    op.drop_column("hardware_products", "nvidia_cuda_compute_capability_major")
    op.drop_column("hardware_products", "nvidia_cuda_compute_capability_minor")


def downgrade() -> None:
    op.add_column(
        "hardware_products",
        sa.Column("nvidia_cuda_compute_capability_major", sa.Integer(), nullable=True),
    )
    op.add_column(
        "hardware_products",
        sa.Column("nvidia_cuda_compute_capability_minor", sa.Integer(), nullable=True),
    )
    # The previous release holds one capability per product: the first listed.
    op.execute(
        "UPDATE hardware_products SET "
        "nvidia_cuda_compute_capability_major = split_part(nvidia_cuda_compute_capabilities[1], '.', 1)::integer, "
        "nvidia_cuda_compute_capability_minor = split_part(nvidia_cuda_compute_capabilities[1], '.', 2)::integer "
        "WHERE nvidia_cuda_compute_capabilities IS NOT NULL"
    )
    op.drop_column("hardware_products", "nvidia_mig_profiles")
    op.drop_column("hardware_products", "nvidia_cuda_compute_capabilities")
