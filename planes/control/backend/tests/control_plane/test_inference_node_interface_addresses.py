"""An inference node machine's own interface addresses in the node list.

The node reports them in its hardware inventory (``network_interface_addresses``), and
the list answers them under ``hardware_inventory.network_interface_addresses`` -- the
inventory is their one home. An empty list means the node could read none (or runs a
release that does not report them), never an invented address, and MCP answers exactly
what the route answers.
"""

import json
import uuid
from datetime import UTC, datetime

from fastapi import status
from google.protobuf.timestamp_pb2 import Timestamp

import control_plane.database as database_module
from control_plane.hardware_inventory import (
    node_hardware_inventory_from_protobuf,
    node_hardware_inventory_from_storage,
)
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

_REPORTED_ADDRESSES = ("10.0.0.5", "192.168.0.17", "2001:db8::42")


def _inventory(*addresses: str) -> pb.NodeHardwareInventory:
    observed_at = Timestamp()
    observed_at.FromDatetime(datetime(2026, 10, 7, 10, tzinfo=UTC))
    return pb.NodeHardwareInventory(
        schema_version=3,
        observed_at=observed_at,
        operating_system=pb.OperatingSystemIdentity(id="linux"),
        network_interface_addresses=list(addresses),
    )


async def _store_inventory(sessions, inference_node_id: uuid.UUID, inventory) -> None:
    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        assert inference_node is not None
        inference_node.hardware_inventory = node_hardware_inventory_from_protobuf(
            inventory
        ).model_dump(mode="json")
        await session.commit()


async def test_the_list_answers_the_reported_interface_addresses(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "addresses.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    await _store_inventory(sessions, inference_node_id, _inventory(*_REPORTED_ADDRESSES))

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.hardware_inventory is not None
    assert listed.hardware_inventory.network_interface_addresses == _REPORTED_ADDRESSES
    await engine.dispose()


async def test_none_read_is_an_empty_list_never_a_placeholder(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "none.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    await _store_inventory(sessions, inference_node_id, _inventory())

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)

    assert listed.hardware_inventory is not None
    assert listed.hardware_inventory.network_interface_addresses == ()
    await engine.dispose()


def test_an_inventory_stored_before_nodes_reported_them_reads_as_an_empty_list() -> None:
    stored = node_hardware_inventory_from_protobuf(_inventory("10.0.0.5")).model_dump(
        mode="json"
    )
    del stored["network_interface_addresses"]
    assert node_hardware_inventory_from_storage(stored).network_interface_addresses == ()


async def test_mcp_answers_the_interface_addresses_the_route_answers(harness) -> None:  # noqa: F811
    main, browser = harness
    inference_node_id = uuid.uuid4()
    sessions = database_module.session_factory
    await add_connected_inference_node(sessions, inference_node_id, display_name="lan-node")
    await _store_inventory(sessions, inference_node_id, _inventory(*_REPORTED_ADDRESSES))
    control_plane_api_key = await _create_control_plane_api_key(main)
    direct = await browser.get("/api/v1/inference-nodes/list")
    assert direct.status_code == status.HTTP_200_OK, direct.text

    async with _mcp_client(main, control_plane_api_key) as client:
        result = await client.call_tool(
            "inference_nodes_read", {"operation": "get", "arguments": {"inference_node_id": str(inference_node_id)}}
        )

    assert not result.is_error, _text_of(result)
    node = json.loads(_text_of(result))
    assert [node] == direct.json()["inference_nodes"]
    assert node["hardware_inventory"]["network_interface_addresses"] == list(
        _REPORTED_ADDRESSES
    )
