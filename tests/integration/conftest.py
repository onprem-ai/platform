"""Pytest configuration for the cross-component tests.

They run with the repository root as ``rootdir``, so neither plane's
``pyproject.toml`` applies: tests mark themselves ``asyncio`` explicitly.

The suite's role: the cross-component tests that drive the control plane
itself. Every scenario that drove an inference node against the control
plane lives in the lifecycle manager's Go suites — the management stream,
reconciliation loops, and file transfers against the contract-speaking fake
control plane (``planes/inference/lifecycle-manager/internal/managementstream``
and its siblings), the inference API tunnel against the fake API gateway
(``.../internal/inferenceapitunnel``), and the real-hardware tier under
``.../tests/gpuhost``.
"""

from pathlib import Path

from sqlalchemy.ext.asyncio import AsyncEngine, create_async_engine
from sqlalchemy import event

BUSY_TIMEOUT_SECONDS = 30


def control_plane_test_engine(database_path: Path) -> AsyncEngine:
    """The control plane's database for one test: PostgreSQL in production, SQLite here.

    WAL is the mode where a read proceeds beside a write; ``busy_timeout`` then
    covers the remaining writer-against-writer case. The configuration is
    pinned by ``test_shared_test_database.py`` rather than left implicit in a
    helper no one reads, because a test that polls its own database while
    another connection writes fails on a busy runner with ``database is
    locked`` for reasons that have nothing to do with the code under test —
    the incident that introduced this helper.
    """
    engine = create_async_engine(
        f"sqlite+aiosqlite:///{database_path}",
        connect_args={"timeout": BUSY_TIMEOUT_SECONDS},
    )

    @event.listens_for(engine.sync_engine, "connect")
    def _enable_write_ahead_logging(dbapi_connection, _connection_record):
        cursor = dbapi_connection.cursor()
        cursor.execute("PRAGMA journal_mode=WAL")
        cursor.close()

    return engine
