"""The console log notification bus between control-plane backend instances.

The chunk itself is the notification: the instance holding the node's management
stream publishes it, every instance's listener delivers it to its local Socket.IO
subscribers, and no instance reads the replay buffer on the live path. Carrying the
payload rather than a pointer keeps delivery at pub/sub speed -- the buffer stays cold
while nobody joins, and a browser that was not subscribed when a chunk arrived replays
from the buffer, not from the bus.

Redis Pub/Sub is fire-and-forget, and that is fine: the buffer holds the window for a
reconnecting viewer, the registry row holds the record, and a Redis outage logs its
complete reason and pauses the live view until Redis answers.

The bus carries two notifications, as one discriminated envelope: a chunk, and a
stream's new registry state (its archive landed, or why it will not). The envelope is
the bus's own wire shape; publishers hand over, and subscribers receive, the chunk
record and the stream state themselves -- the same shapes the buffer and Socket.IO
carry.
"""

import logging
from collections.abc import AsyncIterator
from typing import Annotated, Literal

from pydantic import BaseModel, ConfigDict, Field, TypeAdapter, ValidationError
from redis.asyncio import Redis
from redis.exceptions import RedisError

from control_plane.config import settings
from control_plane.console_logs.domain import ConsoleLogChunkRecord, ConsoleLogStreamState

from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)


class ConsoleLogChunkNotification(BaseModel):
    model_config = _STRICT

    console_log_notification_kind: Literal["console_log_chunk"] = "console_log_chunk"
    console_log_chunk: ConsoleLogChunkRecord


class ConsoleLogStreamStateNotification(BaseModel):
    model_config = _STRICT

    console_log_notification_kind: Literal["console_log_stream_state"] = (
        "console_log_stream_state"
    )
    console_log_stream_state: ConsoleLogStreamState


ConsoleLogNotification = Annotated[
    ConsoleLogChunkNotification | ConsoleLogStreamStateNotification,
    Field(discriminator="console_log_notification_kind"),
]
_CONSOLE_LOG_NOTIFICATION = TypeAdapter(ConsoleLogNotification)


class ConsoleLogBus:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def publish(self, record: ConsoleLogChunkRecord) -> None:
        """Publish one chunk to every control-plane backend instance.

        A failed publish never reports success: the complete reason is logged and the
        live view pauses until Redis answers, while the registry row and the replay
        window's append -- a separate exchange -- are unaffected wherever they
        succeeded.
        """
        try:
            await self._redis_client.publish(
                settings.console_log_notifications_channel,
                ConsoleLogChunkNotification(console_log_chunk=record).model_dump_json(),
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not publish console log chunk %d of stream %s on the "
                "notification bus (%s): %s; subscribed browsers see the live view "
                "pause until Redis answers, and the replay window and registry row "
                "keep what they already hold",
                record.sequence,
                record.console_log_stream_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def publish_stream_state(self, state: ConsoleLogStreamState) -> None:
        """Tell every control-plane backend instance a stream's registry state changed.

        A failed publish logs the complete reason; the registry row already holds the
        new state, and a viewer who opens the stream again reads it from there.
        """
        try:
            await self._redis_client.publish(
                settings.console_log_notifications_channel,
                ConsoleLogStreamStateNotification(
                    console_log_stream_state=state
                ).model_dump_json(),
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not publish the new state of console log stream %s on the "
                "notification bus (%s): %s; subscribed browsers learn it when they open "
                "the console log again, from the registry row that already holds it",
                state.console_log_stream_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def subscribe(
        self,
    ) -> AsyncIterator[ConsoleLogChunkRecord | ConsoleLogStreamState]:
        """Yield validated chunks and stream states; malformed payloads are logged and
        skipped.

        The caller owns reconnection: this generator ends when the subscription ends,
        and the lifespan task that iterates it resubscribes with backoff, exactly as
        the desired-state forwarder does.
        """
        redis_pubsub = self._redis_client.pubsub()
        await redis_pubsub.subscribe(settings.console_log_notifications_channel)
        try:
            while True:
                redis_message = await redis_pubsub.get_message(
                    ignore_subscribe_messages=True,
                    timeout=15.0,
                )
                if redis_message is None:
                    continue
                notification_data = redis_message["data"]
                if isinstance(notification_data, bytes):
                    notification_data = notification_data.decode(
                        "utf-8", errors="replace"
                    )
                try:
                    notification = _CONSOLE_LOG_NOTIFICATION.validate_json(
                        notification_data
                    )
                except ValidationError as validation_error:
                    log_expected_exception(
                        "Ignoring malformed console log notification on channel %s "
                        "(%s): %s; payload=%r",
                        settings.console_log_notifications_channel,
                        type(validation_error).__name__,
                        validation_error,
                        notification_data[:2048],
                    )
                    continue
                if isinstance(notification, ConsoleLogChunkNotification):
                    yield notification.console_log_chunk
                else:
                    yield notification.console_log_stream_state
        finally:
            await redis_pubsub.unsubscribe(settings.console_log_notifications_channel)
            await redis_pubsub.aclose()

    async def close(self) -> None:
        await self._redis_client.aclose()


def create_console_log_bus() -> ConsoleLogBus:
    return ConsoleLogBus(Redis.from_url(settings.redis_url, decode_responses=False))
