"""Migrations 0085 to 0088: the pushed source, the import in progress on the catalog's
row, the release that imported a built-in revision, and the directory source retired.
Rendered as PostgreSQL SQL, the way the other migrations are tested."""

import importlib.util
import io
from pathlib import Path

import pytest
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.models import Base

VERSIONS = Path(__file__).resolve().parents[2] / "migrations/versions"


def _render(filename: str, direction: str) -> tuple[object, str]:
    spec = importlib.util.spec_from_file_location(filename, VERSIONS / filename)
    assert spec is not None and spec.loader is not None
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return migration, buffer.getvalue()


@pytest.mark.parametrize(
    ("filename", "revision", "down_revision"),
    [
        ("0085_catalog_pushed_source.py", "0085_catalog_pushed_source", "0084_catalog_git_sources"),
        ("0086_catalog_import_lease.py", "0086_catalog_import_lease", "0085_catalog_pushed_source"),
        (
            "0087_catalog_revision_release.py",
            "0087_catalog_revision_release",
            "0086_catalog_import_lease",
        ),
    ],
)
def test_the_chain(filename: str, revision: str, down_revision: str) -> None:
    migration, _ = _render(filename, "upgrade")
    assert (migration.revision, migration.down_revision) == (revision, down_revision)


def test_every_source_type_the_code_knows_is_named_and_nothing_else() -> None:
    _, sql = _render("0085_catalog_pushed_source.py", "upgrade")
    assert "source_type IN ('builtin', 'git', 's3_directory', 'pushed')" in sql
    _, down = _render("0085_catalog_pushed_source.py", "downgrade")
    # A pushed catalog is removed with its rows before the constraint goes, so the
    # previous release never meets a source type it does not know.
    assert down.index("DELETE FROM model_catalogs WHERE source_type = 'pushed'") < down.index(
        "DROP CONSTRAINT ck_model_catalogs_source_type"
    )


def test_the_import_in_progress_is_both_columns_or_neither() -> None:
    _, sql = _render("0086_catalog_import_lease.py", "upgrade")
    assert "import_started_at TIMESTAMP WITH TIME ZONE" in sql
    assert "import_lease_expires_at TIMESTAMP WITH TIME ZONE" in sql
    assert "(import_started_at IS NULL) = (import_lease_expires_at IS NULL)" in sql
    table = Base.metadata.tables["model_catalogs"]
    assert table.columns["import_started_at"].nullable


def test_the_importing_release_is_nullable_on_every_revision() -> None:
    _, sql = _render("0087_catalog_revision_release.py", "upgrade")
    assert "ALTER TABLE model_catalog_revisions ADD COLUMN imported_by_release VARCHAR(64)" in sql
    assert Base.metadata.tables["model_catalog_revisions"].columns["imported_by_release"].nullable


def test_a_directory_catalog_becomes_pushed_and_the_constraint_names_three_sources() -> None:
    migration, sql = _render("0088_catalog_directory_retired.py", "upgrade")
    assert migration.down_revision == "0087_catalog_revision_release"
    assert sql.index("DROP CONSTRAINT ck_model_catalogs_source_type") < sql.index(
        "UPDATE model_catalogs SET source_type = 'pushed' WHERE source_type = 's3_directory'"
    )
    assert "source_type IN ('builtin', 'git', 'pushed')" in sql


def test_every_revision_id_fits_the_version_table() -> None:
    """alembic_version.version_num is VARCHAR(32): a longer id fails the upgrade's last
    statement, after the migration itself ran."""
    import re

    for path in sorted(VERSIONS.glob("*.py")):
        match = re.search(r'^revision = "([^"]+)"', path.read_text(encoding="utf-8"), re.M)
        assert match is not None, path.name
        assert len(match.group(1)) <= 32, f"{path.name}: {match.group(1)!r} is over 32 characters"
