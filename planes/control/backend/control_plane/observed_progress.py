"""High-frequency observed progress for inference nodes, in Redis only.

Progress that changes every two seconds while something is in flight and is worthless a
minute later does not belong in PostgreSQL (spec decision 11): a transfer's bytes and
speed, a replica's progress percent and status line, and the VRAM a replica is measured
to use. PostgreSQL keeps everything an operator still needs after a restart -- phases,
errors, GPU and port allocations, container states -- and the Socket.IO broadcasters
merge the two, exactly as ``inference_node_inventory`` merges inventory with telemetry.

Redis is a non-authoritative cache. A failed read logs the complete reason and degrades
to blank progress, which is the documented behaviour during a Redis outage: phases stay,
progress goes blank. A failed write logs the complete reason and never reports success.
"""

import logging
import uuid
from collections.abc import Iterable
from datetime import UTC, datetime

from pydantic import BaseModel, ConfigDict, ValidationError
from redis.asyncio import Redis
from redis.exceptions import RedisError

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.config import settings
from control_plane.log_expectations import log_expected_exception

TRANSFER_PROGRESS_KIND = "transfer progress"
INFERENCE_SERVICE_REPLICA_PROGRESS_KIND = "inference service replica progress"

logger = logging.getLogger("uvicorn.error")

# Long enough to survive a missed report from a node reporting every two seconds, short
# enough that a disconnected node's progress disappears on its own. Not a setting: no
# operator can act on this number, and the reporting interval it follows is the node's.
OBSERVED_PROGRESS_TTL_SECONDS = 60

TRANSFER_PROGRESS_KEY_PREFIX = "onprem_ai:inference_node_transfer_progress"
REPLICA_PROGRESS_KEY_PREFIX = "onprem_ai:inference_node_replica_progress"

# Enum values are stored as their protobuf names, exactly as the phase columns do.
_RESOURCE_KIND_NAMES = {
    value.number: value.name for value in pb.ResourceKind.DESCRIPTOR.values
}
_TRANSFER_PHASE_NAMES = {
    value.number: value.name for value in pb.TransferPhase.DESCRIPTOR.values
}


class TransferProgressSnapshot(BaseModel):
    """One running download or image pull, as the inference node last reported it.

    Timestamps are ISO 8601 strings: the value travels through JSON in Redis and is
    rendered as a string in every payload built from it.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    transfer_id: str
    resource_id: str
    # Protobuf ResourceKind enum name, for example RESOURCE_KIND_MODEL_WEIGHT.
    resource_kind: str
    # Protobuf TransferPhase enum name, for example TRANSFER_PHASE_DOWNLOADING.
    phase: str
    completed_bytes: int
    total_bytes: int
    progress_percent: int
    bytes_per_second: int
    status_message: str
    error: dict | None
    started_at: str | None
    updated_at: str
    # When the node starts the next attempt of a transfer waiting out a retry
    # backoff; None in every other phase.
    next_retry_at: str | None = None


class ReplicaGpuMeasurement(BaseModel):
    """One replica's measured share of one GPU, as the node last reported it.

    ``vram_used_bytes`` is the GPU's per-process memory attributed to this
    replica's own processes — several replicas may share one GPU, and each
    reports its own share. ``vram_used_by_other_processes_bytes`` is a
    per-GPU value repeated on every replica holding the GPU: the whole
    GPU's sampled used memory minus the sum attributed to this node's
    replicas, the memory other processes hold. The utilization samples are
    attributed the same way, summed over the replica's processes. Zero
    means unknown, the convention the wire fields define.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    vram_used_bytes: int
    vram_used_by_other_processes_bytes: int
    sm_utilization_percent: float
    memory_bandwidth_utilization_percent: float
    encoder_utilization_percent: float
    decoder_utilization_percent: float


class InferenceServiceReplicaProgressSnapshot(BaseModel):
    """What a replica's status carries that is worthless a minute later."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_id: str
    progress_percent: int
    status_message: str
    # The measured share per allocated GPU, keyed by GPU UUID; the
    # allocation itself is in PostgreSQL.
    gpu_measurements_by_uuid: dict[str, ReplicaGpuMeasurement]
    observed_at: str


class InferenceNodeObservedProgressCache:
    def __init__(self, redis_client: Redis) -> None:
        self._redis_client = redis_client

    async def verify_connection(self) -> None:
        await self._redis_client.ping()

    async def store_transfer_progress(
        self, inference_node_id: uuid.UUID, transfer: TransferProgressSnapshot
    ) -> None:
        await self._store(
            _transfer_progress_key(inference_node_id),
            {transfer.transfer_id: transfer.model_dump_json()},
            inference_node_id,
            TRANSFER_PROGRESS_KIND,
        )

    async def replace_transfer_progress(
        self, inference_node_id: uuid.UUID, transfers: Iterable[TransferProgressSnapshot]
    ) -> None:
        await self._replace(
            _transfer_progress_key(inference_node_id),
            {transfer.transfer_id: transfer.model_dump_json() for transfer in transfers},
            inference_node_id,
            TRANSFER_PROGRESS_KIND,
        )

    async def read_transfer_progress(
        self, inference_node_ids: Iterable[uuid.UUID]
    ) -> dict[uuid.UUID, dict[str, TransferProgressSnapshot]]:
        return await self._read(
            inference_node_ids,
            _transfer_progress_key,
            TransferProgressSnapshot,
            TRANSFER_PROGRESS_KIND,
        )

    async def store_replica_progress(
        self,
        inference_node_id: uuid.UUID,
        replica: InferenceServiceReplicaProgressSnapshot,
    ) -> None:
        await self._store(
            _replica_progress_key(inference_node_id),
            {replica.inference_service_replica_id: replica.model_dump_json()},
            inference_node_id,
            INFERENCE_SERVICE_REPLICA_PROGRESS_KIND,
        )

    async def replace_replica_progress(
        self,
        inference_node_id: uuid.UUID,
        replicas: Iterable[InferenceServiceReplicaProgressSnapshot],
    ) -> None:
        await self._replace(
            _replica_progress_key(inference_node_id),
            {
                replica.inference_service_replica_id: replica.model_dump_json()
                for replica in replicas
            },
            inference_node_id,
            INFERENCE_SERVICE_REPLICA_PROGRESS_KIND,
        )

    async def read_replica_progress(
        self, inference_node_ids: Iterable[uuid.UUID]
    ) -> dict[uuid.UUID, dict[str, InferenceServiceReplicaProgressSnapshot]]:
        return await self._read(
            inference_node_ids,
            _replica_progress_key,
            InferenceServiceReplicaProgressSnapshot,
            INFERENCE_SERVICE_REPLICA_PROGRESS_KIND,
        )

    async def close(self) -> None:
        await self._redis_client.aclose()

    async def _store(
        self,
        key: str,
        entries: dict[str, str],
        inference_node_id: uuid.UUID,
        what: str,
    ) -> None:
        try:
            # One exchange: two round trips would leave the key without its TTL in
            # between, so a crash between them would keep a dead node's progress forever.
            async with self._redis_client.pipeline(transaction=True) as pipeline:
                pipeline.hset(key, mapping=entries)
                pipeline.expire(key, OBSERVED_PROGRESS_TTL_SECONDS)
                await pipeline.execute()
        except RedisError as redis_error:
            log_expected_exception(
                "Could not cache %s for inference node %s (%s): %s; the phases in "
                "PostgreSQL are unaffected and progress stays blank until Redis answers",
                what,
                inference_node_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def _replace(
        self,
        key: str,
        entries: dict[str, str],
        inference_node_id: uuid.UUID,
        what: str,
    ) -> None:
        try:
            # One exchange, so no reader ever sees the node's progress deleted but not
            # yet rewritten, and the rewritten key never outlives its TTL.
            async with self._redis_client.pipeline(transaction=True) as pipeline:
                pipeline.delete(key)
                if entries:
                    pipeline.hset(key, mapping=entries)
                    pipeline.expire(key, OBSERVED_PROGRESS_TTL_SECONDS)
                await pipeline.execute()
        except RedisError as redis_error:
            log_expected_exception(
                "Could not replace cached %s for inference node %s (%s): %s; the phases "
                "in PostgreSQL are unaffected and progress stays blank until Redis answers",
                what,
                inference_node_id,
                type(redis_error).__name__,
                redis_error,
            )

    async def _read(
        self,
        inference_node_ids: Iterable[uuid.UUID],
        key_of,
        snapshot_model: type[BaseModel],
        what: str,
    ) -> dict:
        progress_by_inference_node_id: dict = {}
        for inference_node_id in inference_node_ids:
            entries: dict = {}
            progress_by_inference_node_id[inference_node_id] = entries
            try:
                stored: dict[str, str] = await self._redis_client.hgetall(key_of(inference_node_id))  # pyright: ignore[reportGeneralTypeIssues]
            except RedisError as redis_error:
                log_expected_exception(
                    "Could not read cached %s for inference node %s (%s): %s; phases come "
                    "from PostgreSQL and progress stays blank until Redis answers",
                    what,
                    inference_node_id,
                    type(redis_error).__name__,
                    redis_error,
                )
                continue
            for field, value in stored.items():
                entry_id = field.decode("utf-8") if isinstance(field, bytes) else field
                try:
                    entries[entry_id] = snapshot_model.model_validate_json(value)
                except ValidationError as validation_error:
                    log_expected_exception(
                        "Ignoring unreadable cached %s entry %r of inference node %s "
                        "(%s): %s",
                        what,
                        entry_id,
                        inference_node_id,
                        type(validation_error).__name__,
                        validation_error,
                    )
        return progress_by_inference_node_id


def _transfer_progress_key(inference_node_id: uuid.UUID) -> str:
    return f"{TRANSFER_PROGRESS_KEY_PREFIX}:{inference_node_id}"


def _replica_progress_key(inference_node_id: uuid.UUID) -> str:
    return f"{REPLICA_PROGRESS_KEY_PREFIX}:{inference_node_id}"


def _enum_name(
    names_by_value: dict[int, str],
    value: int,
    *,
    unspecified_name: str,
    field: str,
    transfer_id: str,
) -> str:
    """One protobuf enum value's name, tolerating a value this control plane does not know.

    A node newer than this control plane build can report a resource kind or transfer
    phase it has never seen. The transfer is still worth caching -- its bytes and speed
    are what an operator is watching -- so an unrecognized value is recorded as
    unspecified rather than raised, with the numeric value in the warning so it is
    distinguishable from a value that is genuinely unspecified. Raising here would take
    the node's whole management stream down over one progress report.
    """
    name = names_by_value.get(value)
    if name is None:
        logger.warning(
            "Transfer %s reported %s value %d, which this control plane does not "
            "recognize; caching it as unspecified",
            transfer_id,
            field,
            value,
        )
        return unspecified_name
    return name


def transfer_progress_from_protobuf(transfer, error) -> TransferProgressSnapshot:
    """One ``TransferProgress`` as the cached snapshot; ``error`` is already sanitized."""
    started_at = transfer.started_at
    next_retry_at = transfer.next_retry_at
    return TransferProgressSnapshot(
        transfer_id=transfer.transfer_id,
        resource_id=transfer.resource_id,
        resource_kind=_enum_name(
            _RESOURCE_KIND_NAMES,
            transfer.resource_kind,
            unspecified_name=_RESOURCE_KIND_NAMES[pb.RESOURCE_KIND_UNSPECIFIED],
            field="resource kind",
            transfer_id=transfer.transfer_id,
        ),
        phase=_enum_name(
            _TRANSFER_PHASE_NAMES,
            transfer.phase,
            unspecified_name=_TRANSFER_PHASE_NAMES[pb.TRANSFER_PHASE_UNSPECIFIED],
            field="transfer phase",
            transfer_id=transfer.transfer_id,
        ),
        completed_bytes=transfer.completed_bytes,
        total_bytes=transfer.total_bytes,
        progress_percent=transfer.progress_percent,
        bytes_per_second=transfer.bytes_per_second,
        status_message=transfer.status_message[:32_768],
        error=error,
        started_at=(
            None
            if started_at.seconds == 0 and started_at.nanos == 0
            else started_at.ToDatetime(tzinfo=UTC).isoformat()
        ),
        updated_at=(
            transfer.updated_at.ToDatetime(tzinfo=UTC).isoformat()
            if transfer.updated_at.seconds or transfer.updated_at.nanos
            else datetime.now(UTC).isoformat()
        ),
        next_retry_at=(
            None
            if next_retry_at.seconds == 0 and next_retry_at.nanos == 0
            else next_retry_at.ToDatetime(tzinfo=UTC).isoformat()
        ),
    )


def create_inference_node_observed_progress_cache() -> InferenceNodeObservedProgressCache:
    redis_client = Redis.from_url(settings.redis_url, decode_responses=False)
    return InferenceNodeObservedProgressCache(redis_client)
