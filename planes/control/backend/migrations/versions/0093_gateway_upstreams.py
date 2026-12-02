"""A deployed inference service records the container and port that answer its APIs.

A model may serve its APIs on several containers and ports (#214). The deploy records,
beside each passthrough path prefix, the container and port its requests go to
(``gateway_path_upstream_containers`` and ``gateway_path_upstream_ports``, paired with
the path lists); the container and port of each API family the API gateway routes by
the request's ``model`` (``openai_upstream_*``, ``anthropic_upstream_*``; NULL when the
service has no such API); and the containers and ports its engine publishes event
streams on (``byte_stream_upstream_*``; NULL when it declares none). The desired-state
builder reads them into the replica spec: they are every port of the replica the API
gateway reaches.

A service deployed before this revision has none of them recorded: its rows keep NULL,
and its replicas are refused by the inference node with that reason until it is
deployed again (#205 decides how a deployment survives a plan format change). Only a
service with passthrough path prefixes recorded (revision 0092, which no release carried) cannot be
kept, because its paths would have no container and port: the upgrade refuses while
one exists, naming it.

Revision ID: 0093_gateway_upstreams
Revises: 0092_gateway_path_prefixes
Create Date: 2026-10-16
"""

import sqlalchemy as sa
from alembic import op
from sqlalchemy.dialects import postgresql

revision = "0093_gateway_upstreams"
down_revision = "0092_gateway_path_prefixes"
branch_labels = None
depends_on = None

TABLE = "desired_inference_services"
PATHS_PAIRED = "ck_desired_inference_services_gateway_path_prefixes_paired"
FAMILIES_PAIRED = "ck_desired_inference_services_api_family_upstreams_paired"
EVENTS_PAIRED = "ck_desired_inference_services_byte_stream_upstreams_paired"
PORTS_IN_RANGE = "ck_desired_inference_services_upstream_ports_in_range"

ORIGINAL_PATHS_PAIRED = (
    "(gateway_path_prefixes IS NULL) = (gateway_upstream_path_prefixes IS NULL) "
    "AND coalesce(cardinality(gateway_path_prefixes), 0) "
    "= coalesce(cardinality(gateway_upstream_path_prefixes), 0)"
)


def upgrade() -> None:
    with_paths = (
        op.get_bind()
        .execute(
            sa.text(
                f"SELECT inference_service_id, routing_model_id FROM {TABLE} "
                "WHERE gateway_path_prefixes IS NOT NULL"
            )
        )
        .all()
    )
    if with_paths:
        listed = ", ".join(f"{row[0]} ({row[1]})" for row in with_paths)
        raise RuntimeError(
            "These inference services have API paths recorded without the container and "
            f"port that answer them: {listed}. Undeploy them, run the upgrade again, and "
            "deploy them again."
        )
    op.add_column(TABLE, sa.Column("gateway_path_upstream_containers", postgresql.ARRAY(sa.Text())))
    op.add_column(TABLE, sa.Column("gateway_path_upstream_ports", postgresql.ARRAY(sa.Integer())))
    op.add_column(TABLE, sa.Column("openai_upstream_container", sa.Text()))
    op.add_column(TABLE, sa.Column("openai_upstream_port", sa.Integer()))
    op.add_column(TABLE, sa.Column("anthropic_upstream_container", sa.Text()))
    op.add_column(TABLE, sa.Column("anthropic_upstream_port", sa.Integer()))
    op.add_column(TABLE, sa.Column("byte_stream_upstream_containers", postgresql.ARRAY(sa.Text())))
    op.add_column(TABLE, sa.Column("byte_stream_upstream_ports", postgresql.ARRAY(sa.Integer())))
    # The four path lists are one list of (prefix, engine prefix, container, port).
    op.drop_constraint(PATHS_PAIRED, TABLE)
    op.create_check_constraint(
        PATHS_PAIRED,
        TABLE,
        "(gateway_path_prefixes IS NULL) = (gateway_upstream_path_prefixes IS NULL) "
        "AND (gateway_path_prefixes IS NULL) = (gateway_path_upstream_containers IS NULL) "
        "AND (gateway_path_prefixes IS NULL) = (gateway_path_upstream_ports IS NULL) "
        "AND coalesce(cardinality(gateway_path_prefixes), 0) "
        "= coalesce(cardinality(gateway_upstream_path_prefixes), 0) "
        "AND coalesce(cardinality(gateway_path_prefixes), 0) "
        "= coalesce(cardinality(gateway_path_upstream_containers), 0) "
        "AND coalesce(cardinality(gateway_path_prefixes), 0) "
        "= coalesce(cardinality(gateway_path_upstream_ports), 0)",
    )
    op.create_check_constraint(
        FAMILIES_PAIRED,
        TABLE,
        "(openai_upstream_container IS NULL) = (openai_upstream_port IS NULL) "
        "AND (anthropic_upstream_container IS NULL) = (anthropic_upstream_port IS NULL)",
    )
    op.create_check_constraint(
        EVENTS_PAIRED,
        TABLE,
        "(byte_stream_upstream_containers IS NULL) = (byte_stream_upstream_ports IS NULL) "
        "AND coalesce(cardinality(byte_stream_upstream_containers), 0) "
        "= coalesce(cardinality(byte_stream_upstream_ports), 0)",
    )
    op.create_check_constraint(
        PORTS_IN_RANGE,
        TABLE,
        "(openai_upstream_port IS NULL OR openai_upstream_port BETWEEN 1 AND 65535) "
        "AND (anthropic_upstream_port IS NULL OR anthropic_upstream_port BETWEEN 1 AND 65535) "
        "AND (gateway_path_upstream_ports IS NULL "
        "OR 1 <= ALL(gateway_path_upstream_ports) AND 65535 >= ALL(gateway_path_upstream_ports)) "
        "AND (byte_stream_upstream_ports IS NULL "
        "OR 1 <= ALL(byte_stream_upstream_ports) AND 65535 >= ALL(byte_stream_upstream_ports))",
    )


def downgrade() -> None:
    op.drop_constraint(PORTS_IN_RANGE, TABLE)
    op.drop_constraint(EVENTS_PAIRED, TABLE)
    op.drop_constraint(FAMILIES_PAIRED, TABLE)
    op.drop_constraint(PATHS_PAIRED, TABLE)
    op.create_check_constraint(PATHS_PAIRED, TABLE, ORIGINAL_PATHS_PAIRED)
    for column in (
        "byte_stream_upstream_ports",
        "byte_stream_upstream_containers",
        "anthropic_upstream_port",
        "anthropic_upstream_container",
        "openai_upstream_port",
        "openai_upstream_container",
        "gateway_path_upstream_ports",
        "gateway_path_upstream_containers",
    ):
        op.drop_column(TABLE, column)
