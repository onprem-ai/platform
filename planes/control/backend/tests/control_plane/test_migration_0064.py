"""Migration 0064 lets an account have no password and link to an identity provider."""

import importlib.util
import io
from pathlib import Path

from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0064_single_sign_on_accounts.py"
)


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0064", MIGRATION_PATH)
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


def test_the_migration_follows_0063() -> None:
    migration = _load_migration()
    assert migration.revision == "0064_single_sign_on_accounts"
    assert migration.down_revision == "0063_smoke_test_failures"


def test_the_upgrade_makes_the_password_optional_and_the_empty_one_null() -> None:
    sql = _render("upgrade")
    assert "ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL" in sql
    # The system user's empty string meant "no password"; NULL says it now, once.
    assert "UPDATE users SET password_hash = NULL WHERE password_hash = ''" in sql
    assert Base.metadata.tables["users"].columns["password_hash"].nullable


def test_the_upgrade_adds_the_identity_link_and_the_last_sign_in() -> None:
    sql = _render("upgrade")
    users = Base.metadata.tables["users"]
    for column_name in ("oidc_issuer", "oidc_subject", "last_sign_in_at"):
        assert f"ALTER TABLE users ADD COLUMN {column_name}" in sql
        assert users.columns[column_name].nullable
    assert "uq_users_oidc_issuer_oidc_subject" in sql
    assert "ck_users_oidc_identity_complete" in sql
    constraint_names = {constraint.name for constraint in users.constraints}
    assert {"uq_users_oidc_issuer_oidc_subject", "ck_users_oidc_identity_complete"} <= (
        constraint_names
    )


def test_the_downgrade_restores_the_required_password() -> None:
    sql = _render("downgrade")
    assert "UPDATE users SET password_hash = '' WHERE password_hash IS NULL" in sql
    assert "ALTER TABLE users ALTER COLUMN password_hash SET NOT NULL" in sql
    for column_name in ("oidc_issuer", "oidc_subject", "last_sign_in_at"):
        assert f"ALTER TABLE users DROP COLUMN {column_name}" in sql
