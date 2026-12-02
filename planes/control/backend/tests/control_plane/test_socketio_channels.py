from control_plane.socketio_server import (
    DOCKER_CONTAINER_VERIFICATION_CHANNEL,
    INFERENCE_NODE_INVENTORY_CHANNEL,
    INFERENCE_SERVICE_INVENTORY_CHANNEL,
    MODEL_ARTIFACT_INVENTORY_CHANNEL,
    SUPPORTED_CHANNELS,
)
import pytest

from control_plane import socketio_server as socketio_module


def test_realtime_inference_node_channels_share_the_unified_socketio_server() -> None:
    assert INFERENCE_NODE_INVENTORY_CHANNEL in SUPPORTED_CHANNELS
    assert DOCKER_CONTAINER_VERIFICATION_CHANNEL in SUPPORTED_CHANNELS
    assert MODEL_ARTIFACT_INVENTORY_CHANNEL == "model_artifact_inventory"
    assert MODEL_ARTIFACT_INVENTORY_CHANNEL in SUPPORTED_CHANNELS
    assert INFERENCE_SERVICE_INVENTORY_CHANNEL == "inference_service_inventory"
    assert INFERENCE_SERVICE_INVENTORY_CHANNEL in SUPPORTED_CHANNELS


def test_model_weight_inventory_channel_has_no_alias() -> None:
    assert "model_weight_inventory" not in SUPPORTED_CHANNELS
    assert not hasattr(socketio_module, "MODEL_WEIGHT_INVENTORY_CHANNEL")


@pytest.mark.asyncio
async def test_a_catalog_inventory_update_reaches_the_room_not_every_client(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """One operator's catalog import is one operator's update.

    The announce is scoped to the room -- the set of clients that subscribed
    to the model catalog channel -- the same scoping every periodic
    broadcaster carries; an unscoped emit is a broadcast that hands every
    connected browser the inventory it never asked for.
    """
    from unittest.mock import AsyncMock

    catalog_views = [{"model_catalog_id": "catalog-1"}]
    monkeypatch.setattr(
        socketio_module, "_build_model_catalog_inventory", AsyncMock(return_value=catalog_views)
    )
    emit = AsyncMock()
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)

    await socketio_module.announce_model_catalog_inventory()

    emit.assert_awaited_once_with(
        socketio_module.MODEL_CATALOG_INVENTORY_CHANNEL,
        {"model_catalogs": catalog_views},
        room=socketio_module.MODEL_CATALOG_INVENTORY_CHANNEL,
    )
