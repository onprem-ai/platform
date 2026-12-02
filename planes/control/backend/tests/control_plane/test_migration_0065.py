"""Migration 0065 puts the single sign-on settings on the operator's settings row."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0065_single_sign_on_settings.py"
)

_OIDC_COLUMNS = (
    "oidc_issuer_url",
    "oidc_client_id",
    "oidc_display_name",
    "oidc_groups_claim",
    "oidc_username_claim",
    "oidc_allowed_group",
    "oidc_admin_group",
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0065", MIGRATION_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _render(direction: str) -> str:
    migration = _load_migration()
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return buffer.getvalue()


def test_the_migration_follows_0064() -> None:
    migration = _load_migration()
    assert migration.revision == "0065_single_sign_on_settings"
    assert migration.down_revision == "0064_single_sign_on_accounts"


def test_the_upgrade_adds_the_login_methods_as_a_text_array_defaulting_to_passwords() -> None:
    sql = _render("upgrade")
    assert (
        "ALTER TABLE control_plane_settings ADD COLUMN login_methods TEXT[] "
        "DEFAULT ARRAY['local']::text[] NOT NULL" in sql
    )
    assert "ck_control_plane_settings_login_methods" in sql
    assert (
        "cardinality(login_methods) >= 1 AND login_methods <@ ARRAY['local', 'oidc']::text[]"
        in sql
    )
    column = Base.metadata.tables["control_plane_settings"].columns["login_methods"]
    assert not column.nullable


def test_no_identity_provider_column_may_be_an_empty_string() -> None:
    sql = _render("upgrade")
    for column_name in _OIDC_COLUMNS:
        assert f"ck_control_plane_settings_{column_name}_not_empty" in sql
        assert f"{column_name} <> ''" in sql


#: The columns a later migration renamed: 0083 named the administrator group after the
#: role it gives.
_RENAMED_SINCE = {"oidc_admin_group": "oidc_administrator_group"}


def test_the_upgrade_adds_every_identity_provider_column_nullable() -> None:
    sql = _render("upgrade")
    table = Base.metadata.tables["control_plane_settings"]
    for column_name in _OIDC_COLUMNS:
        assert f"ALTER TABLE control_plane_settings ADD COLUMN {column_name}" in sql
        assert table.columns[_RENAMED_SINCE.get(column_name, column_name)].nullable
    # The client secret is not a column: it is an encrypted row of the table this
    # migration knew as control_plane_config (control_plane_secrets since 0103).
    assert "oidc_client_secret" not in table.columns


def test_the_downgrade_removes_the_columns_and_the_stored_secret() -> None:
    sql = _render("downgrade")
    for column_name in (*_OIDC_COLUMNS, "login_methods"):
        assert f"ALTER TABLE control_plane_settings DROP COLUMN {column_name}" in sql
    assert "DELETE FROM control_plane_config WHERE config_key = 'oidc_client_secret'" in sql
