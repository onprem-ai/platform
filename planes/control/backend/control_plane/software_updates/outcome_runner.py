"""The periodic pass that decides open software update requests without waiting for
anybody to open a page or for an inference node's next message.

Each pass does two things, under one advisory lock so one control-plane backend
instance works per pass:

1. For the control plane's own update: it reads the update-sidecar's status and records
   the finished update and the update whose job is gone, as the status route does (the
   route keeps doing it too; both go through the same conditional update).
2. For every inference node whose pin names an open request: it decides the request
   (a settled failure, the deadline, a healthy node whose notice was lost). When the
   request ended failed or rolled-back, its pin was withdrawn and the node is sent its
   new desired state, here and on the control-plane backend instance that holds the
   node's management stream, the way a notice that ends a request does it.

The shape follows ``certificate_maintenance.py``: a start function, an interval loop
that logs a failed pass and goes on, and a lifespan task.
"""

import asyncio
import logging
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta
from typing import Any

from fastapi import FastAPI
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.atomicity import try_advisory_transaction_lock
from control_plane.database import session_factory
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeSoftwareUpdateRequestRow,
)
from control_plane.notifications import INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED
from control_plane.software_updates.control_plane_updates import (
    UpdateSidecarClient,
    close_updates_without_a_job,
    record_finished_update,
)
from control_plane.software_updates.request_outcomes import (
    settle_open_software_update_request_or_report,
)

logger = logging.getLogger("uvicorn.error")

SOFTWARE_UPDATE_OUTCOME_INTERVAL = timedelta(seconds=5)

#: The advisory lock one pass holds, so every control-plane backend instance schedules
#: the pass and exactly one runs it.
_OUTCOME_PASS_LOCK_KEY = "software-update-outcomes"

#: Error codes of a failure inside the pass (a defect: no operator action resolves it).
CONTROL_PLANE_UPDATE_OUTCOME_FAILED_CODE = "control-plane-update-outcome-recording-failed"
OUTCOME_PASS_FAILED_CODE = "software-update-outcome-pass-failed"
INFERENCE_NODE_DESIRED_STATE_AFTER_UPDATE_FAILED_CODE = (
    "inference-node-desired-state-after-update-failed"
)

AnnounceDesiredStateChange = Callable[[uuid.UUID], Awaitable[None]]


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


async def _record_control_plane_update_outcomes(
    database_sessions: async_sessionmaker[AsyncSession],
    update_sidecar_client: UpdateSidecarClient,
) -> None:
    sidecar_status: dict[str, Any] = await update_sidecar_client.read_status()
    async with database_sessions() as database_session:
        update_status = sidecar_status.get("update_status")
        if isinstance(update_status, dict):
            await record_finished_update(database_session, update_status)
        await close_updates_without_a_job(database_session, sidecar_status)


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


async def _withdrawn_pins_not_announced(
    database_session: AsyncSession,
) -> list[tuple[uuid.UUID, datetime]]:
    """The nodes whose pin is withdrawn and whose node was not yet told so, each with
    the withdrawal time that was read."""
    pin = DesiredInferenceNodeLifecycleManagerReleaseRow
    rows = (
        (
            await database_session.execute(
                select(pin.inference_node_id, pin.withdrawn_at)
                .where(pin.withdrawn_at.is_not(None), pin.withdrawal_announced_at.is_(None))
                .order_by(pin.inference_node_id)
            )
        )
        .tuples()
        .all()
    )
    # The query keeps only withdrawn pins; the filter states that to the type checker.
    return [(node_id, withdrawn) for node_id, withdrawn in rows if withdrawn is not None]


async def _mark_withdrawal_announced(
    database_sessions: async_sessionmaker[AsyncSession],
    inference_node_id: uuid.UUID,
    withdrawn_at: datetime,
    now: datetime,
) -> None:
    """The node was told: only for the withdrawal that was announced (a new request
    since has cleared it and is not marked)."""
    pin = DesiredInferenceNodeLifecycleManagerReleaseRow
    async with database_sessions() as database_session:
        await database_session.execute(
            update(pin)
            .where(
                pin.inference_node_id == inference_node_id,
                pin.withdrawn_at == withdrawn_at,
                pin.withdrawal_announced_at.is_(None),
            )
            .values(withdrawal_announced_at=now)
            .execution_options(synchronize_session=False)
        )
        await database_session.commit()


async def _settle_inference_node_requests(
    database_sessions: async_sessionmaker[AsyncSession],
    announce_desired_state_change: AnnounceDesiredStateChange,
    now: datetime,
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
    # A request that ended failed or rolled-back withdrew its pin: the node gets its
    # desired state without it. Selected from the pin's own record (withdrawn, not yet
    # announced), not from this pass's outcomes, so an announcement that failed (or a
    # pass that stopped before it) is made again by the next pass until it succeeds.
    async with database_sessions() as database_session:
        to_announce = await _withdrawn_pins_not_announced(database_session)
    for inference_node_id, withdrawn_at in to_announce:
        try:
            await announce_desired_state_change(inference_node_id)
            await _mark_withdrawal_announced(
                database_sessions, inference_node_id, withdrawn_at, now
            )
        except Exception as exc:
            await _report_failure(
                exc,
                code=INFERENCE_NODE_DESIRED_STATE_AFTER_UPDATE_FAILED_CODE,
                operation="software update: send the desired state after the outcome",
                what_failed=(
                    "The control plane could not send an inference node its new "
                    "settings after its software update ended."
                ),
                involved_object_ids={"inference_node_id": str(inference_node_id)},
            )


async def record_software_update_outcomes_once(
    database_sessions: async_sessionmaker[AsyncSession],
    update_sidecar_client: UpdateSidecarClient | None,
    announce_desired_state_change: AnnounceDesiredStateChange,
    *,
    now: datetime,
) -> None:
    """One pass, on the instance that takes the pass's lock (another instance that tries
    at the same moment skips the pass).

    ``announce_desired_state_change`` sends an inference node its new desired state on
    whichever control-plane backend instance holds its management stream. Without an
    update-sidecar (``None``) the control plane's own update is skipped. A failure of
    the control plane half is reported and does not stop the inference node half.
    """
    async with database_sessions() as lock_session:
        async with lock_session.begin():
            if not await try_advisory_transaction_lock(lock_session, _OUTCOME_PASS_LOCK_KEY):
                return
            if update_sidecar_client is not None:
                try:
                    await _record_control_plane_update_outcomes(
                        database_sessions, update_sidecar_client
                    )
                except Exception as exc:
                    await _report_failure(
                        exc,
                        code=CONTROL_PLANE_UPDATE_OUTCOME_FAILED_CODE,
                        operation="control plane software update: record the outcome",
                        what_failed=(
                            "The control plane could not record how its own software "
                            "update ended."
                        ),
                        involved_object_ids={},
                    )
            await _settle_inference_node_requests(
                database_sessions, announce_desired_state_change, now
            )


async def run_software_update_outcome_pass_guarded(
    database_sessions: async_sessionmaker[AsyncSession],
    update_sidecar_client: UpdateSidecarClient | None,
    announce_desired_state_change: AnnounceDesiredStateChange,
    *,
    now: datetime,
) -> None:
    """One pass whose failure is logged in full and reported, never raised: the loop
    goes on with the next pass."""
    try:
        await record_software_update_outcomes_once(
            database_sessions, update_sidecar_client, announce_desired_state_change, now=now
        )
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


async def _run_forever(
    database_sessions: async_sessionmaker[AsyncSession],
    update_sidecar_client: UpdateSidecarClient | None,
    announce_desired_state_change: AnnounceDesiredStateChange,
) -> None:
    while True:
        await run_software_update_outcome_pass_guarded(
            database_sessions,
            update_sidecar_client,
            announce_desired_state_change,
            now=datetime.now(UTC),
        )
        await asyncio.sleep(SOFTWARE_UPDATE_OUTCOME_INTERVAL.total_seconds())


def desired_state_announcer(
    inference_management_service: Any, control_plane_notification_bus: Any
) -> AnnounceDesiredStateChange:
    """The announcement of a node's new desired state after a withdrawn pin."""

    async def announce_desired_state_change(inference_node_id: uuid.UUID) -> None:
        # As the notice ingest does after a withdrawal: a new revision, pushed on this
        # instance. The announcement on the bus follows even when this push fails: the
        # instance that holds the node's connection may be another one, and it pushes
        # on the announcement. A failure of either reaches the pass, which reports it
        # (the second carries the first as its context) and tries again at its next pass.
        try:
            await inference_management_service.push_desired_state(
                inference_node_id, force_new_revision=True
            )
        finally:
            await control_plane_notification_bus.publish_inference_node_state_changed(
                event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
                inference_node_id=inference_node_id,
            )

    return announce_desired_state_change


def start_software_update_outcome_runner(app: FastAPI) -> asyncio.Task[None]:
    """Start the periodic pass as a lifespan task."""
    announce_desired_state_change = desired_state_announcer(
        app.state.inference_management_service, app.state.control_plane_notification_bus
    )

    return asyncio.create_task(
        _run_forever(
            session_factory, app.state.update_sidecar_client, announce_desired_state_change
        ),
        name="software-update-outcome-runner",
    )
