"""Guard for the database the cross-component tests share.

Any test here that polls its own tables while another connection writes into the same
file meets exactly the situation SQLite's rollback journal refuses: the read comes back
`database is locked` instead of waiting. That surfaced as a failure of a cross-component
test on a loaded CI runner and nowhere else: the node's management
stream wrote session rows into the control plane's database while the test polled it.
The engine helper in `conftest.py` configures WAL mode to make the read proceed, so the
configuration is pinned here rather than left implicit in a helper no one reads.
"""

from pathlib import Path

import aiosqlite
import pytest
from conftest import control_plane_test_engine


@pytest.mark.asyncio
async def test_a_polling_read_proceeds_while_another_connection_writes(tmp_path: Path) -> None:
    database_path = tmp_path / "control-plane.sqlite"
    engine = control_plane_test_engine(database_path)
    try:
        async with engine.begin() as connection:
            await connection.exec_driver_sql("CREATE TABLE marker (value BLOB)")

        # A second connection holding a large write open and never committing it. The
        # small cache forces the dirty pages to disk, which is what makes the rollback
        # journal visible to a reader at all; the real management stream writes little,
        # but its commit window is enough to hit the same lock.
        async with aiosqlite.connect(database_path) as writer:
            await writer.execute("PRAGMA cache_size=-64")
            await writer.execute("BEGIN IMMEDIATE")
            await writer.execute("INSERT INTO marker (value) VALUES (zeroblob(4000000))")

            async with engine.connect() as reader:
                rows = (await reader.exec_driver_sql("SELECT count(*) FROM marker")).scalar()

            await writer.execute("ROLLBACK")
    finally:
        await engine.dispose()

    assert rows == 0, (
        "a read through the test engine met another connection's open write instead of "
        "reading the last committed state, so these tests report `database is locked` "
        "whenever the management stream writes while they poll"
    )
