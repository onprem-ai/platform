"""Every table, column, constraint and index name fits PostgreSQL's identifier limit.

PostgreSQL truncates or refuses an identifier longer than 63 bytes (NAMEDATALEN - 1),
and a migration that names one fails on every real install. The tests run on SQLite,
which has no such limit, and the PostgreSQL init tests run only where a scratch
database exists; a check constraint named in 66 characters once passed every local
test and would have stopped `init` on every installation. This test reads the names
from the models and from the migration files themselves, so neither can carry one.
"""

import re
from pathlib import Path

from control_plane.models import Base

#: PostgreSQL's identifier limit in bytes.
POSTGRESQL_IDENTIFIER_LIMIT = 63

MIGRATIONS = Path(__file__).resolve().parents[2] / "migrations" / "versions"

#: The names a migration gives explicitly: name="...", the first argument of the
#: create calls, and op.create_check_constraint/op.create_index's name argument.
_NAMED = re.compile(
    r"""(?:name\s*=\s*|create_(?:check_constraint|index|unique_constraint|foreign_key|table)\(\s*)"([A-Za-z0-9_]+)\""""
)


def test_every_model_identifier_fits_postgresql() -> None:
    too_long: list[str] = []
    for table in Base.metadata.tables.values():
        names = [table.name, *(column.name for column in table.columns)]
        names += [constraint.name for constraint in table.constraints if isinstance(constraint.name, str)]
        names += [index.name for index in table.indexes if isinstance(index.name, str)]
        too_long += [
            f"{table.name}: {name} ({len(name.encode())} bytes)"
            for name in names
            if len(name.encode()) > POSTGRESQL_IDENTIFIER_LIMIT
        ]
    assert not too_long, f"identifiers over {POSTGRESQL_IDENTIFIER_LIMIT} bytes: {too_long}"


def test_every_migration_identifier_fits_postgresql() -> None:
    too_long = [
        f"{path.name}: {name} ({len(name.encode())} bytes)"
        for path in sorted(MIGRATIONS.glob("*.py"))
        for name in _NAMED.findall(path.read_text(encoding="utf-8"))
        if len(name.encode()) > POSTGRESQL_IDENTIFIER_LIMIT
    ]
    assert not too_long, f"identifiers over {POSTGRESQL_IDENTIFIER_LIMIT} bytes: {too_long}"
