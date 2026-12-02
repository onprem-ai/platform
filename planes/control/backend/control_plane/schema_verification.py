"""The guard that refuses a database whose schema does not match the models.

The init step runs `alembic upgrade head` and then this check. A database can
sit at the head revision and still not match the models: a migration that any
database had already applied was edited in place, so the revision numbers line
up while the columns do not. Without this check that state reaches the backend
and fails as a raw missing-column error inside a retry loop, which tells an
operator nothing about what to do. With it, the init step refuses to finish and
names every difference and the next step.
"""

import sqlalchemy as sa
from sqlalchemy.ext.asyncio import AsyncEngine

from control_plane.models import Base


def schema_differences(connection: sa.Connection) -> list[str]:
    """One operator-readable line per difference; empty when the schema matches.

    Tables the control plane's models do not define -- other services sharing
    the database, and alembic's own bookkeeping -- are not ours to judge and
    are ignored.
    """
    inspector = sa.inspect(connection)
    table_names = set(inspector.get_table_names())
    differences: list[str] = []
    for table in Base.metadata.sorted_tables:
        if table.name not in table_names:
            differences.append(f"{table.name}: the table is missing from the database")
            continue
        live_columns = {column["name"] for column in inspector.get_columns(table.name)}
        expected_columns = {column.name for column in table.columns}
        missing_columns = sorted(expected_columns - live_columns)
        if missing_columns:
            differences.append(
                f"{table.name}: the database is missing "
                f"{_column_list(missing_columns)}"
            )
        extra_columns = sorted(live_columns - expected_columns)
        if extra_columns:
            differences.append(
                f"{table.name}: the database has {_column_list(extra_columns)}, "
                "which this build does not define"
            )
    return differences


def _column_list(columns: list[str]) -> str:
    noun = "the column" if len(columns) == 1 else "the columns"
    return f"{noun} {', '.join(columns)}"


def schema_mismatch_message(differences: list[str]) -> str:
    return (
        "The control plane cannot start: the database schema does not match "
        "this build.\n\n"
        "The database was brought to the latest schema revision, but these "
        "differences remain:\n"
        + "".join(f"- {difference}\n" for difference in differences)
        + "\nFor a development stack, recreate the database from empty with "
        "'./dev/run-dev.sh --fresh'. For a deployment, restore the database "
        "from a backup of a matching release. If recreating the database does "
        "not clear this list, contact support with it."
    )


async def verify_database_schema(engine: AsyncEngine) -> None:
    """Exit with the difference list unless the live schema matches the models.

    The exit is the operator surface: the init container's logs are where an
    operator looks when the stack does not come up.
    """
    async with engine.connect() as connection:
        differences = await connection.run_sync(schema_differences)
    if differences:
        raise SystemExit(schema_mismatch_message(differences))


def running_control_plane_schema_message(differences: list[str]) -> str:
    """Why a control-plane backend instance refuses to start, and what to do.

    The init step brings the database to head before the backend starts. A backend
    that meets a mismatched schema was started without it -- restarted on its own
    after an update -- or runs older code than the database. The next step is the
    operator's, and it names no internal component.
    """
    return (
        "The control plane cannot start: its database is not at the version this "
        "control plane needs.\n\n"
        "The database differs from this build:\n"
        + "".join(f"- {difference}\n" for difference in differences)
        + "\nThis happens when the control plane was updated or restarted without its "
        "database update. Restart the control plane so its database update runs (on a "
        "development machine: ./dev/run-dev.sh --restart). If the database is newer than "
        "this control plane, update the control plane to the matching version."
    )


async def require_matching_database_schema(engine: AsyncEngine) -> None:
    """Refuse to start a backend instance against a database it cannot query.

    Without this, the instance starts, reports healthy, and fails every inference node's
    connection at its first query of a missing column -- the nodes show as disconnected
    with no reason. Refusing here puts the reason where an operator looks first: the
    backend's own exit.
    """
    async with engine.connect() as connection:
        differences = await connection.run_sync(schema_differences)
    if differences:
        raise SystemExit(running_control_plane_schema_message(differences))
