"""Migration 0017 behaviourally: the two columns that named a folder on a control-plane
backend instance's disk, dropped and put back again, through Alembic's own ``Operations``
proxy against a real SQLite database.

The control plane keeps its packages in object storage from this release on, so neither
the setting that chose a folder nor the per-report path into one can be obeyed by an
instance that does not have that disk. The inference node's own folder setting stays: a
node still has a data directory.
"""

import importlib.util
from pathlib import Path

import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations/versions"
FILE_NAME = "0017_drop_control_plane_error_report_package_paths.py"
SETTINGS_TABLE = "control_plane_settings"
SETTINGS_COLUMN = "error_report_package_directory"
ERROR_REPORTS_TABLE = "error_reports"
ERROR_REPORTS_COLUMN = "package_path"


def _load_migration(file_name: str, module_name: str):
    spec = importlib.util.spec_from_file_location(module_name, MIGRATIONS / file_name)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _create_pre_0017_tables(connection: sa.Connection) -> None:
    connection.exec_driver_sql(
        "CREATE TABLE control_plane_settings ("
        "singleton_key INTEGER NOT NULL PRIMARY KEY, "
        "timezone VARCHAR(128) NOT NULL, "
        "api_gateway_public_base_url VARCHAR(2048), "
        "api_gateway_lan_base_url VARCHAR(2048), "
        "error_report_package_directory VARCHAR(1024), "
        "error_report_package_cap_bytes BIGINT, "
        "inference_node_error_report_package_directory VARCHAR(1024), "
        "inference_node_error_report_package_cap_bytes BIGINT)"
    )
    connection.exec_driver_sql(
        "INSERT INTO control_plane_settings VALUES "
        "(1, 'UTC', NULL, NULL, '/mnt/diagnostics/error-reports', 2147483648, "
        "'/var/lib/onprem-ai/inference-node/error-reports', 1073741824)"
    )
    connection.exec_driver_sql(
        "CREATE TABLE error_reports ("
        "error_report_id VARCHAR(36) NOT NULL PRIMARY KEY, "
        "package_location VARCHAR(32) NOT NULL, "
        "package_state VARCHAR(32) NOT NULL, "
        "package_state_reason TEXT, "
        "package_path VARCHAR(1024), "
        "package_size_bytes BIGINT NOT NULL)"
    )
    connection.exec_driver_sql(
        "INSERT INTO error_reports VALUES "
        "('11111111-1111-4111-8111-111111111111', 'CONTROL_PLANE', 'AVAILABLE', NULL, "
        "'/mnt/diagnostics/error-reports/11111111-1111-4111-8111-111111111111', 4096)"
    )


def test_migration_drops_both_columns_and_keeps_everything_else() -> None:
    migration = _load_migration(FILE_NAME, "migration_0017")
    assert migration.revision == "0017"
    assert migration.down_revision == "0016"

    engine = sa.create_engine("sqlite:///:memory:")
    with engine.connect() as connection:
        _create_pre_0017_tables(connection)
        context = MigrationContext.configure(connection)
        with Operations.context(context):
            migration.upgrade()

        settings_columns = {
            column["name"] for column in sa.inspect(connection).get_columns(SETTINGS_TABLE)
        }
        assert SETTINGS_COLUMN not in settings_columns
        # The cap stays -- it is still an operator's to set -- and so does every setting
        # that belongs to an inference node, which still has a data directory.
        assert "error_report_package_cap_bytes" in settings_columns
        assert "inference_node_error_report_package_directory" in settings_columns
        assert connection.exec_driver_sql(
            "SELECT error_report_package_cap_bytes, "
            "inference_node_error_report_package_directory FROM control_plane_settings"
        ).one() == (
            2147483648,
            "/var/lib/onprem-ai/inference-node/error-reports",
        )

        report_columns = {
            column["name"]
            for column in sa.inspect(connection).get_columns(ERROR_REPORTS_TABLE)
        }
        assert ERROR_REPORTS_COLUMN not in report_columns
        # The report itself is never dropped with the path: the row is the history.
        assert connection.exec_driver_sql(
            "SELECT error_report_id, package_state, package_size_bytes FROM error_reports"
        ).one() == ("11111111-1111-4111-8111-111111111111", "AVAILABLE", 4096)

        with Operations.context(context):
            migration.downgrade()
        assert SETTINGS_COLUMN in {
            column["name"] for column in sa.inspect(connection).get_columns(SETTINGS_TABLE)
        }
        assert ERROR_REPORTS_COLUMN in {
            column["name"]
            for column in sa.inspect(connection).get_columns(ERROR_REPORTS_TABLE)
        }
    engine.dispose()


def test_the_models_no_longer_have_the_columns() -> None:
    """``Base.metadata`` (what ``create_all`` gives every other test) must agree with the
    migration (what PostgreSQL gets)."""
    from control_plane.models import Base

    settings_table = Base.metadata.tables[SETTINGS_TABLE]
    assert SETTINGS_COLUMN not in settings_table.columns
    assert "inference_node_error_report_package_directory" in settings_table.columns
    assert ERROR_REPORTS_COLUMN not in Base.metadata.tables[ERROR_REPORTS_TABLE].columns


def test_downgrade_is_real() -> None:
    source = (MIGRATIONS / FILE_NAME).read_text(encoding="utf-8")
    downgrade_source = source[source.index("def downgrade") :]
    assert "pass" not in downgrade_source
    assert downgrade_source.count("add_column") == 2
