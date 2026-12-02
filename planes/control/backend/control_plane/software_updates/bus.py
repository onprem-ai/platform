"""The software update notification bus between control-plane backend instances.

The notice itself is the notification: the instance holding the node's
management stream publishes it, every instance's listener delivers it to its
local Socket.IO subscribers, and there is one delivery path rather than a
local one and a distributed one that can disagree. Notices are transient --
the durable record of an update is the node's own audit ledger and the
reconnecting ``NodeHello`` -- so unlike the console log chunk there is no
replay window; a browser that joins late sees the next notice and the
Servers page's per-node version, never a stale phase. Redis Pub/Sub is
fire-and-forget and that is fine: a Redis outage logs its complete reason and
pauses the live progress until Redis answers.
"""

import contextlib
import logging
from collections.abc import AsyncIterator
from control_plane.log_expectations import log_expected_exception

from pydantic import ValidationError
from redis.asyncio import Redis
from redis.exceptions import RedisError

from control_plane.config import settings
from control_plane.software_updates.domain import SoftwareUpdateNoticeRecord

logger = logging.getLogger("uvicorn.error")


class SoftwareUpdateBus:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def publish(self, record: SoftwareUpdateNoticeRecord) -> None:
        """Publish one notice to every control-plane backend instance.

        A failed publish never reports success: the complete reason is logged
        and the live progress pauses until Redis answers, while the update
        itself proceeds on the node regardless.
        """
        try:
            await self._redis_client.publish(
                settings.software_update_notifications_channel,
                record.model_dump_json(),
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not publish the %s software update notice for inference "
                "node %s on the notification bus (%s): %s; subscribed browsers "
                "see live update progress pause until Redis answers, while the "
                "update itself proceeds on the inference node",
                record.phase,
                record.inference_node_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def subscribe(self) -> AsyncIterator[SoftwareUpdateNoticeRecord]:
        """Yield every notice the bus carries, forever, for this instance."""
        pubsub = self._redis_client.pubsub()
        # The subscribe sits inside the guard: a subscription that itself
        # fails used to leave the pubsub object alive and unclosed, and every
        # reconnect of the forwarding task paid another one.
        try:
            await pubsub.subscribe(settings.software_update_notifications_channel)
            async for message in pubsub.listen():
                if message["type"] != "message":
                    continue
                try:
                    yield SoftwareUpdateNoticeRecord.model_validate_json(
                        message["data"]
                    )
                except ValidationError as validation_error:
                    log_expected_exception(
                        "Ignoring a software update notification that does not "
                        "validate (%s): %s",
                        type(validation_error).__name__,
                        validation_error,
                    )
        finally:
            # Unsubscribing a channel the failed subscribe never took raises
            # its own error, which must not cost the close beside it.
            with contextlib.suppress(Exception):
                await pubsub.unsubscribe(settings.software_update_notifications_channel)
            with contextlib.suppress(Exception):
                await pubsub.close()


def create_software_update_bus() -> SoftwareUpdateBus:
    return SoftwareUpdateBus(Redis.from_url(settings.redis_url, decode_responses=False))
