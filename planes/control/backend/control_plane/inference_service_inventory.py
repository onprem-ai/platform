"""One inference service inventory payload, merged from PostgreSQL and Redis.

What the operator asked for (the desired service and replica rows, with the artifacts
and GPUs its deployment plan references, and the node they are placed on) is merged with
what the node reports (the observed status row) and with the progress Redis holds. The
desired half is always present, so a replica whose node has not reported yet still says
where it runs and what it was allocated instead of rendering as a blank row. REST and the
``inference_service_inventory`` Socket.IO channel build the same models, so a browser
sees one shape whichever way it asked.

Every replica view carries its deploy stage and the stage's reason, computed here
rather than re-derived in the panel (``control_plane.replica_deploy_stages`` holds the
rules): the node's session lease, the service's test requests, and the stored facts
-- a node that stopped reporting keeps its last words forever, and a stage that only
read them would paint a dead inference service green. The snapshot also carries each
model name's availability, derived from the stages of its replicas.

Phases, container states, and health are protobuf enum names, exactly as ``ResourcePhase``
names already travel; the frontend owns the one function that turns a name into an
operator label.
"""

from typing import Any

import uuid
from datetime import UTC, datetime

from pydantic import BaseModel, ConfigDict
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.replica_reasons import replica_failure_headline
from control_plane.config import settings
from control_plane.error_detail import ErrorDetailView
from control_plane.gpu_memory_allocation import GpuVramLedgerEntry, read_gpu_vram_ledgers
from control_plane.host_ram_allocation import HostRamLedger, read_host_ram_ledgers
from control_plane.hardware_catalog import read_hardware_catalog
from control_plane.inference_node_liveness import connection_status_of_inference_node
from control_plane.inference_nodes import (
    InferenceNodeResponse,
    read_inference_nodes,
)
from control_plane.inference_service_replica_ingest import (
    FAILED_REPLICA_PHASE,
    FAILED_RESOURCE_PHASE,
    PENDING_REPLICA_PHASE,
    READY_REPLICA_PHASE,
    UNSPECIFIED_REPLICA_PHASE,
)
from control_plane.models import (
    ObservedInferenceNodeMaintenanceRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaCachedFileSetMountRow,
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    EnvFileRow,
    EnvFileVersionRow,
    InferenceNodeRow,
    ObservedInferenceGatewayRouteRow,
    ObservedInferenceServiceReplicaEventRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    InferenceServiceReplicaProgressSnapshot,
    ReplicaGpuMeasurement,
    TransferProgressSnapshot,
)
from control_plane.metrics_unsuccessful_requests import (
    RecentClientTraffic,
    read_recent_client_traffic,
)
from control_plane.replica_deploy_stages import (
    SERVING_STAGES,
    STOPPING,
    ModelReplicaStage,
    ModelTraffic,
    NodeFacts,
    ReplicaDeployStage,
    ReplicaFacts,
    ReplicaTraffic,
    ReplicaStageVerdict,
    RoutingModelAvailability,
    ServiceTestRequestResult,
    model_availability,
    replica_stage,
    status_summary,
)
from control_plane.service_api_keys import service_api_key_name
from control_plane.service_uptime import service_test_request_results
from control_plane.victoria_metrics import process_victoria_metrics_queries
from control_plane.stored_moments import as_utc
from control_plane.telemetry import InferenceNodeTelemetryCache, read_latest_telemetry

#: The event kind the node writes when a replica changes phase.
_PHASE_CHANGED_EVENT_KIND = "phase-changed"
#: The transfer phases of a download or pull still moving bytes.
_TRANSFER_PHASES_IN_FLIGHT = frozenset(
    {"TRANSFER_PHASE_QUEUED", "TRANSFER_PHASE_DOWNLOADING", "TRANSFER_PHASE_VERIFYING"}
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class DesiredGpuAllocationView(BaseModel):
    """One GPU the operator selected for this replica, from its GPU assignment, and the
    VRAM the replica booked on it.

    Present from the moment of the deploy, before the node has reported anything, so a
    replica waiting for its weights still shows which GPU it will run on and what it
    booked there. One entry per selected GPU.
    """

    model_config = _STRICT

    gpu_uuid: str
    # The VRAM this replica booked on the GPU at deploy: its allocated VRAM.
    vram_allocated_bytes: int
    # The VRAM the replica's engine is held to there by its own memory flag; None when
    # its engine sets none, so nothing holds it to the booking.
    vram_engine_limit_bytes: int | None
    # What the replica's own processes are measured using on the GPU; None when the
    # node has not measured it (not running yet, or no per-process attribution).
    vram_used_bytes: int | None = None
    # The replica uses more than it booked, and so takes memory its neighbours on the
    # GPU were promised. False when use is not measured.
    vram_used_above_allocated: bool = False


class GpuAllocationView(BaseModel):
    """What the node reports it actually allocated, and measures it using.

    Under GPU stacking several replicas share one GPU:
    ``vram_used_bytes`` and the utilization samples are this replica's own
    attributed share, and ``vram_used_by_other_processes_bytes`` is a
    per-GPU value repeated on every replica holding the GPU — the memory
    other processes hold on it. Zero means unknown, the wire fields'
    convention.
    """

    model_config = _STRICT

    gpu_uuid: str
    # This replica's attributed share, from Redis; 0 when unknown or while
    # Redis is unavailable.
    vram_used_bytes: int
    vram_used_by_other_processes_bytes: int
    sm_utilization_percent: float
    memory_bandwidth_utilization_percent: float
    encoder_utilization_percent: float
    decoder_utilization_percent: float


class PortAllocationView(BaseModel):
    model_config = _STRICT

    container_port: int
    host_port: int
    host_address: str
    protocol: str
    exposure: str = "INGRESS_EXPOSURE_UNSPECIFIED"
    # The ``ContainerStatusView.name`` publishing this port; None when the node named
    # none (a direct-process engine's port).
    container_name: str | None = None


class InferenceGatewayRouteView(BaseModel):
    """Whether requests can reach a replica through the API gateways. As the replica's
    ``inference_gateway_route``: all API gateways taken together, ROUTABLE when at least
    one accepted the route, ``api_gateway_control_plane_node_id`` null. As an entry of
    its ``inference_gateway_routes``: one API gateway's acknowledgement, the API gateway
    named by the control-plane machine it runs on."""

    model_config = _STRICT

    phase: str
    inference_gateway_session_id: str | None
    changed_at: datetime | None
    error: ErrorDetailView | None
    api_gateway_control_plane_node_id: str | None


class ContainerStatusView(BaseModel):
    """One container of a replica, and everything known about it.

    The one record per container: a new fact about a container is a new field here,
    joined on the control plane, so the panel renders a container without matching
    anything itself. ``port_allocations`` is the replica's list narrowed to the ports
    this container publishes; the replica keeps its complete list for consumers that
    do not care which container a port belongs to.
    """

    model_config = _STRICT

    name: str
    state: str
    health: str
    exit_code: int
    restart_count: int
    started_at: datetime | None
    status_message: str
    # The model image the container runs, from the replica's deployment plan; None when
    # the node named none.
    model_image_id: str | None = None
    port_allocations: list[PortAllocationView] = []
    # What the container runtime on the node calls it, for an operator reading
    # ``docker ps`` or the runtime's log there: its name, its full id, and the image id
    # it was created from. None when the workload is not a container, or the runtime
    # no longer knows it.
    runtime_container_name: str | None = None
    runtime_container_id: str | None = None
    runtime_image_id: str | None = None
    # When it last stopped; None while it has not stopped since it started.
    finished_at: datetime | None = None
    # Whether the kernel killed its process for running out of memory.
    oom_killed: bool = False


class PinnedEnvFileView(BaseModel):
    """One env file version a replica runs with. Never its bytes or its variables."""

    model_config = _STRICT

    # The position in the plan's ``env_file:`` lists: later overrides earlier.
    position: int
    env_file_id: str
    # The env file's name now; ``env_file_name_as_rendered`` is the filename the plan
    # names, fixed until the next deploy.
    env_file_name: str
    env_file_name_as_rendered: str
    # Where a mounted env file appears in the replica's containers, read-only; None for
    # an env file read as variables.
    container_path: str | None
    env_file_version_id: str
    env_file_version_number: int
    env_file_sha256: str
    # The pinned version was hard-deleted: the replica cannot start again with it.
    env_file_version_deleted: bool
    # The env file's newest version that was not deleted; None when every version was.
    newest_env_file_version_number: int | None
    # A newer version exists than the one pinned; a restart pins it.
    behind_newest_env_file_version: bool


class InferenceServiceReplicaView(BaseModel):
    model_config = _STRICT

    inference_service_replica_id: str
    inference_service_id: str
    # The inference node this replica is placed on; a replica always has one.
    inference_node_id: str
    # The deploy profile the replica's service was deployed from, named by its pair: the
    # model catalog it was read from, and its id there (an id is unique only within its
    # catalog). Whatever the catalog's source -- built in, pushed, or git -- the pair is
    # the same.
    # None when the profile was sent with the deploy and is in no catalog.
    model_catalog_id: str | None
    deploy_profile_path: str
    # The catalog commit this replica's profile was read at (a row of GET
    # /api/v1/model-catalog/deploy-profiles/revisions/list, or a commit between two of
    # its rows). Answered per replica, so a reader never assumes every replica of a
    # service runs the same one. None for a replica deployed before revisions were
    # recorded.
    model_catalog_revision_id: str | None
    # Whether the service's profile in its catalog now differs from the catalog profile
    # the service was deployed from: True after a change to the profile's files in the
    # catalog, which redeploy applies; None when the catalog no longer lists the profile.
    deploy_profile_changed_since_deploy: bool | None
    # Whether the service runs its profile with files the operator replaced at deploy.
    deploy_profile_edited: bool
    # Why redeploy is not available for the service, in operator words; None when it is.
    redeploy_unavailable_reason: str | None
    # The model name clients send as `model` to reach this replica's service; None when
    # the service has no name and answers only to its inference service id. It is the
    # service's label, so every replica of one service carries the same one, and several
    # services may carry the same label; it identifies nothing.
    routing_model_id: str | None
    # The API gateway path that reaches this replica's service's main API (its OpenAI,
    # else Anthropic, else first passthrough path prefix's container and port), any replica of it:
    # ``/_debug/services/<inference service id>/<container>/<port>/``. What a client
    # uses for a service with no model name. None for a service deployed without the
    # container and port recorded.
    debug_service_path: str | None
    requested_at: datetime
    # From the replica's deployment plan index: what this replica mounts and runs.
    model_weight_directories: list[str]
    model_image_ids: list[str]
    # The env files the replica runs with, in plan order.
    pinned_env_files: list[PinnedEnvFileView]
    # When an operator removed the replica (undeploy, or set-replicas without it); null
    # while it is wanted. A removed replica stays listed, as Stopping, until its
    # inference node's snapshot no longer contains it.
    removal_requested_at: datetime | None
    # InferenceServiceReplicaPhase enum name.
    phase: str
    # The deploy's progress on its way to READY, 1-100; None when there is no progress
    # to show: the replica is ready, pending, stopping, stopped or failed (the node
    # reports 0 for those), or the node's progress is not known right now.
    progress_percent: int | None
    # The inference node's own detail line for the replica, whole: the dependency wait
    # with every missing artifact, the health check error. The stage reason carries it
    # behind the info icon.
    status_message: str
    # A short line for under the replica's pills: what the replica's phase means for
    # the model, with its progress. The node's detail line is the stage reason's.
    status_summary: str
    # The deploy's console log stream id, as the node minted it; empty when no
    # stream exists (a direct-process replica, an adopted one, a node without the
    # console log seams wired). The console log panel binds it.
    console_log_stream_id: str
    # What was asked for (always present) and what the node reports and measures (only
    # once it has reported): the desired allocation is the answer while the observed
    # overlay is still empty.
    desired_gpu_allocations: list[DesiredGpuAllocationView]
    gpu_allocations: list[GpuAllocationView]
    port_allocations: list[PortAllocationView]
    # The ports no reported container publishes: a direct-process engine's port, which
    # belongs to no container, or a port whose container the node did not name. Every
    # other port is on its container in ``containers``.
    port_allocations_without_container: list[PortAllocationView]
    inference_gateway_route: InferenceGatewayRouteView | None
    # One entry per API gateway, sorted by its control-plane machine; empty while the
    # node reports none (an API gateway that does not name itself).
    inference_gateway_routes: list[InferenceGatewayRouteView]
    containers: list[ContainerStatusView]
    error: ErrorDetailView | None
    # The error's code in a few words ("Not enough VRAM"), for the bold line beside
    # the replica; null exactly when ``error`` is. The list is replica_reasons.
    error_headline: str | None
    observed_at: datetime | None
    # Where the replica is on its way to serving, and whether that is expected:
    # PREPARING (downloading, GPUs not held), BLOCKED (every download it waits for
    # failed; an operator action resolves it), STARTING (GPUs held, engine starting,
    # route registering, first test request), SERVING, SATURATED (serving clients at
    # its capacity: its test request was turned away for load while clients got
    # answers), UNAVAILABLE (it should serve and something between a client and the
    # engine is broken), FAILED, STOPPING.
    deploy_stage: ReplicaDeployStage
    # The stage's reason in operator words: what the replica does or waits for, or
    # what is broken and where to look. Null exactly when the stage is SERVING.
    deploy_stage_reason: str | None
    # Clients reach this replica through the API gateway now: true exactly when the
    # stage is SERVING or SATURATED.
    serving: bool


class InferenceNodeInferenceServiceReplicaInventory(BaseModel):
    model_config = _STRICT

    inference_node_id: str
    display_name: str
    connection_status: str
    inference_gateway_connection: dict | None
    execution_class: str
    inference_service_replicas_by_id: dict[str, InferenceServiceReplicaView]
    # Every GPU of the node with its total, allocated, used and free VRAM, keyed by GPU
    # UUID: what the Servers page shows per GPU, and what a deploy plans against.
    gpu_vram_by_uuid: dict[str, GpuVramLedgerEntry]
    # The node's host RAM: its total, what its replicas booked at deploy, what their
    # containers hold, and what is free (negative: overbooked). What the Servers page
    # shows in the node's RAM box, and what a deploy plans against. The host RAM
    # reserve and the memory programs outside the replicas hold are not counted.
    host_ram: HostRamLedger


class RoutingModelAvailabilityView(BaseModel):
    """Whether a client sending one model name gets an answer, from its replicas' stages.

    Counted replicas are those expected to serve now: SERVING, SATURATED, UNAVAILABLE,
    BLOCKED or FAILED. A replica PREPARING, STARTING or STOPPING is not counted, so one
    replica serving while two deploy is SERVING. A real fault wins over load:
    NOT_SERVING > DEGRADED > SATURATED > SERVING.

    - SERVING: every counted replica serves.
    - SATURATED: every counted replica serves (a saturated one counts as serving), and a
      replica is saturated or clients were turned away for load (at least 3 refusals and
      5% of the model's requests in the last 5 minutes, while others got answers).
    - DEGRADED: at least one counted replica serves and at least one does not, or a
      serving replica's newest test request failed (fewer times in a row than make it
      unavailable).
    - DEPLOYING: no replica serves, none is counted, and one is PREPARING or STARTING.
    - NOT_SERVING: no replica serves, and one is counted or none is coming up.
    """

    model_config = _STRICT

    routing_model_id: str
    availability: RoutingModelAvailability
    # The first reason in the order an operator checks (node, test request, report age,
    # gateway connection, route, phase), naming the replica's inference node. Null
    # exactly when SERVING.
    availability_reason: str | None
    serving_replica_count: int
    counted_replica_count: int
    replica_count: int
    # At least one replica's inference node is lost: not heard from past the bound
    # after which an undeploy removes the record instead of waiting for the node.
    inference_node_lost: bool


class InferenceServiceInventorySnapshot(BaseModel):
    model_config = _STRICT

    generated_at: datetime
    inference_nodes_by_id: dict[str, InferenceNodeInferenceServiceReplicaInventory]
    # Every model name a replica carries, with its availability. Replicas without a
    # model name are reachable only by their inference service id and are not here.
    routing_models_by_id: dict[str, RoutingModelAvailabilityView]


def _combined_route_view(
    observed: ObservedInferenceServiceReplicaStatusRow | None,
) -> InferenceGatewayRouteView | None:
    """The replica's route status over every API gateway, None until the node reported
    one."""
    if observed is None or observed.inference_gateway_route_phase is None:
        return None
    return InferenceGatewayRouteView(
        phase=observed.inference_gateway_route_phase,
        inference_gateway_session_id=observed.inference_gateway_session_id,
        changed_at=as_utc(observed.inference_gateway_route_changed_at),
        error=(
            ErrorDetailView.model_validate(observed.inference_gateway_route_error)
            if observed.inference_gateway_route_error is not None
            else None
        ),
        api_gateway_control_plane_node_id=None,
    )


def _api_gateway_route_view(route: ObservedInferenceGatewayRouteRow) -> InferenceGatewayRouteView:
    return InferenceGatewayRouteView(
        phase=route.phase,
        inference_gateway_session_id=route.inference_gateway_session_id,
        changed_at=as_utc(route.changed_at),
        error=ErrorDetailView.model_validate(route.error) if route.error is not None else None,
        api_gateway_control_plane_node_id=str(route.api_gateway_control_plane_node_id),
    )


def _status_message_of(
    progress: Any | None, observed: Any | None
) -> str:
    """The status message from whichever record carries one, empty when neither."""
    if progress is not None:
        return progress.status_message
    if observed is not None:
        return observed.status_message
    return ""


# The phases the observed row carries while the node has said nothing about the replica
# itself. A refusal never moves them: the node does not track a replica it refused.
_UNREPORTED_REPLICA_PHASES = frozenset({PENDING_REPLICA_PHASE, UNSPECIFIED_REPLICA_PHASE})


def _observed_phase(observed: ObservedInferenceServiceReplicaStatusRow | None) -> str:
    """The operator-facing phase of one replica, merged from the row's two phase columns.

    ``phase`` is what the node reported about a replica it tracks; ``resource_phase`` is
    what it reported about applying the desired state. A replica the node *refused* is
    never tracked, so its ``phase`` stays PENDING while the refusal lives in
    ``resource_phase`` and ``error``. Reporting PENDING there would tell the operator the
    replica is waiting its turn when nothing will ever happen to it, so a failed resource
    result surfaces as FAILED until the node reports a phase of its own.
    """
    if observed is None:
        return PENDING_REPLICA_PHASE
    if (
        observed.phase in _UNREPORTED_REPLICA_PHASES
        and observed.resource_phase == FAILED_RESOURCE_PHASE
    ):
        return FAILED_REPLICA_PHASE
    return observed.phase


def _unknown_gpu_measurement() -> ReplicaGpuMeasurement:
    """The zero measurement a GPU without cached progress reports.

    Zero is the wire fields' unknown convention, so a replica the progress
    cache says nothing about — Redis unavailable, or the node's report not
    yet cached — renders the same unknown the node itself sends.
    """
    return ReplicaGpuMeasurement(
        vram_used_bytes=0,
        vram_used_by_other_processes_bytes=0,
        sm_utilization_percent=0.0,
        memory_bandwidth_utilization_percent=0.0,
        encoder_utilization_percent=0.0,
        decoder_utilization_percent=0.0,
    )


class _ReplicaPlanIndex(BaseModel):
    """What one replica's records say it holds and runs, read beside the replica row."""

    model_config = _STRICT

    gpu_allocations: list[DesiredGpuAllocationView] = []
    model_weight_directories: list[str] = []
    model_image_ids: list[str] = []
    pinned_env_files: list[PinnedEnvFileView] = []


async def _replica_plan_indexes(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> dict[str, _ReplicaPlanIndex]:
    """The GPUs, weight directories and images of every named replica, in plan order."""
    indexes = {
        inference_service_replica_id: _ReplicaPlanIndex()
        for inference_service_replica_id in inference_service_replica_ids
    }
    for assignment in (
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaGpuAssignmentRow)
            .where(
                DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id.in_(
                    inference_service_replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaGpuAssignmentRow.position)
        )
    ).all():
        indexes[assignment.inference_service_replica_id].gpu_allocations.append(
            DesiredGpuAllocationView(
                gpu_uuid=assignment.gpu_uuid,
                vram_allocated_bytes=assignment.vram_allocated_bytes,
                vram_engine_limit_bytes=assignment.vram_engine_limit_bytes,
            )
        )
    for replica_id, directory in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaCachedFileSetMountRow.cached_file_set_path,
            )
            .where(
                DesiredInferenceServiceReplicaCachedFileSetMountRow.inference_service_replica_id.in_(
                    inference_service_replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaCachedFileSetMountRow.position)
        )
    ).tuples():
        indexes[replica_id].model_weight_directories.append(directory)
    for replica_id, model_image_id in (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaModelImageRow.model_image_id,
            )
            .where(
                DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id.in_(
                    inference_service_replica_ids
                )
            )
            .order_by(DesiredInferenceServiceReplicaModelImageRow.position)
        )
    ).tuples():
        indexes[replica_id].model_image_ids.append(model_image_id)
    await _add_pinned_env_files(database_session, indexes)
    return indexes


async def _add_pinned_env_files(
    database_session: AsyncSession, indexes: dict[str, _ReplicaPlanIndex]
) -> None:
    """Each replica's pinned env files, and whether a newer version exists."""
    pinned_rows = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaPinnedEnvFileRow,
                EnvFileRow.env_file_name,
                EnvFileVersionRow.env_file_version_number,
                EnvFileVersionRow.env_file_sha256,
                EnvFileVersionRow.deleted_at,
            )
            .join(
                EnvFileVersionRow,
                EnvFileVersionRow.env_file_version_id
                == DesiredInferenceServiceReplicaPinnedEnvFileRow.env_file_version_id,
            )
            .join(
                EnvFileRow,
                EnvFileRow.env_file_id == DesiredInferenceServiceReplicaPinnedEnvFileRow.env_file_id,
            )
            .where(
                DesiredInferenceServiceReplicaPinnedEnvFileRow.inference_service_replica_id.in_(
                    list(indexes)
                )
            )
            .order_by(DesiredInferenceServiceReplicaPinnedEnvFileRow.position)
        )
    ).tuples().all()
    if not pinned_rows:
        return
    newest_version_number_by_env_file_id = dict(
        (
            await database_session.execute(
                select(
                    EnvFileVersionRow.env_file_id,
                    func.max(EnvFileVersionRow.env_file_version_number),
                )
                .where(
                    EnvFileVersionRow.env_file_id.in_({pin.env_file_id for pin, *_ in pinned_rows}),
                    EnvFileVersionRow.deleted_at.is_(None),
                )
                .group_by(EnvFileVersionRow.env_file_id)
            )
        )
        .tuples()
        .all()
    )
    for pin, env_file_name, env_file_version_number, env_file_sha256, deleted_at in pinned_rows:
        newest_version_number = newest_version_number_by_env_file_id.get(pin.env_file_id)
        indexes[pin.inference_service_replica_id].pinned_env_files.append(
            PinnedEnvFileView(
                position=pin.position,
                env_file_id=str(pin.env_file_id),
                env_file_name=env_file_name,
                env_file_name_as_rendered=pin.env_file_name_as_rendered,
                container_path=pin.container_path,
                env_file_version_id=str(pin.env_file_version_id),
                env_file_version_number=env_file_version_number,
                env_file_sha256=env_file_sha256,
                env_file_version_deleted=deleted_at is not None,
                newest_env_file_version_number=newest_version_number,
                behind_newest_env_file_version=(
                    newest_version_number is not None
                    and newest_version_number > env_file_version_number
                ),
            )
        )


async def current_deploy_profile_digests(
    database_session: AsyncSession, services: list[DesiredInferenceServiceRow]
) -> dict[tuple[str, str], str]:
    """The content digest each named service's profile has in its catalog now, by
    (model catalog, deploy profile); a profile its catalog no longer lists is absent,
    and so is every profile of a catalog whose state could not be built (its failure
    is reported, and the model list says so)."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    catalog_ids = {
        service.model_catalog_id for service in services if service.model_catalog_id is not None
    }
    profiles = await model_catalog_built_states.deploy_profiles_of(
        database_session, catalog_ids, skip_failed=True, wait_for_current=False
    )
    return {key: profile.deploy_profile_digest for key, profile in profiles.items()}


def deploy_profile_changed_since_deploy(
    service: DesiredInferenceServiceRow, current_digests: dict[tuple[str, str], str]
) -> bool | None:
    """Whether the profile in its catalog now differs from the catalog profile the
    service was deployed from; None when the catalog no longer lists the profile. It
    compares with ``deploy_profile_digest``, never the snapshot: a service that runs an
    operator's edit differs from its catalog by that edit, which is no catalog change."""
    if service.model_catalog_id is None:
        return None
    current = current_digests.get((service.model_catalog_id, service.deploy_profile_path))
    return None if current is None else current != service.deploy_profile_digest


def deploy_profile_edited(service: DesiredInferenceServiceRow) -> bool:
    """Whether the service runs its catalog profile with files the operator replaced at
    deploy: its snapshot differs from the catalog profile it was read from."""
    return service.deployed_profile_snapshot_digest != service.deploy_profile_digest


#: Why redeploy is not offered for a service whose profile was edited at deploy: a
#: redeploy renders every replica from the catalog's profile, so the edit would be lost.
REDEPLOY_UNAVAILABLE_EDITED_REASON = (
    "Redeploy is not available: this model runs a deploy profile edited at deploy, and a "
    "redeploy would replace the edit with the catalog's version. To run the catalog's "
    "version, deploy it as a new model, then undeploy this one."
)
#: Why redeploy is not offered for a service whose profile is in no catalog.
REDEPLOY_UNAVAILABLE_NO_CATALOG_REASON = (
    "Redeploy is not available: this model runs a deploy profile that is in no catalog; it "
    "was sent with the deploy. Save the profile into a catalog first (API: POST "
    "/api/v1/model-catalog/catalogs/files/save-running-deploy-profile)."
)
#: Why redeploy is not offered for a service whose profile its catalog no longer lists.
REDEPLOY_UNAVAILABLE_UNLISTED_REASON = (
    "Redeploy is not available: the catalog no longer lists this deploy profile."
)


def redeploy_unavailable_reason(
    service: DesiredInferenceServiceRow, current_digests: dict[tuple[str, str], str]
) -> str | None:
    """Why the service cannot be redeployed, in operator words; None when it can."""
    if service.model_catalog_id is None:
        return REDEPLOY_UNAVAILABLE_NO_CATALOG_REASON
    if deploy_profile_edited(service):
        return REDEPLOY_UNAVAILABLE_EDITED_REASON
    if (service.model_catalog_id, service.deploy_profile_path) not in current_digests:
        return REDEPLOY_UNAVAILABLE_UNLISTED_REASON
    return None


def debug_service_path(service: DesiredInferenceServiceRow) -> str | None:
    """The debug path of a service's main API, or None when no container and port
    were recorded for it."""
    for container, port in (
        (service.openai_upstream_container, service.openai_upstream_port),
        (service.anthropic_upstream_container, service.anthropic_upstream_port),
        (
            (service.gateway_path_upstream_containers or [None])[0],
            (service.gateway_path_upstream_ports or [None])[0],
        ),
    ):
        if container is not None and port is not None:
            return f"/_debug/services/{service.inference_service_id}/{container}/{port}/"
    return None


def _replica_view(
    desired: DesiredInferenceServiceReplicaRow,
    service: DesiredInferenceServiceRow,
    plan_index: _ReplicaPlanIndex,
    observed: ObservedInferenceServiceReplicaStatusRow | None,
    progress: InferenceServiceReplicaProgressSnapshot | None,
    api_gateway_routes: list[ObservedInferenceGatewayRouteRow],
    current_digests: dict[tuple[str, str], str],
    node_in_maintenance: bool = False,
) -> InferenceServiceReplicaView:
    measurements_by_uuid = progress.gpu_measurements_by_uuid if progress is not None else {}

    def gpu_allocation_view(allocation: dict) -> GpuAllocationView:
        measurement = measurements_by_uuid.get(
            str(allocation["gpu_uuid"]), _unknown_gpu_measurement()
        )
        return GpuAllocationView(
            gpu_uuid=str(allocation["gpu_uuid"]),
            vram_used_bytes=measurement.vram_used_bytes,
            vram_used_by_other_processes_bytes=measurement.vram_used_by_other_processes_bytes,
            sm_utilization_percent=measurement.sm_utilization_percent,
            memory_bandwidth_utilization_percent=(
                measurement.memory_bandwidth_utilization_percent
            ),
            encoder_utilization_percent=measurement.encoder_utilization_percent,
            decoder_utilization_percent=measurement.decoder_utilization_percent,
        )

    port_allocations = [
        PortAllocationView.model_validate(allocation)
        for allocation in (observed.port_allocations if observed is not None else [])
    ]
    container_names = {
        container["name"] for container in (observed.containers if observed is not None else [])
    }

    return InferenceServiceReplicaView(
        inference_service_replica_id=desired.inference_service_replica_id,
        inference_service_id=desired.inference_service_id,
        inference_node_id=str(desired.inference_node_id),
        model_catalog_id=service.model_catalog_id,
        deploy_profile_path=service.deploy_profile_path,
        model_catalog_revision_id=service.model_catalog_revision_id,
        deploy_profile_changed_since_deploy=deploy_profile_changed_since_deploy(service, current_digests),
        deploy_profile_edited=deploy_profile_edited(service),
        redeploy_unavailable_reason=redeploy_unavailable_reason(service, current_digests),
        routing_model_id=service.routing_model_id,
        debug_service_path=debug_service_path(service),
        requested_at=as_utc(desired.requested_at) or datetime.now(UTC),
        removal_requested_at=as_utc(desired.removal_requested_at),
        model_weight_directories=list(plan_index.model_weight_directories),
        model_image_ids=list(plan_index.model_image_ids),
        pinned_env_files=list(plan_index.pinned_env_files),
        phase=_observed_phase(observed),
        # The contract's 0 is "no progress to show", never a measured zero.
        progress_percent=(
            progress.progress_percent
            if progress is not None and progress.progress_percent > 0
            else None
        ),
        # The cached line carries the elapsed time; the stored one is the last durable
        # line. Neither exists before the node has reported anything.
        status_message=(
            _status_message_of(progress, observed)
        ),
        status_summary=status_summary(
            _observed_phase(observed),
            progress.progress_percent
            if progress is not None and progress.progress_percent > 0
            else None,
            node_in_maintenance=node_in_maintenance,
        ),
        # The deploy's console log stream id, as the node minted it: the panel
        # binds it the moment the deploy starts. Empty when no stream exists.
        console_log_stream_id=(
            observed.console_log_stream_id if observed is not None else ""
        ),
        desired_gpu_allocations=[
            _with_measured_use(allocation, measurements_by_uuid.get(allocation.gpu_uuid))
            for allocation in plan_index.gpu_allocations
        ],
        gpu_allocations=[
            gpu_allocation_view(allocation)
            for allocation in (observed.gpu_allocations if observed is not None else [])
        ],
        port_allocations=port_allocations,
        port_allocations_without_container=[
            allocation
            for allocation in port_allocations
            if allocation.container_name not in container_names
        ],
        inference_gateway_route=_combined_route_view(observed),
        inference_gateway_routes=[_api_gateway_route_view(route) for route in api_gateway_routes],
        containers=[
            _container_status_view(container, port_allocations)
            for container in (observed.containers if observed is not None else [])
        ],
        error=(
            ErrorDetailView.model_validate(observed.error)
            if observed is not None and observed.error is not None
            else None
        ),
        error_headline=(
            replica_failure_headline(str(observed.error.get("code") or "") or None)
            if observed is not None and observed.error is not None
            else None
        ),
        observed_at=(as_utc(observed.observed_at) if observed is not None else None),
        # Placeholders until the stage pass fills them; every builder of these views
        # runs it before they escape this module.
        deploy_stage=ReplicaDeployStage.PREPARING,
        deploy_stage_reason=None,
        serving=False,
    )


def _with_measured_use(
    allocation: DesiredGpuAllocationView, measurement: ReplicaGpuMeasurement | None
) -> DesiredGpuAllocationView:
    """One booking with the replica's measured use on that GPU beside it."""
    used = (
        measurement.vram_used_bytes
        if measurement is not None and measurement.vram_used_bytes > 0
        else None
    )
    return allocation.model_copy(
        update={
            "vram_used_bytes": used,
            "vram_used_above_allocated": used is not None
            and used > allocation.vram_allocated_bytes,
        }
    )


def _container_status_view(
    container: dict, port_allocations: list[PortAllocationView]
) -> ContainerStatusView:
    """One stored container with the facts joined onto it by its name."""
    return ContainerStatusView.model_validate(
        {
            **container,
            "started_at": (
                datetime.fromisoformat(container["started_at"])
                if container.get("started_at") is not None
                else None
            ),
            "finished_at": (
                datetime.fromisoformat(container["finished_at"])
                if container.get("finished_at") is not None
                else None
            ),
            "port_allocations": [
                allocation
                for allocation in port_allocations
                if allocation.container_name == container["name"]
            ],
        }
    )


async def replica_views_by_inference_node_id(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
    inference_node_ids: list[uuid.UUID] | None = None,
) -> dict[uuid.UUID, dict[str, InferenceServiceReplicaView]]:
    """Every desired replica, keyed by node and replica id, merged with what is observed."""
    views, _verdicts, _traffic = await _replica_views_and_stage_verdicts(
        database_session, observed_progress_cache, inference_node_ids
    )
    return views


async def _replica_views_and_stage_verdicts(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    inference_node_ids: list[uuid.UUID] | None,
) -> tuple[
    dict[uuid.UUID, dict[str, InferenceServiceReplicaView]],
    dict[str, ReplicaStageVerdict],
    RecentClientTraffic | None,
]:
    replica_query = select(DesiredInferenceServiceReplicaRow, DesiredInferenceServiceRow).join(
        DesiredInferenceServiceRow,
        DesiredInferenceServiceRow.inference_service_id
        == DesiredInferenceServiceReplicaRow.inference_service_id,
    )
    if inference_node_ids is not None:
        replica_query = replica_query.where(
            DesiredInferenceServiceReplicaRow.inference_node_id.in_(inference_node_ids)
        )
    rows = (
        await database_session.execute(
            replica_query.order_by(
                DesiredInferenceServiceReplicaRow.requested_at,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id,
            )
        )
    ).tuples().all()
    if not rows:
        return {}, {}, None
    observed_by_replica_id = {
        observed.inference_service_replica_id: observed
        for observed in (
            await database_session.scalars(
                select(ObservedInferenceServiceReplicaStatusRow).where(
                    ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id.in_(
                        [desired.inference_service_replica_id for desired, _service in rows]
                    )
                )
            )
        ).all()
    }
    api_gateway_routes_by_replica_id: dict[str, list[ObservedInferenceGatewayRouteRow]] = {}
    for route in (
        await database_session.scalars(
            select(ObservedInferenceGatewayRouteRow)
            .where(
                ObservedInferenceGatewayRouteRow.inference_service_replica_id.in_(
                    [desired.inference_service_replica_id for desired, _service in rows]
                )
            )
            .order_by(ObservedInferenceGatewayRouteRow.api_gateway_control_plane_node_id)
        )
    ).all():
        api_gateway_routes_by_replica_id.setdefault(route.inference_service_replica_id, []).append(
            route
        )
    progress_by_inference_node_id: dict[uuid.UUID, dict] = {}
    if observed_progress_cache is not None:
        progress_by_inference_node_id = await observed_progress_cache.read_replica_progress(
            sorted({desired.inference_node_id for desired, _service in rows})
        )
    plan_indexes = await _replica_plan_indexes(
        database_session, [desired.inference_service_replica_id for desired, _service in rows]
    )
    current_digests = await current_deploy_profile_digests(
        database_session, list({service.inference_service_id: service for _desired, service in rows}.values())
    )
    nodes_in_maintenance = await _nodes_in_maintenance(
        database_session, sorted({desired.inference_node_id for desired, _service in rows})
    )
    views: dict[uuid.UUID, dict[str, InferenceServiceReplicaView]] = {}
    for desired, service in rows:
        views.setdefault(desired.inference_node_id, {})[desired.inference_service_replica_id] = (
            _replica_view(
                desired,
                service,
                plan_indexes[desired.inference_service_replica_id],
                observed_by_replica_id.get(desired.inference_service_replica_id),
                progress_by_inference_node_id.get(desired.inference_node_id, {}).get(
                    desired.inference_service_replica_id
                ),
                api_gateway_routes_by_replica_id.get(desired.inference_service_replica_id, []),
                current_digests,
                node_in_maintenance=desired.inference_node_id in nodes_in_maintenance,
            )
        )
    verdicts, traffic = await _apply_replica_stages(
        database_session, views, observed_progress_cache, nodes_in_maintenance
    )
    return views, verdicts, traffic


async def _nodes_in_maintenance(
    database_session: AsyncSession, inference_node_ids: list[uuid.UUID]
) -> set[uuid.UUID]:
    """The nodes that report they are entering or in maintenance."""
    return set(
        (
            await database_session.scalars(
                select(ObservedInferenceNodeMaintenanceRow.inference_node_id).where(
                    ObservedInferenceNodeMaintenanceRow.inference_node_id.in_(inference_node_ids),
                    ObservedInferenceNodeMaintenanceRow.phase.in_(
                        ("entering-maintenance", "in-maintenance")
                    ),
                )
            )
        ).all()
    )


#: How stale a connected node's replica report may be before a READY replica is
#: unavailable: three snapshot-request intervals, the cadence the periodic pull
#: established, so a healthy reporter never trips the bound and a wedged one cannot
#: sit inside it. Derived, not a second knob: the bound is honest only while it is
#: tied to the cadence that makes reports periodic at all.
def _report_freshness_bound() -> float:
    return 3.0 * settings.snapshot_request_interval_seconds


class _ReplicaStageInputs(BaseModel):
    """What the stage pass reads beside the views, read once for every replica."""

    model_config = _STRICT

    database_current_time: datetime
    node_facts_by_id: dict[uuid.UUID, NodeFacts]
    test_requests_by_service_id: dict[str, ServiceTestRequestResult]
    ready_since_by_replica_id: dict[str, datetime]
    stop_failed_replica_ids: set[str]
    transfers_by_node_id: dict[uuid.UUID, list[TransferProgressSnapshot]]
    # The API gateway's recent client traffic; None when it could not be read.
    client_traffic: RecentClientTraffic | None


async def _ready_since_by_replica_id(
    database_session: AsyncSession, inference_service_replica_ids: list[str]
) -> dict[str, datetime]:
    """Each replica's newest moment of entering READY, from its phase-changed events."""
    if not inference_service_replica_ids:
        return {}
    rows = (
        await database_session.execute(
            select(
                ObservedInferenceServiceReplicaEventRow.inference_service_replica_id,
                func.max(ObservedInferenceServiceReplicaEventRow.occurred_at),
            )
            .where(
                ObservedInferenceServiceReplicaEventRow.inference_service_replica_id.in_(
                    inference_service_replica_ids
                ),
                ObservedInferenceServiceReplicaEventRow.kind == _PHASE_CHANGED_EVENT_KIND,
                ObservedInferenceServiceReplicaEventRow.phase_to == READY_REPLICA_PHASE,
            )
            .group_by(ObservedInferenceServiceReplicaEventRow.inference_service_replica_id)
        )
    ).tuples()
    ready_since: dict[str, datetime] = {}
    for replica_id, occurred_at in rows:
        moment = as_utc(occurred_at)
        if moment is not None:
            ready_since[replica_id] = moment
    return ready_since


async def _stop_failed_replica_ids(
    database_session: AsyncSession, views: list[InferenceServiceReplicaView]
) -> set[str]:
    """The removed replicas whose node failed to stop them, from their phase-changed
    events: the node enters STOPPING before every stop, so a failed stop is the change
    from STOPPING to FAILED."""
    failed = [
        view.inference_service_replica_id
        for view in views
        if view.removal_requested_at is not None and view.phase == FAILED_REPLICA_PHASE
    ]
    if not failed:
        return set()
    return set(
        await database_session.scalars(
            select(ObservedInferenceServiceReplicaEventRow.inference_service_replica_id).where(
                ObservedInferenceServiceReplicaEventRow.inference_service_replica_id.in_(failed),
                ObservedInferenceServiceReplicaEventRow.kind == _PHASE_CHANGED_EVENT_KIND,
                ObservedInferenceServiceReplicaEventRow.phase_from == STOPPING,
                ObservedInferenceServiceReplicaEventRow.phase_to == FAILED_REPLICA_PHASE,
            )
        )
    )


async def _transfers_by_node_id(
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    inference_node_ids: list[uuid.UUID],
) -> dict[uuid.UUID, list[TransferProgressSnapshot]]:
    """The downloads and pulls in flight per node; empty without the progress cache."""
    if observed_progress_cache is None or not inference_node_ids:
        return {}
    return {
        inference_node_id: [
            transfer
            for transfer in transfers.values()
            if transfer.phase in _TRANSFER_PHASES_IN_FLIGHT
        ]
        for inference_node_id, transfers in (
            await observed_progress_cache.read_transfer_progress(inference_node_ids)
        ).items()
    }


def _model_weights_cache_key_of(model_weight_directory: str) -> str:
    """The model weights cache key a weight directory (``<provider>/<id>``) names; the node names
    a weight's transfer by this id alone."""
    return model_weight_directory.split("/", 1)[-1]


def _replica_transfer_bytes(
    view: InferenceServiceReplicaView,
    transfers: list[TransferProgressSnapshot],
) -> tuple[int | None, int | None]:
    """The completed and total bytes of the replica's own downloads in flight."""
    weight_ids = {_model_weights_cache_key_of(directory) for directory in view.model_weight_directories}
    image_ids = set(view.model_image_ids)
    mine = [
        transfer
        for transfer in transfers
        if (
            transfer.resource_kind == "RESOURCE_KIND_MODEL_WEIGHT"
            and transfer.resource_id in weight_ids
        )
        or (
            transfer.resource_kind == "RESOURCE_KIND_MODEL_IMAGE"
            and transfer.resource_id in image_ids
        )
    ]
    total = sum(transfer.total_bytes for transfer in mine if transfer.total_bytes > 0)
    if total == 0:
        return None, None
    completed = sum(transfer.completed_bytes for transfer in mine if transfer.total_bytes > 0)
    return completed, total


def _replica_facts(
    view: InferenceServiceReplicaView,
    inputs: _ReplicaStageInputs,
    inference_node_id: uuid.UUID,
) -> ReplicaFacts:
    completed, total = _replica_transfer_bytes(
        view, inputs.transfers_by_node_id.get(inference_node_id, [])
    )
    return ReplicaFacts(
        phase=view.phase,
        status_message=view.status_message,
        progress_percent=view.progress_percent,
        route_phase=(
            view.inference_gateway_route.phase if view.inference_gateway_route is not None else None
        ),
        observed_at=as_utc(view.observed_at),
        ready_since=inputs.ready_since_by_replica_id.get(view.inference_service_replica_id),
        error_message=view.error.message if view.error is not None else None,
        transfer_completed_bytes=completed,
        transfer_total_bytes=total,
        removal_requested_at=as_utc(view.removal_requested_at),
        stop_failed=view.inference_service_replica_id in inputs.stop_failed_replica_ids,
    )


def _stage_of(
    view: InferenceServiceReplicaView,
    inputs: _ReplicaStageInputs,
    inference_node_id: uuid.UUID,
) -> ReplicaStageVerdict:
    node = inputs.node_facts_by_id.get(inference_node_id) or NodeFacts(
        connection_status="lost", last_contact_at=None, gateway_connection_phase=None
    )
    now = as_utc(inputs.database_current_time)
    assert now is not None  # the database answered its own clock
    traffic = inputs.client_traffic
    return replica_stage(
        _replica_facts(view, inputs, inference_node_id),
        node,
        inputs.test_requests_by_service_id.get(view.inference_service_id),
        _report_freshness_bound(),
        now,
        ReplicaTraffic(
            successful_responses=(
                traffic.successful_responses_by_replica.get(
                    view.inference_service_replica_id, 0.0
                )
                if traffic is not None
                else None
            )
        ),
    )


async def _apply_replica_stages(
    database_session: AsyncSession,
    views_by_inference_node_id: dict[uuid.UUID, dict[str, InferenceServiceReplicaView]],
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    nodes_in_maintenance: set[uuid.UUID] | None = None,
) -> tuple[dict[str, ReplicaStageVerdict], RecentClientTraffic | None]:
    """Fill every view's deploy stage, its reason and the serving flag; return each
    replica's verdict, whose reason rank orders a model's reasons, and the client
    traffic the model availability reads too."""
    if not views_by_inference_node_id:
        return {}, None
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); "
            "the replica stage computation cannot continue"
        )
    node_rows = {
        node_row.inference_node_id: node_row
        for node_row in (
            await database_session.scalars(
                select(InferenceNodeRow).where(
                    InferenceNodeRow.inference_node_id.in_(views_by_inference_node_id)
                )
            )
        ).all()
    }
    node_facts_by_id: dict[uuid.UUID, NodeFacts] = {}
    for inference_node_id in views_by_inference_node_id:
        connection_status, last_contact_at, _active_session = (
            await connection_status_of_inference_node(
                database_session, inference_node_id, database_current_time
            )
        )
        node_row = node_rows.get(inference_node_id)
        gateway_connection_phase = None
        if node_row is not None and isinstance(node_row.inference_gateway_connection, dict):
            phase = node_row.inference_gateway_connection.get("phase")
            gateway_connection_phase = phase if isinstance(phase, str) else None
        node_facts_by_id[inference_node_id] = NodeFacts(
            connection_status=connection_status,
            last_contact_at=as_utc(last_contact_at),
            gateway_connection_phase=gateway_connection_phase,
            in_maintenance=inference_node_id in (nodes_in_maintenance or set()),
        )
    all_views = [
        view for views in views_by_inference_node_id.values() for view in views.values()
    ]
    routing_model_ids = sorted(
        {view.routing_model_id for view in all_views if view.routing_model_id is not None}
    )
    now = as_utc(database_current_time)
    assert now is not None
    inputs = _ReplicaStageInputs(
        database_current_time=now,
        node_facts_by_id=node_facts_by_id,
        test_requests_by_service_id=await service_test_request_results(
            process_victoria_metrics_queries(), routing_model_ids, now
        ),
        ready_since_by_replica_id=await _ready_since_by_replica_id(
            database_session, [view.inference_service_replica_id for view in all_views]
        ),
        stop_failed_replica_ids=await _stop_failed_replica_ids(database_session, all_views),
        transfers_by_node_id=await _transfers_by_node_id(
            observed_progress_cache, list(views_by_inference_node_id)
        ),
        client_traffic=await read_recent_client_traffic(
            process_victoria_metrics_queries(), service_api_key_name("smoke-test")
        ),
    )
    verdicts: dict[str, ReplicaStageVerdict] = {}
    for inference_node_id, views in views_by_inference_node_id.items():
        for view in views.values():
            verdict = _stage_of(view, inputs, inference_node_id)
            view.deploy_stage = verdict.stage
            view.deploy_stage_reason = verdict.reason
            verdicts[view.inference_service_replica_id] = verdict
            view.serving = verdict.stage in SERVING_STAGES
    return verdicts, inputs.client_traffic


def _routing_models_by_id(
    views_by_inference_node_id: dict[uuid.UUID, dict[str, InferenceServiceReplicaView]],
    verdicts: dict[str, ReplicaStageVerdict],
    traffic: RecentClientTraffic | None,
    display_names_by_node_id: dict[uuid.UUID, str],
    connection_status_by_node_id: dict[uuid.UUID, str],
) -> dict[str, RoutingModelAvailabilityView]:
    """Every model name's availability, from the stages of the replicas carrying it."""
    replicas_by_model: dict[str, list[ModelReplicaStage]] = {}
    for inference_node_id, views in views_by_inference_node_id.items():
        for view in views.values():
            if view.routing_model_id is None:
                continue
            replicas_by_model.setdefault(view.routing_model_id, []).append(
                ModelReplicaStage(
                    inference_node_display_name=display_names_by_node_id.get(
                        inference_node_id, str(inference_node_id)
                    ),
                    verdict=verdicts[view.inference_service_replica_id],
                    inference_node_lost=(
                        connection_status_by_node_id.get(inference_node_id) == "lost"
                    ),
                )
            )
    models: dict[str, RoutingModelAvailabilityView] = {}
    for routing_model_id in sorted(replicas_by_model):
        verdict = model_availability(
            replicas_by_model[routing_model_id], _model_traffic(traffic, routing_model_id)
        )
        models[routing_model_id] = RoutingModelAvailabilityView(
            routing_model_id=routing_model_id,
            availability=verdict.availability,
            availability_reason=verdict.reason,
            serving_replica_count=verdict.serving_replica_count,
            counted_replica_count=verdict.counted_replica_count,
            replica_count=verdict.replica_count,
            inference_node_lost=verdict.inference_node_lost,
        )
    return models


def _model_traffic(
    traffic: RecentClientTraffic | None, routing_model_id: str
) -> ModelTraffic | None:
    """One model name's share of the recent client traffic; None when unknown."""
    if traffic is None:
        return None
    return ModelTraffic(
        successful_responses=traffic.successful_responses_by_model.get(routing_model_id, 0.0),
        load_rejections=traffic.load_rejections_by_model.get(routing_model_id, 0.0),
        answered_requests=traffic.requests_by_model.get(routing_model_id, 0.0),
    )


async def build_inference_service_inventory(
    database_session: AsyncSession,
    observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
    telemetry_cache: InferenceNodeTelemetryCache | None = None,
) -> InferenceServiceInventorySnapshot:
    """The complete payload of the ``inference_service_inventory`` channel."""
    inference_nodes: list[InferenceNodeResponse] = await read_inference_nodes(database_session)
    views, verdicts, traffic = await _replica_views_and_stage_verdicts(
        database_session,
        observed_progress_cache,
        [inference_node.inference_node_id for inference_node in inference_nodes],
    )
    inference_node_rows = list(
        (
            await database_session.scalars(
                select(InferenceNodeRow).where(
                    InferenceNodeRow.inference_node_id.in_(
                        [inference_node.inference_node_id for inference_node in inference_nodes]
                    )
                )
            )
        ).all()
    )
    latest_telemetry = await read_latest_telemetry(telemetry_cache)
    ledgers = await read_gpu_vram_ledgers(
        database_session,
        inference_node_rows,
        observed_progress_cache,
        latest_telemetry,
        await read_hardware_catalog(database_session),
    )
    host_ram_ledgers = await read_host_ram_ledgers(
        database_session, inference_node_rows, latest_telemetry
    )
    return InferenceServiceInventorySnapshot(
        generated_at=datetime.now(UTC),
        inference_nodes_by_id={
            str(inference_node.inference_node_id): (
                InferenceNodeInferenceServiceReplicaInventory(
                    inference_node_id=str(inference_node.inference_node_id),
                    display_name=inference_node.display_name,
                    connection_status=inference_node.connection_status,
                    inference_gateway_connection=(inference_node.inference_gateway_connection),
                    execution_class=inference_node.execution_class,
                    inference_service_replicas_by_id=views.get(
                        inference_node.inference_node_id, {}
                    ),
                    gpu_vram_by_uuid=ledgers.get(inference_node.inference_node_id, {}),
                    host_ram=host_ram_ledgers[inference_node.inference_node_id],
                )
            )
            for inference_node in inference_nodes
        },
        routing_models_by_id=_routing_models_by_id(
            views,
            verdicts,
            traffic,
            {
                inference_node.inference_node_id: inference_node.display_name
                for inference_node in inference_nodes
            },
            {
                inference_node.inference_node_id: inference_node.connection_status
                for inference_node in inference_nodes
            },
        ),
    )
