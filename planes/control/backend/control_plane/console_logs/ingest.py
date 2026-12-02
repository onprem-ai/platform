"""The seam the management stream calls for every ``ConsoleLogChunk``.

One call: validate into the one record shape, keep the registry row current (created
on the first chunk seen, finished on the terminal chunk -- every other chunk leaves
PostgreSQL alone), append to the replay window, and publish on the bus. The Socket.IO
emit is deliberately not here: every instance, the holding one included, emits from
the bus notification, so there is one delivery path rather than a local one and a
distributed one that can disagree.
"""

import logging
import uuid
from collections import OrderedDict
from collections.abc import Callable
from datetime import UTC, datetime

from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.config import settings
from control_plane.console_logs.buffer import ConsoleLogBuffer
from control_plane.console_logs.bus import ConsoleLogBus
from control_plane.console_logs.domain import (
    ConsoleLogChunkRecord,
    console_log_chunk_record_from_protobuf,
)
from control_plane.console_logs.registry import (
    finish_console_log_stream,
    interrupt_deployment_streams_not_reported,
    read_console_log_stream_state,
    upsert_console_log_stream_started,
)
from control_plane.models import InferenceNodeSessionRow
from control_plane.protobuf_storage import timestamp_to_datetime
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")


class ConsoleLogIngester:
    def __init__(
        self,
        database_sessions: Callable[[], AsyncSession] | async_sessionmaker[AsyncSession],
        console_log_buffer: ConsoleLogBuffer,
        console_log_bus: ConsoleLogBus,
    ) -> None:
        self._database_sessions = database_sessions
        self._console_log_buffer = console_log_buffer
        self._console_log_bus = console_log_bus
        # The stream ids whose registry row this process has already created or seen.
        # A cache, not state: it keeps PostgreSQL cold for the chunks between a
        # stream's first and last, and losing it costs one extra registry read per
        # stream after a restart.
        # Bounded, FIFO: the cache exists to keep PostgreSQL cold for a
        # stream's mid-run chunks, and an unbounded set is a leak on a
        # long-lived instance -- an evicted id costs one registry read, the
        # documented tradeoff, never a wrong answer.
        self._registry_known_stream_ids: OrderedDict[uuid.UUID, None] = OrderedDict()
        self._registry_known_stream_ids_limit = 512

    async def record_console_log_chunk(
        self,
        *,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        console_log_chunk: pb.ConsoleLogChunk,
        occurred_at: datetime,
    ) -> ConsoleLogChunkRecord | None:
        """Ingest one ``ConsoleLogChunk`` from a node's management stream.

        Returns the record once the registry row is committed -- the management service
        asks for a finished stream's archive from it -- or ``None`` for a chunk that was
        ignored.

        A chunk whose ``inference_node_id`` does not match the session's node raises,
        and the management stream's payload guard turns the reason into an error
        report -- the same fence telemetry already has. A chunk from a session that is
        no longer active is ignored with its complete reason in the log: the stream
        was superseded mid-run, and its replacement carries the operation forward.
        """
        record = console_log_chunk_record_from_protobuf(
            console_log_chunk,
            occurred_at=occurred_at,
            cp_backend_instance_id=settings.cp_backend_instance_id,
        )
        if record.inference_node_id != inference_node_id:
            raise ValueError(
                f"Console log chunk {record.sequence} of stream "
                f"{record.console_log_stream_id} names inference node "
                f"{record.inference_node_id}, which is not the node of this "
                f"management stream session ({inference_node_id})"
            )
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                logger.warning(
                    "Ignoring console log chunk %d of stream %s from inference node "
                    "%s: the management stream session it arrived on (%s) is not "
                    "active; a superseded session's late chunks end here and the "
                    "operation's current stream carries it forward",
                    record.sequence,
                    record.console_log_stream_id,
                    inference_node_id,
                    inference_node_session_id,
                )
                return None
            if (
                record.stream_started
                or record.console_log_stream_id not in self._registry_known_stream_ids
            ):
                await upsert_console_log_stream_started(database_session, record)
                self._registry_known_stream_ids[record.console_log_stream_id] = None
                while (
                    len(self._registry_known_stream_ids)
                    > self._registry_known_stream_ids_limit
                ):
                    self._registry_known_stream_ids.popitem(last=False)
            if record.stream_finished is not None:
                await finish_console_log_stream(database_session, record)
            await database_session.commit()
        # Live delivery first: a viewer watching now is the primary path, and
        # a buffer append that fails after the publish costs the replay window
        # one chunk -- the reverse order cost the live viewer the chunk, which
        # is the path that cannot be recovered by re-subscribing.
        await self._console_log_bus.publish(record)
        await self._console_log_buffer.append(record)
        return record

    async def interrupt_deployment_streams_of_ended_processes(
        self,
        *,
        inference_node_id: uuid.UUID,
        inference_node_snapshot: pb.NodeSnapshot,
    ) -> list[uuid.UUID]:
        """End INTERRUPTED the deployment streams a node process left running when it
        died, from the node's next snapshot, and tell every viewer; answers their ids so
        the caller asks the node for their log files.

        The snapshot names the deployment stream of every replica the living process
        runs (``registry.interrupt_deployment_streams_not_reported`` says why that is
        enough). A snapshot without its observation time decides nothing.
        """
        observed_at = timestamp_to_datetime(inference_node_snapshot.observed_at)
        if observed_at is None:
            return []
        reported = {
            replica.console_log_stream_id
            for replica in inference_node_snapshot.inference_service_replicas
            if replica.console_log_stream_id
        }
        async with self._database_sessions() as database_session:
            interrupted = await interrupt_deployment_streams_not_reported(
                database_session,
                inference_node_id=inference_node_id,
                reported_console_log_stream_ids=reported,
                observed_at=observed_at,
                finished_at=datetime.now(UTC),
            )
            await database_session.commit()
        for console_log_stream_id in interrupted:
            logger.info(
                "Ended deployment console log stream %s of inference node %s as interrupted: "
                "the node's snapshot of %s no longer names it, so the process that wrote it "
                "has ended without finishing it",
                console_log_stream_id,
                inference_node_id,
                observed_at.isoformat(),
            )
            async with self._database_sessions() as database_session:
                state = await read_console_log_stream_state(database_session, console_log_stream_id)
            await self._console_log_bus.publish_stream_state(state)
        return interrupted
