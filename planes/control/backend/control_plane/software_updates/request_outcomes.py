"""The state of an inference node's software update requests, and how each one ends.

A request is open from the moment the control plane accepts it until its outcome is
written. The node's pin names the request it belongs to, so the open request is read
through the pin: one row to follow, never a scan of the node's history.

The outcome is decided once, by the control plane, from what the node reports: the
release it runs when it connects, its update notices, and a deadline
(``decide_request_outcome``). ``settle_open_software_update_request`` writes it with one
conditional update, so of two control-plane backend instances that settle the same
request one writes the outcome, withdraws a failed pin and writes the error report.
"""

import logging
import uuid
from collections.abc import Sequence
from datetime import datetime, timedelta
from typing import Literal

from pydantic import BaseModel, ConfigDict
from sqlalchemy import and_, or_, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.inference_node_liveness import connection_status_of_inference_node
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeRow,
    InferenceNodeSoftwareUpdateRequestRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.software_updates.compatibility import runs_release
from control_plane.software_updates.connection_status import (
    latest_software_update_error_report_id,
)
from control_plane.software_updates.domain import SoftwareUpdateNoticeRecord
from control_plane.stored_moments import as_utc

logger = logging.getLogger("uvicorn.error")

#: How long an inference node's software update may take before the control plane
#: decides it failed.
INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE = timedelta(minutes=30)
# A failed notice is final only when no healthy notice followed within the node's
# health window (120 s) plus a margin.
FAILED_NOTICE_SETTLE_TIME = timedelta(seconds=150)

#: The error code of an inference node software update that did not finish before the
#: deadline (the error report's code; contract vocabulary, never reworded).
INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE_PASSED_CODE = (
    "inference-node-software-update-deadline-passed"
)


#: The closed vocabulary of how a software update request ends (the stored ``outcome``).
RequestOutcomeName = Literal["healthy", "failed", "rolled-back"]


class RequestOutcome(BaseModel):
    """How one software update request ended."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    outcome: RequestOutcomeName
    #: The node's own words for a rollback or a failure it reported, the operator
    #: message for a deadline failure; None for a healthy update.
    outcome_message: str | None
    finished_at: datetime


async def open_software_update_request(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> InferenceNodeSoftwareUpdateRequestRow | None:
    """The request the node's pin points at, when that request has no outcome yet.

    None when the node has no pin, when its pin names no request (a pin written before
    requests were linked to pins), or when the request it names has an outcome.

    Both rows are read from the database even when the session holds them already
    (``populate_existing``): a caller that locked the node's row to check again reads
    what another request committed since, never its own earlier copy.
    """
    pin = await database_session.get(
        DesiredInferenceNodeLifecycleManagerReleaseRow,
        inference_node_id,
        populate_existing=True,
    )
    if pin is None or pin.inference_node_software_update_request_id is None:
        return None
    request_row = await database_session.get(
        InferenceNodeSoftwareUpdateRequestRow,
        pin.inference_node_software_update_request_id,
        populate_existing=True,
    )
    if request_row is None or request_row.outcome is not None:
        return None
    return request_row


def _failed_notice_that_is_final(
    notices: Sequence[SoftwareUpdateNoticeRecord], now: datetime
) -> SoftwareUpdateNoticeRecord | None:
    """The newest failed notice when no healthy notice followed it and its settle time
    has passed; None otherwise."""
    failed = [notice for notice in notices if notice.phase == "failed"]
    if not failed:
        return None
    latest_failed = failed[-1]
    healthy_after = any(
        notice.phase == "healthy" and notice.occurred_at > latest_failed.occurred_at
        for notice in notices
    )
    if healthy_after or now < latest_failed.occurred_at + FAILED_NOTICE_SETTLE_TIME:
        return None
    return latest_failed


def _deadline_message(
    inference_node_display_name: str,
    request_version: str,
    notices: Sequence[SoftwareUpdateNoticeRecord],
) -> str:
    minutes = int(INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE.total_seconds() // 60)
    cause = (
        f"{notices[-1].phase}: {notices[-1].message}"
        if notices
        else "the inference node sent no report"
    )
    return (
        f"The update of inference node {inference_node_display_name} to {request_version} "
        f"did not finish in {minutes} minutes.\n"
        f"Cause: {cause}\n"
        "Fix: 1. Check that the inference node is connected (Servers). "
        "2. Start the update again (Updates)."
    )


def decide_request_outcome(
    *,
    inference_node_display_name: str,
    request_version: str,
    requested_at: datetime,
    reported_version: str | None,
    connected_since: datetime | None,
    notices: Sequence[SoftwareUpdateNoticeRecord],
    now: datetime,
) -> RequestOutcome | None:
    """How a software update request ended, or None while it is still open.

    ``connected_since`` is when the node's current connection began; None when it is
    not connected. ``notices`` are the request's own, oldest first. In this order:

    1. The node reported a rollback: rolled-back, in its words, at its time.
    2. The node is connected and runs the requested release (``runs_release``, the
       comparison the desired state uses to skip a pin the node already runs), and
       either it reported healthy, or its connection has lasted
       ``FAILED_NOTICE_SETTLE_TIME`` (a healthy notice that was lost): healthy. A node
       says hello on the new release before its health window ends, and may still
       roll back, so the hello alone decides nothing.
    3. The node reported a failure, no healthy notice followed it, and its settle time
       has passed: failed, in its words, at its time.
    4. The deadline has passed: failed, with the operator message that names the last
       report.
    """
    rolled_back = [notice for notice in notices if notice.phase == "rolled-back"]
    if rolled_back:
        return RequestOutcome(
            outcome="rolled-back",
            outcome_message=rolled_back[-1].message,
            finished_at=rolled_back[-1].occurred_at,
        )
    if (
        connected_since is not None
        and reported_version is not None
        and runs_release(reported_version, request_version)
        and (
            any(notice.phase == "healthy" for notice in notices)
            or now >= connected_since + FAILED_NOTICE_SETTLE_TIME
        )
    ):
        return RequestOutcome(outcome="healthy", outcome_message=None, finished_at=now)
    failed = _failed_notice_that_is_final(notices, now)
    if failed is not None:
        return RequestOutcome(
            outcome="failed", outcome_message=failed.message, finished_at=failed.occurred_at
        )
    if now >= requested_at + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE:
        return RequestOutcome(
            outcome="failed",
            outcome_message=_deadline_message(
                inference_node_display_name, request_version, notices
            ),
            finished_at=now,
        )
    return None


async def request_notices(
    database_session: AsyncSession, request_row: InferenceNodeSoftwareUpdateRequestRow
) -> list[SoftwareUpdateNoticeRecord]:
    """The request's notices, oldest first: the ones that name it, and the ones that
    name no request and arrived after it was made (a node that does not state the
    request it reports on)."""
    rows = (
        await database_session.scalars(
            select(SoftwareUpdateNoticeRow)
            .where(
                SoftwareUpdateNoticeRow.inference_node_id == request_row.inference_node_id,
                or_(
                    SoftwareUpdateNoticeRow.inference_node_software_update_request_id
                    == request_row.inference_node_software_update_request_id,
                    and_(
                        SoftwareUpdateNoticeRow.inference_node_software_update_request_id.is_(
                            None
                        ),
                        SoftwareUpdateNoticeRow.occurred_at >= request_row.requested_at,
                    ),
                ),
            )
            .order_by(SoftwareUpdateNoticeRow.occurred_at, SoftwareUpdateNoticeRow.event_sequence)
        )
    ).all()
    return [
        SoftwareUpdateNoticeRecord(
            inference_node_id=row.inference_node_id,
            phase=row.phase,
            message=row.message,
            occurred_at=as_utc(row.occurred_at) or row.occurred_at,
            software_update_request_id=row.inference_node_software_update_request_id,
        )
        for row in rows
    ]


async def settle_open_software_update_request(
    database_session: AsyncSession, inference_node_id: uuid.UUID, *, now: datetime
) -> RequestOutcome | None:
    """Decide the node's open software update request and write its outcome, once.

    Returns the outcome this call wrote; None when the node has no open request, the
    request is still open, or another caller wrote its outcome first. The writer whose
    conditional update changed the row goes on alone: for ``failed`` and
    ``rolled-back`` it withdraws the pin (the node is sent it no more until an operator
    asks again); for a failure the node reported it names the error report the node
    sent; for the deadline it writes the error report itself. Commits.
    """
    request_row = await open_software_update_request(database_session, inference_node_id)
    if request_row is None:
        return None
    request_id = request_row.inference_node_software_update_request_id
    inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
    if inference_node is None:
        return None
    connection_status, _last_contact_at, current_session = (
        await connection_status_of_inference_node(database_session, inference_node_id, now)
    )
    requested_at = as_utc(request_row.requested_at) or request_row.requested_at
    notices = await request_notices(database_session, request_row)
    outcome = decide_request_outcome(
        inference_node_display_name=inference_node.display_name,
        request_version=request_row.version,
        requested_at=requested_at,
        reported_version=inference_node.lifecycle_manager_version,
        connected_since=(
            None
            if current_session is None
            else as_utc(current_session.connected_at) or current_session.connected_at
        ),
        notices=notices,
        now=now,
    )
    if outcome is None:
        return None
    # Claim the row: only the caller whose conditional update changed it goes on. The
    # claim and the pin's withdrawal commit together, so a request never ends failed
    # or rolled-back while its pin stays in force.
    claimed = await database_session.execute(
        update(InferenceNodeSoftwareUpdateRequestRow)
        .where(
            InferenceNodeSoftwareUpdateRequestRow.inference_node_software_update_request_id
            == request_id,
            InferenceNodeSoftwareUpdateRequestRow.outcome.is_(None),
        )
        .values(
            outcome=outcome.outcome,
            outcome_message=outcome.outcome_message,
            finished_at=outcome.finished_at,
        )
        .execution_options(synchronize_session=False)
    )
    if not getattr(claimed, "rowcount", 0):
        await database_session.rollback()
        return None
    if outcome.outcome == "healthy":
        await database_session.commit()
        logger.info(
            "Inference node %s runs %s: its software update request %s ended healthy",
            inference_node_id,
            request_row.version,
            request_id,
        )
        return outcome
    # Withdrawn only while the pin still names this request: a new request since has
    # its own pin, which this outcome does not touch.
    await database_session.execute(
        update(DesiredInferenceNodeLifecycleManagerReleaseRow)
        .where(
            DesiredInferenceNodeLifecycleManagerReleaseRow.inference_node_id == inference_node_id,
            DesiredInferenceNodeLifecycleManagerReleaseRow.inference_node_software_update_request_id
            == request_id,
        )
        .values(withdrawn_at=outcome.finished_at)
        .execution_options(synchronize_session=False)
    )
    await database_session.commit()
    deadline_failure = (
        outcome.outcome == "failed" and _failed_notice_that_is_final(notices, now) is None
    )
    outcome_message = outcome.outcome_message
    if deadline_failure:
        assert outcome.outcome_message is not None  # the deadline rule always words its message
        context = {
            "request_version": request_row.version,
            "reported_version": inference_node.lifecycle_manager_version,
            "connection_status": connection_status,
        }
        if request_row.from_version is not None:
            context["from_version"] = request_row.from_version
        error_report_id = await record_error_report(
            domain="inference-nodes",
            operation="software update",
            error=ErrorDetailView(
                code=INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE_PASSED_CODE,
                message=outcome.outcome_message,
                retryable=True,
                context=context,
            ),
            exception=None,
            involved_object_ids={
                "inference_node_id": str(inference_node_id),
                "inference_node_software_update_request_id": str(request_id),
            },
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        outcome_message = f"{outcome.outcome_message}\nReport: {error_report_id}"
        logger.warning(
            "The software update of inference node %s to %s did not finish in time; "
            "request %s ended failed (error report %s)",
            inference_node_id,
            request_row.version,
            request_id,
            error_report_id,
        )
    else:
        # The report the node sent for its own failure or rollback, when it sent one.
        error_report_id = await latest_software_update_error_report_id(
            database_session, inference_node_id, since=request_row.requested_at
        )
        logger.info(
            "Inference node %s reported its software update to %s %s; request %s ended "
            "%s and its release is not sent again until an operator requests it "
            "(error report %s)",
            inference_node_id,
            request_row.version,
            outcome.outcome,
            request_id,
            outcome.outcome,
            error_report_id,
        )
    await database_session.execute(
        update(InferenceNodeSoftwareUpdateRequestRow)
        .where(
            InferenceNodeSoftwareUpdateRequestRow.inference_node_software_update_request_id
            == request_id
        )
        .values(error_report_id=error_report_id, outcome_message=outcome_message)
        .execution_options(synchronize_session=False)
    )
    await database_session.commit()
    return outcome.model_copy(update={"outcome_message": outcome_message})


#: The error code of a failure while the control plane decided how an inference node's
#: software update request ended (a defect: no operator action resolves it).
SOFTWARE_UPDATE_REQUEST_SETTLING_FAILED_CODE = "software-update-request-settling-failed"


async def settle_open_software_update_request_or_report(
    database_session: AsyncSession, inference_node_id: uuid.UUID, *, now: datetime
) -> RequestOutcome | None:
    """``settle_open_software_update_request`` as a step of its own, for a caller that
    goes on whatever it answers (a node's hello, a notice): a failure is logged with its
    complete reason, written as an error report, and answers None. The request stays
    open, and the node's next hello or notice (a replayed one included) settles it."""
    try:
        return await settle_open_software_update_request(
            database_session, inference_node_id, now=now
        )
    except Exception as exc:
        logger.exception(
            "Could not decide how the software update request of inference node %s "
            "ended (%s): %s; the request stays open and is decided again at the node's "
            "next report",
            inference_node_id,
            type(exc).__name__,
            exc,
        )
        error_report_id = await record_error_report(
            domain="inference-nodes",
            operation="software update: decide the outcome",
            error=ErrorDetailView(
                code=SOFTWARE_UPDATE_REQUEST_SETTLING_FAILED_CODE,
                message=(
                    "The control plane could not record how the software update of an "
                    "inference node ended.\n"
                    f"Cause: an internal error in the control plane ({type(exc).__name__}); "
                    "this is a defect, not an operator error.\n"
                    "Fix: 1. Send this error report to support. "
                    "2. The update's state is decided again when the inference node "
                    "reports next (Updates)."
                ),
                retryable=False,
                context={"exception": f"{type(exc).__name__}: {exc}"},
            ),
            exception=exc,
            involved_object_ids={"inference_node_id": str(inference_node_id)},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        logger.warning(
            "Error report %s records the failure to decide the software update request "
            "of inference node %s",
            error_report_id,
            inference_node_id,
        )
        return None
