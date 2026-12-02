"""Every database operation on ``console_log_streams``.

One module owns the table so the ingester, the socket channel, and the archive flow
cannot drift apart. Each function takes the caller's ``AsyncSession`` and never
commits: the caller owns the transaction, exactly as ``error_reports/store`` does.

The row is lean and durable -- identity, source, timestamps, outcome, final sequence,
archive reference. The chunk text itself never enters PostgreSQL: it lives minutes in
the replay buffer and forever in the archive, and the registry row is the record an
operator still needs after a restart.
"""

import uuid
from datetime import datetime

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy import update as sa_update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.atomicity import insert_if_absent

from control_plane.console_logs.domain import ConsoleLogChunkRecord, ConsoleLogStreamState
from control_plane.models import ConsoleLogStreamRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The source of a replica's deployment stream, as the registry row stores it.
DEPLOYMENT_SOURCE = pb.ConsoleLogSource.Name(
    pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT
)
#: The outcome of a stream that could not finish, as the registry row stores it.
INTERRUPTED_OUTCOME = pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED)


async def upsert_console_log_stream_started(
    database_session: AsyncSession,
    record: ConsoleLogChunkRecord,
) -> None:
    """Create the stream's registry row on the first chunk the control plane sees.

    Called for whatever chunk arrives first -- ``stream_started`` normally, a later
    chunk when this control plane came up mid-run and the node's send window had
    already dropped the start -- so a row exists for every stream the control plane
    has ever ingested a chunk from. Idempotent by primary key, and atomic by
    construction: one ``INSERT ... ON CONFLICT DO NOTHING``, so a re-sent first
    chunk after a management-stream redial is harmless, and so are two first
    chunks racing on two backend instances -- the read-then-add this replaced
    let both pass the read, and one chunk's whole ingest died on the primary
    key instead.
    """
    await insert_if_absent(
        database_session,
        ConsoleLogStreamRow,
        {
            "console_log_stream_id": str(record.console_log_stream_id),
            "inference_node_id": record.inference_node_id,
            "console_log_source": record.console_log_source,
            "operation_reference": record.operation_reference,
            "started_at": record.occurred_at,
            "start_observed": True,
        },
    )


async def finish_console_log_stream(
    database_session: AsyncSession,
    record: ConsoleLogChunkRecord,
) -> None:
    """Record a stream's finish from its terminal chunk.

    Idempotent: a terminal chunk re-sent after a management-stream redial writes the
    same outcome, finished-at, and final sequence again. A terminal chunk for a stream
    whose start this control plane never saw still creates the row, finished -- the
    registry records the run even when only its last word arrived.
    """
    # The row exists before the finish fields are written, atomically: the
    # creation is one upsert, and the finish is one primary-keyed update, so
    # a terminal chunk racing the stream's own first chunk (two backend
    # instances, one ingest each) cannot lose either write.
    await insert_if_absent(
        database_session,
        ConsoleLogStreamRow,
        {
            "console_log_stream_id": str(record.console_log_stream_id),
            "inference_node_id": record.inference_node_id,
            "console_log_source": record.console_log_source,
            "operation_reference": record.operation_reference,
            "started_at": record.occurred_at,
        },
    )
    await database_session.execute(
        sa_update(ConsoleLogStreamRow)
        .where(ConsoleLogStreamRow.console_log_stream_id == str(record.console_log_stream_id))
        .values(
            outcome=record.stream_finished,
            finished_at=record.occurred_at,
            final_sequence=record.sequence,
        )
    )


async def interrupt_deployment_streams_not_reported(
    database_session: AsyncSession,
    *,
    inference_node_id: uuid.UUID,
    reported_console_log_stream_ids: set[str],
    observed_at: datetime,
    finished_at: datetime,
) -> list[uuid.UUID]:
    """End INTERRUPTED every running deployment stream of the node that its snapshot no
    longer names, and answer their ids.

    A node process names the deployment stream of every replica it runs in each
    snapshot (``InferenceServiceReplicaStatus.console_log_stream_id``: the current or
    most recent run's), from before the stream's first chunk is sent. A running stream
    that started before the snapshot was observed and that the snapshot does not name
    belongs to no living process: the process that ran it died (killed, out of memory,
    a crash) before it could send the terminal chunk, and nothing will ever finish it.
    Both times are the node's own clock (the chunk's and the snapshot's), so no clock
    difference between the planes matters. A real terminal chunk that still arrives
    later finishes the stream again with its own outcome.
    """
    rows = (
        (
            await database_session.execute(
                select(ConsoleLogStreamRow).where(
                    ConsoleLogStreamRow.inference_node_id == inference_node_id,
                    ConsoleLogStreamRow.console_log_source == DEPLOYMENT_SOURCE,
                    ConsoleLogStreamRow.finished_at.is_(None),
                    ConsoleLogStreamRow.started_at < observed_at,
                )
            )
        )
        .scalars()
        .all()
    )
    interrupted = [
        row.console_log_stream_id
        for row in rows
        if row.console_log_stream_id not in reported_console_log_stream_ids
    ]
    if not interrupted:
        return []
    await database_session.execute(
        sa_update(ConsoleLogStreamRow)
        .where(
            ConsoleLogStreamRow.console_log_stream_id.in_(interrupted),
            ConsoleLogStreamRow.finished_at.is_(None),
        )
        .values(outcome=INTERRUPTED_OUTCOME, finished_at=finished_at)
    )
    return [uuid.UUID(console_log_stream_id) for console_log_stream_id in interrupted]


async def read_console_log_stream_state(
    database_session: AsyncSession,
    console_log_stream_id: uuid.UUID,
) -> ConsoleLogStreamState:
    """The registry's answer for one console log stream id.

    ``exists`` false is not an error: the first chunk may still be in flight (the panel
    opens before the operation prints anything), and the id may name a stream this
    control plane has never seen. The caller decides which, from what it knows about
    the operation it is watching.
    """
    row = await database_session.get(
        ConsoleLogStreamRow, str(console_log_stream_id)
    )
    if row is None:
        return ConsoleLogStreamState(
            console_log_stream_id=console_log_stream_id,
            exists=False,
        )
    return ConsoleLogStreamState(
        console_log_stream_id=console_log_stream_id,
        exists=True,
        start_observed=row.start_observed,
        inference_node_id=row.inference_node_id,
        console_log_source=row.console_log_source,
        operation_reference=row.operation_reference,
        started_at=row.started_at if row.start_observed else None,
        finished_at=row.finished_at,
        outcome=row.outcome,
        final_sequence=row.final_sequence,
        archive_object_key=row.archive_object_key,
        archive_byte_size=row.archive_byte_size,
        archive_sha256=row.archive_sha256,
        archive_unavailable_reason=row.archive_unavailable_reason,
    )


class ConsoleLogArchiveReference(BaseModel):
    """Where one console log stream's archive is, or why it is not."""

    model_config = ConfigDict(extra="forbid", strict=True)

    console_log_stream_id: uuid.UUID
    archive_object_key: str | None
    archive_byte_size: int | None
    archive_sha256: str | None
    archive_unavailable_reason: str | None


async def read_console_log_archive_reference(
    database_session: AsyncSession,
    console_log_stream_id: uuid.UUID,
) -> ConsoleLogArchiveReference | None:
    """The stream's archive reference, or ``None`` when the registry holds no row."""
    row = await database_session.get(ConsoleLogStreamRow, str(console_log_stream_id))
    if row is None:
        return None
    return ConsoleLogArchiveReference(
        console_log_stream_id=console_log_stream_id,
        archive_object_key=row.archive_object_key,
        archive_byte_size=row.archive_byte_size,
        archive_sha256=row.archive_sha256,
        archive_unavailable_reason=row.archive_unavailable_reason,
    )


async def record_console_log_archive(
    database_session: AsyncSession,
    console_log_stream_id: uuid.UUID,
    *,
    archive_object_key: str,
    archive_byte_size: int,
    archive_sha256: str,
) -> None:
    """Point the stream's row at its stored archive; any earlier reason is cleared."""
    await database_session.execute(
        sa_update(ConsoleLogStreamRow)
        .where(ConsoleLogStreamRow.console_log_stream_id == str(console_log_stream_id))
        .values(
            archive_object_key=archive_object_key,
            archive_byte_size=archive_byte_size,
            archive_sha256=archive_sha256,
            archive_unavailable_reason=None,
        )
    )


async def mark_console_log_archive_unavailable(
    database_session: AsyncSession,
    console_log_stream_id: uuid.UUID,
    *,
    reason: str,
) -> None:
    """The stream has no archive, and this is why, in operator words.

    Clears any archive reference, so retention removing an archive and an archive that
    never arrived read the same way: no reference, one reason.
    """
    await database_session.execute(
        sa_update(ConsoleLogStreamRow)
        .where(ConsoleLogStreamRow.console_log_stream_id == str(console_log_stream_id))
        .values(
            archive_object_key=None,
            archive_byte_size=None,
            archive_sha256=None,
            archive_unavailable_reason=reason,
        )
    )


async def console_log_archives_beyond_newest(
    database_session: AsyncSession,
    *,
    keep: int,
) -> list[tuple[uuid.UUID, str]]:
    """``(console_log_stream_id, archive_object_key)`` of every archived stream older
    than the newest ``keep``, oldest first. The age is the stream's finish, the start
    when no finish was recorded."""
    rows = (
        await database_session.execute(
            select(
                ConsoleLogStreamRow.console_log_stream_id,
                ConsoleLogStreamRow.archive_object_key,
            )
            .where(ConsoleLogStreamRow.archive_object_key.is_not(None))
            .order_by(
                ConsoleLogStreamRow.finished_at.desc().nulls_last(),
                ConsoleLogStreamRow.started_at.desc(),
                ConsoleLogStreamRow.console_log_stream_id.desc(),
            )
            .offset(keep)
        )
    ).tuples().all()
    return [
        (uuid.UUID(console_log_stream_id), archive_object_key)
        for console_log_stream_id, archive_object_key in reversed(rows)
        if archive_object_key is not None
    ]
