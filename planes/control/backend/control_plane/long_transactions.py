"""Reports a database transaction that this backend instance keeps open too long.

An open transaction keeps a lock on every table it has used. A control plane update
changes those tables while this release still serves, so a transaction that stays open
longer than the update tries again (about 3 minutes, ``control_plane.initialize``) makes
the update fail (docs/architecture/updates.md, "The database update gives way to the
control plane that serves"). Nothing else shows such a transaction: the request that
holds it looks healthy.

``LongTransactionWatch`` follows the engine's transactions in memory and writes one error
report for each place in the code that holds one longer than ``REPORT_AFTER_SECONDS``.
The report names the code that ran the last statement and the code that waits, which is
what a developer needs to end the transaction before the wait
(``database.end_transaction_before_waiting``).

We do not read ``pg_stat_activity`` for this: it knows the session and its statement, but
not the code, and the code is what has to change.
"""

import asyncio
import logging
import os
import sys
import time
import weakref
from collections.abc import Callable
from pathlib import Path
from types import CodeType, CoroutineType, FrameType

import greenlet
from sqlalchemy import Connection, event
from sqlalchemy.ext.asyncio import AsyncEngine

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger(__name__)

LONG_TRANSACTION_CODE = "database-transaction-open-too-long"

#: Well above the 5 seconds a transaction may take by design
#: (docs/architecture/updates.md), so that only the clear cases write an error report.
REPORT_AFTER_SECONDS = 30.0

CHECK_INTERVAL_SECONDS = 5.0

#: Enough of a statement to recognise it by.
STATEMENT_MAXIMUM_CHARACTERS = 500

_PACKAGE_DIRECTORY = Path(__file__).resolve().parent


class OpenTransaction:
    """One transaction while it is open. Holds no frame and no strong reference to the
    task, which would keep an abandoned session alive."""

    def __init__(self, *, opened_at: float, task: asyncio.Task[object] | None) -> None:
        self.opened_at = opened_at
        self.task = weakref.ref(task) if task is not None else None
        self.last_statement: str | None = None
        #: The code object and the line, made readable only for a report: this is set
        #: on every statement.
        self.last_used_in: tuple[CodeType, int] | None = None
        self.reported = False


class LongTransactionWatch:
    """Follows the transactions of one engine from ``start`` to ``stop``."""

    def __init__(
        self,
        database_engine: AsyncEngine,
        *,
        code_directory: Path = _PACKAGE_DIRECTORY,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._engine = database_engine.sync_engine
        self._code_root = str(code_directory.parent) + os.sep
        self._code_prefix = str(code_directory) + os.sep
        self._clock = clock
        # Weak: a session that is abandoned without a rollback takes its entry with it.
        self._open: weakref.WeakKeyDictionary[Connection, OpenTransaction] = (
            weakref.WeakKeyDictionary()
        )
        self._task: asyncio.Task[None] | None = None

    async def start(self) -> None:
        if self._task is not None:
            return
        event.listen(self._engine, "begin", self._on_begin)
        event.listen(self._engine, "before_cursor_execute", self._on_statement)
        event.listen(self._engine, "commit", self._on_end)
        event.listen(self._engine, "rollback", self._on_end)
        self._task = asyncio.create_task(self._run(), name="long-transaction-watch")

    async def stop(self) -> None:
        if self._task is None:
            return
        self._task.cancel()
        await asyncio.gather(self._task, return_exceptions=True)
        self._task = None
        event.remove(self._engine, "begin", self._on_begin)
        event.remove(self._engine, "before_cursor_execute", self._on_statement)
        event.remove(self._engine, "commit", self._on_end)
        event.remove(self._engine, "rollback", self._on_end)

    async def report_long_transactions(self) -> list[str]:
        """One check: the error report ids written for the transactions open too long.

        A transaction is reported once. Every later one from the same place in the code
        joins that place's report, across restarts too."""
        now = self._clock()
        report_ids: list[str] = []
        for transaction in list(self._open.values()):
            open_seconds = now - transaction.opened_at
            if transaction.reported or open_seconds < REPORT_AFTER_SECONDS:
                continue
            transaction.reported = True
            report_ids.append(await self._report(transaction, open_seconds))
        return report_ids

    async def _report(self, transaction: OpenTransaction, open_seconds: float) -> str:
        context = {"open_seconds": str(round(open_seconds))}
        last_used_in = (
            self._readable(*transaction.last_used_in)
            if transaction.last_used_in is not None
            else None
        )
        if last_used_in is not None:
            context["last_statement_in"] = last_used_in
        if transaction.last_statement is not None:
            context["last_statement"] = transaction.last_statement[:STATEMENT_MAXIMUM_CHARACTERS]
        waiting_in = self._waiting_in(transaction)
        if waiting_in is not None:
            context["waiting_in"] = waiting_in
        report_id = await record_error_report(
            domain="database",
            # The place in the code tells one defect from another, so it is part of
            # what a repeat is matched by. Without the line, which moves with every edit.
            operation="keep a database transaction open"
            + (
                f" ({last_used_in.rsplit(':', 1)[0]})"
                if last_used_in is not None
                else ""
            ),
            error=ErrorDetailView(
                code=LONG_TRANSACTION_CODE,
                message=(
                    "The control plane has kept its database in use for "
                    f"{round(open_seconds)} seconds without a break.\n"
                    "Cause: a defect in the control plane, not something you did. It delays "
                    "an update of the control plane, and an update fails when it lasts for "
                    "minutes.\n"
                    "Fix: send this error report to support. If an update failed, start it "
                    "again."
                ),
                retryable=False,
                context=context,
            ),
            exception=None,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
            coalesce_across_starts=True,
        )
        logger.error(
            "A database transaction has been open for %.0f seconds (error report %s): last "
            "statement in %s, waiting in %s",
            open_seconds,
            report_id,
            last_used_in,
            waiting_in,
        )
        return report_id

    async def _run(self) -> None:
        while True:
            await asyncio.sleep(CHECK_INTERVAL_SECONDS)
            try:
                await self.report_long_transactions()
            except Exception as exc:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                log_expected_exception(
                    "Could not check for database transactions open too long (%s): %s; "
                    "the next check runs on schedule",
                    type(exc).__name__,
                    exc,
                )

    def _on_begin(self, connection: Connection) -> None:
        try:
            task = asyncio.current_task()
        except RuntimeError:  # no event loop in this thread: there is no task to name
            task = None
        self._open[connection] = OpenTransaction(opened_at=self._clock(), task=task)

    def _on_statement(
        self,
        connection: Connection,
        _cursor: object,
        statement: str,
        _parameters: object,
        _context: object,
        _executemany: bool,
    ) -> None:
        transaction = self._open.get(connection)
        if transaction is None:
            return
        # The statement's text only, never its parameters: they hold the values.
        transaction.last_statement = statement
        transaction.last_used_in = self._calling_code()

    def _on_end(self, connection: Connection) -> None:
        self._open.pop(connection, None)

    def _calling_code(self) -> tuple[CodeType, int] | None:
        """The innermost place in the control plane's code that runs this statement.

        SQLAlchemy runs it in a greenlet, whose own frames are all SQLAlchemy's; the
        code that awaits the statement is in the greenlet's parent."""
        parent = greenlet.getcurrent().parent
        frame = parent.gr_frame if parent is not None else sys._getframe()
        while frame is not None:
            if self._is_our_code(frame):
                return frame.f_code, frame.f_lineno
            frame = frame.f_back
        return None

    def _waiting_in(self, transaction: OpenTransaction) -> str | None:
        """The innermost place in the control plane's code where the transaction's task
        is suspended, or None when the task has ended or waits outside that code."""
        task = transaction.task() if transaction.task is not None else None
        if task is None or task.done():
            return None
        place: str | None = None
        awaited: object = task.get_coro()
        while isinstance(awaited, CoroutineType):
            frame = awaited.cr_frame
            if frame is not None and self._is_our_code(frame):
                place = self._readable(frame.f_code, frame.f_lineno)
            awaited = awaited.cr_await
        return place

    def _is_our_code(self, frame: FrameType) -> bool:
        return frame.f_code.co_filename.startswith(self._code_prefix)

    def _readable(self, code: CodeType, line: int) -> str:
        """``control_plane/<file> <function>:<line>`` for the control plane's own code."""
        return f"{code.co_filename.removeprefix(self._code_root)} {code.co_qualname}:{line}"
