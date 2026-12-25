"""Reading a stored moment back as the UTC it was written as.

Every moment this plane stores is UTC. PostgreSQL returns a ``DateTime(timezone=True)``
column timezone-aware; SQLite, which the tests stand PostgreSQL in for, returns the same
column naive. A naive value read back is therefore UTC, and this is the one place that
says so -- two copies of this helper is two chances for one of them to say something
else.

Bounded, in-memory work, so it is synchronous.
"""

from datetime import UTC, datetime
from typing import overload


@overload
def as_utc(value: datetime) -> datetime: ...
@overload
def as_utc(value: None) -> None: ...
@overload
def as_utc(value: datetime | None) -> datetime | None: ...
def as_utc(value: datetime | None) -> datetime | None:
    """One stored moment as an aware UTC ``datetime``; ``None`` stays ``None``."""
    if value is None:
        return None
    return value if value.tzinfo is not None else value.replace(tzinfo=UTC)
