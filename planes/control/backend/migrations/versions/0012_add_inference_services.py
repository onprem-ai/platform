"""Inference services, the desired_/observed_ table scheme, and transfers out of PostgreSQL.

Table names carry their role as a prefix (spec decision 10): ``desired_`` for what an
operator asked for and the desired-state builder reads, ``observed_`` for what inference
nodes report. The slice 1 and slice 2 tables are renamed to the same scheme here, with
their SQLAlchemy models and tests, and no alias is kept.

``desired_inference_services`` holds one row per deployed catalog entry;
``desired_inference_service_replicas`` one row per running copy on one inference node,
carrying the ``InferenceServiceReplicaSpec`` as protobuf JSON;
``observed_inference_service_replica_statuses`` what each node reports about its replicas;
``observed_inference_service_replica_events`` the append-only reconciliation event log the
node ships, whose highest ``event_sequence`` per node is the resume cursor sent back in
``ControlHello.last_received_event_sequence``.

``inference_node_transfers`` is removed (spec decision 11). It took one upsert per
transfer every two seconds for values that are worthless a minute later; a transfer's
existence and phase changes still reach PostgreSQL through the model weight directory and
model image rows, and its progress lives in Redis with a short TTL.

The two indexes carried over by the renames keep their old names. Renaming an index is
cosmetic, and migration 0009 recreated both tables through ``batch_alter_table`` on
SQLite, where the index may no longer exist at all; a rename that must succeed on both
backends is not worth a cosmetic name. Primary-key and unique-constraint names on the
renamed tables keep their pre-rename spelling too, deliberately, for the same reason.

Revision ID: 0012
Revises: 0011
"""

from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql

revision = "0012"
down_revision = "0011"
branch_labels = None
depends_on = None

JSON_TYPE = sa.JSON().with_variant(postgresql.JSONB(astext_type=sa.Text()), "postgresql")

RENAMES = (
    ("inference_node_model_weights", "desired_inference_node_model_weights"),
    ("inference_node_model_images", "desired_inference_node_model_images"),
    (
        "inference_node_model_weight_directories",
        "observed_inference_node_model_weight_directories",
    ),
    ("inference_node_observed_model_images", "observed_inference_node_model_images"),
)


def upgrade() -> None:
    for old_name, new_name in RENAMES:
        op.rename_table(old_name, new_name)

    op.drop_table("inference_node_transfers")

    op.create_table(
        "desired_inference_services",
        sa.Column("inference_service_id", sa.String(length=64), nullable=False),
        sa.Column("deploy_profile_id", sa.String(length=255), nullable=False),
        sa.Column("routing_model_id", sa.String(length=255), nullable=True),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("requested_by_user_id", sa.Uuid(), nullable=True),
        sa.PrimaryKeyConstraint("inference_service_id", name="pk_desired_inference_services"),
    )
    # A plain index, not a unique constraint: the deploy profile is the template a
    # service was made from, and any number of services may come from one profile.
    op.create_index(
        "ix_desired_inference_services_deploy_profile_id",
        "desired_inference_services",
        ["deploy_profile_id"],
    )
    # Also a plain index: several services may be deployed under one model name, which is
    # exactly what the API gateway load-balances across. Null means the service has no
    # model name and is addressable only by its inference service id.
    op.create_index(
        "ix_desired_inference_services_routing_model_id",
        "desired_inference_services",
        ["routing_model_id"],
    )
    op.create_table(
        "desired_inference_service_replicas",
        sa.Column("inference_service_replica_id", sa.String(length=64), nullable=False),
        sa.Column("inference_service_id", sa.String(length=64), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("spec", JSON_TYPE, nullable=False),
        sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(
            ["inference_service_id"], ["desired_inference_services.inference_service_id"]
        ),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id", name="pk_desired_inference_service_replicas"
        ),
        # One replica of a service per inference node in this slice; lifting this is the
        # only thing standing between one and several replicas per node.
        sa.UniqueConstraint(
            "inference_service_id",
            "inference_node_id",
            name="uq_desired_inference_service_replicas_service_node",
        ),
    )
    op.create_index(
        "ix_desired_inference_service_replicas_inference_service_id",
        "desired_inference_service_replicas",
        ["inference_service_id"],
    )
    op.create_index(
        "ix_desired_inference_service_replicas_inference_node_id",
        "desired_inference_service_replicas",
        ["inference_node_id"],
    )
    op.create_table(
        "observed_inference_service_replica_statuses",
        sa.Column("inference_service_replica_id", sa.String(length=64), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("inference_service_id", sa.String(length=64), nullable=False),
        # InferenceServiceReplicaPhase enum name: what the operator sees.
        sa.Column("phase", sa.String(length=64), nullable=False),
        # ResourcePhase enum name from the latest ResourceResult: internal aggregation.
        sa.Column("resource_phase", sa.String(length=64), nullable=True),
        sa.Column("status_message", sa.Text(), nullable=False),
        sa.Column("gpu_allocations", JSON_TYPE, nullable=False),
        sa.Column("port_allocations", JSON_TYPE, nullable=False),
        sa.Column("containers", JSON_TYPE, nullable=False),
        sa.Column("error", JSON_TYPE, nullable=True),
        sa.Column("observed_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint(
            "inference_service_replica_id",
            name="pk_observed_inference_service_replica_statuses",
        ),
    )
    # PostgreSQL identifiers are limited to 63 characters; the conventional
    # ix_<table>_<column> name for this index is 64, so it is shortened here and
    # declared explicitly on the model with the same name.
    op.create_index(
        "ix_observed_inference_service_replica_statuses_node_id",
        "observed_inference_service_replica_statuses",
        ["inference_node_id"],
    )
    op.create_table(
        "observed_inference_service_replica_events",
        sa.Column("event_id", sa.String(length=64), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("inference_service_replica_id", sa.String(length=64), nullable=False),
        # Per-node monotonic sequence assigned by the inference node; the control plane
        # sends the highest it holds back as ControlHello.last_received_event_sequence.
        sa.Column("event_sequence", sa.BigInteger(), nullable=False),
        sa.Column("desired_state_revision", sa.BigInteger(), nullable=False),
        sa.Column("spec_fingerprint", sa.String(length=64), nullable=False),
        sa.Column("transition_id", sa.String(length=64), nullable=False),
        sa.Column("occurred_at", sa.DateTime(timezone=True), nullable=False),
        sa.Column("phase_from", sa.String(length=64), nullable=False),
        sa.Column("phase_to", sa.String(length=64), nullable=False),
        sa.Column("kind", sa.String(length=64), nullable=False),
        sa.Column("error", JSON_TYPE, nullable=True),
        sa.Column("context", JSON_TYPE, nullable=False),
        sa.Column("failure_bundle_id", sa.String(length=64), nullable=True),
        sa.Column("received_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint(
            "event_id", name="pk_observed_inference_service_replica_events"
        ),
    )
    op.create_index(
        "ix_observed_inference_service_replica_events_node_sequence",
        "observed_inference_service_replica_events",
        ["inference_node_id", "event_sequence"],
    )
    op.create_index(
        "ix_observed_inference_service_replica_events_replica_id",
        "observed_inference_service_replica_events",
        ["inference_service_replica_id"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_observed_inference_service_replica_events_replica_id",
        table_name="observed_inference_service_replica_events",
    )
    op.drop_index(
        "ix_observed_inference_service_replica_events_node_sequence",
        table_name="observed_inference_service_replica_events",
    )
    op.drop_table("observed_inference_service_replica_events")
    op.drop_index(
        "ix_observed_inference_service_replica_statuses_node_id",
        table_name="observed_inference_service_replica_statuses",
    )
    op.drop_table("observed_inference_service_replica_statuses")
    op.drop_index(
        "ix_desired_inference_service_replicas_inference_node_id",
        table_name="desired_inference_service_replicas",
    )
    op.drop_index(
        "ix_desired_inference_service_replicas_inference_service_id",
        table_name="desired_inference_service_replicas",
    )
    op.drop_table("desired_inference_service_replicas")
    op.drop_table("desired_inference_services")

    # Recreated empty: transfer progress is ephemeral, and the next NodeSnapshot after a
    # downgrade fills the table again through the pre-0012 ingest path.
    op.create_table(
        "inference_node_transfers",
        sa.Column("transfer_id", sa.String(length=128), nullable=False),
        sa.Column("inference_node_id", sa.Uuid(), nullable=False),
        sa.Column("resource_id", sa.String(length=128), nullable=False),
        sa.Column("resource_kind", sa.String(length=64), nullable=False),
        sa.Column("phase", sa.String(length=64), nullable=False),
        sa.Column("completed_bytes", sa.BigInteger(), nullable=False),
        sa.Column("total_bytes", sa.BigInteger(), nullable=False),
        sa.Column("progress_percent", sa.Integer(), nullable=False),
        sa.Column("bytes_per_second", sa.BigInteger(), nullable=False),
        sa.Column("status_message", sa.Text(), nullable=False),
        sa.Column("error", JSON_TYPE, nullable=True),
        sa.Column("started_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("updated_at", sa.DateTime(timezone=True), nullable=False),
        sa.ForeignKeyConstraint(["inference_node_id"], ["inference_nodes.inference_node_id"]),
        sa.PrimaryKeyConstraint("transfer_id"),
    )
    op.create_index(
        "ix_inference_node_transfers_inference_node_id",
        "inference_node_transfers",
        ["inference_node_id"],
    )

    for old_name, new_name in RENAMES:
        op.rename_table(new_name, old_name)
