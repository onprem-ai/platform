import asyncio
from logging.config import fileConfig

from alembic import context
from sqlalchemy import Connection, pool
from sqlalchemy.ext.asyncio import async_engine_from_config

from control_plane.config import settings
from control_plane.models import Base

alembic_config = context.config
# The alembic CLI configures logging from alembic.ini. The init step
# (control_plane.initialize) runs these migrations in its own process with its
# own logging already set up, and says so; reconfiguring here would replace it
# mid-run.
if alembic_config.config_file_name and not alembic_config.attributes.get("logging_configured"):
    fileConfig(alembic_config.config_file_name)

alembic_config.set_main_option("sqlalchemy.url", settings.database_url)
target_metadata = Base.metadata


def run_migrations_offline() -> None:
    context.configure(
        url=alembic_config.get_main_option("sqlalchemy.url"),
        target_metadata=target_metadata,
        literal_binds=True,
        dialect_opts={"paramstyle": "named"},
    )
    with context.begin_transaction():
        context.run_migrations()


def run_migrations_with_connection(database_connection: Connection) -> None:
    context.configure(
        connection=database_connection,
        target_metadata=target_metadata,
        compare_type=True,
    )
    with context.begin_transaction():
        context.run_migrations()


async def run_migrations_online() -> None:
    async_engine = async_engine_from_config(
        alembic_config.get_section(alembic_config.config_ini_section, {}),
        prefix="sqlalchemy.",
        poolclass=pool.NullPool,
    )
    async with async_engine.connect() as database_connection:
        await database_connection.run_sync(run_migrations_with_connection)
    await async_engine.dispose()


if context.is_offline_mode():
    run_migrations_offline()
elif (shared_connection := alembic_config.attributes.get("connection")) is not None:
    # The init step hands over the connection that holds its migration lock, so
    # the migrations run inside that lock rather than on a second connection.
    run_migrations_with_connection(shared_connection)
else:
    asyncio.run(run_migrations_online())
