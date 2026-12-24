"""The one SQLite engine the control-plane tests run against.

Every test database is built here so that every test database behaves like the
PostgreSQL it stands in for. SQLite ignores foreign keys unless ``PRAGMA
foreign_keys=ON`` is issued on each connection, so an engine built without it accepts a
child row whose parent does not exist -- and the same insert fails in production. That
was issue #3, and it is the reason no test module builds its own engine.
"""

from pathlib import Path

from sqlalchemy import QueuePool, event
from sqlalchemy.ext.asyncio import (
    AsyncEngine,
    AsyncSession,
    async_sessionmaker,
    create_async_engine,
)

from control_plane.models import Base


def connections_in_use(engine: AsyncEngine) -> int:
    """How many connections sessions hold now: one per open transaction."""
    pool = engine.sync_engine.pool
    assert isinstance(pool, QueuePool)
    return pool.checkedout()


async def create_sqlite_sessions(
    database_path: Path,
) -> tuple[AsyncEngine, async_sessionmaker[AsyncSession]]:
    """A SQLite engine that enforces foreign keys, with every table created."""
    engine = create_async_engine(f"sqlite+aiosqlite:///{database_path}")

    @event.listens_for(engine.sync_engine, "connect")
    def _enforce_foreign_keys(dbapi_connection, _connection_record) -> None:
        cursor = dbapi_connection.cursor()
        cursor.execute("PRAGMA foreign_keys=ON")
        cursor.close()

    async with engine.begin() as connection:
        await connection.run_sync(Base.metadata.create_all)
    return engine, async_sessionmaker(engine, expire_on_commit=False)
