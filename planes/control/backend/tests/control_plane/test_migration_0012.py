"""Migration 0012 behaviourally: renames keep their rows, the new tables appear, the
transfers table goes, and the downgrade puts everything back.

The migration is executed against a real SQLite database through Alembic's own
``Operations`` proxy, so this test fails when the migration would fail rather than when
its source text changes.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0012_add_inference_services.py"
)

RENAMES = {
    "inference_node_model_weights": "desired_inference_node_model_weights",
    "inference_node_model_images": "desired_inference_node_model_images",
    "inference_node_model_weight_directories": (
        "observed_inference_node_model_weight_directories"
    ),
    "inference_node_observed_model_images": "observed_inference_node_model_images",
}
NEW_TABLES = (
    "desired_inference_services",
    "desired_inference_service_replicas",
    "observed_inference_service_replica_statuses",
    "observed_inference_service_replica_events",
)
# Indexes a later migration adds to these tables, each named with that migration; the
# later migration's own test pins them.
INDEXES_ADDED_LATER = {
    (
        "desired_inference_service_replicas",
        "ix_desired_inference_service_replicas_deployment_plan_digest",
        ("deployment_plan_digest",),
    ),  # 0045
    (
        "observed_inference_service_replica_events",
        "ix_observed_inference_service_replica_events_service_id",
        ("inference_service_id", "occurred_at"),
    ),  # 0119
}
# Indexes a later migration renames, as this migration creates them -> as the models name
# them; the later migration's own test pins the rename.
INDEXES_RENAMED_LATER = {
    (
        "desired_inference_services",
        "ix_desired_inference_services_deploy_profile_id",
        ("deploy_profile_id",),
    ): (
        "desired_inference_services",
        "ix_desired_inference_services_deploy_profile_path",
        ("deploy_profile_path",),
    ),  # 0122
}


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0012", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0012_schema(connection: sa.Connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE inference_nodes (inference_node_id CHAR(32) NOT NULL PRIMARY KEY)"
    )
    connection.exec_driver_sql("INSERT INTO inference_nodes VALUES ('node-1')")
    for table in RENAMES:
        connection.exec_driver_sql(
            f'CREATE TABLE "{table}" (inference_node_id CHAR(32) NOT NULL, marker VARCHAR(32))'
        )
        connection.exec_driver_sql(f"INSERT INTO \"{table}\" VALUES ('node-1', '{table}')")
    connection.exec_driver_sql(
        "CREATE TABLE inference_node_transfers ("
        "transfer_id VARCHAR(128) NOT NULL PRIMARY KEY, inference_node_id CHAR(32))"
    )
    connection.exec_driver_sql("INSERT INTO inference_node_transfers VALUES ('t-1', 'node-1')")


def test_migration_renames_adds_and_removes_and_reverses() -> None:
    migration = _load_migration()
    assert migration.revision == "0012"
    assert migration.down_revision == "0011"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0012_schema(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        tables = set(sa.inspect(connection).get_table_names())

        # Renamed, with their rows: an operator's downloads are not truncated.
        for old_name, new_name in RENAMES.items():
            assert old_name not in tables
            assert new_name in tables
            markers = connection.exec_driver_sql(
                f'SELECT marker FROM "{new_name}"'
            ).scalars().all()
            assert markers == [old_name]
        # Transfer progress is Redis-only from here on.
        assert "inference_node_transfers" not in tables
        # The inference service tables exist with the columns the ingest writes.
        for table in NEW_TABLES:
            assert table in tables
        columns = {
            column["name"]
            for column in sa.inspect(connection).get_columns(
                "observed_inference_service_replica_statuses"
            )
        }
        assert {
            "inference_service_replica_id",
            "inference_node_id",
            "inference_service_id",
            "phase",
            "resource_phase",
            "status_message",
            "gpu_allocations",
            "port_allocations",
            "containers",
            "error",
            "observed_at",
        } <= columns
        event_columns = {
            column["name"]
            for column in sa.inspect(connection).get_columns(
                "observed_inference_service_replica_events"
            )
        }
        assert {"event_id", "event_sequence", "kind", "phase_from", "phase_to"} <= event_columns

        with Operations.context(context):
            migration.downgrade()
        tables = set(sa.inspect(connection).get_table_names())
        for old_name, new_name in RENAMES.items():
            assert old_name in tables
            assert new_name not in tables
        assert "inference_node_transfers" in tables
        for table in NEW_TABLES:
            assert table not in tables
    engine.dispose()


def test_new_table_indexes_match_the_models() -> None:
    """The migration is the source of truth for PostgreSQL; ``Base.metadata`` must agree.

    ``create_all`` (used by every other test) never diverges from the migration, so a
    model index the migration doesn't create, or a migration index the model doesn't
    know about, only ever surfaces against real PostgreSQL. Comparing the two here turns
    that into a fast, backend-agnostic guard.
    """
    from control_plane.models import Base

    migration = _load_migration()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0012_schema(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        inspector = sa.inspect(connection)
        migration_indexes = {
            INDEXES_RENAMED_LATER.get(created, created)
            for created in (
                (table, index["name"], tuple(index["column_names"]))
                for table in NEW_TABLES
                for index in inspector.get_indexes(table)
            )
        }
    engine.dispose()

    model_indexes = {
        (table, index.name, tuple(column.name for column in index.columns))
        for table in NEW_TABLES
        for index in Base.metadata.tables[table].indexes
    }
    assert migration_indexes == model_indexes - INDEXES_ADDED_LATER


def test_downgrade_is_real() -> None:
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    downgrade_source = source[source.index("def downgrade") :]
    assert "pass" not in downgrade_source
    for table in NEW_TABLES:
        assert f'op.drop_table("{table}")' in downgrade_source
