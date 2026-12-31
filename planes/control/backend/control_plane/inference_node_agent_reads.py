"""The inference nodes' live use and their model files, for agents
(docs/architecture/agent-reads.md, R3 and R4).

``live_use`` answers "how busy, how hot, how full, right now"; ``model-artifacts/overview``
"which files lie where, and what uses them". Both read what the pages' live channels carry.
"""

import uuid
from collections.abc import Sequence
from datetime import datetime
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only
from control_plane.api_gateway_sparklines import TimeSeriesPoint
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_reports.domain import crop_text
from control_plane.inference_node_usage_history import (
    ContainerUsageHistory,
    InferenceNodeUsageHistory,
    InferenceNodeUsageHistorySnapshot,
)
from control_plane.live_channels import SNAPSHOT_CHANNELS
from control_plane.model_artifact_states import ModelArtifactDisplayKind
from control_plane.model_weights import (
    BenchmarkFileSetStatus,
    InferenceNodeModelArtifactInventory,
    ModelArtifactInventorySnapshot,
    ModelImageStatus,
    ModelWeightStatus,
    build_model_artifact_inventory,
    observed_progress_cache_of,
)
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.socketio_server import (
    INFERENCE_NODE_INVENTORY_CHANNEL,
    INFERENCE_NODE_USAGE_HISTORY_CHANNEL,
    InferenceNodeGpuStats,
    InferenceNodeInventoryEntry,
    InferenceNodeInventorySnapshot,
)

router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference-nodes"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: GPUs and containers one answer describes; the nodes after that wait for the next call.
LIVE_USE_ROWS = 24
#: The fullest filesystems of a node.
LIVE_USE_FILESYSTEMS = 2
ARTIFACTS_DEFAULT_LIMIT = 12
ARTIFACTS_MAXIMUM_LIMIT = 100
#: The deploy profiles one artifact names.
ARTIFACT_DEPLOY_PROFILES = 2
READY_TO_DEPLOY_DEPLOY_PROFILES = 10
ERROR_CHARACTERS = 300


class FilesystemUse(BaseModel):
    model_config = _STRICT

    device: str
    used_percent: float
    available_bytes: int


class GpuUse(BaseModel):
    """``*_window_average`` and ``*_window_maximum`` are over the last 15 minutes, null
    when nothing was measured; everything else is the newest sample."""

    model_config = _STRICT

    gpu_uuid: str
    model_name: str
    health: str
    gpu_utilization_percent: float
    gpu_utilization_percent_window_average: float | None
    vram_used_bytes: int
    vram_total_bytes: int
    temperature_celsius: float
    temperature_celsius_window_maximum: float | None
    power_usage_watts: float
    power_limit_enforced_watts: float | None
    throttle_reason_names: list[str]


class ContainerUse(BaseModel):
    model_config = _STRICT

    routing_model_id: str | None
    inference_service_replica_id: str
    container_name: str
    #: Of the whole machine, as the node's own.
    cpu_utilization_percent: float | None
    cpu_utilization_percent_window_maximum: float | None
    memory_used_bytes: float | None
    memory_used_bytes_window_maximum: float | None
    #: Null: no limit.
    memory_limit_bytes: int | None


class InferenceNodeLiveUse(BaseModel):
    model_config = _STRICT

    display_name: str
    inference_node_id: str
    connection_status: str
    #: Null, like every value of the newest sample: the node sent none in the last seconds.
    observed_at: str | None
    cpu_utilization_percent: float | None
    cpu_utilization_percent_window_average: float | None
    memory_used_bytes: int | None
    memory_total_bytes: int | None
    swap_used_bytes: int | None
    fullest_filesystems: list[FilesystemUse]
    gpus: list[GpuUse]
    containers: list[ContainerUse]


class LiveUseResponse(BaseModel):
    model_config = _STRICT

    inference_nodes: list[InferenceNodeLiveUse]
    total: int
    #: Not described here: name one in inference_node_id.
    inference_nodes_left_out: list[str]
    #: Why the containers and the window values are missing; null when they are not.
    window_unavailable_reason: str | None


def _average(points: Sequence[TimeSeriesPoint]) -> float | None:
    return round(sum(point.value for point in points) / len(points), 1) if points else None


def _maximum(points: Sequence[TimeSeriesPoint]) -> float | None:
    return round(max(point.value for point in points), 1) if points else None


def _newest(points: Sequence[TimeSeriesPoint]) -> float | None:
    return round(points[-1].value, 1) if points else None


def _gpu_use(gpu: InferenceNodeGpuStats, window: InferenceNodeUsageHistory | None) -> GpuUse:
    history = next((each for each in window.gpus if each.gpu_uuid == gpu.gpu_uuid), None) if window else None
    return GpuUse(
        gpu_uuid=gpu.gpu_uuid,
        model_name=gpu.model_name,
        health=gpu.health,
        gpu_utilization_percent=round(gpu.gpu_utilization_percent, 1),
        gpu_utilization_percent_window_average=_average(history.utilization_percent) if history else None,
        vram_used_bytes=gpu.vram_used_bytes,
        vram_total_bytes=gpu.vram_total_bytes,
        temperature_celsius=gpu.temperature_celsius,
        temperature_celsius_window_maximum=_maximum(history.temperature_celsius) if history else None,
        power_usage_watts=round(gpu.power_usage_watts, 1),
        power_limit_enforced_watts=gpu.power_limit_enforced_watts,
        throttle_reason_names=gpu.throttle_reason_names,
    )


def _container_use(
    container: ContainerUsageHistory, model_of_replica: dict[str, str | None]
) -> ContainerUse:
    return ContainerUse(
        routing_model_id=model_of_replica.get(container.inference_service_replica_id),
        inference_service_replica_id=container.inference_service_replica_id,
        container_name=container.container_name,
        cpu_utilization_percent=_newest(container.cpu_utilization_percent),
        cpu_utilization_percent_window_maximum=_maximum(container.cpu_utilization_percent),
        memory_used_bytes=_newest(container.memory_used_bytes),
        memory_used_bytes_window_maximum=_maximum(container.memory_used_bytes),
        memory_limit_bytes=container.memory_limit_bytes,
    )


def _node_live_use(
    entry: InferenceNodeInventoryEntry,
    window: InferenceNodeUsageHistory | None,
    model_of_replica: dict[str, str | None],
) -> InferenceNodeLiveUse:
    stats = entry.stats
    host = stats.host if stats else None
    measured = [each for each in host.filesystem_usage if each.error is None] if host else []
    return InferenceNodeLiveUse(
        display_name=entry.overview.display_name,
        inference_node_id=entry.inference_node_id,
        connection_status=entry.overview.connection_status,
        observed_at=stats.observed_at if stats else None,
        cpu_utilization_percent=round(host.cpu_utilization_percent, 1) if host else None,
        cpu_utilization_percent_window_average=_average(window.cpu_utilization_percent) if window else None,
        memory_used_bytes=host.memory_used_bytes if host else None,
        memory_total_bytes=host.memory_total_bytes if host else None,
        swap_used_bytes=host.swap_used_bytes if host else None,
        fullest_filesystems=[
            FilesystemUse(
                device=each.device,
                used_percent=round(each.used_percent, 1),
                available_bytes=each.available_bytes,
            )
            for each in sorted(measured, key=lambda each: -each.used_percent)[:LIVE_USE_FILESYSTEMS]
        ],
        gpus=[_gpu_use(gpu, window) for gpu in stats.gpu_devices_by_id.values()] if stats else [],
        containers=[
            _container_use(container, model_of_replica) for container in window.containers
        ] if window else [],
    )


def live_use(
    inventory: InferenceNodeInventorySnapshot,
    history: InferenceNodeUsageHistorySnapshot,
    model_of_replica: dict[str, str | None],
    inference_node_id: str | None = None,
) -> LiveUseResponse:
    entries = inventory.inference_nodes_by_id
    if inference_node_id is not None:
        if inference_node_id not in entries:
            raise LookupError(
                f"No active inference node has the id {inference_node_id}. "
                "inference_nodes_read, operation overview, lists them."
            )
        entries = {inference_node_id: entries[inference_node_id]}
    answered: list[InferenceNodeLiveUse] = []
    left_out: list[str] = []
    rows = 0
    for node_id, entry in entries.items():
        node = _node_live_use(entry, history.inference_nodes_by_id.get(node_id), model_of_replica)
        rows += 1 + len(node.gpus) + len(node.containers)
        # The first node is answered whatever its size.
        if answered and rows > LIVE_USE_ROWS:
            left_out.append(node_id)
        else:
            answered.append(node)
    return LiveUseResponse(
        inference_nodes=answered,
        total=len(entries),
        inference_nodes_left_out=left_out,
        window_unavailable_reason=history.error.message if history.error else None,
    )


@router.get("/live-use", **agents_only())
async def get_inference_node_live_use(
    database_session: Annotated[AsyncSession, Depends(get_session)],
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_READ))],
    inference_node_id: Annotated[
        uuid.UUID | None, Query(description="This inference node only.")
    ] = None,
) -> LiveUseResponse:
    """How busy each inference node is now: CPU, memory, disk, each GPU's use, memory,
    temperature and power, and the CPU and memory of each model's containers.

    An earlier moment, or the course over time: time_series_read.
    """
    from control_plane.inference_services import inference_service_views

    inventory = await SNAPSHOT_CHANNELS[INFERENCE_NODE_INVENTORY_CHANNEL].snapshot(None)
    channel = SNAPSHOT_CHANNELS[INFERENCE_NODE_USAGE_HISTORY_CHANNEL]
    if channel.window_choices is None:
        raise RuntimeError("The usage history channel has no window to read")
    history = await channel.snapshot(
        channel.window_choices.default()
    )
    services = await inference_service_views(database_session, observed_progress_cache_of(request))
    try:
        return live_use(
            InferenceNodeInventorySnapshot.model_validate(inventory),
            InferenceNodeUsageHistorySnapshot.model_validate(history),
            {
                replica.inference_service_replica_id: service.routing_model_id
                for service in services
                for replica in service.replicas
            },
            str(inference_node_id) if inference_node_id else None,
        )
    except LookupError as error:
        raise HTTPException(status.HTTP_404_NOT_FOUND, str(error.args[0])) from error


ArtifactKind = Literal["model_weights", "model_image", "benchmark_file_set"]


class ArtifactRow(BaseModel):
    model_config = _STRICT

    #: As wait_for_change takes it. Weights and benchmark files: "<provider>/<cache key>",
    #: which remove and retry take apart; an image: its model_image_id.
    artifact_id: str
    kind: ArtifactKind
    inference_node_id: str
    state: ModelArtifactDisplayKind
    size_bytes: int | None
    #: What deleting it alone frees; less than its size when it shares files.
    unshared_size_bytes: int | None
    completed_bytes: int | None
    eta_seconds: int | None
    error_message: str | None
    error_report_id: str | None
    #: The deployed models that use it now. Empty: it can be removed.
    used_by_routing_model_ids: list[str | None]
    #: When a replica that used it last stopped on this node (node clock). Use now:
    #: used_by_routing_model_ids. None: no replica stopped since the node records it,
    #: or not the node's own (not created or pulled by it). Benchmark files: None.
    last_used_at: datetime | None
    #: The first 2 that need it, deployed or not.
    deploy_profile_paths: list[str]


class StorageUse(BaseModel):
    model_config = _STRICT

    display_name: str
    inference_node_id: str
    storage_id: str
    used_bytes: int
    available_bytes: int
    error_message: str | None


class ReadyDeployProfile(BaseModel):
    model_config = _STRICT

    deploy_profile_path: str
    inference_node_id: str


class ModelArtifactsOverviewResponse(BaseModel):
    model_config = _STRICT

    #: Not downloaded first, then the largest.
    artifacts: list[ArtifactRow]
    total: int
    #: Of all that match, also those over the limit.
    total_size_bytes: int
    storage: list[StorageUse]
    #: Downloaded completely, not deployed there. The first 10.
    ready_to_deploy: list[ReadyDeployProfile]
    ready_to_deploy_count: int


def _artifact_row(
    inference_node_id: str,
    artifact_id: str,
    kind: ArtifactKind,
    artifact: ModelWeightStatus | ModelImageStatus | BenchmarkFileSetStatus,
) -> ArtifactRow:
    state = artifact.display_state
    return ArtifactRow(
        artifact_id=artifact_id,
        kind=kind,
        inference_node_id=inference_node_id,
        state=state.kind,
        size_bytes=state.size_bytes,
        unshared_size_bytes=(
            artifact.unshared_size_bytes if isinstance(artifact, ModelWeightStatus) else None
        ),
        completed_bytes=state.completed_bytes,
        eta_seconds=state.eta_seconds,
        error_message=crop_text(state.error_message, ERROR_CHARACTERS)[0] if state.error_message else None,
        error_report_id=state.error_report_id,
        used_by_routing_model_ids=[
            service.routing_model_id for service in artifact.usage.inference_services
        ],
        last_used_at=(
            artifact.last_used_at
            if isinstance(artifact, ModelWeightStatus | ModelImageStatus)
            else None
        ),
        deploy_profile_paths=[
            profile.deploy_profile_path
            for profile in artifact.usage.deploy_profiles[:ARTIFACT_DEPLOY_PROFILES]
        ],
    )


def _artifact_rows(node: InferenceNodeModelArtifactInventory) -> list[ArtifactRow]:
    node_id = node.inference_node_id
    return [
        *(_artifact_row(node_id, key, "model_weights", each) for key, each in node.model_weights_by_id.items()),
        *(_artifact_row(node_id, key, "model_image", each) for key, each in node.model_images_by_id.items()),
        *(
            _artifact_row(node_id, key, "benchmark_file_set", each)
            for key, each in node.benchmark_file_sets_by_id.items()
        ),
    ]


def model_artifacts_overview(
    snapshot: ModelArtifactInventorySnapshot,
    *,
    query: str | None = None,
    in_use: bool | None = None,
    inference_node_id: str | None = None,
    limit: int = ARTIFACTS_DEFAULT_LIMIT,
) -> ModelArtifactsOverviewResponse:
    nodes = snapshot.inference_nodes_by_id
    if inference_node_id is not None:
        if inference_node_id not in nodes:
            raise LookupError(
                f"No active inference node has the id {inference_node_id}. "
                "inference_nodes_read, operation overview, lists them."
            )
        nodes = {inference_node_id: nodes[inference_node_id]}
    words = (query or "").casefold().split()
    rows = [
        row
        for node in nodes.values()
        for row in _artifact_rows(node)
        if (in_use is None or bool(row.used_by_routing_model_ids) == in_use)
        and all(word in " ".join((row.artifact_id, *row.deploy_profile_paths)).casefold() for word in words)
    ]
    rows.sort(key=lambda row: (row.state == "downloaded", -(row.size_bytes or 0), row.artifact_id))
    ready = [
        ReadyDeployProfile(
            deploy_profile_path=profile.deploy_profile_path, inference_node_id=node.inference_node_id
        )
        for node in nodes.values()
        for profile in node.ready_to_deploy_deploy_profiles
    ]
    return ModelArtifactsOverviewResponse(
        artifacts=rows[:limit],
        total=len(rows),
        total_size_bytes=sum(row.size_bytes or 0 for row in rows),
        storage=[
            StorageUse(
                display_name=node.display_name,
                inference_node_id=node.inference_node_id,
                storage_id=each.storage_id,
                used_bytes=each.used_bytes,
                available_bytes=each.available_bytes,
                error_message=crop_text(each.error.message, ERROR_CHARACTERS)[0] if each.error else None,
            )
            for node in nodes.values()
            for each in node.storage
        ],
        ready_to_deploy=ready[:READY_TO_DEPLOY_DEPLOY_PROFILES],
        ready_to_deploy_count=len(ready),
    )


@router.get("/model-artifacts/overview", **agents_only())
async def get_model_artifacts_overview(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    _user: Annotated[User, Depends(require_permission(Permission.MODEL_ARTIFACTS_READ))],
    query: Annotated[
        str | None, Query(max_length=200, description="Words in its name or deploy profile.")
    ] = None,
    in_use: Annotated[
        bool | None, Query(description="false: only what no deployed model uses.")
    ] = None,
    inference_node_id: Annotated[
        uuid.UUID | None, Query(description="This inference node only.")
    ] = None,
    limit: Annotated[
        int, Query(ge=1, le=ARTIFACTS_MAXIMUM_LIMIT, description="Artifacts to answer; total counts all.")
    ] = ARTIFACTS_DEFAULT_LIMIT,
) -> ModelArtifactsOverviewResponse:
    """The model weights, container images and benchmark files on every inference node:
    download state, size, which deployed models use them, the disk space left, and the
    deploy profiles ready to deploy without a download."""
    snapshot = await build_model_artifact_inventory(
        database_session, observed_progress_cache_of(request)
    )
    try:
        return model_artifacts_overview(
            snapshot,
            query=query,
            in_use=in_use,
            inference_node_id=str(inference_node_id) if inference_node_id else None,
            limit=limit,
        )
    except LookupError as error:
        raise HTTPException(status.HTTP_404_NOT_FOUND, str(error.args[0])) from error


__all__ = ["live_use", "model_artifacts_overview", "router"]
