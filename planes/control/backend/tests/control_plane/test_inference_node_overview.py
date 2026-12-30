"""The inference node overview and the one-node read.

GET /api/v1/inference-nodes/overview answers every node in one short row, under the
full record's own field names; POST /api/v1/inference-nodes/get answers one node in
full. The overview's size per node is a budget a test holds, so a new field on the
full record never makes the agent's first answer grow.
"""

import json
import uuid
from datetime import UTC, datetime

from fastapi import status
from google.protobuf.timestamp_pb2 import Timestamp

from control_plane.hardware_inventory import node_hardware_inventory_from_protobuf
from control_plane.inference_nodes import (
    InferenceNodeOverview,
    inference_node_overview_of,
    read_inference_nodes,
)
from control_plane.provider_detections import ProviderDetection
from control_plane.inference_engine_detections import InferenceEngineDetection
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _create_control_plane_api_key,
    _mcp_client,
    _text_of,
    harness,
)

#: The most characters one node's overview row may take, as the MCP endpoint answers
#: it (compact JSON), for a node with 8 GPUs, every provider and engine
#: reported, in maintenance, with a connection failure. The full record of the same
#: node is many times longer.
OVERVIEW_CHARACTERS_PER_NODE_BUDGET = 3_000

_GPU_COUNT = 8


def _heavy_inventory() -> pb.NodeHardwareInventory:
    observed_at = Timestamp()
    observed_at.FromDatetime(datetime(2026, 11, 1, 10, tzinfo=UTC))
    return pb.NodeHardwareInventory(
        schema_version=1,
        observed_at=observed_at,
        operating_system=pb.OperatingSystemIdentity(
            id="linux", name="Ubuntu", version="24.04", architecture="amd64"
        ),
        processors=[
            pb.ProcessorIdentity(processor_id=str(socket), display_name="___probe___ CPU 64-core")
            for socket in range(2)
        ],
        compute_devices=[
            pb.ComputeDevice(
                compute_device_id=f"gpu-{index}",
                display_name="___probe___ GPU 96 GB",
                provider="nvidia",
                provider_device_id=f"GPU-{uuid.UUID(int=index)}",
                memory=pb.ComputeDeviceMemory(capacity_bytes=96 * 1024**3),
            )
            for index in range(_GPU_COUNT)
        ],
    )


def _heavy_detections() -> list[ProviderDetection]:
    """Providers with long probe evidence: the part of a real record that made one node
    list 83,000 characters for 4 nodes."""
    evidence = [
        {"probe": f"___probe___ probe {index}", "output": "x" * 1_500, "error": ""}
        for index in range(6)
    ]
    return [
        ProviderDetection.model_validate_json(
            json.dumps({
                "provider_name": name,
                "overall": "fully_capable",
                "capabilities": [
                    {"name": "inference_container", "status": "available", "reason": "y" * 300}
                ],
                "probe_evidence": evidence,
            })
        )
        for name in ("nvidia", "amd", "intel", "apple-metal")
    ]


def _heavy_engines() -> list[InferenceEngineDetection]:
    return [
        InferenceEngineDetection.model_validate_json(
            json.dumps({
                "engine_name": f"INFERENCE_ENGINE_{name}",
                "status": "detected",
                "version": "1.2.3",
                "reason": "z" * 400,
                "probe_evidence": [{"probe": "___probe___", "output": "o" * 1_000, "error": ""}],
            })
        )
        for name in ("VLLM", "SGLANG", "LLAMA_SERVER")
    ]


def _answered_size(model) -> int:
    """The characters the MCP endpoint answers for one model: compact JSON."""
    return len(json.dumps(model.model_dump(mode="json"), separators=(",", ":"), ensure_ascii=False))


async def test_an_overview_row_stays_within_its_budget_while_the_full_record_is_long(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "overview.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        [plain] = await read_inference_nodes(session)
    await engine.dispose()
    heavy_connection = {"endpoint": "___probe___", "phase": "connected", "detail": "d" * 2_000}
    full = plain.model_copy(
        update={
            "hardware_inventory": node_hardware_inventory_from_protobuf(_heavy_inventory()),
            "provider_detections": _heavy_detections(),
            "inference_engine_detections": _heavy_engines(),
            "container_runtime_probe": {"output": "p" * 5_000},
            "management_connection": heavy_connection,
            "inference_gateway_connection": heavy_connection,
            "victoria_metrics_connection": heavy_connection,
        }
    )

    overview = inference_node_overview_of(full)

    assert len(overview.compute_devices) == _GPU_COUNT
    assert overview.compute_devices[0].memory_capacity_bytes == 96 * 1024**3
    assert overview.operating_system_name == "Ubuntu"
    assert [detection.overall for detection in overview.provider_detections or []] == [
        "fully_capable"
    ] * 4
    assert _answered_size(overview) <= OVERVIEW_CHARACTERS_PER_NODE_BUDGET, _answered_size(overview)
    assert _answered_size(full) > 10 * _answered_size(overview)


def test_every_overview_field_is_the_full_records_field_or_names_its_source() -> None:
    """The overview renames nothing: a field either is the full record's own, or it is
    derived from a part of it and named after the path it comes from."""
    from control_plane.inference_nodes import InferenceNodeResponse

    derived_from_a_path = {
        "maintenance_display_in_maintenance",
        "operating_system_kernel_version",
        "nvidia_driver_version",
        "nvidia_cuda_version",
        "maintenance_display_label",
        "operating_system_name",
        "operating_system_version",
        "operating_system_architecture",
        "processor_display_names",
        "logical_cpu_count",
        "memory_total_bytes",
        "compute_devices",
    }
    for name in InferenceNodeOverview.model_fields:
        assert name in InferenceNodeResponse.model_fields or name in derived_from_a_path, name


async def test_overview_get_and_list_answer_the_same_nodes_over_mcp(harness) -> None:  # noqa: F811
    main, browser = harness
    control_plane_api_key = await _create_control_plane_api_key(main)
    import control_plane.database as database_module

    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(database_module.session_factory, inference_node_id)

    async with _mcp_client(main, control_plane_api_key) as client:
        overview = await client.call_tool("inference_nodes_read", {"operation": "overview"})
        got = await client.call_tool(
            "inference_nodes_read",
            {"operation": "get", "arguments": {"inference_node_id": str(inference_node_id)}},
        )
        missing = await client.call_tool(
            "inference_nodes_read",
            {"operation": "get", "arguments": {"inference_node_id": str(uuid.uuid4())}},
        )
    listed = await browser.get("/api/v1/inference-nodes/list")

    assert not overview.is_error, _text_of(overview)
    rows = json.loads(_text_of(overview))
    assert rows["total"] == 1
    assert rows["inference_nodes"][0]["inference_node_id"] == str(inference_node_id)
    assert not got.is_error, _text_of(got)
    assert json.loads(_text_of(got)) == listed.json()["inference_nodes"][0]
    assert missing.is_error
    assert json.loads(_text_of(missing))["status"] == status.HTTP_404_NOT_FOUND
    # The route the refusal names is given as the operation an agent calls.
    assert "inference_nodes.overview lists every node" in _text_of(missing)
