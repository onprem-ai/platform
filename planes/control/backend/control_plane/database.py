from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from control_plane.config import settings

engine = create_async_engine(settings.database_url, pool_pre_ping=True)
session_factory = async_sessionmaker(engine, expire_on_commit=False)


async def get_session():
    async with session_factory() as session:
        yield session


async def end_transaction_before_waiting(session: AsyncSession) -> None:
    """End the session's transaction before something slow that needs no database: a
    transfer, or a request to another server.

    A transaction keeps a lock on every table it read until it ends, and a session from
    ``get_session`` ends only after the whole response is sent. A database update that
    changes one of those tables waits for it, and every other query on the table waits
    behind the update. The session stays usable (its next statement opens a new
    transaction) and the rows it loaded stay readable."""
    await session.commit()
