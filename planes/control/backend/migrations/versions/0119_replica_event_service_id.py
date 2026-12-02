"""The inference service of each stored replica event.

``observed_inference_service_replica_events.inference_service_id``: the inference
service the event's replica belongs to, as the node reports it
(``InferenceServiceReplicaEvent.inference_service_id``). It lets a service's replica
events be read after its replicas are removed, when no desired or observed replica row
names the service any more. NULL when it is not known: an ``events-lost`` event names no
replica, and an event stored before this column whose replica is gone cannot be placed.

Existing events are filled from the replica rows still present, the desired replica first
and the observed status second; an event of a replica neither names stays NULL.

Revision ID: 0119_replica_event_service_id
Revises: 0118_replica_benchmark_image
"""

from __future__ import annotations

import sqlalchemy as sa
from alembic import op

revision = "0119_replica_event_service_id"
down_revision = "0118_replica_benchmark_image"
branch_labels = None
depends_on = None

TABLE = "observed_inference_service_replica_events"
INDEX = "ix_observed_inference_service_replica_events_service_id"


def upgrade() -> None:
    op.add_column(TABLE, sa.Column("inference_service_id", sa.String(64), nullable=True))
    op.execute(
        f"""
        UPDATE {TABLE} SET inference_service_id = (
            SELECT replicas.inference_service_id
            FROM desired_inference_service_replicas AS replicas
            WHERE replicas.inference_service_replica_id = {TABLE}.inference_service_replica_id
        )
        WHERE inference_service_id IS NULL
        """
    )
    op.execute(
        f"""
        UPDATE {TABLE} SET inference_service_id = (
            SELECT statuses.inference_service_id
            FROM observed_inference_service_replica_statuses AS statuses
            WHERE statuses.inference_service_replica_id = {TABLE}.inference_service_replica_id
        )
        WHERE inference_service_id IS NULL
        """
    )
    op.create_index(INDEX, TABLE, ["inference_service_id", "occurred_at"])


def downgrade() -> None:
    op.drop_index(INDEX, table_name=TABLE)
    op.drop_column(TABLE, "inference_service_id")
