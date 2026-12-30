"""The inference nodes' live use and model files, as agents read them: the channels' facts,
bounded, with what is left out said."""

import uuid
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module
from control_plane.api_gateway_sparklines import TimeSeriesPoint
from control_plane.inference_node_agent_reads import (
    LIVE_USE_ROWS,
    live_use,
    model_artifacts_overview,
)
from control_plane.inference_node_usage_history import (
    ContainerUsageHistory,
    GpuUsageHistory,
    InferenceNodeUsageHistory,
    InferenceNodeUsageHistorySnapshot,
)
from control_plane.model_weights import ModelArtifactInventorySnapshot, build_model_artifact_inventory
from tests.control_plane.catalog_test_support import TEST_MODEL_CATALOG_ID
from tests.control_plane.test_inference_services_api import ServicesHarness, api  # noqa: F401
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS
from tests.control_plane.test_socketio_server import FakeTelemetryCache, socketio_overview

NODES = [uuid.uuid4() for _ in range(6)]
GPUS = 8


class _FullServers(FakeTelemetryCache):
    async def read_all_latest_telemetry(self) -> list[dict]:
        [sample] = await super().read_all_latest_telemetry()
        [gpu] = sample["gpu_devices"]
        gpu |= {
            "model_name": "NVIDIA RTX PRO 6000 Blackwell Server Edition",
            "vram_total_bytes": 102641958912,
            "vram_used_bytes": 97491681280,
            "power_usage_watts": 378.769,
            "power_limit_enforced_watts": 500.0,
            "throttle_reason_names": ["SW_POWER_CAP"],
        }
        return [
            sample
            | {
                "inference_node_id": str(node),
                "gpu_devices": [gpu | {"gpu_uuid": f"GPU-{uuid.uuid4()}"} for _ in range(GPUS)],
            }
            for node in NODES
        ]


def _points(*values: float) -> list[TimeSeriesPoint]:
    return [TimeSeriesPoint(timestamp=index, value=value) for index, value in enumerate(values)]


def _history(gpus_by_node: dict[str, list[str]]) -> InferenceNodeUsageHistorySnapshot:
    return InferenceNodeUsageHistorySnapshot(
        generated_at=datetime(2026, 12, 25, tzinfo=UTC),
        window_minutes=15,
        window_minutes_choices=[15],
        default_window_minutes=15,
        window_start_timestamp=0,
        window_end_timestamp=900,
        step_seconds=6,
        inference_nodes_by_id={
            node: InferenceNodeUsageHistory(
                inference_node_id=node,
                cpu_utilization_percent=_points(10, 30),
                memory_utilization_percent=[],
                gpu_power_usage_watts=[],
                gpu_power_axis_maximum_watts=100,
                gpus=[
                    GpuUsageHistory(
                        gpu_uuid=gpu,
                        gpu_label="GPU",
                        temperature_celsius=_points(80, 42),
                        utilization_percent=_points(100, 0),
                        sm_utilization_percent=[],
                        memory_bandwidth_utilization_percent=[],
                    )
                    for gpu in gpus
                ],
                replica_gpus=[],
                containers=[
                    ContainerUsageHistory(
                        inference_service_replica_id=f"replica-{index}-{node}",
                        container_name="inference",
                        cpu_utilization_percent=_points(9, 4),
                        memory_used_bytes=_points(7e9, 6e9),
                        memory_limit_bytes=25769803776,
                    )
                    for index in range(GPUS)
                ],
            )
            for node, gpus in gpus_by_node.items()
        },
        error=None,
    )


async def test_live_use_answers_whole_nodes_within_the_budget(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(socketio_module, "_telemetry_cache", _FullServers())
    monkeypatch.setattr(
        socketio_module,
        "read_inference_nodes",
        AsyncMock(return_value=[socketio_overview(inference_node_id=node) for node in NODES]),
    )
    inventory = await socketio_module._build_inference_node_inventory()
    stats = {node: entry.stats for node, entry in inventory.inference_nodes_by_id.items()}
    history = _history(
        {node: [gpu.gpu_uuid for gpu in each.gpu_devices_by_id.values()] for node, each in stats.items() if each}
    )
    models: dict[str, str | None] = {f"replica-0-{NODES[0]}": "model-a"}

    answer = live_use(inventory, history, models)

    # A node is answered whole or named as left out.
    assert len(answer.inference_nodes) + len(answer.inference_nodes_left_out) == answer.total == 6
    assert sum(1 + len(n.gpus) + len(n.containers) for n in answer.inference_nodes) <= LIVE_USE_ROWS
    assert len(answer.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    node = answer.inference_nodes[0]
    first = stats[node.inference_node_id]
    assert first is not None
    assert (node.memory_used_bytes, node.memory_total_bytes) == (50, 100)
    assert (node.cpu_utilization_percent, node.cpu_utilization_percent_window_average) == (12.5, 20.0)
    for gpu, full in zip(node.gpus, first.gpu_devices_by_id.values(), strict=True):
        assert (gpu.gpu_uuid, gpu.vram_used_bytes) == (full.gpu_uuid, full.vram_used_bytes)
        assert (gpu.temperature_celsius, gpu.temperature_celsius_window_maximum) == (42, 80)
        assert gpu.gpu_utilization_percent_window_average == 50
    container = node.containers[0]
    assert container.routing_model_id == "model-a"
    assert (container.memory_used_bytes, container.memory_used_bytes_window_maximum) == (6e9, 7e9)

    left_out = answer.inference_nodes_left_out[0]
    one = live_use(inventory, history, models, left_out)
    assert [each.inference_node_id for each in one.inference_nodes] == [left_out]
    with pytest.raises(LookupError, match="overview"):
        live_use(inventory, history, models, str(uuid.uuid4()))


async def test_model_files_agree_with_the_page(api: ServicesHarness) -> None:  # noqa: F811
    paths = "/api/v1/inference-nodes/model-artifacts"
    node = {"inference_node_id": str(api.inference_node_id)}
    await api.deployed()
    downloaded = await api.client.post(
        f"{paths}/request-download",
        json=node | {"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": "rtx6k/converted"},
    )
    assert downloaded.status_code == 202, downloaded.text
    full = (await api.client.get(f"{paths}/list", params=node)).json()
    answer = (await api.client.get(f"{paths}/overview")).json()

    page = full["model_weights_by_id"] | full["model_images_by_id"] | full["benchmark_file_sets_by_id"]
    assert answer["total"] == len(page) == len(answer["artifacts"]) >= 3
    for row in answer["artifacts"]:
        shown = page[row["artifact_id"]]
        assert row["state"] == shown["display_state"]["kind"]
        assert row["size_bytes"] == shown["display_state"]["size_bytes"]
        # Nothing uses it exactly when the page offers to remove it.
        assert (not row["used_by_routing_model_ids"]) == (
            not shown["usage"]["inference_services"]
        )
    unused = (await api.client.get(f"{paths}/overview", params={"in_use": False})).json()
    assert 0 < unused["total"] < answer["total"]
    assert all(row["used_by_routing_model_ids"] == [] for row in unused["artifacts"])
    named = (await api.client.get(f"{paths}/overview", params={"query": "converted"})).json()
    assert named["total"] >= 1
    unknown = await api.client.get(
        f"{paths}/overview", params={"inference_node_id": str(uuid.uuid4())}
    )
    assert unknown.status_code == 404


async def test_many_model_files_stay_within_the_budget(api: ServicesHarness) -> None:  # noqa: F811
    await api.deployed()
    async with api.sessions() as session:
        snapshot = await build_model_artifact_inventory(session)
    [node] = snapshot.inference_nodes_by_id.values()
    [weight] = node.model_weights_by_id.values()
    failed = weight.display_state.model_copy(
        update={"kind": "failed", "error_message": "no route to host " * 100, "error_report_id": str(uuid.uuid4())}
    )
    node.model_weights_by_id = {
        f"huggingface/organization--{'long-model-name-' * 4}{index}": weight.model_copy(
            update={"display_state": failed, "last_used_at": datetime(2026, 12, 30, 9, 14, 2, tzinfo=UTC)}
        )
        for index in range(60)
    }
    answer = model_artifacts_overview(
        ModelArtifactInventorySnapshot(
            generated_at=snapshot.generated_at,
            inference_nodes_by_id={node.inference_node_id: node},
            deploy_profile_download_statuses=[],
        )
    )
    assert answer.total == 61
    assert len(answer.model_dump_json()) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS

