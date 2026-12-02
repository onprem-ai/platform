"""Recognising a database whose schema does not match this control plane's code.

PostgreSQL names the condition by SQLSTATE: 42703 (undefined column) and 42P01 (undefined
table) mean a query this build issues refers to something the database does not have.
With models and migrations shipped together, that happens for one reason only: the
database and the running code are at different schema revisions -- the code was updated
and the database migration did not run, or the database is newer than the code.

The operator's fix is the same whichever side is ahead, and it names no internal
component: apply the control plane's database update (the init step) and restart the
control plane, or run the control plane version the database belongs to.
"""

from sqlalchemy.exc import DBAPIError

#: SQLSTATEs that mean "the query names something the schema does not have".
SCHEMA_MISMATCH_SQLSTATES = frozenset({"42703", "42P01"})

SCHEMA_MISMATCH_CODE = "control-plane-database-schema-mismatch"

SCHEMA_MISMATCH_OPERATOR_MESSAGE = (
    "The control plane's database is not at the version this control plane needs, so it "
    "cannot serve inference nodes. This happens when the control plane was updated or "
    "restarted without its database update. Restart the control plane so its database "
    "update runs (on a development machine: ./dev/run-dev.sh --restart). If the database "
    "is newer than this control plane, update the control plane to the matching version."
)


def schema_mismatch_sqlstate(exception: BaseException) -> str | None:
    """The SQLSTATE when ``exception`` (or anything it chains) is a schema mismatch.

    Walks ``__cause__`` and ``__context__`` so a mismatch wrapped by our own code on its
    way up is still recognised; bounded so a cycle cannot spin.
    """
    seen: set[int] = set()
    current: BaseException | None = exception
    for _ in range(16):
        if current is None or id(current) in seen:
            return None
        seen.add(id(current))
        if isinstance(current, DBAPIError):
            sqlstate = _sqlstate_of(current.orig)
            if sqlstate in SCHEMA_MISMATCH_SQLSTATES:
                return sqlstate
        current = current.__cause__ or current.__context__
    return None


def _sqlstate_of(driver_error: BaseException | None) -> str | None:
    """asyncpg's adapted errors carry ``sqlstate``; psycopg's carry ``pgcode``."""
    for attribute in ("sqlstate", "pgcode"):
        value = getattr(driver_error, attribute, None)
        if isinstance(value, str) and value:
            return value
    return None
