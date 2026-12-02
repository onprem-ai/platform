"""A replica books host RAM when it is deployed.

``desired_inference_service_replicas.host_ram_allocated_bytes``: the host RAM one
replica booked on its inference node at deploy, the deploy profile's
``hardware.memory.host_bytes`` (its allocated host RAM). NULL when the profile states
none: nothing is booked, and no amount is invented in its place.

The replicas deployed before this revision keep their booking in the copy of the deploy
profile their service runs (the deployed profile snapshot), which lives in object
storage; a migration cannot reach object storage. Their column starts NULL here, and the
control plane fills it at its next start from that snapshot
(``control_plane.host_ram_allocation.fill_host_ram_allocated_from_snapshots``).

Revision ID: 0135_replica_host_ram_allocated
Revises: 0134_unshared_size_bytes
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0135_replica_host_ram_allocated"
down_revision = "0134_unshared_size_bytes"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.add_column(
        "desired_inference_service_replicas",
        sa.Column("host_ram_allocated_bytes", sa.BigInteger(), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("desired_inference_service_replicas", "host_ram_allocated_bytes")
