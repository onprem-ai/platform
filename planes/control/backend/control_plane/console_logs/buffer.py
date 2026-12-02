"""The console log replay window: one Redis Stream per console log stream.

Appends come from the control-plane backend instance holding the node's management
stream; reads come from any instance serving a (re)subscribing browser. An entry is
the chunk record as JSON under one field, and the entry id is ``0-<sequence>`` so
replay is a ranged read from an exact cursor. An at-least-once re-send after a
management-stream redial is absorbed rather than duplicated: Redis refuses an XADD
whose id is not strictly greater than the stream's last id (it has no identical-
payload no-op), and the refusal is answered by reading that exact id back -- present
means the window already holds this chunk, so the re-send costs one read and the
entry stays single.

Redis here is a cache and nothing else (the ``observed_progress`` pattern): the
registry row in PostgreSQL is the record, the archive is the whole run, and a failed
append or read logs its complete reason and degrades -- a failed append never reports
success and the live path continues without the window; a failed read returns no
backfill and the live chunks keep arriving.
"""

import logging
import uuid
from control_plane.log_expectations import log_expected_exception

from pydantic import ValidationError
from redis.asyncio import Redis
from redis.exceptions import RedisError

from control_plane.config import settings
from control_plane.console_logs.domain import (
    CONSOLE_LOG_BUFFER_ACTIVE_TTL_SECONDS,
    CONSOLE_LOG_BUFFER_FINISHED_TTL_SECONDS,
    CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES,
    ConsoleLogChunkRecord,
)

logger = logging.getLogger("uvicorn.error")

#: Where the replay windows live. The pattern names the concept and the entity, as the
#: observed-progress keys do.
CONSOLE_LOG_BUFFER_KEY_PREFIX = "onprem_ai:console_log_buffer"


def console_log_buffer_key(console_log_stream_id: uuid.UUID) -> str:
    return f"{CONSOLE_LOG_BUFFER_KEY_PREFIX}:{console_log_stream_id}"


class ConsoleLogBuffer:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def append(self, record: ConsoleLogChunkRecord) -> None:
        """Append one chunk, trim to the window, and refresh the TTL in one exchange.

        One transactional pipeline, so a crash between commands can never leave the
        key untrimmed or without its TTL -- the same one-exchange rationale as the
        observed-progress cache. A finished stream gets the shorter TTL: its only
        future reader is a browser that reconnects within minutes, and the registry
        row plus the archive answer for everything after that.
        """
        key = console_log_buffer_key(record.console_log_stream_id)
        entry_id = f"0-{record.sequence}"
        ttl_seconds = (
            CONSOLE_LOG_BUFFER_ACTIVE_TTL_SECONDS
            if record.stream_finished is None
            else CONSOLE_LOG_BUFFER_FINISHED_TTL_SECONDS
        )
        try:
            async with self._redis_client.pipeline(transaction=True) as pipeline:
                pipeline.xadd(
                    key,
                    {"chunk": record.model_dump_json()},
                    id=entry_id,
                )
                pipeline.xtrim(key, maxlen=CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES, approximate=False)
                pipeline.expire(key, ttl_seconds)
                await pipeline.execute()
        except RedisError as redis_error:
            # The redial re-send: the id is one the window already holds, and
            # Redis refuses it for not being greater than the stream's last
            # id. Reading the exact id back settles it -- present means the
            # duplicate, absorbed; absent means a real failure, logged below.
            if await self._entry_is_already_present(key, entry_id):
                logger.debug(
                    "Console log chunk %d of stream %s was already in the replay "
                    "window: the redial re-send is absorbed",
                    record.sequence,
                    record.console_log_stream_id,
                )
                return
            log_expected_exception(
                "Could not append console log chunk %d of stream %s to the replay "
                "window (%s): %s; the live delivery and the registry row are "
                "unaffected, and a reconnecting browser sees the window from the "
                "next appended chunk until Redis answers",
                record.sequence,
                record.console_log_stream_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def _entry_is_already_present(self, key: str, entry_id: str) -> bool:
        """Whether the window already holds this exact entry id.

        A cache answer for a cache question: a failed check answers False so
        the caller reports the original failure, never a guessed duplicate.
        """
        try:
            entries = await self._redis_client.xrange(key, min=entry_id, max=entry_id)
        except RedisError:
            return False
        return len(entries) > 0

    async def read_from(
        self,
        console_log_stream_id: uuid.UUID,
        *,
        after_sequence: int = 0,
    ) -> list[ConsoleLogChunkRecord]:
        """Every chunk after ``after_sequence``, oldest first.

        The read starts at ``0-<after_sequence + 1>``: entry ids are exactly the
        sequences, so the range begins at the first chunk the caller has not seen,
        whether or not earlier entries have already been trimmed. An entry that cannot
        be decoded or validated is logged with its complete reason and skipped -- one
        defective entry must not cost the viewer the rest of the window.
        """
        key = console_log_buffer_key(console_log_stream_id)
        try:
            entries = await self._redis_client.xrange(
                key, min=f"0-{after_sequence + 1}", max="+"
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not read the console log replay window of stream %s from "
                "sequence %d (%s): %s; the live chunks keep arriving and the window "
                "returns with them once Redis answers",
                console_log_stream_id,
                after_sequence,
                type(redis_error).__name__,
                redis_error,
            )
            return []
        records: list[ConsoleLogChunkRecord] = []
        for entry_id, fields in entries:
            raw = fields.get(b"chunk")
            if raw is None:
                log_expected_exception(
                    "Ignoring a console log replay window entry of stream %s with no "
                    "chunk field (entry id %r)",
                    console_log_stream_id,
                    entry_id,
                )
                continue
            if isinstance(raw, bytes):
                raw = raw.decode("utf-8", errors="replace")
            try:
                records.append(ConsoleLogChunkRecord.model_validate_json(raw))
            except ValidationError as validation_error:
                log_expected_exception(
                    "Ignoring an unreadable console log replay window entry of stream "
                    "%s (entry id %r) (%s): %s",
                    console_log_stream_id,
                    entry_id,
                    type(validation_error).__name__,
                    validation_error,
                )
        return records

    async def close(self) -> None:
        await self._redis_client.aclose()


def create_console_log_buffer() -> ConsoleLogBuffer:
    return ConsoleLogBuffer(Redis.from_url(settings.redis_url, decode_responses=False))
