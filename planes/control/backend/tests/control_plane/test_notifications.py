import json
import uuid
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest
from pydantic import ValidationError

from control_plane.config import settings
from control_plane.notifications import (
    INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
    ControlPlaneNotificationBus,
    InferenceNodeStateChangedNotification,
)


def test_notification_round_trips_with_publisher_instance_id() -> None:
    notification = InferenceNodeStateChangedNotification(
        event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
        inference_node_id=uuid.uuid4(),
        cp_backend_instance_id=uuid.uuid4(),
        observed_state_revision=None,
        desired_state_revision=3,
        published_at=datetime.now(UTC),
    )
    restored = InferenceNodeStateChangedNotification.model_validate_json(
        notification.model_dump_json()
    )
    assert restored == notification
    with pytest.raises(ValidationError):
        InferenceNodeStateChangedNotification.model_validate_json(
            json.dumps({"event_type": "x", "inference_node_id": str(uuid.uuid4())})
        )


@pytest.mark.asyncio
async def test_publish_includes_this_instance_as_publisher() -> None:
    redis_client = AsyncMock()
    bus = ControlPlaneNotificationBus(redis_client)
    inference_node_id = uuid.uuid4()
    await bus.publish_inference_node_state_changed(
        event_type=INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED,
        inference_node_id=inference_node_id,
    )
    channel, payload = redis_client.publish.await_args.args
    assert channel == settings.inference_node_notifications_channel
    published = InferenceNodeStateChangedNotification.model_validate_json(payload)
    assert published.cp_backend_instance_id == settings.cp_backend_instance_id
    assert published.inference_node_id == inference_node_id
    assert published.event_type == INFERENCE_NODE_DESIRED_STATE_REVISION_CREATED
