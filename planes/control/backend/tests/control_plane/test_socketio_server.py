import asyncio
import uuid
from datetime import UTC, datetime, timedelta
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module
from control_plane.inference_node_data_directories import InferenceNodeDataDirectories
from control_plane.inference_nodes import InferenceNodeResponse
from control_plane.software_updates.connection_status import (
    plain_operator_connection_status,
)
from control_plane.hardware_inventory import (
    AccessBackendStatus,
    ComputeDevice,
    ComputeDeviceAccessBackend,
    ComputeDeviceKind,
    GpuPairConnection,
    IdentityConfidence,
    IdentitySource,
    NodeHardwareInventory,
    OperatingSystemIdentity,
    ProcessorIdentity,
    SystemIdentity,
)

#: Subscriptions here are called without a connection; see the fixture.
pytestmark = pytest.mark.usefixtures("socket_account_holds_every_permission")


class FakeTelemetryCache:
    def __init__(self, cached_at: datetime | None = None) -> None:
        self.cached_at = cached_at or datetime.now(UTC)

    async def read_all_latest_telemetry(self) -> list[dict]:
        return [
            {
                "inference_node_id": str(INFERENCE_NODE_ID),
                "telemetry_sequence": 42,
                "observed_at": self.cached_at.isoformat(),
                "cached_at": self.cached_at.isoformat(),
                "expires_at": self.cached_at.isoformat(),
                "host": {
                    "cpu_utilization_percent": 12.5,
                    "memory_total_bytes": 100,
                    "memory_used_bytes": 50,
                    "memory_utilization_percent": 50.0,
                },
                "gpu_devices": [
                    {
                        "gpu_uuid": "GPU-a",
                        "pci_bus_id": "0000:01:00.0",
                        "vendor": "NVIDIA",
                        "model_name": "A100",
                        "vram_total_bytes": 80,
                        "vram_used_bytes": 20,
                        "gpu_utilization_percent": 25.0,
                        "temperature_celsius": 42.0,
                        "power_usage_watts": 100.0,
                        "health": "GPU_HEALTH_HEALTHY",
                        "mig_devices": [],
                    }
                ],
            }
        ]


INFERENCE_NODE_ID = uuid.UUID("f1ff3c16-cd5b-460d-8816-e3cb9a15a18b")


def socketio_overview(
    *,
    inference_node_id: uuid.UUID = INFERENCE_NODE_ID,
    latest_snapshot_at: datetime | None = datetime(2026, 9, 3, 8, tzinfo=UTC),
    hardware_inventory: NodeHardwareInventory | None = None,
    data_directories: InferenceNodeDataDirectories | None = None,
) -> InferenceNodeResponse:
    """One inference node as PostgreSQL read reports it. The inventory channel
    is what keys the hardware inventory by compute device id, so the fixture
    stays on the read side of that step instead of pre-building the payload."""
    return InferenceNodeResponse(
        inference_node_id=inference_node_id,
        display_name="gpu-1",
        nickname=None,
        hostname="gpu-1",
        lifecycle_manager_version="dev",
        execution_class="container",
        supported_deployment_plan_format_versions=[4],
        container_runtime="docker",
        container_runtime_version="27.3.1",
        administrative_state="active",
        administrative_state_changed_at=datetime(2026, 9, 3, 8, tzinfo=UTC),
        connection_status="connected",
        operator_connection_status=plain_operator_connection_status("gpu-1", "connected"),
        scheduling_eligible=True,
        active_control_plane_node_id=None,
        active_cp_backend_instance_id=None,
        active_inference_node_session_id=None,
        session_lease_expires_at=None,
        last_contact_at=datetime(2026, 9, 3, 8, tzinfo=UTC),
        latest_snapshot_at=latest_snapshot_at,
        observed_state_revision=1,
        applied_desired_state_revision=1,
        hardware_inventory=hardware_inventory,
        data_directories=data_directories,
        victoria_metrics_connection=None,
        inference_gateway_connection=None,
        management_connection=None,
        desired_state_error=None,
    )


@pytest.mark.asyncio
async def test_inventory_snapshot_is_keyed_by_domain_ids(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    overview = socketio_overview(
        hardware_inventory=NodeHardwareInventory(
            schema_version=1,
            observed_at=datetime(2026, 9, 3, 8, tzinfo=UTC),
            operating_system=OperatingSystemIdentity(
                id="linux",
                name="Linux",
                version=None,
                build_id=None,
                architecture="arm64",
                description=None,
                kernel_name=None,
                kernel_version=None,
                libc_name=None,
                libc_version=None,
            ),
            system=SystemIdentity(
                vendor=None,
                model=None,
                model_identifier=None,
                display_name=None,
                sku=None,
                environment_type=None,
                identity_source=None,
            ),
            processors=(
                ProcessorIdentity(
                    processor_id="socket-0",
                    kind=ComputeDeviceKind.CPU,
                    vendor=None,
                    model=None,
                    display_name="CPU",
                    architecture="arm64",
                    instruction_set="arm64",
                    identity_source=None,
                ),
            ),
            compute_devices=(
                ComputeDevice(
                    compute_device_id="gpu-a",
                    kind=ComputeDeviceKind.GPU,
                    vendor="nvidia",
                    model=None,
                    display_name="A100",
                    provider="nvidia",
                    provider_device_id="GPU-a",
                    pci=None,
                    parent_compute_device_id=None,
                    partition_profile=None,
                    memory=None,
                    access_backends=(
                        ComputeDeviceAccessBackend(
                            id="nvml", status=AccessBackendStatus.AVAILABLE, version=None
                        ),
                    ),
                    capabilities=(),
                    identity_source=IdentitySource(
                        provider="nvidia", confidence=IdentityConfidence.EXACT
                    ),
                    compute_capability="8.0",
                    iommu_mode="passthrough",
                ),
            ),
            gpu_pair_connections=(
                GpuPairConnection(
                    compute_device_id_a="gpu-a", compute_device_id_b="gpu-b", pcie_path="host-bridge"
                ),
            ),
        ),
        data_directories=InferenceNodeDataDirectories(
            data_directory="/var/lib/onprem-ai/inference-node",
            cached_file_set_directory="/var/lib/onprem-ai/inference-node/cached-file-sets",
        ),
    )
    monkeypatch.setattr(socketio_module, "_telemetry_cache", FakeTelemetryCache())
    monkeypatch.setattr(
        socketio_module,
        "read_inference_nodes",
        AsyncMock(return_value=[overview]),
    )

    inventory = await socketio_module._build_inference_node_inventory()

    entry = inventory.inference_nodes_by_id[str(INFERENCE_NODE_ID)]
    assert entry.overview.connection_status == "connected"
    assert entry.stats is not None
    assert entry.stats.host.cpu_utilization_percent == 12.5
    assert entry.stats.gpu_devices_by_id["gpu-a"].compute_device_id == "gpu-a"
    assert entry.stats.gpu_devices_by_id["gpu-a"].model_name == "A100"
    assert entry.overview.hardware_inventory is not None
    assert "socket-0" in entry.overview.hardware_inventory.processors_by_id
    assert "gpu-a" in entry.overview.hardware_inventory.compute_devices_by_id
    assert inventory.model_dump(mode="json")["inference_nodes_by_id"][str(INFERENCE_NODE_ID)][
        "overview"
    ]["hardware_inventory"]["compute_devices_by_id"]["gpu-a"]["compute_capability"] == "8.0"
    # How the GPUs are attached and connected travels to the Machine tab too.
    keyed = inventory.model_dump(mode="json")["inference_nodes_by_id"][str(INFERENCE_NODE_ID)][
        "overview"
    ]["hardware_inventory"]
    assert keyed["compute_devices_by_id"]["gpu-a"]["iommu_mode"] == "passthrough"
    assert keyed["gpu_pair_connections"][0]["pcie_path"] == "host-bridge"
    # The data directory and the cached file set directory travel to the Servers page's
    # Config tab on this channel; the data directory is never edited from there.
    assert entry.overview.data_directories is not None
    assert entry.overview.data_directories.data_directory == (
        "/var/lib/onprem-ai/inference-node"
    )
    assert inventory.model_dump(mode="json")["inference_nodes_by_id"][str(INFERENCE_NODE_ID)][
        "overview"
    ]["data_directories"] == {
        "data_directory": "/var/lib/onprem-ai/inference-node",
        "cached_file_set_directory": "/var/lib/onprem-ai/inference-node/cached-file-sets",
    }


@pytest.mark.asyncio
@pytest.mark.parametrize("sample_age_seconds", [6, 12, 60])
async def test_a_late_telemetry_sample_leaves_an_open_session_connected(
    monkeypatch: pytest.MonkeyPatch, sample_age_seconds: int
) -> None:
    """The session decides the connection status. A node busy with its health checks sent
    its samples 6 to 12 seconds apart, and the Servers page showed it as reconnecting on
    a connection that never dropped."""
    late = datetime.now(UTC) - timedelta(seconds=sample_age_seconds)
    monkeypatch.setattr(socketio_module, "_telemetry_cache", FakeTelemetryCache(late))
    monkeypatch.setattr(
        socketio_module, "read_inference_nodes", AsyncMock(return_value=[socketio_overview()])
    )

    inventory = await socketio_module._build_inference_node_inventory()

    entry = inventory.inference_nodes_by_id[str(INFERENCE_NODE_ID)]
    assert entry.overview.connection_status == "connected"
    assert entry.overview.operator_connection_status.status == "connected"
    assert entry.overview.scheduling_eligible is True


@pytest.mark.asyncio
async def test_inventory_subscription_sends_an_immediate_complete_snapshot(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = socketio_module.InferenceNodeInventorySnapshot(
        generated_at=datetime(2026, 9, 3, 8, tzinfo=UTC),
        inference_nodes_by_id={},
    )
    enter_room = AsyncMock()
    emit = AsyncMock()
    monkeypatch.setattr(
        socketio_module, "_build_inference_node_inventory", AsyncMock(return_value=inventory)
    )
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)

    await socketio_module.subscribe("socket-1", socketio_module.INFERENCE_NODE_INVENTORY_CHANNEL)

    enter_room.assert_awaited_once_with(
        "socket-1", socketio_module.INFERENCE_NODE_INVENTORY_CHANNEL
    )
    emit.assert_awaited_once_with(
        socketio_module.INFERENCE_NODE_INVENTORY_CHANNEL,
        inventory.model_dump(mode="json"),
        to="socket-1",
    )


@pytest.mark.asyncio
async def test_a_live_chart_subscription_joins_the_room_of_its_window(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Each window is its own room, so each browser gets the window it picked; a
    subscription to another window leaves the rooms of the others."""
    build = AsyncMock(return_value=None)
    enter_room = AsyncMock()
    leave_room = AsyncMock()
    monkeypatch.setattr(socketio_module, "_build_inference_node_usage_history", build)
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "leave_room", leave_room)
    channel = socketio_module.INFERENCE_NODE_USAGE_HISTORY_CHANNEL

    await socketio_module.subscribe("socket-1", channel, {"window_minutes": 10})

    enter_room.assert_awaited_once_with("socket-1", f"{channel}:10")
    assert {call.args[1] for call in leave_room.await_args_list} == {
        f"{channel}:{minutes}" for minutes in (3, 5, 10, 15)
    }
    assert build.await_args.args[0].window_minutes == 10


@pytest.mark.asyncio
@pytest.mark.parametrize("parameters", [None, {}, {"window_minutes": 7}, {"window_minutes": "10"}])
async def test_a_live_chart_subscription_without_an_offered_window_gets_the_default(
    monkeypatch: pytest.MonkeyPatch, parameters: dict | None
) -> None:
    build = AsyncMock(return_value=None)
    enter_room = AsyncMock()
    monkeypatch.setattr(socketio_module, "_build_api_gateway_sparklines", build)
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "leave_room", AsyncMock())
    channel = socketio_module.API_GATEWAY_SPARKLINES_CHANNEL

    await socketio_module.subscribe("socket-1", channel, parameters)

    enter_room.assert_awaited_once_with("socket-1", f"{channel}:5")
    assert build.await_args.args[0].window_minutes == 5


@pytest.mark.asyncio
async def test_a_live_chart_broadcast_builds_only_the_watched_windows(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    channel = socketio_module.API_GATEWAY_SPARKLINES_CHANNEL
    build = AsyncMock(return_value={"window": "payload"})
    emit = AsyncMock()
    monkeypatch.setattr(socketio_module, "_build_api_gateway_sparklines", build)
    monkeypatch.setattr(socketio_module.socketio_server, "emit", emit)
    monkeypatch.setattr(
        socketio_module.socketio_server.manager,
        "get_participants",
        lambda namespace, room: iter(("socket-1",)) if room == f"{channel}:15" else iter(()),
    )
    monkeypatch.setattr(
        socketio_module.asyncio, "sleep", AsyncMock(side_effect=asyncio.CancelledError)
    )

    with pytest.raises(asyncio.CancelledError):
        await socketio_module._broadcast_channel_forever(socketio_module.SNAPSHOT_CHANNELS[channel])

    assert [call.args[0].window_minutes for call in build.await_args_list] == [15]
    emit.assert_awaited_once_with(channel, {"window": "payload"}, room=f"{channel}:15")


def test_inference_node_realtime_features_use_the_supported_socketio_channels() -> None:
    assert socketio_module.SUPPORTED_CHANNELS == {
        socketio_module.INFERENCE_NODE_INVENTORY_CHANNEL,
        socketio_module.DOCKER_CONTAINER_VERIFICATION_CHANNEL,
        socketio_module.MODEL_ARTIFACT_INVENTORY_CHANNEL,
        socketio_module.INFERENCE_SERVICE_INVENTORY_CHANNEL,
        socketio_module.ERROR_REPORT_INVENTORY_CHANNEL,
        socketio_module.MODEL_CATALOG_INVENTORY_CHANNEL,
        socketio_module.API_GATEWAY_SPARKLINES_CHANNEL,
        # The Servers page's usage charts, read from VictoriaMetrics.
        socketio_module.INFERENCE_NODE_USAGE_HISTORY_CHANNEL,
        # The one channel whose scope is a single console log stream; its subscription
        # carries the stream id as parameters and its rooms are per stream.
        socketio_module.CONSOLE_LOG_STREAM_CHANNEL,
        # The software update notices' broadcast channel: transient progress,
        # no replay, the Servers page's per-node version is the durable view.
        socketio_module.INFERENCE_NODE_SOFTWARE_UPDATES_CHANNEL,
        # The navigation bar's live alert count: one small summary on the
        # same channel discipline (snapshot on subscribe, cadence while
        # subscribed), wired only when the deployment runs alert evaluation.
        socketio_module.ALERTS_SUMMARY_CHANNEL,
    }


@pytest.mark.asyncio
async def test_inventory_broadcast_skips_build_without_local_subscribers(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    build_inventory = AsyncMock()
    monkeypatch.setattr(
        socketio_module.socketio_server.manager,
        "get_participants",
        lambda namespace, room: iter(()),
    )
    monkeypatch.setattr(
        socketio_module,
        "_build_inference_node_inventory",
        build_inventory,
    )
    monkeypatch.setattr(
        socketio_module.asyncio,
        "sleep",
        AsyncMock(side_effect=asyncio.CancelledError),
    )

    with pytest.raises(asyncio.CancelledError):
        await socketio_module._broadcast_channel_forever(
            socketio_module.SNAPSHOT_CHANNELS[socketio_module.INFERENCE_NODE_INVENTORY_CHANNEL]
        )

    build_inventory.assert_not_awaited()


@pytest.mark.asyncio
async def test_disconnect_accepts_the_reason_python_socketio_passes(caplog):
    """python-socketio 5.16 calls ``disconnect(sid, reason)``; the handler must not raise.

    Before this test the handler took one argument and every browser disconnect ended
    in ``TypeError: disconnect() takes 1 positional argument but 2 were given`` and an
    error report.
    """
    from control_plane import socketio_server

    with caplog.at_level("INFO"):
        await socketio_server.disconnect("socket-1", "transport close")
    assert "socket_id=socket-1" in caplog.text
    assert "reason=transport close" in caplog.text


def test_cached_telemetry_with_health_counters_validates_into_the_inventory_stats() -> None:
    """The crossing seam this file never crossed before 2026-09-13: the
    telemetry cache's serialization and the Socket.IO inventory's wire model
    are two ends of one payload, and they must agree field-for-field. A
    NodeTelemetry carrying the health counters serializes in the cache and
    validates into the inventory stats — the exact pair that broke the
    panel's node list when the cache gained fields the model refused."""
    from onprem_ai.platform.v1 import inference_management_pb2 as pb
    from control_plane.telemetry import InferenceNodeTelemetryCache

    telemetry = pb.NodeTelemetry(
        inference_node_id=str(INFERENCE_NODE_ID),
        telemetry_sequence=7,
        gpu_devices=[
            pb.GpuTelemetry(
                gpu_uuid="GPU-a",
                vendor="NVIDIA",
                model_name="A100",
                ecc_corrected_volatile_count=4,
                ecc_uncorrected_volatile_count=0,
                ecc_corrected_aggregate_count=12,
                ecc_uncorrected_aggregate_count=1,
                row_remapping_corrected_rows=2,
                row_remapping_uncorrectable_rows=0,
                row_remapping_pending=True,
                row_remapping_failure=False,
                total_energy_millijoules=9001000,
                sm_clock_megahertz=1965,
                memory_clock_megahertz=2619,
                throttle_reasons_bitmask=1 << 2,
                throttle_reason_names=["software power cap"],
                power_limit_enforced_watts=500.0,
                pcie_link_generation_current=1,
                pcie_link_generation_max=5,
                pcie_link_width_current=16,
                pcie_link_width_max=16,
                performance_state=0,
                memory_temperature_celsius=71.0,
            )
        ],
    )
    cached = InferenceNodeTelemetryCache._serialize_telemetry(telemetry)

    stats = socketio_module._stats_from_telemetry(cached, None)

    gpu = stats.gpu_devices_by_id["GPU-a"]
    assert gpu.ecc_corrected_volatile_count == 4
    assert gpu.ecc_uncorrected_aggregate_count == 1
    assert gpu.row_remapping_corrected_rows == 2
    assert gpu.row_remapping_pending is True
    assert gpu.row_remapping_failure is False
    assert gpu.total_energy_millijoules == 9001000
    assert gpu.sm_clock_megahertz == 1965
    assert gpu.memory_clock_megahertz == 2619
    assert gpu.throttle_reasons_bitmask == 1 << 2
    assert gpu.throttle_reason_names == ["software power cap"]
    assert gpu.power_limit_enforced_watts == 500.0
    assert (gpu.pcie_link_generation_current, gpu.pcie_link_generation_max) == (1, 5)
    assert (gpu.pcie_link_width_current, gpu.pcie_link_width_max) == (16, 16)
    # P0 is a reading, not an absence.
    assert gpu.performance_state == 0
    assert gpu.memory_temperature_celsius == 71.0
    # A passively cooled GPU reports no fan speed: None, never 0 percent.
    assert gpu.fan_speed_percent is None


def test_cached_filesystem_usage_validates_into_the_inventory_stats() -> None:
    """The filesystem usage crosses the same seam: the cache's serialization
    and the inventory's host stats agree on it, a filesystem the node could
    not measure included."""
    from onprem_ai.platform.v1 import inference_management_pb2 as pb
    from control_plane.telemetry import InferenceNodeTelemetryCache

    telemetry = pb.NodeTelemetry(
        inference_node_id=str(INFERENCE_NODE_ID),
        telemetry_sequence=8,
        host=pb.HostTelemetry(
            filesystem_usage=[
                pb.FilesystemUsage(
                    device="/dev/mapper/vg-data",
                    total_bytes=8000,
                    used_bytes=5400,
                    available_bytes=2600,
                    used_percent=67.5,
                ),
                pb.FilesystemUsage(
                    device="/dev/mapper/vg-pod",
                    error=pb.ErrorDetail(
                        code="inference-node-filesystem-usage-unreadable",
                        message="could not measure the filesystem on /dev/mapper/vg-pod: denied",
                        retryable=True,
                    ),
                ),
            ]
        ),
    )
    stats = socketio_module._stats_from_telemetry(
        InferenceNodeTelemetryCache._serialize_telemetry(telemetry), None
    )

    data, pod = stats.host.filesystem_usage
    assert (data.device, data.used_percent, data.error) == ("/dev/mapper/vg-data", 67.5, None)
    assert pod.error is not None and "denied" in pod.error.message


def test_one_nodes_refused_telemetry_serves_the_node_without_stats_not_a_dead_fleet(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The hardening the 2026-09-13 incident asked for: a telemetry payload
    the wire model refuses — a node on a newer release reporting fields this
    control plane does not know yet — must cost that node its live stats and
    nothing else. The node is still served, the complete validation reason is
    logged for the operator, and no exception escapes to kill the snapshot."""
    from pydantic import ValidationError

    overview = socketio_overview()
    # A payload from a hypothetical newer node: one field this control
    # plane's wire model has never heard of.
    future_payload = asyncio.run(
        FakeTelemetryCache().read_all_latest_telemetry()
    )[0].copy()
    future_payload["gpu_devices"] = [
        {**future_payload["gpu_devices"][0], "quantum_flux_percent": 99.9}
    ]

    with caplog.at_level("ERROR"):
        stats = socketio_module._node_stats_or_none(overview, future_payload)

    assert stats is None
    assert any(
        "Could not validate the cached telemetry" in record.message
        and "gpu-1" in record.message
        and "quantum_flux_percent" in record.getMessage()
        for record in caplog.records
    )

    # The refused payload is a validation error, never a silent skip: the
    # helper classifies only what it catches.
    with pytest.raises(ValidationError):
        socketio_module._stats_from_telemetry(future_payload, None)


@pytest.mark.asyncio
async def test_token_experience_switches_rooms_without_subscribing_aggregate_charts(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    build = AsyncMock(return_value=None)
    enter_room, leave_room = AsyncMock(), AsyncMock()
    monkeypatch.setattr(socketio_module, "_build_api_gateway_sparklines", build)
    monkeypatch.setattr(socketio_module.socketio_server, "enter_room", enter_room)
    monkeypatch.setattr(socketio_module.socketio_server, "leave_room", leave_room)
    channel = socketio_module.API_GATEWAY_SPARKLINES_CHANNEL
    await socketio_module.subscribe("socket-1", channel, {"include_token_experience": True})
    enter_room.assert_awaited_once_with("socket-1", f"{channel}:5:token_experience")
    assert build.await_args.args[0].include_token_experience
    for minutes, expected in ((15, 15), (10, 10), (3, 5)):
        previous = build.await_args.args[0].window_minutes
        leave_room.reset_mock()
        await socketio_module.subscribe("socket-1", channel, {
            "include_token_experience": True, "window_minutes": minutes,
        })
        leave_room.assert_any_await("socket-1", f"{channel}:{previous}:token_experience")
        enter_room.assert_awaited_with("socket-1", f"{channel}:{expected}:token_experience")
        assert build.await_args.args[0].window_minutes == expected
        assert build.await_args.args[0].include_token_experience
    leave_room.reset_mock()
    await socketio_module.subscribe("socket-1", channel, {"window_minutes": 5})
    leave_room.assert_any_await("socket-1", f"{channel}:5:token_experience")
    enter_room.assert_awaited_with("socket-1", f"{channel}:5")
    assert not build.await_args.args[0].include_token_experience
