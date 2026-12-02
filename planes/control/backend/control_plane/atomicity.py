"""The control plane's shared atomic row operations.

Every check-then-act race in this plane is the same shape: read a row, decide,
write -- and two concurrent operations can both pass the check and both write,
producing the wrong state. The review counted about fifteen modules
re-implementing that pattern independently; this module is the one home for its
three honest fixes, so each new site reaches for a named, tested operation
instead of re-deriving one:

- ``insert_if_absent`` -- the get-or-create races. One ``INSERT ... ON
  CONFLICT DO NOTHING``: the second concurrent creator is a no-op instead of an
  ``IntegrityError`` that costs the operation its whole transaction.
- ``conditional_update`` -- the claim races. Check and act fused into ONE
  ``UPDATE`` whose ``WHERE`` carries the whole check: exactly one of any number
  of concurrent claims wins, on every database, with no lock and no retry.
- ``advisory_transaction_lock`` -- the multi-object sequences (publish, then
  read) that no single statement can make atomic. A transaction-scoped
  PostgreSQL advisory lock serializes them across backend instances; on engines
  without advisory locks it is a documented no-op, and the sequences it guards
  degrade to the interleaving they always had.

PostgreSQL is the production engine and SQLite is the test engine; the
dialect-specific insert is chosen once, here, rather than at each call site.
"""

import hashlib
import logging

import sqlalchemy as sa
from sqlalchemy import CursorResult
from sqlalchemy.dialects.postgresql import insert as postgresql_insert
from sqlalchemy.dialects.sqlite import insert as sqlite_insert
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.sql.elements import ColumnElement

logger = logging.getLogger("uvicorn.error")


async def insert_if_absent(
    database_session: AsyncSession, model_class: type, values: dict[str, object]
) -> bool:
    """Insert one row unless a concurrent operation already inserted it.

    True when this call created the row; False when the row was already there
    (or a concurrent call created it first -- the statement itself cannot tell
    the two apart, and no caller has ever needed to). The caller owns the
    transaction, exactly as every store in this plane does.

    The conflict target is the model's primary key: every get-or-create race
    in this plane is keyed by the row's own identity. A model without a
    single-column primary key is refused rather than silently unlocked.
    """
    primary_key_columns = [
        column for column in model_class.__table__.primary_key.columns
    ]
    if len(primary_key_columns) != 1:
        raise ValueError(
            f"{model_class.__name__} does not have a single-column primary key, "
            "which is the only conflict target insert_if_absent guards"
        )
    dialect = _dialect_of(database_session)
    if dialect == "postgresql":
        statement = postgresql_insert(model_class).values(**values)
    elif dialect == "sqlite":
        statement = sqlite_insert(model_class).values(**values)
    else:
        raise ValueError(
            f"the {dialect} dialect has no upsert insert_if_absent knows how to "
            "build; teach it here rather than falling back to a racy read"
        )
    statement = statement.on_conflict_do_nothing(
        index_elements=[primary_key_columns[0].name]
    )
    result = await database_session.execute(statement)
    return bool(rowcount_of(result) == 1)


async def conditional_update(
    database_session: AsyncSession,
    model_class: type,
    values: dict[str, object],
    *conditions: ColumnElement[bool],
) -> bool:
    """Update rows that satisfy the conditions; the rowcount is the verdict.

    This is a claim, a gate, or a compare-and-swap: the check lives in the
    ``WHERE`` and the act in the ``SET``, one statement, so of any number of
    concurrent callers exactly as many succeed as there are rows still
    satisfying the conditions when each statement runs. A caller that must know
    what the row said (and not only whether the update happened) re-reads the
    row after: the update's own atomicity is what makes the re-read settled.
    """
    statement = sa.update(model_class).where(*conditions).values(**values)
    result = await database_session.execute(statement)
    return bool(rowcount_of(result) == 1)


async def advisory_transaction_lock(
    database_session: AsyncSession, key: str
) -> None:
    """Serialize same-key multi-statement sequences for this transaction.

    ``pg_advisory_xact_lock``: held until the transaction ends, chosen over the
    session-level lock because every sequence in this plane already lives
    inside one transaction, and a lock that outlives its transaction is a leak
    wearing a different name. The key is hashed to the 64-bit lock space
    PostgreSQL offers; the collision odds over this plane's key count are
    noise, and a collision costs serialization, never correctness.

    On engines without advisory locks (the SQLite test engine) this is a
    no-op: the sequences it guards degrade to the interleaving they had before
    it existed, which on one process's test database is exactly what the tests
    want -- the operations under test are the single-statement ones above.
    """
    dialect = _dialect_of(database_session)
    if dialect != "postgresql":
        return
    lock_key = advisory_lock_key(key)
    await database_session.execute(
        sa.text("SELECT pg_advisory_xact_lock(:lock_key)").bindparams(
            lock_key=lock_key
        )
    )


async def try_advisory_transaction_lock(database_session: AsyncSession, key: str) -> bool:
    """Take the same-key lock for this transaction if no one holds it; whether we did.

    ``pg_try_advisory_xact_lock``: for work that one control-plane backend instance at
    a time should do and the others should skip rather than wait for (a periodic round
    every instance schedules). Held until the transaction ends. On engines without
    advisory locks (the SQLite test engine) every caller gets it, which on one
    process's test database is the one caller there is.
    """
    if _dialect_of(database_session) != "postgresql":
        return True
    return bool(
        await database_session.scalar(
            sa.text("SELECT pg_try_advisory_xact_lock(:lock_key)").bindparams(
                lock_key=advisory_lock_key(key)
            )
        )
    )


def advisory_lock_key(key: str) -> int:
    """One key string's slot in the signed 64-bit advisory lock space.

    ``pg_advisory_xact_lock`` takes a signed ``BIGINT``, so the key's SHA-256
    digest is read as a signed 64-bit value: every key lands in range by
    construction, the mapping stays uniform over the whole lock space, and the
    same key string always maps to the same number -- which is the whole
    contract, since every participant in a sequence must compute the same
    marker without a central registry.
    """
    return int.from_bytes(hashlib.sha256(key.encode()).digest()[:8], "big", signed=True)


def rowcount_of(result: object) -> int:
    """The rowcount an executed write answers, for the statements here and
    every conditional write elsewhere in the plane.

    All are writes, so the result is a ``CursorResult`` whose rowcount is
    defined; ``Result`` leaves it unknown to type checkers because reads do
    not have one.
    """
    if isinstance(result, CursorResult):
        return int(result.rowcount or 0)
    return 0


def _dialect_of(database_session: AsyncSession) -> str:
    """The engine's dialect name, from the session's bind.

    The bind is the session factory's engine in every caller this plane has;
    a session without one is a wiring defect this refuses rather than guesses.
    """
    bind = database_session.bind
    if bind is None:
        raise ValueError(
            "the session has no engine bound, so its dialect cannot be chosen; "
            "insert_if_absent refuses to guess"
        )
    return bind.dialect.name
