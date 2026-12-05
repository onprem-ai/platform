"""The seam the management stream calls for every software update notice.

One call: validate into the one record shape, check the session honestly
(notices from a dead session are dropped with the complete reason logged,
never silently), store the notice row (the history the panel reads; the transient
bus delivery was always lossy by design, the row is the record), settle the node's
open software update request (``request_outcomes``: a rollback or a failure the node
reports ends it), and publish on the bus. The row is progress; the request's outcome
is decided by the control plane, once.
"""

import logging
import uuid
from collections.abc import Callable
from datetime import UTC, datetime

from control_plane.log_expectations import log_expected_exception

from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.models import (
    InferenceNodeSessionRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.software_updates.bus import SoftwareUpdateBus
from control_plane.software_updates.domain import (
    software_update_notice_record_from_protobuf,
)
from control_plane.software_updates.request_outcomes import (
    settle_open_software_update_request_or_report,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")


class SoftwareUpdateIngester:
    def __init__(
        self,
        database_sessions: Callable[[], AsyncSession] | async_sessionmaker[AsyncSession],
        software_update_bus: SoftwareUpdateBus,
    ) -> None:
        self._database_sessions = database_sessions
        self._software_update_bus = software_update_bus

    async def record_software_update_notice(
        self,
        *,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        notice: pb.SoftwareUpdateNotice,
        occurred_at: datetime,
        event_id: str,
    ) -> bool:
        """Ingest one ``SoftwareUpdateNotice`` from a node's management stream, and
        answer whether it withdrew the node's software update pin (the notice ended
        the open request failed or rolled-back): the caller then sends the node a
        desired state without it.

        Notices arrive on the node's software update event stream, at least once: a
        notice whose ``event_id`` is already stored is the node replaying after a
        reconnect, and is logged and left as it is -- never stored or published twice.
        A notice without its ``event_id`` or its ``event_sequence`` is refused like any
        other invalid notice: every node sends both.
        """
        try:
            if not event_id:
                raise ValueError("Software update notice carries no event_id")
            if notice.event_sequence == 0:
                raise ValueError("Software update notice carries no event_sequence")
            record = software_update_notice_record_from_protobuf(
                inference_node_id=inference_node_id,
                notice=notice,
                occurred_at=occurred_at,
            )
        except ValueError as validation_error:
            log_expected_exception(
                "Could not ingest a software update notice from inference node "
                "%s (%s): %s; the notice is dropped and the update itself is "
                "unaffected",
                inference_node_id,
                type(validation_error).__name__,
                validation_error,
            )
            return False
        async with self._database_sessions() as database_session:
            active_session = await database_session.scalar(
                select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_session_id
                    == inference_node_session_id
                )
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                logger.warning(
                    "Dropping a software update notice for inference node %s from "
                    "session %s: the session is not this node's active session",
                    inference_node_id,
                    inference_node_session_id,
                )
                return False
            already_stored = await database_session.scalar(
                select(SoftwareUpdateNoticeRow.software_update_notice_id).where(
                    SoftwareUpdateNoticeRow.event_id == event_id
                )
            )
            if already_stored is not None:
                logger.info(
                    "Ignoring already-stored software update notice %s from inference "
                    "node %s (event_sequence=%d)",
                    event_id,
                    inference_node_id,
                    notice.event_sequence,
                )
                # The node replays a notice it is not sure arrived; the first delivery
                # may have stored it without deciding the request (a failure there is
                # reported), so the replay decides it again.
                return await self._settle(database_session, inference_node_id)
            # The durable half of the notice: the phase is persisted before
            # the bus delivers it, so a browser that was not subscribed still
            # has the history -- the transient bus delivery was always
            # lossy by design, the row is the record. The request id is the one the
            # node named, verbatim: it is the node's statement, not a reference, so a
            # notice naming a request this control plane does not hold belongs to none.
            database_session.add(
                SoftwareUpdateNoticeRow(
                    inference_node_id=inference_node_id,
                    phase=record.phase,
                    message=record.message,
                    occurred_at=record.occurred_at,
                    event_id=event_id,
                    event_sequence=notice.event_sequence,
                    inference_node_software_update_request_id=record.software_update_request_id,
                )
            )
            await database_session.commit()
            withdrawn = await self._settle(database_session, inference_node_id)
        await self._software_update_bus.publish(record)
        return withdrawn

    @staticmethod
    async def _settle(database_session: AsyncSession, inference_node_id: uuid.UUID) -> bool:
        """Decide the node's open request after a notice; True when it ended failed or
        rolled-back, so its pin is withdrawn and the caller sends the node a desired
        state without it. A failure to decide is reported and answers False: the
        notice is stored and published all the same."""
        outcome = await settle_open_software_update_request_or_report(
            database_session, inference_node_id, now=datetime.now(UTC)
        )
        return outcome is not None and outcome.outcome != "healthy"


async def latest_software_update_event_sequence(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> int:
    """The highest software update event sequence stored for one inference node; 0 when
    it has sent none -- ``ControlHello.last_received_software_update_event_sequence``."""
    highest = await database_session.scalar(
        select(func.max(SoftwareUpdateNoticeRow.event_sequence)).where(
            SoftwareUpdateNoticeRow.inference_node_id == inference_node_id
        )
    )
    return int(highest or 0)
