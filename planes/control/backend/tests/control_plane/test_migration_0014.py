"""Migration 0014 behaviourally: the error reports table with its indexes, and the four
nullable settings columns, applied against a real SQLite database through Alembic's own
``Operations`` proxy, so the test fails when the migration would fail.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0014_add_error_reports.py"
)
TABLE = "error_reports"
SETTINGS_COLUMNS = {
    "error_report_package_directory",
    "error_report_package_cap_bytes",
    "inference_node_error_report_package_directory",
    "inference_node_error_report_package_cap_bytes",
}


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0014", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0014_schema(connection: sa.Connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE inference_nodes (inference_node_id CHAR(32) NOT NULL PRIMARY KEY)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER NOT NULL PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL, "
        "api_gateway_public_base_url VARCHAR(2048), "
        "api_gateway_lan_base_url VARCHAR(2048))"
    )
    connection.exec_driver_sql(
        "INSERT INTO control_plane_settings VALUES (1, 'UTC', NULL, NULL)"
    )


def test_migration_adds_the_table_the_settings_columns_and_reverses() -> None:
    migration = _load_migration()
    assert migration.revision == "0014"
    assert migration.down_revision == "0013"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0014_schema(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        inspector = sa.inspect(connection)
        assert TABLE in set(inspector.get_table_names())
        columns = {column["name"] for column in inspector.get_columns(TABLE)}
        assert columns == {
            "error_report_id", "occurred_at", "last_occurred_at", "occurrence_count",
            "plane", "inference_node_id", "domain", "operation",
            "error_code", "error_message", "error_retryable", "error_context",
            "exception_class_name", "source_file", "source_function", "source_line",
            "involved_object_ids", "correlation_id", "username", "client_ip",
            "package_location", "package_state", "package_state_reason", "package_path",
            "package_size_bytes", "package_files", "retrieved_at",
            "event_sequence", "coalescing_key",
        }
        index_names = {index["name"] for index in inspector.get_indexes(TABLE)}
        assert index_names == {
            "ix_error_reports_occurred_at",
            "ix_error_reports_plane",
            "ix_error_reports_inference_node_id",
            "ix_error_reports_coalescing_key",
        }
        # PostgreSQL truncates identifiers longer than 63 characters.
        for index_name in index_names:
            assert len(index_name) <= 63

        settings_columns = {
            column["name"] for column in inspector.get_columns("control_plane_settings")
        }
        assert SETTINGS_COLUMNS <= settings_columns
        # NULL means "the default"; the existing row keeps its values.
        row = connection.exec_driver_sql(
            "SELECT timezone, error_report_package_directory, error_report_package_cap_bytes "
            "FROM control_plane_settings"
        ).one()
        assert row == ("UTC", None, None)

        with Operations.context(context):
            migration.downgrade()
        inspector = sa.inspect(connection)
        assert TABLE not in set(inspector.get_table_names())
        settings_columns = {
            column["name"] for column in inspector.get_columns("control_plane_settings")
        }
        assert not (SETTINGS_COLUMNS & settings_columns)
    engine.dispose()


def test_new_table_indexes_match_the_models() -> None:
    """``Base.metadata`` (what ``create_all`` gives every other test) must agree with the
    migration (what PostgreSQL gets), or an index divergence only ever surfaces in
    production."""
    from control_plane.models import Base

    migration = _load_migration()
    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0014_schema(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()
        inspector = sa.inspect(connection)
        migration_indexes = {
            (index["name"], tuple(index["column_names"]))
            for index in inspector.get_indexes(TABLE)
        }
    engine.dispose()

    model_indexes = {
        (index.name, tuple(column.name for column in index.columns))
        for index in Base.metadata.tables[TABLE].indexes
    }
    assert migration_indexes == model_indexes


def test_downgrade_is_real() -> None:
    source = MIGRATION_PATH.read_text(encoding="utf-8")
    downgrade_source = source[source.index("def downgrade") :]
    assert "pass" not in downgrade_source
    assert f'op.drop_table("{TABLE}")' in downgrade_source
    for column in SETTINGS_COLUMNS:
        assert column in downgrade_source
