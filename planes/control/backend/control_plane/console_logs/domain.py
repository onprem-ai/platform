"""The console log stream's one shape and its bounds.

A console log chunk crosses three boundaries as one Pydantic record: the Redis Pub/Sub
notification every control-plane backend instance delivers to its Socket.IO
subscribers, the Redis Stream entry a reconnecting browser replays from, and the
Socket.IO payload itself. One shape beats three shapes that drift apart
(docs/proposals/console-log-streaming.md).

The bounds here are constants with their rationale, not settings: no operator can act
on them. The node's producer coalesces to the same numbers, and the control plane
enforces them again so a defective or older producer cannot push unbounded bytes
through the live path -- defense in depth, with the cap logged, never silent.
"""

import logging
import uuid
from datetime import datetime

from pydantic import BaseModel, ConfigDict, Field

from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

#: One redacted console log line at its cap. The node's redactor already caps a line at
#: 500 code points; this is the same number enforced at the boundary.
CONSOLE_LOG_LINE_MAXIMUM_CHARACTERS = 500
#: Lines in one coalesced chunk. The producer's own coalescing bound, enforced again
#: here.
CONSOLE_LOG_CHUNK_MAXIMUM_LINES = 64
#: Entries in one console log stream's replay window. Typical chunks are a few hundred
#: bytes, so the window sits well under 1 MiB; the worst case a defective producer can
#: force is bounded by this times the chunk bound, and the archive holds the whole run
#: regardless of what the window dropped.
CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES = 2000
#: How long an active stream's window survives silence. Fifteen minutes is the window
#: the error report rings already standardize; a stream quiet that long is read from
#: its registry row and archive, not from Redis.
CONSOLE_LOG_BUFFER_ACTIVE_TTL_SECONDS = 900
#: A finished stream's window evaporates on this timescale. The terminal state and the
#: archive reference live on the registry row; the only reader after the finish is a
#: browser that reconnects within minutes.
CONSOLE_LOG_BUFFER_FINISHED_TTL_SECONDS = 300
#: One chunk's ``output_source``: a container's name from the deploy profile, or
#: ``engine``. Container names are short; the cap only keeps a defective producer from
#: pushing an unbounded string through every chunk of the live path.
CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS = 128
#: The one source whose stream writes no log file on the node: a followed stream is
#: observation of a log the container engine (or the engine process capture) already
#: keeps, so it is never archived.
CONSOLE_LOG_SOURCE_WITHOUT_ARCHIVE = pb.ConsoleLogSource.Name(
    pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_OUTPUT
)

_CONSOLE_LOG_SOURCE_NAMES = {
    value.number: value.name for value in pb.ConsoleLogSource.DESCRIPTOR.values
}
_CONSOLE_LOG_STREAM_OUTCOME_NAMES = {
    value.number: value.name for value in pb.ConsoleLogStreamOutcome.DESCRIPTOR.values
}


class ConsoleLogChunkRecord(BaseModel):
    """One console log chunk in the one shape that crosses every boundary.

    ``console_log_source`` and ``stream_finished`` carry Protobuf enum names, exactly as
    the phase columns carry theirs; ``stream_finished`` is ``None`` while the stream
    runs. ``occurred_at`` is the management stream envelope's ``sent_at`` -- the node's
    clock -- so a replayed or re-sent chunk keeps when the node wrote it.
    """

    model_config = _STRICT

    console_log_stream_id: uuid.UUID
    inference_node_id: uuid.UUID
    console_log_source: str
    operation_reference: str
    sequence: int = Field(ge=1)
    lines: list[str]
    stream_started: bool
    stream_finished: str | None
    omitted_line_count: int = Field(ge=0)
    # The process the lines came from (a container's name, or ``engine``); empty when
    # the operation runs one process and the node named none.
    output_source: str
    occurred_at: datetime
    cp_backend_instance_id: uuid.UUID


class ConsoleLogStreamState(BaseModel):
    """The registry's answer for one console log stream.

    Emitted on subscribe -- before the replay, so a late viewer knows whether the run
    it opened is finished and where its archive lives -- and again when the archive
    reference lands. ``exists`` false means the registry holds no row for the id: the
    first chunk has not arrived yet (the panel opens before the operation prints
    anything) or the id names a stream this control plane has never seen. Both join
    the room; the first will light up when its first chunk does.
    """

    model_config = _STRICT

    console_log_stream_id: uuid.UUID
    exists: bool
    inference_node_id: uuid.UUID | None = None
    console_log_source: str | None = None
    operation_reference: str | None = None
    # None when no start chunk was ever observed: a row created by the
    # terminal chunk carries the finish's own moment as its ordering
    # placeholder, and answering it as a start would fabricate a zero-duration
    # run. The flag says which happened.
    start_observed: bool = False
    started_at: datetime | None = None
    finished_at: datetime | None = None
    # ConsoleLogStreamOutcome enum name, or None while the stream runs.
    outcome: str | None = None
    final_sequence: int | None = None
    archive_object_key: str | None = None
    archive_byte_size: int | None = None
    archive_sha256: str | None = None
    # Why the finished stream has no archive, in operator words; None while the archive
    # is on its way, once it landed, and for a stream that writes no log file.
    archive_unavailable_reason: str | None = None


def console_log_source_name(value: int) -> str:
    """One ``ConsoleLogSource`` value's name, tolerating a value this control plane
    does not recognize.

    A node newer than this control plane build can report a source it has never seen.
    The chunks are still worth delivering -- an operator is watching them -- so an
    unrecognized value is recorded as unspecified with the number in the warning,
    rather than raised: raising here would take the node's whole management stream down
    over one log chunk.
    """
    name = _CONSOLE_LOG_SOURCE_NAMES.get(value)
    if name is None:
        logger.warning(
            "A console log chunk reported source value %d, which this control plane "
            "does not recognize; recording it as unspecified",
            value,
        )
        return _CONSOLE_LOG_SOURCE_NAMES[pb.CONSOLE_LOG_SOURCE_UNSPECIFIED]
    return name


def console_log_stream_outcome_name(value: int) -> str | None:
    """One ``ConsoleLogStreamOutcome`` value's name, or ``None`` while the stream runs.

    The same tolerance as the source, with one addition: a terminal value this control
    plane does not recognize stays terminal -- recorded as unspecified, not as running
    -- because a stream that finished must finish in the registry and in every
    viewer, whatever vocabulary the finishing node used. The warning carries the
    number so the unrecognized value is distinguishable from a genuinely unspecified
    one.
    """
    name = _CONSOLE_LOG_STREAM_OUTCOME_NAMES.get(value)
    if name is None:
        logger.warning(
            "A console log chunk reported stream outcome value %d, which this control "
            "plane does not recognize; recording the stream as finished with an "
            "unspecified outcome",
            value,
        )
        return _CONSOLE_LOG_STREAM_OUTCOME_NAMES[pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED]
    if value == pb.CONSOLE_LOG_STREAM_OUTCOME_UNSPECIFIED:
        return None
    return name


def console_log_chunk_record_from_protobuf(
    chunk: pb.ConsoleLogChunk,
    *,
    occurred_at: datetime,
    cp_backend_instance_id: uuid.UUID,
) -> ConsoleLogChunkRecord:
    """One ``ConsoleLogChunk`` as the one record shape, with the bounds enforced.

    The node's producer already caps lines and chunk size to the same numbers, so a
    line or chunk that is capped here is a defective or older producer's work; the cap
    keeps the live path bounded and the warning names the stream, the sequence, and
    how much was capped -- complete reason, never a silent trim.
    """
    capped_lines = 0
    capped_characters = 0
    lines: list[str] = []
    for line in chunk.lines[: CONSOLE_LOG_CHUNK_MAXIMUM_LINES]:
        if len(line) > CONSOLE_LOG_LINE_MAXIMUM_CHARACTERS:
            capped_characters += len(line) - CONSOLE_LOG_LINE_MAXIMUM_CHARACTERS
            line = line[: CONSOLE_LOG_LINE_MAXIMUM_CHARACTERS]
        lines.append(line)
    if len(chunk.lines) > CONSOLE_LOG_CHUNK_MAXIMUM_LINES:
        capped_lines = len(chunk.lines) - CONSOLE_LOG_CHUNK_MAXIMUM_LINES
    output_source = chunk.output_source
    if len(output_source) > CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS:
        capped_characters += len(output_source) - CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS
        output_source = output_source[:CONSOLE_LOG_OUTPUT_SOURCE_MAXIMUM_CHARACTERS]
    if capped_lines or capped_characters:
        logger.warning(
            "Capped console log chunk %d of stream %s from inference node %s to the "
            "control plane's bounds: %d lines and %d characters beyond the cap were "
            "not delivered live; the producer's own bounds should have capped them, "
            "and the archive on the node holds the node's own full text",
            chunk.sequence,
            chunk.console_log_stream_id,
            chunk.inference_node_id,
            capped_lines,
            capped_characters,
        )
    try:
        console_log_stream_id = uuid.UUID(chunk.console_log_stream_id)
        inference_node_id = uuid.UUID(chunk.inference_node_id)
    except ValueError as value_error:
        # The complete reason, with the unreadable values in it, so the error report
        # the payload guard writes names exactly what the node sent.
        raise ValueError(
            f"A console log chunk (sequence {chunk.sequence}) named an unreadable id: "
            f"console_log_stream_id {chunk.console_log_stream_id!r} or "
            f"inference_node_id {chunk.inference_node_id!r} "
            f"({type(value_error).__name__}): {value_error}"
        ) from value_error
    return ConsoleLogChunkRecord(
        console_log_stream_id=console_log_stream_id,
        inference_node_id=inference_node_id,
        console_log_source=console_log_source_name(chunk.console_log_source),
        operation_reference=chunk.operation_reference[:255],
        sequence=chunk.sequence,
        lines=lines,
        stream_started=chunk.stream_started,
        stream_finished=console_log_stream_outcome_name(chunk.stream_finished),
        omitted_line_count=chunk.omitted_line_count,
        output_source=output_source,
        occurred_at=occurred_at,
        cp_backend_instance_id=cp_backend_instance_id,
    )
