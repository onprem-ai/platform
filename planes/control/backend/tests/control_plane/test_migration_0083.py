"""Migration 0083 replaces the administrator flag with roles and marks service accounts.

Rendered as PostgreSQL SQL, the way the other single sign-on migrations are tested: every
person keeps exactly the rights its flag stood for, the system account becomes a service
account holding the role that changes nothing, and the downgrade restores the flags from
the roles.
"""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base
from control_plane.permissions import Role

MIGRATION_PATH = Path(__file__).resolve().parents[2] / "migrations/versions/0083_user_roles.py"


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0083", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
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


def test_the_migration_follows_0082() -> None:
    migration = _load_migration()
    assert migration.revision == "0083_user_roles"
    assert migration.down_revision == "0082_node_update_required"


def test_the_upgrade_creates_one_row_per_role_an_account_holds() -> None:
    sql = _render("upgrade")
    assert "CREATE TABLE user_roles" in sql
    assert "PRIMARY KEY (user_id, role)" in sql
    assert "FOREIGN KEY(user_id) REFERENCES users (user_id)" in sql
    # The stored vocabulary is exactly the roles the code knows.
    for role in Role:
        assert f"'{role.value}'" in sql
    assert "ck_user_roles_role" in sql
    table = Base.metadata.tables["user_roles"]
    assert {column.name for column in table.columns} == {"user_id", "role"}


def test_every_person_keeps_the_rights_its_flag_stood_for() -> None:
    """is_admin true becomes administrator, false becomes operator, and the system
    account becomes viewer; the system account's check comes first, so its flag is
    never read as a person's."""
    sql = _render("upgrade")
    assert (
        "INSERT INTO user_roles (user_id, role) SELECT user_id, CASE "
        "WHEN is_system THEN 'viewer' "
        "WHEN is_admin THEN 'administrator' "
        "ELSE 'operator' END FROM users"
    ) in sql
    # The roles are copied before the flags they are read from are dropped.
    assert sql.index("INSERT INTO user_roles") < sql.index("DROP COLUMN is_admin")
    assert sql.index("INSERT INTO user_roles") < sql.index("DROP COLUMN is_system")


def test_the_system_account_becomes_a_service_account_that_never_signs_in() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE users ADD COLUMN account_kind VARCHAR(32) DEFAULT 'person' NOT NULL" in sql
    assert "UPDATE users SET account_kind = 'service-account' WHERE is_system" in sql
    assert sql.index("SET account_kind = 'service-account'") < sql.index("DROP COLUMN is_system")
    assert "account_kind IN ('person', 'service-account')" in sql
    assert (
        "account_kind = 'person' OR (password_hash IS NULL AND oidc_issuer IS NULL)" in sql
    )
    users = Base.metadata.tables["users"]
    assert "is_admin" not in users.columns
    assert "is_system" not in users.columns
    assert not users.columns["account_kind"].nullable


def test_the_administrator_group_is_renamed_and_the_two_role_groups_are_added() -> None:
    sql = _render("upgrade")
    assert (
        "ALTER TABLE control_plane_settings RENAME oidc_admin_group TO oidc_administrator_group"
        in sql
    )
    assert "DROP CONSTRAINT ck_control_plane_settings_oidc_admin_group_not_empty" in sql
    for column_name in ("oidc_operator_group", "oidc_viewer_group"):
        assert f"ALTER TABLE control_plane_settings ADD COLUMN {column_name} VARCHAR(255)" in sql
    settings_table = Base.metadata.tables["control_plane_settings"]
    for column_name in ("oidc_administrator_group", "oidc_operator_group", "oidc_viewer_group"):
        assert f"ck_control_plane_settings_{column_name}_not_empty" in sql
        assert f"{column_name} <> ''" in sql
        assert settings_table.columns[column_name].nullable
    assert "oidc_admin_group" not in settings_table.columns


def test_the_downgrade_restores_the_flags_from_the_roles() -> None:
    sql = _render("downgrade")
    assert "ALTER TABLE users ADD COLUMN is_admin BOOLEAN DEFAULT false NOT NULL" in sql
    assert "ALTER TABLE users ADD COLUMN is_system BOOLEAN DEFAULT false NOT NULL" in sql
    assert (
        "UPDATE users SET is_admin = EXISTS (SELECT 1 FROM user_roles r "
        "WHERE r.user_id = users.user_id AND r.role = 'administrator')"
    ) in sql
    assert "UPDATE users SET is_system = (account_kind = 'service-account')" in sql
    # The flags are read from the roles and the account kind before those are dropped.
    assert sql.index("SET is_admin = EXISTS") < sql.index("DROP TABLE user_roles")
    assert sql.index("SET is_system =") < sql.index("DROP COLUMN account_kind")
    assert (
        "ALTER TABLE control_plane_settings RENAME oidc_administrator_group TO oidc_admin_group"
        in sql
    )
    for column_name in ("oidc_operator_group", "oidc_viewer_group"):
        assert f"ALTER TABLE control_plane_settings DROP COLUMN {column_name}" in sql
    assert "ck_control_plane_settings_oidc_admin_group_not_empty" in sql
