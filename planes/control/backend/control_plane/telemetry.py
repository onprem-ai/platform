"""Each inference node's live telemetry in Redis: a short window, never history.

One Redis Stream per node holds the samples of the last ``TELEMETRY_WINDOW_SECONDS``.
Every sample is appended with its node's own observation time as the entry id and the
stream is trimmed by that time in the same command (``XADD ... MINID``), so Redis keeps
the window: no writer holds history, a node whose connection moves to another
control-plane backend instance keeps its window, and a sample arriving twice or late is
refused by the stream's own ordering instead of drawn twice. The latest sample is the
stream's last entry -- the one place that fact lives. The key expires when a node goes
silent. VictoriaMetrics is the history; this window is only the charts' freshest tail
(``control_plane.inference_node_usage_history``) and the live numbers.
"""

import json
import logging
import uuid
from datetime import UTC, datetime

from redis.asyncio import Redis
from redis.exceptions import ResponseError

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.config import settings
from control_plane.protobuf_storage import error_detail_to_storage, validated_enum_name


logger = logging.getLogger("uvicorn.error")

#: How far back each node's window reaches: the default live chart window, so a chart
#: of 5 minutes or less is drawn from here alone. A longer window, or a part this one
#: misses (a node that reconnected, a restarted Redis), comes from VictoriaMetrics.
TELEMETRY_WINDOW_SECONDS = 300
_TELEMETRY_FIELD = "telemetry"
#: The GpuTelemetry fields that are optional on the wire, carried as None when absent.
GPU_TELEMETRY_OPTIONAL_FIELDS: tuple[str, ...] = (
    "power_limit_enforced_watts",
    "pcie_link_generation_current",
    "pcie_link_generation_max",
    "pcie_link_width_current",
    "pcie_link_width_max",
    "fan_speed_percent",
    "performance_state",
    "memory_temperature_celsius",
    "nvlink_active_link_count",
    "nvlink_fabric_state",
    "nvlink_fabric_health",
)


def _enum_name(enum_class: type, value: int) -> str:
    """The validated name lookup: an out-of-range wire value answers the
    enum's unspecified member, logged, instead of raising past this read."""
    return validated_enum_name(
        enum_class, value, described_as="protobuf enum value"
    )


class InferenceNodeTelemetryCache:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def store_latest_telemetry(self, telemetry: pb.NodeTelemetry) -> dict:
        """Append one sample to the node's window and return it as cached.

        The entry id is the node's observation time in milliseconds, so the window is
        ordered and trimmed by when the node measured, not when the sample arrived. A
        sample not newer than the window's last one (a duplicate, or one overtaken on a
        reconnect) is kept out: the stream refuses it, and the latest stays the latest.
        """
        inference_node_id = uuid.UUID(telemetry.inference_node_id)
        telemetry_payload = self._serialize_telemetry(telemetry)
        serialized_telemetry = json.dumps(telemetry_payload, separators=(",", ":"))
        observed_milliseconds = _observed_milliseconds(telemetry)
        key = self._telemetry_key(inference_node_id)
        try:
            async with self._redis_client.pipeline(transaction=True) as pipeline:
                pipeline.xadd(
                    key,
                    {_TELEMETRY_FIELD: serialized_telemetry},
                    id=f"{observed_milliseconds}-0",
                    minid=str(observed_milliseconds - TELEMETRY_WINDOW_SECONDS * 1000),
                )
                pipeline.expire(key, TELEMETRY_WINDOW_SECONDS)
                await pipeline.execute()
        except ResponseError as error:
            if str(error).startswith("WRONGTYPE"):
                # A key written by a control plane before the window existed (one
                # latest value, not a stream): replaced by this sample's window. It
                # expires within seconds anyway; this spares the charts those seconds.
                logger.info(
                    "Telemetry key of inference node %s held a single latest value; "
                    "replaced by its window of samples",
                    inference_node_id,
                )
                await self._redis_client.delete(key)
                return await self.store_latest_telemetry(telemetry)
            if "equal or smaller than the target stream top item" not in str(error):
                raise
            logger.debug(
                "Telemetry sample of inference node %s observed at %s is not newer than the "
                "window's latest; kept out: %s",
                inference_node_id,
                telemetry_payload["observed_at"],
                error,
            )
        return telemetry_payload

    async def read_all_latest_telemetry(self) -> list[dict]:
        """Every node's newest sample within its freshness bound: the window's last
        entry, when it was cached less than ``inference_node_telemetry_ttl_seconds``
        ago. An older one is a node that stopped sending; its live numbers are gone."""
        telemetry_payloads: list[dict] = []
        now = datetime.now(UTC)
        async for telemetry_key in self._redis_client.scan_iter(
            match="onprem_ai:inference_node_telemetry:*", _type="stream"
        ):
            entries = await self._redis_client.xrevrange(telemetry_key, count=1)
            if not entries:
                continue
            telemetry_payload = self._decode_telemetry(
                _entry_field(entries[0], _TELEMETRY_FIELD)
            )
            if telemetry_payload is None:
                continue
            if datetime.fromisoformat(telemetry_payload["expires_at"]) <= now:
                continue
            telemetry_payloads.append(telemetry_payload)
        telemetry_payloads.sort(key=lambda payload: payload["inference_node_id"])
        return telemetry_payloads

    async def read_telemetry_windows(self, since: datetime) -> dict[str, list[dict]]:
        """Every node's samples observed at or after ``since``, oldest first."""
        windows: dict[str, list[dict]] = {}
        minimum = f"{int(since.timestamp() * 1000)}-0"
        async for telemetry_key in self._redis_client.scan_iter(
            match="onprem_ai:inference_node_telemetry:*", _type="stream"
        ):
            payloads = [
                payload
                for payload in (
                    self._decode_telemetry(_entry_field(entry, _TELEMETRY_FIELD))
                    for entry in await self._redis_client.xrange(telemetry_key, min=minimum)
                )
                if payload is not None
            ]
            if payloads:
                windows[payloads[0]["inference_node_id"]] = payloads
        return windows

    async def close(self) -> None:
        await self._redis_client.aclose()

    @staticmethod
    def _serialize_telemetry(telemetry: pb.NodeTelemetry) -> dict:
        cached_at = datetime.now(UTC)
        return {
            "inference_node_id": str(uuid.UUID(telemetry.inference_node_id)),
            "telemetry_sequence": telemetry.telemetry_sequence,
            "observed_at": telemetry.observed_at.ToJsonString(),
            "cached_at": cached_at.isoformat(),
            "expires_at": datetime.fromtimestamp(
                cached_at.timestamp() + settings.inference_node_telemetry_ttl_seconds,
                tz=UTC,
            ).isoformat(),
            "host": {
                "cpu_utilization_percent": telemetry.host.cpu_utilization_percent,
                "memory_total_bytes": telemetry.host.memory_total_bytes,
                "memory_used_bytes": telemetry.host.memory_used_bytes,
                "memory_utilization_percent": telemetry.host.memory_utilization_percent,
                "swap_used_bytes": (
                    telemetry.host.swap_used_bytes
                    if telemetry.host.HasField("swap_used_bytes")
                    else None
                ),
                "filesystem_usage": [
                    {
                        "device": usage.device,
                        "total_bytes": usage.total_bytes,
                        "used_bytes": usage.used_bytes,
                        "available_bytes": usage.available_bytes,
                        "used_percent": usage.used_percent,
                        "error": (
                            error_detail_to_storage(usage.error)
                            if usage.HasField("error")
                            else None
                        ),
                    }
                    for usage in telemetry.host.filesystem_usage
                ],
            },
            "gpu_devices": [
                {
                    "gpu_uuid": gpu_device.gpu_uuid,
                    "pci_bus_id": gpu_device.pci_bus_id,
                    "vendor": gpu_device.vendor,
                    "model_name": gpu_device.model_name,
                    "vram_total_bytes": gpu_device.vram_total_bytes,
                    "vram_used_bytes": gpu_device.vram_used_bytes,
                    "gpu_utilization_percent": gpu_device.gpu_utilization_percent,
                    "temperature_celsius": gpu_device.temperature_celsius,
                    "power_usage_watts": gpu_device.power_usage_watts,
                    "health": _enum_name(pb.GpuHealth, gpu_device.health),
                    # The NVML health counters (the per-card telemetry of
                    # docs/architecture/hardware-detection.md), carried to
                    # the panel with the message's documented zero-for-
                    # unsampled convention.
                    "ecc_corrected_volatile_count": gpu_device.ecc_corrected_volatile_count,
                    "ecc_uncorrected_volatile_count": gpu_device.ecc_uncorrected_volatile_count,
                    "ecc_corrected_aggregate_count": gpu_device.ecc_corrected_aggregate_count,
                    "ecc_uncorrected_aggregate_count": gpu_device.ecc_uncorrected_aggregate_count,
                    "row_remapping_corrected_rows": gpu_device.row_remapping_corrected_rows,
                    "row_remapping_uncorrectable_rows": gpu_device.row_remapping_uncorrectable_rows,
                    "row_remapping_pending": gpu_device.row_remapping_pending,
                    "row_remapping_failure": gpu_device.row_remapping_failure,
                    "total_energy_millijoules": gpu_device.total_energy_millijoules,
                    "sm_clock_megahertz": gpu_device.sm_clock_megahertz,
                    "memory_clock_megahertz": gpu_device.memory_clock_megahertz,
                    "throttle_reasons_bitmask": gpu_device.throttle_reasons_bitmask,
                    "throttle_reason_names": list(gpu_device.throttle_reason_names),
                    # The values the message carries as optional: None, never
                    # zero, when the GPU did not report them (a passively
                    # cooled GPU has no fan speed, a GDDR GPU no memory
                    # temperature), because P0 and 0 percent are real readings.
                    **{
                        field: getattr(gpu_device, field) if gpu_device.HasField(field) else None
                        for field in GPU_TELEMETRY_OPTIONAL_FIELDS
                    },
                    "mig_devices": [
                        {
                            "mig_device_uuid": mig_device.mig_device_uuid,
                            "profile_name": mig_device.profile_name,
                            "vram_total_bytes": mig_device.vram_total_bytes,
                            "vram_used_bytes": mig_device.vram_used_bytes,
                        }
                        for mig_device in gpu_device.mig_devices
                    ],
                }
                for gpu_device in telemetry.gpu_devices
            ],
            # Each running replica's containers in the same sample; a value the
            # kernel did not offer stays None.
            "containers": [
                {
                    "inference_service_replica_id": container.inference_service_replica_id,
                    "container_name": container.container_name,
                    **{
                        field: getattr(container, field) if container.HasField(field) else None
                        for field in (
                            "cpu_usage_seconds",
                            "memory_used_bytes",
                            "memory_limit_bytes",
                            "network_receive_bytes",
                            "network_transmit_bytes",
                            "disk_read_bytes",
                            "disk_written_bytes",
                            "tasks",
                        )
                    },
                }
                for container in telemetry.containers
            ],
            # Each replica's measured use of its GPUs in the same sample: the lines its
            # status carries (GpuAllocation), keyed by replica and GPU.
            "replica_gpu_usage": [
                {
                    "inference_service_replica_id": replica.inference_service_replica_id,
                    "gpu_allocations": [
                        {
                            "gpu_uuid": allocation.gpu_uuid,
                            "vram_used_bytes": allocation.vram_used_bytes,
                            "sm_utilization_percent": allocation.sm_utilization_percent,
                            "memory_bandwidth_utilization_percent": (
                                allocation.memory_bandwidth_utilization_percent
                            ),
                            "encoder_utilization_percent": allocation.encoder_utilization_percent,
                            "decoder_utilization_percent": allocation.decoder_utilization_percent,
                        }
                        for allocation in replica.gpu_allocations
                    ],
                }
                for replica in telemetry.replica_gpu_usage
            ],
        }

    @staticmethod
    def _decode_telemetry(serialized_telemetry: bytes | str | None) -> dict | None:
        if serialized_telemetry is None:
            return None
        if isinstance(serialized_telemetry, bytes):
            serialized_telemetry = serialized_telemetry.decode("utf-8")
        return json.loads(serialized_telemetry)

    @staticmethod
    def _telemetry_key(inference_node_id: uuid.UUID) -> str:
        return f"onprem_ai:inference_node_telemetry:{inference_node_id}"


def gpu_power_limit_enforced_watts(telemetry_sample: dict) -> float | None:
    """One node's GPU power limits, summed as its driver enforces them in this sample.
    None without GPUs, or when any GPU's limit is missing: a sum that leaves a GPU out
    is not the node's limit."""
    limits = [
        gpu.get("power_limit_enforced_watts") for gpu in telemetry_sample.get("gpu_devices", [])
    ]
    if limits and all(isinstance(limit, (int, float)) and limit > 0 for limit in limits):
        return float(sum(limits))
    return None


async def read_latest_telemetry(
    telemetry_cache: InferenceNodeTelemetryCache | None,
) -> list[dict]:
    """Every node's newest telemetry sample (``read_all_latest_telemetry``); empty
    without a telemetry cache (a control-plane backend instance running without Redis, a
    test). A request that builds both the GPU and the host RAM ledgers reads it once and
    hands it to both, so the two never rest on different samples."""
    if telemetry_cache is None:
        return []
    return await telemetry_cache.read_all_latest_telemetry()


def _observed_milliseconds(telemetry: pb.NodeTelemetry) -> int:
    """The node's observation time in milliseconds; the arrival time when the node
    sent none, so a sample is never placed at the epoch."""
    if telemetry.HasField("observed_at"):
        return telemetry.observed_at.ToMilliseconds()
    return int(datetime.now(UTC).timestamp() * 1000)


def _entry_field(entry: tuple, field: str) -> bytes | str | None:
    """One field of a stream entry ``(id, {field: value})``, bytes or str keys alike."""
    _entry_id, fields = entry
    return fields.get(field.encode("utf-8"), fields.get(field))


def create_inference_node_telemetry_cache() -> InferenceNodeTelemetryCache:
    redis_client = Redis.from_url(settings.redis_url, decode_responses=False)
    return InferenceNodeTelemetryCache(redis_client)
