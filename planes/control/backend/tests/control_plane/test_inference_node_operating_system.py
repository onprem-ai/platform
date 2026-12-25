"""An inference node's operating system, kernel, and CPU architecture in the node list.

The node reports them in its hardware inventory (``OperatingSystemIdentity``), and the
list answers them under ``hardware_inventory.operating_system`` -- one home for the
fact, no second copy beside it. A fact the node could not read is None, never a
placeholder, and MCP answers exactly what the route answers.
"""

import json
import uuid
from datetime import UTC, datetime

from fastapi import status
from google.protobuf.timestamp_pb2 import Timestamp

import control_plane.database as database_module
from control_plane.hardware_inventory import node_hardware_inventory_from_protobuf
from control_plane.inference_nodes import read_inference_nodes
from control_plane.models import InferenceNodeRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _create_control_plane_api_key,
    _mcp_client,
    _text_of,
    harness,
)


def _inventory(operating_system: pb.OperatingSystemIdentity) -> pb.NodeHardwareInventory:
    observed_at = Timestamp()
    observed_at.FromDatetime(datetime(2026, 10, 7, 10, tzinfo=UTC))
    return pb.NodeHardwareInventory(
        schema_version=1, observed_at=observed_at, operating_system=operating_system
    )


_REPORTED = pb.OperatingSystemIdentity(
    id="linux",
    name="Ubuntu",
    version="24.04",
    architecture="arm64",
    kernel_name="Linux",
    kernel_version="6.17.0-35-generic",
)


async def _store_inventory(sessions, inference_node_id: uuid.UUID, inventory) -> None:
    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        assert inference_node is not None
        inference_node.hardware_inventory = (
            None
            if inventory is None
            else node_hardware_inventory_from_protobuf(inventory).model_dump(mode="json")
        )
        await session.commit()


async def test_the_list_answers_the_reported_operating_system(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "os.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    await _store_inventory(sessions, inference_node_id, _inventory(_REPORTED))

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.hardware_inventory is not None
    operating_system = listed.hardware_inventory.operating_system
    assert operating_system.name == "Ubuntu"
    assert operating_system.version == "24.04"
    assert operating_system.kernel_name == "Linux"
    assert operating_system.kernel_version == "6.17.0-35-generic"
    assert operating_system.architecture == "arm64"
    await engine.dispose()


async def test_an_unread_fact_is_none_never_a_placeholder(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "absent.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    # No inventory reported yet: the whole inventory is None.
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.hardware_inventory is None

    # An inventory whose operating system facts the node could not read.
    await _store_inventory(sessions, inference_node_id, _inventory(pb.OperatingSystemIdentity()))
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.hardware_inventory is not None
    answered = listed.hardware_inventory.operating_system.model_dump(mode="json")
    for fact in ("name", "version", "kernel_name", "kernel_version", "architecture"):
        assert answered[fact] is None, fact
    await engine.dispose()


async def test_mcp_answers_the_operating_system_the_route_answers(harness) -> None:  # noqa: F811
    main, browser = harness
    inference_node_id = uuid.uuid4()
    absent_inference_node_id = uuid.uuid4()
    sessions = database_module.session_factory
    await add_connected_inference_node(sessions, inference_node_id, display_name="arm-node")
    await add_connected_inference_node(
        sessions, absent_inference_node_id, display_name="silent-node"
    )
    await _store_inventory(sessions, inference_node_id, _inventory(_REPORTED))
    await _store_inventory(
        sessions, absent_inference_node_id, _inventory(pb.OperatingSystemIdentity())
    )
    control_plane_api_key = await _create_control_plane_api_key(main)
    direct = await browser.get("/api/v1/inference-nodes/list")
    assert direct.status_code == status.HTTP_200_OK, direct.text

    async with _mcp_client(main, control_plane_api_key) as client:
        results = [
            await client.call_tool(
                "inference_nodes_read",
                {"operation": "get", "arguments": {"inference_node_id": str(node_id)}},
            )
            for node_id in (inference_node_id, absent_inference_node_id)
        ]

    answered = [json.loads(_text_of(result)) for result in results]
    by_name = {node["display_name"]: node for node in answered}
    assert by_name == {node["display_name"]: node for node in direct.json()["inference_nodes"]}
    reported = by_name["arm-node"]["hardware_inventory"]["operating_system"]
    assert reported["name"] == "Ubuntu"
    assert reported["version"] == "24.04"
    assert reported["kernel_name"] == "Linux"
    assert reported["kernel_version"] == "6.17.0-35-generic"
    assert reported["architecture"] == "arm64"
    unread = by_name["silent-node"]["hardware_inventory"]["operating_system"]
    for fact in ("name", "version", "kernel_name", "kernel_version", "architecture"):
        assert unread[fact] is None, fact
