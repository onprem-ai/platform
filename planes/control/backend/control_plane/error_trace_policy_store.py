"""Where the error trace policy's stored rules live, and the per-instance cache.

The rules are records in PostgreSQL (``error_trace_rules``, one typed column per field).
Every control-plane backend instance reads them into memory and reads them again once
they are older than ``REFRESH_SECONDS``, on the next failed request that needs them, so
a change made through any instance reaches every instance within seconds. Nothing
depends on which instance stored the change: the database is the one record, and an
instance that cannot read it keeps deciding with the rules it last read, and says so in
its log.
"""

import asyncio
import logging
import time

from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_trace_policy import ErrorTraceRule
from control_plane.log_expectations import log_expected_exception
from control_plane.models import ErrorTraceRuleRow

logger = logging.getLogger("uvicorn.error")

#: How old the cached rules may grow before the next failed request reads them again.
REFRESH_SECONDS = 5.0


def rule_of_row(row: ErrorTraceRuleRow) -> ErrorTraceRule:
    """One stored row as the policy's rule; the check constraints hold the vocabulary."""
    return ErrorTraceRule.model_validate(
        {
            "caller": row.caller,
            "authentication": row.authentication,
            "status": row.status,
            "path": row.path,
            "error_report": row.error_report,
            "audit": row.audit,
            "metric": row.metric,
            "log_level": row.log_level,
        }
    )


async def read_stored_rules(database_session: AsyncSession) -> list[ErrorTraceRule]:
    """The stored rules, in the order they are matched."""
    rows = (
        await database_session.scalars(
            select(ErrorTraceRuleRow).order_by(ErrorTraceRuleRow.position)
        )
    ).all()
    return [rule_of_row(row) for row in rows]


async def replace_stored_rules(
    database_session: AsyncSession, rules: list[ErrorTraceRule]
) -> None:
    """Replace the whole list in the caller's transaction; the caller commits."""
    await database_session.execute(delete(ErrorTraceRuleRow))
    # The deletes reach the database before the inserts, so a rule that keeps its
    # position never meets its own old row on the unique position.
    await database_session.flush()
    for position, rule in enumerate(rules, start=1):
        database_session.add(
            ErrorTraceRuleRow(
                position=position,
                caller=rule.caller,
                authentication=rule.authentication,
                status=rule.status.strip(),
                path=rule.path.strip(),
                error_report=rule.error_report,
                audit=rule.audit,
                metric=rule.metric,
                log_level=rule.log_level,
            )
        )


class ErrorTracePolicyCache:
    """This instance's copy of the stored rules, read again once it is stale."""

    def __init__(self, refresh_seconds: float = REFRESH_SECONDS) -> None:
        self._refresh_seconds = refresh_seconds
        self._rules: list[ErrorTraceRule] | None = None
        self._read_at: float | None = None
        self._read_from: async_sessionmaker[AsyncSession] | None = None
        self._lock = asyncio.Lock()

    def invalidate(self) -> None:
        """Read the rules again on the next request: this instance just changed them."""
        self._read_at = None

    def _fresh(self, database_sessions: async_sessionmaker[AsyncSession]) -> bool:
        return (
            self._rules is not None
            and self._read_at is not None
            and self._read_from is database_sessions
            and time.monotonic() - self._read_at < self._refresh_seconds
        )

    async def stored_rules(
        self, database_sessions: async_sessionmaker[AsyncSession] | None
    ) -> list[ErrorTraceRule]:
        """The stored rules, read again when older than the refresh interval.

        Without a database (a process where error reports are not configured), and when
        the first read fails, the shipped defaults alone decide: there is no stored rule
        this instance knows of. A failed later read keeps the rules last read. Both are
        logged with the complete reason. Never raises: the failure being answered must
        reach its caller.
        """
        if database_sessions is None:
            return []
        if self._fresh(database_sessions):
            return list(self._rules or [])
        async with self._lock:
            if self._fresh(database_sessions):
                return list(self._rules or [])
            try:
                async with database_sessions() as database_session:
                    rules = await read_stored_rules(database_session)
            except Exception as exc:
                known = self._rules if self._read_from is database_sessions else None
                log_expected_exception(
                    "Could not read the error trace policy's stored rules (%s): %s; this "
                    "control-plane backend instance decides with %s until the next read",
                    type(exc).__name__,
                    exc,
                    "the rules it last read"
                    if known is not None
                    else "the shipped defaults alone",
                )
                # Retry after the interval, not on every failed request.
                self._rules = list(known or [])
                self._read_from = database_sessions
                self._read_at = time.monotonic()
                return list(self._rules)
            self._rules = rules
            self._read_from = database_sessions
            self._read_at = time.monotonic()
            return list(rules)


#: This process's cache: one per control-plane backend instance.
error_trace_policy_cache = ErrorTracePolicyCache()
