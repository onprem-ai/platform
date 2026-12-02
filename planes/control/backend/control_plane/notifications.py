"""Redis Pub/Sub notification bus between control-plane backend instances.

Redis is an internal, non-authoritative notification bus only. PostgreSQL remains
authoritative; every consumer re-reads state from PostgreSQL before acting.

Event types published with ``publish_inference_node_state_changed``:

- ``inference_node.session_started`` / ``inference_node.session_ended``
- ``inference_node.snapshot_updated``
- ``inference_node.metrics_connection_changed``
- ``inference_node.inference_gateway_connection_changed``,
  ``inference_node.management_connection_changed``,
  ``inference_node.file_transfers_connection_changed``: the node reported one
  ``ConnectionStatus`` of that kind
- ``inference_node.desired_state_changed`` (the node reported a DesiredStateResult)
- ``inference_node.administrative_state_changed``
- ``inference_node.nickname_changed``: an operator gave the node a nickname or removed it
- ``inference_node.transfer_progress`` (the node reported one TransferProgress event)
- ``inference_node.inference_service_replica_progress`` (the node reported one
  ``InferenceServiceReplicaStatus``)
- ``inference_node.desired_state_revision_created``: a mutation to a node's desired
  state (model weight requested, removed, or retried) was committed. The instance
  holding that node's management stream builds and pushes the new ``DesiredState``.
  Publishers include their ``cp_backend_instance_id`` so an instance that already
  pushed locally can skip its own echo.
- ``inference_node.console_log_follow_changed``: a console log follow of the node was
  opened, renewed, or stopped; ``console_log_stream_id`` names it. The instance holding
  the node's management stream re-reads the ``console_log_follows`` row and sends the
  node the follow request or the stop.

Published with ``publish_alert_notifications_config_changed``:

- ``alert_notifications.config_changed``: an operator stored a change of the alert
  notification configuration, templates or secrets. It names no inference node and
  carries no content. Every instance whose machine runs Alertmanager re-reads the rows
  from PostgreSQL, writes the final configuration and reloads Alertmanager
  (``control_plane.alertmanager_delivery``).
"""

import json
import logging
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime

from pydantic import BaseModel, ConfigDict, ValidationError
from redis.asyncio import Redis
from redis.exceptions import RedisError

from control_plane.config import settings
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED = "inference_node.desired_state_revision_created"
INFERENCE_NODE_TRANSFER_PROGRESS = "inference_node.transfer_progress"
INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED = "inference_node.console_log_follow_changed"
INFERENCE_NODE_INFERENCE_SERVICE_REPLICA_PROGRESS = (
    "inference_node.inference_service_replica_progress"
)
ALERT_NOTIFICATIONS_CONFIG_CHANGED = "alert_notifications.config_changed"


class InferenceNodeStateChangedNotification(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    event_type: str
    # None only for an event about no inference node (``alert_notifications.*``).
    inference_node_id: uuid.UUID | None
    cp_backend_instance_id: uuid.UUID
    observed_state_revision: int | None
    desired_state_revision: int | None
    published_at: datetime
    # The console log follow a ``console_log_follow_changed`` notification is about;
    # None for every other event type.
    console_log_stream_id: uuid.UUID | None = None


class ControlPlaneNotificationBus:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def publish_inference_node_state_changed(
        self,
        event_type: str,
        inference_node_id: uuid.UUID,
        observed_state_revision: int | None = None,
        desired_state_revision: int | None = None,
        console_log_stream_id: uuid.UUID | None = None,
    ) -> None:
        notification = InferenceNodeStateChangedNotification(
            event_type=event_type,
            inference_node_id=inference_node_id,
            cp_backend_instance_id=settings.cp_backend_instance_id,
            observed_state_revision=observed_state_revision,
            desired_state_revision=desired_state_revision,
            published_at=datetime.now(UTC),
            console_log_stream_id=console_log_stream_id,
        )
        try:
            await self._redis_client.publish(
                settings.inference_node_notifications_channel,
                notification.model_dump_json(),
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not publish inference-node invalidation notification: "
                "event_type=%s inference_node_id=%s error=%s: %s",
                event_type,
                inference_node_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def publish_alert_notifications_config_changed(self) -> None:
        """Tell every instance that the stored alert notification configuration changed.

        A failed publish logs its complete reason; the instances that write the file
        apply the change at their next start, and the applied state says it is not
        applied until then.
        """
        notification = InferenceNodeStateChangedNotification(
            event_type=ALERT_NOTIFICATIONS_CONFIG_CHANGED,
            inference_node_id=None,
            cp_backend_instance_id=settings.cp_backend_instance_id,
            observed_state_revision=None,
            desired_state_revision=None,
            published_at=datetime.now(UTC),
        )
        try:
            await self._redis_client.publish(
                settings.inference_node_notifications_channel,
                notification.model_dump_json(),
            )
        except RedisError as redis_error:
            log_expected_exception(
                "Could not announce the stored alert notification configuration to the "
                "other control-plane backend instances (%s): %s; the instances that write "
                "it apply it at their next start",
                type(redis_error).__name__,
                redis_error,
            )

    async def subscribe_to_inference_node_state_changes(
        self,
    ) -> AsyncIterator[InferenceNodeStateChangedNotification]:
        """Yield validated notifications; malformed payloads are logged and skipped."""
        redis_pubsub = self._redis_client.pubsub()
        await redis_pubsub.subscribe(settings.inference_node_notifications_channel)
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
                    notification_data = notification_data.decode("utf-8", errors="replace")
                try:
                    yield InferenceNodeStateChangedNotification.model_validate_json(
                        notification_data
                    )
                except (ValidationError, json.JSONDecodeError) as validation_error:
                    log_expected_exception(
                        "Ignoring malformed inference-node notification on channel %s: "
                        "%s: %s; payload=%r",
                        settings.inference_node_notifications_channel,
                        type(validation_error).__name__,
                        validation_error,
                        notification_data[:2048],
                    )
        finally:
            await redis_pubsub.unsubscribe(settings.inference_node_notifications_channel)
            await redis_pubsub.aclose()

    async def close(self) -> None:
        await self._redis_client.aclose()


def create_control_plane_notification_bus() -> ControlPlaneNotificationBus:
    redis_client = Redis.from_url(settings.redis_url, decode_responses=False)
    return ControlPlaneNotificationBus(redis_client)
