"""Migration 0016 behaviourally: the column that holds where an inference node keeps its
files, added to ``inference_nodes`` and taken away again, through Alembic's own
``Operations`` proxy against a real SQLite database.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"
TABLE = "inference_nodes"
FILE_NAME = "0016_add_inference_node_data_directories.py"
COLUMN = "data_directories"


def _load_migration(file_name: str, module_name: str):
    spec = importlib.util.spec_from_file_location(module_name, MIGRATIONS / file_name)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0016_inference_nodes(connection: sa.Connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE inference_nodes ("
        "inference_node_id CHAR(32) NOT NULL PRIMARY KEY, "
        "display_name VARCHAR(255) NOT NULL, "
        "hardware_inventory JSON)"
    )
    connection.exec_driver_sql(
        "INSERT INTO inference_nodes VALUES ('n1', 'gpu-host-01', NULL)"
    )


def test_migration_adds_the_column_and_reverses() -> None:
    migration = _load_migration(FILE_NAME, "migration_0016")
    assert migration.revision == "0016"
    assert migration.down_revision == "0015"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0016_inference_nodes(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        columns = {column["name"]: column for column in sa.inspect(connection).get_columns(TABLE)}
        assert COLUMN in columns
        # An inference node that connected before this release reported no directories,
        # and NULL says exactly that rather than an empty set of paths.
        assert columns[COLUMN]["nullable"]
        assert (
            connection.exec_driver_sql(
                f"SELECT {COLUMN} FROM inference_nodes WHERE inference_node_id = 'n1'"
            ).scalar()
            is None
        )

        with Operations.context(context):
            migration.downgrade()
        assert COLUMN not in {
            column["name"] for column in sa.inspect(connection).get_columns(TABLE)
        }
    engine.dispose()


def test_the_column_matches_the_model() -> None:
    """``Base.metadata`` (what ``create_all`` gives every other test) must agree with the
    migration (what PostgreSQL gets)."""
    from control_plane.models import Base

    table = Base.metadata.tables[TABLE]
    assert COLUMN in table.columns
    assert table.columns[COLUMN].nullable


def test_downgrade_is_real() -> None:
    source = (MIGRATIONS / FILE_NAME).read_text(encoding="utf-8")
    downgrade_source = source[source.index("def downgrade") :]
    assert "pass" not in downgrade_source
    assert "drop_column" in downgrade_source
