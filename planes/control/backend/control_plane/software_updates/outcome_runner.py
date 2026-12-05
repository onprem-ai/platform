"""The periodic pass that decides open inference node software update requests without
waiting for anybody to open a page or for an inference node's next message.

Each pass, under one advisory lock so one control-plane backend instance works per
pass, decides the request of every inference node whose pin names an open one (the
deadline, a healthy node whose notice was lost) and records its outcome. It records and
changes nothing else: it withdraws no pin, sends no inference node a desired state, and
does not touch the control plane's own update, whose outcome the status route records.

The shape follows ``certificate_maintenance.py``: a start function, an interval loop
that logs a failed pass and goes on, and a lifespan task.
"""

import asyncio
import logging
import uuid
from datetime import UTC, datetime, timedelta

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.atomicity import try_advisory_transaction_lock
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeSoftwareUpdateRequestRow,
)
from control_plane.software_updates.request_outcomes import (
    settle_open_software_update_request_or_report,
)

logger = logging.getLogger("uvicorn.error")

SOFTWARE_UPDATE_OUTCOME_INTERVAL = timedelta(seconds=5)

#: The advisory lock one pass holds, so every control-plane backend instance schedules
#: the pass and exactly one runs it.
_OUTCOME_PASS_LOCK_KEY = "software-update-outcomes"

#: The error code of a failure inside the pass (a defect: no operator action resolves it).
OUTCOME_PASS_FAILED_CODE = "software-update-outcome-pass-failed"


async def _report_failure(
    exc: Exception,
    *,
    code: str,
    operation: str,
    what_failed: str,
    involved_object_ids: dict[str, str],
) -> None:
    """Log the complete reason and write the error report; repeats coalesce."""
    logger.exception(
        "%s (%s): %s; the next pass tries again", what_failed, type(exc).__name__, exc
    )
    error_report_id = await record_error_report(
        domain="software-updates",
        operation=operation,
        error=ErrorDetailView(
            code=code,
            message=(
                f"{what_failed}\n"
                f"Cause: an internal error in the control plane ({type(exc).__name__}); "
                "this is a defect, not an operator error.\n"
                "Fix: 1. Send this error report to support. "
                "2. The next check runs automatically within seconds (Updates)."
            ),
            retryable=False,
            context={"exception": f"{type(exc).__name__}: {exc}"},
        ),
        exception=exc,
        involved_object_ids=involved_object_ids,
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )
    logger.warning("Error report %s records: %s", error_report_id, what_failed)


async def _inference_node_ids_with_an_open_request(
    database_session: AsyncSession,
) -> list[uuid.UUID]:
    pin = DesiredInferenceNodeLifecycleManagerReleaseRow
    request = InferenceNodeSoftwareUpdateRequestRow
    return list(
        (
            await database_session.scalars(
                select(pin.inference_node_id)
                .join(
                    request,
                    request.inference_node_software_update_request_id
                    == pin.inference_node_software_update_request_id,
                )
                .where(request.outcome.is_(None))
                .order_by(pin.inference_node_id)
            )
        ).all()
    )


async def _settle_inference_node_requests(
    database_sessions: async_sessionmaker[AsyncSession], now: datetime
) -> None:
    async with database_sessions() as database_session:
        inference_node_ids = await _inference_node_ids_with_an_open_request(database_session)
    for inference_node_id in inference_node_ids:
        # One node at a time, each in its own session: a failure for one node is logged
        # and reported by the settle function and never stops the pass for the others.
        async with database_sessions() as database_session:
            await settle_open_software_update_request_or_report(
                database_session, inference_node_id, now=now
            )


async def record_software_update_outcomes_once(
    database_sessions: async_sessionmaker[AsyncSession], *, now: datetime
) -> None:
    """One pass, on the instance that takes the pass's lock (another instance that tries
    at the same moment skips the pass)."""
    async with database_sessions() as lock_session:
        async with lock_session.begin():
            if not await try_advisory_transaction_lock(lock_session, _OUTCOME_PASS_LOCK_KEY):
                return
            await _settle_inference_node_requests(database_sessions, now)


async def run_software_update_outcome_pass_guarded(
    database_sessions: async_sessionmaker[AsyncSession], *, now: datetime
) -> None:
    """One pass whose failure is logged in full and reported, never raised: the loop
    goes on with the next pass."""
    try:
        await record_software_update_outcomes_once(database_sessions, now=now)
    except Exception as exc:  # noqa: BLE001 -- last-resort cycle guard, reason kept
        await _report_failure(
            exc,
            code=OUTCOME_PASS_FAILED_CODE,
            operation="software update: outcome pass",
            what_failed=(
                "The control plane's periodic check of software updates failed "
                f"(next check in {SOFTWARE_UPDATE_OUTCOME_INTERVAL.total_seconds():.0f} seconds)."
            ),
            involved_object_ids={},
        )


async def _run_forever(database_sessions: async_sessionmaker[AsyncSession]) -> None:
    while True:
        await run_software_update_outcome_pass_guarded(database_sessions, now=datetime.now(UTC))
        await asyncio.sleep(SOFTWARE_UPDATE_OUTCOME_INTERVAL.total_seconds())


def start_software_update_outcome_runner(
    database_sessions: async_sessionmaker[AsyncSession],
) -> asyncio.Task[None]:
    """Start the periodic pass as a lifespan task."""
    return asyncio.create_task(
        _run_forever(database_sessions), name="software-update-outcome-runner"
    )
