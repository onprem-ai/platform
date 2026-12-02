"""The OCR replica benchmark's load generator image, an operator setting.

``control_plane_settings.replica_ocr_benchmark_image``: the image an OCR replica
benchmark runs as its job's one service, by digest: the load generator with the
olmOCR-Bench checker that scores the page texts. NULL means the release's own OCR load
generator, whose digest the installed release's record names; an operator sets it only
to run another image, and resets it to NULL to return to the release's. It stands beside
``replica_benchmark_image``, the image every other benchmark runs.

Revision ID: 0131_replica_ocr_benchmark_image
Revises: 0130_software_update_channel
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0131_replica_ocr_benchmark_image"
down_revision = "0130_software_update_channel"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "control_plane_settings",
        sa.Column("replica_ocr_benchmark_image", sa.String(512), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("control_plane_settings", "replica_ocr_benchmark_image")
