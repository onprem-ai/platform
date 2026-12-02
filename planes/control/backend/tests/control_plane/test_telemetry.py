import uuid
from datetime import UTC, datetime, timedelta

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from redis.exceptions import ResponseError

from control_plane.config import settings
from control_plane.telemetry import TELEMETRY_WINDOW_SECONDS, InferenceNodeTelemetryCache
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.observed_progress_test_support import FakeRedis


def _sample(inference_node_id: uuid.UUID, observed: datetime, cpu: float = 12.5) -> pb.NodeTelemetry:
    observed_at = Timestamp()
    observed_at.FromDatetime(observed)
    return pb.NodeTelemetry(
        inference_node_id=str(inference_node_id),
        telemetry_sequence=1,
        observed_at=observed_at,
        host=pb.HostTelemetry(cpu_utilization_percent=cpu),
        gpu_devices=[
            pb.GpuTelemetry(gpu_uuid="GPU-a", vendor="NVIDIA", model_name="A100", health=pb.GPU_HEALTH_HEALTHY),
            pb.GpuTelemetry(gpu_uuid="GPU-b", vendor="NVIDIA", model_name="L40S", health=pb.GPU_HEALTH_DEGRADED),
        ],
        replica_gpu_usage=[
            pb.ReplicaGpuUsage(
                inference_service_replica_id="rep-1",
                gpu_allocations=[
                    pb.GpuAllocation(
                        gpu_uuid="GPU-a",
                        vram_used_bytes=4096,
                        sm_utilization_percent=61.5,
                        memory_bandwidth_utilization_percent=33.0,
                    )
                ],
            )
        ],
    )


@pytest.mark.asyncio
async def test_each_sample_is_appended_to_the_nodes_window_by_its_observation_time() -> None:
    """The window lives in Redis: each sample is one append keyed by when the node
    measured it, the stream trimmed to the window in the same command, the key expiring
    when the node goes silent."""
    redis = FakeRedis()
    cache = InferenceNodeTelemetryCache(redis)  # type: ignore[arg-type]
    inference_node_id = uuid.UUID("f1ff3c16-cd5b-460d-8816-e3cb9a15a18b")
    # One minute more than the window is sent; only the window stays.
    sent_seconds = TELEMETRY_WINDOW_SECONDS + 60
    start = datetime.now(UTC) - timedelta(seconds=sent_seconds)

    for offset in range(0, sent_seconds + 1, 3):
        result = await cache.store_latest_telemetry(
            _sample(inference_node_id, start + timedelta(seconds=offset), cpu=float(offset))
        )

    assert result["inference_node_id"] == str(inference_node_id)
    assert [gpu["gpu_uuid"] for gpu in result["gpu_devices"]] == ["GPU-a", "GPU-b"]
    key = f"onprem_ai:inference_node_telemetry:{inference_node_id}"
    entries = redis.streams[key]
    # Five minutes at one sample every 3 seconds, inclusive: 101 entries, not 121.
    assert TELEMETRY_WINDOW_SECONDS == 300
    assert len(entries) == TELEMETRY_WINDOW_SECONDS // 3 + 1
    assert redis.expirations[key] == TELEMETRY_WINDOW_SECONDS
    window = (await cache.read_telemetry_windows(start))[str(inference_node_id)]
    assert [sample["host"]["cpu_utilization_percent"] for sample in window][0] == 60.0
    assert window[-1]["host"]["cpu_utilization_percent"] == float(sent_seconds)
    # Each replica's share of its GPUs rides in the same sample.
    assert window[-1]["replica_gpu_usage"] == [
        {
            "inference_service_replica_id": "rep-1",
            "gpu_allocations": [
                {
                    "gpu_uuid": "GPU-a",
                    "vram_used_bytes": 4096,
                    "sm_utilization_percent": 61.5,
                    "memory_bandwidth_utilization_percent": 33.0,
                    "encoder_utilization_percent": 0.0,
                    "decoder_utilization_percent": 0.0,
                }
            ],
        }
    ]


@pytest.mark.asyncio
async def test_the_latest_sample_is_the_windows_last_and_a_stale_or_repeated_one_is_kept_out() -> None:
    redis = FakeRedis()
    cache = InferenceNodeTelemetryCache(redis)  # type: ignore[arg-type]
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    await cache.store_latest_telemetry(_sample(inference_node_id, now - timedelta(seconds=3), cpu=10))
    await cache.store_latest_telemetry(_sample(inference_node_id, now, cpu=20))
    # The same sample again, and one overtaken on a reconnect: neither is drawn twice
    # and neither replaces the latest.
    await cache.store_latest_telemetry(_sample(inference_node_id, now, cpu=99))
    await cache.store_latest_telemetry(_sample(inference_node_id, now - timedelta(seconds=1), cpu=98))

    (latest,) = await cache.read_all_latest_telemetry()
    assert latest["host"]["cpu_utilization_percent"] == 20
    assert len(redis.streams[f"onprem_ai:inference_node_telemetry:{inference_node_id}"]) == 2


@pytest.mark.asyncio
async def test_a_node_that_stopped_sending_has_no_live_numbers(monkeypatch: pytest.MonkeyPatch) -> None:
    """The window outlives the freshness bound on purpose (the charts read it); the live
    numbers do not show a sample older than the bound."""
    redis = FakeRedis()
    cache = InferenceNodeTelemetryCache(redis)  # type: ignore[arg-type]
    await cache.store_latest_telemetry(_sample(uuid.uuid4(), datetime.now(UTC)))
    assert len(await cache.read_all_latest_telemetry()) == 1

    later = datetime.now(UTC) + timedelta(seconds=settings.inference_node_telemetry_ttl_seconds + 1)
    monkeypatch.setattr("control_plane.telemetry.datetime", _FrozenDatetime(later))
    assert await cache.read_all_latest_telemetry() == []



@pytest.mark.asyncio
async def test_a_latest_value_key_from_before_the_window_is_replaced_not_a_failure() -> None:
    """During an update a node's key may still hold the older single latest value; the
    next sample replaces it with a window instead of failing on the wrong type."""
    redis = FakeRedis()
    cache = InferenceNodeTelemetryCache(redis)  # type: ignore[arg-type]
    inference_node_id = uuid.uuid4()
    key = f"onprem_ai:inference_node_telemetry:{inference_node_id}"
    original_xadd = redis.xadd
    calls = {"count": 0}

    async def wrong_type_once(*args, **kwargs):
        calls["count"] += 1
        if calls["count"] == 1:
            raise ResponseError("WRONGTYPE Operation against a key holding the wrong kind of value")
        return await original_xadd(*args, **kwargs)

    redis.xadd = wrong_type_once  # type: ignore[method-assign]
    await cache.store_latest_telemetry(_sample(inference_node_id, datetime.now(UTC)))
    assert len(redis.streams[key]) == 1
    assert len(await cache.read_all_latest_telemetry()) == 1

class _FrozenDatetime:
    """``datetime`` with ``now`` fixed, everything else the real class."""

    def __init__(self, moment: datetime) -> None:
        self._moment = moment

    def now(self, tz=None):  # noqa: ANN001 -- mirrors datetime.now
        return self._moment

    def __getattr__(self, name: str):
        return getattr(datetime, name)


def test_gpu_telemetry_carries_the_health_counters() -> None:
    """The NVML health counters ride the cached telemetry whole: every
    counter, the row-remapping flags, the clocks, and both the raw bitmask
    and the node-rendered throttle-reason names."""
    telemetry = pb.NodeTelemetry(
        inference_node_id=str(uuid.uuid4()),
        telemetry_sequence=1,
        gpu_devices=[
            pb.GpuTelemetry(
                gpu_uuid="GPU-abc",
                vendor="nvidia",
                model_name="NVIDIA H100",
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
            )
        ],
    )
    payload = InferenceNodeTelemetryCache._serialize_telemetry(telemetry)
    gpu = payload["gpu_devices"][0]
    assert gpu["ecc_corrected_volatile_count"] == 4
    assert gpu["ecc_uncorrected_aggregate_count"] == 1
    assert gpu["row_remapping_corrected_rows"] == 2
    assert gpu["row_remapping_pending"] is True
    assert gpu["row_remapping_failure"] is False
    assert gpu["total_energy_millijoules"] == 9001000
    assert gpu["sm_clock_megahertz"] == 1965
    assert gpu["memory_clock_megahertz"] == 2619
    assert gpu["throttle_reasons_bitmask"] == 1 << 2
    assert gpu["throttle_reason_names"] == ["software power cap"]


def test_gpu_telemetry_carries_the_optional_values_as_none_when_absent() -> None:
    """The power limit, PCIe link, fan, performance state and memory temperature are
    optional on the wire: a value the GPU reported is carried, zero included (P0, a
    stopped fan), and one it did not report is None, never a zero that lies."""
    telemetry = pb.NodeTelemetry(
        inference_node_id=str(uuid.uuid4()),
        telemetry_sequence=1,
        gpu_devices=[
            pb.GpuTelemetry(
                gpu_uuid="GPU-reported",
                power_limit_enforced_watts=500.0,
                pcie_link_generation_current=1,
                pcie_link_generation_max=5,
                pcie_link_width_current=16,
                pcie_link_width_max=16,
                fan_speed_percent=0,
                performance_state=0,
                memory_temperature_celsius=71.0,
            ),
            pb.GpuTelemetry(gpu_uuid="GPU-silent"),
        ],
    )
    payload = InferenceNodeTelemetryCache._serialize_telemetry(telemetry)
    reported, silent = payload["gpu_devices"]
    assert reported["power_limit_enforced_watts"] == 500.0
    assert reported["pcie_link_width_current"] == 16
    assert reported["fan_speed_percent"] == 0
    assert reported["performance_state"] == 0
    assert reported["memory_temperature_celsius"] == 71.0
    for field in (
        "power_limit_enforced_watts",
        "pcie_link_generation_current",
        "pcie_link_generation_max",
        "pcie_link_width_current",
        "pcie_link_width_max",
        "fan_speed_percent",
        "performance_state",
        "memory_temperature_celsius",
    ):
        assert silent[field] is None, field


def test_host_telemetry_carries_each_filesystems_usage_and_the_reason_for_one_not_measured() -> None:
    """Every local filesystem's usage rides the cached telemetry; one the node
    could not measure keeps its complete reason, so it is never shown as 0%."""
    telemetry = pb.NodeTelemetry(
        inference_node_id=str(uuid.uuid4()),
        telemetry_sequence=1,
        host=pb.HostTelemetry(
            cpu_utilization_percent=2.0,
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
                        message="could not measure the filesystem on /dev/mapper/vg-pod: /mnt/x: permission denied",
                        retryable=True,
                    ),
                ),
            ],
        ),
    )
    payload = InferenceNodeTelemetryCache._serialize_telemetry(telemetry)
    data, pod = payload["host"]["filesystem_usage"]
    assert data == {
        "device": "/dev/mapper/vg-data",
        "total_bytes": 8000,
        "used_bytes": 5400,
        "available_bytes": 2600,
        "used_percent": 67.5,
        "error": None,
    }
    assert pod["error"]["code"] == "inference-node-filesystem-usage-unreadable"
    assert "permission denied" in pod["error"]["message"]


def test_swap_in_use_rides_the_host_telemetry_and_is_absent_when_not_reported() -> None:
    reported = InferenceNodeTelemetryCache._serialize_telemetry(
        pb.NodeTelemetry(
            inference_node_id=str(uuid.uuid4()),
            host=pb.HostTelemetry(swap_used_bytes=0),
        )
    )
    assert reported["host"]["swap_used_bytes"] == 0
    silent = InferenceNodeTelemetryCache._serialize_telemetry(
        pb.NodeTelemetry(inference_node_id=str(uuid.uuid4()), host=pb.HostTelemetry())
    )
    assert silent["host"]["swap_used_bytes"] is None
