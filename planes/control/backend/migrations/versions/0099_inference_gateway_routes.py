"""A replica's route status in typed columns, and one row per API gateway.

``observed_inference_service_replica_statuses.inference_gateway_route`` held the
combined route status as JSON that the serving verdict re-reads and acts on. It
becomes four typed columns on the same row (``inference_gateway_route_phase``,
``inference_gateway_session_id``, ``inference_gateway_route_changed_at``,
``inference_gateway_route_error``); each stored value moves into them, so no
replica's verdict changes. ``observed_inference_gateway_routes`` holds each API
gateway's own acknowledgement of a replica's route, one row per replica and API
gateway (approved 2026-10-25, multiple API gateways).

Revision ID: 0099_inference_gateway_routes
Revises: 0098_control_plane_address
Create Date: 2026-10-25
"""

from datetime import datetime

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0099_inference_gateway_routes"
down_revision = "0098_control_plane_address"
branch_labels = None
depends_on = None

_REPLICAS = "observed_inference_service_replica_statuses"
_JSON = sa.JSON().with_variant(postgresql.JSONB(), "postgresql")


def _replicas(*columns: sa.Column) -> sa.Table:
    return sa.table(_REPLICAS, sa.column("inference_service_replica_id", sa.String), *columns)


def upgrade() -> None:
    op.add_column(_REPLICAS, sa.Column("inference_gateway_route_phase", sa.String(64), nullable=True))
    op.add_column(_REPLICAS, sa.Column("inference_gateway_session_id", sa.String(64), nullable=True))
    op.add_column(
        _REPLICAS,
        sa.Column("inference_gateway_route_changed_at", sa.DateTime(timezone=True), nullable=True),
    )
    op.add_column(_REPLICAS, sa.Column("inference_gateway_route_error", _JSON, nullable=True))

    connection = op.get_bind()
    old = _replicas(sa.column("inference_gateway_route", _JSON))
    new = _replicas(
        sa.column("inference_gateway_route_phase", sa.String),
        sa.column("inference_gateway_session_id", sa.String),
        sa.column("inference_gateway_route_changed_at", sa.DateTime(timezone=True)),
        sa.column("inference_gateway_route_error", _JSON),
    )
    rows = connection.execute(
        sa.select(old.c.inference_service_replica_id, old.c.inference_gateway_route).where(
            old.c.inference_gateway_route.is_not(None)
        )
    ).all()
    for replica_id, route in rows:
        changed_at = route.get("changed_at")
        connection.execute(
            new.update()
            .where(new.c.inference_service_replica_id == replica_id)
            .values(
                inference_gateway_route_phase=route.get("phase"),
                inference_gateway_session_id=route.get("inference_gateway_session_id") or None,
                inference_gateway_route_changed_at=(
                    datetime.fromisoformat(changed_at) if changed_at else None
                ),
                inference_gateway_route_error=route.get("error"),
            )
        )
    with op.batch_alter_table(_REPLICAS) as batch:
        batch.drop_column("inference_gateway_route")

    op.create_table(
        "observed_inference_gateway_routes",
        sa.Column("inference_service_replica_id", sa.String(64), nullable=False),
        sa.Column("api_gateway_control_plane_node_id", sa.Uuid(), nullable=False),
        sa.Column("phase", sa.String(64), nullable=False),
        sa.Column("inference_gateway_session_id", sa.String(64), nullable=True),
        sa.Column("changed_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("error", _JSON, nullable=True),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            "api_gateway_control_plane_node_id",
            name="pk_observed_inference_gateway_routes",
        ),
        sa.ForeignKeyConstraint(
            ["inference_service_replica_id"],
            [f"{_REPLICAS}.inference_service_replica_id"],
            ondelete="CASCADE",
            name="fk_observed_inference_gateway_routes_replica",
        ),
    )


def downgrade() -> None:
    op.drop_table("observed_inference_gateway_routes")
    op.add_column(_REPLICAS, sa.Column("inference_gateway_route", _JSON, nullable=True))
    connection = op.get_bind()
    typed = _replicas(
        sa.column("inference_gateway_route_phase", sa.String),
        sa.column("inference_gateway_session_id", sa.String),
        sa.column("inference_gateway_route_changed_at", sa.DateTime(timezone=True)),
        sa.column("inference_gateway_route_error", _JSON),
    )
    rows = connection.execute(
        sa.select(
            typed.c.inference_service_replica_id,
            typed.c.inference_gateway_route_phase,
            typed.c.inference_gateway_session_id,
            typed.c.inference_gateway_route_changed_at,
            typed.c.inference_gateway_route_error,
        ).where(typed.c.inference_gateway_route_phase.is_not(None))
    ).all()
    old = _replicas(sa.column("inference_gateway_route", _JSON))
    for replica_id, phase, session_id, changed_at, error in rows:
        connection.execute(
            old.update()
            .where(old.c.inference_service_replica_id == replica_id)
            .values(
                inference_gateway_route={
                    "phase": phase,
                    "inference_gateway_session_id": session_id or "",
                    "changed_at": changed_at.isoformat() if changed_at else None,
                    "error": error,
                }
            )
        )
    with op.batch_alter_table(_REPLICAS) as batch:
        batch.drop_column("inference_gateway_route_error")
        batch.drop_column("inference_gateway_route_changed_at")
        batch.drop_column("inference_gateway_session_id")
        batch.drop_column("inference_gateway_route_phase")
