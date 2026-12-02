"""Migration 0015 behaviourally: what a retrieval from an inference node needs on the
row -- the moment it started and the state the node's own package was in when it did --
added to ``error_reports`` and taken away again, through Alembic's own ``Operations``
proxy against a real SQLite database.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"
TABLE = "error_reports"
FILE_NAME = "0015_add_error_report_retrieval_state.py"
COLUMNS = {
    "retrieval_started_at",
    "retrieval_collected_package_state",
    "retrieval_collected_package_state_reason",
}


def _load_migration(file_name: str, module_name: str):
    spec = importlib.util.spec_from_file_location(module_name, MIGRATIONS / file_name)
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


def test_migration_adds_the_columns_and_reverses() -> None:
    migration = _load_migration(FILE_NAME, "migration_0015")
    assert migration.revision == "0015"
    assert migration.down_revision == "0014"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0014_schema(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            _load_migration("0014_add_error_reports.py", "migration_0014_for_0015").upgrade()
            migration.upgrade()

        inspector = sa.inspect(connection)
        columns = {column["name"]: column for column in inspector.get_columns(TABLE)}
        assert COLUMNS <= set(columns)
        # A row that predates the columns has no retrieval, and NULL says exactly that.
        assert all(columns[name]["nullable"] for name in COLUMNS)
        # The indexes 0014 created survive the batch rebuild SQLite needs for an ALTER.
        assert {index["name"] for index in inspector.get_indexes(TABLE)} == {
            "ix_error_reports_occurred_at",
            "ix_error_reports_plane",
            "ix_error_reports_inference_node_id",
            "ix_error_reports_coalescing_key",
        }

        with Operations.context(context):
            migration.downgrade()
        inspector = sa.inspect(connection)
        assert not COLUMNS & {column["name"] for column in inspector.get_columns(TABLE)}
    engine.dispose()


def test_the_columns_match_the_model() -> None:
    """``Base.metadata`` (what ``create_all`` gives every other test) must agree with the
    migration (what PostgreSQL gets)."""
    from control_plane.models import Base

    table = Base.metadata.tables[TABLE]
    assert COLUMNS <= set(table.columns.keys())
    assert all(table.columns[name].nullable for name in COLUMNS)


def test_downgrade_is_real() -> None:
    source = (MIGRATIONS / FILE_NAME).read_text(encoding="utf-8")
    downgrade_source = source[source.index("def downgrade") :]
    assert "pass" not in downgrade_source
    assert "drop_column" in downgrade_source
