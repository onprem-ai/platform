import logging
from collections.abc import Iterable
from datetime import UTC, datetime, timedelta
from typing import Literal
import uuid

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import delete, func, select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.control_plane_addresses import host_with_port
from control_plane.control_plane_address import (
    ControlPlaneAddressSource,
    every_machine_address_in_effect,
    where_to_set,
)
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.inference_node_membership import (
    connect_command,
    create_join_token,
    inference_node_removed_refusal,
    install_command,
)
from control_plane.inference_node_maintenance.domain import (
    InferenceNodeMaintenanceDisplay,
    InferenceNodeMaintenanceView,
    maintenance_display,
    node_has_maintenance,
)
from control_plane.inference_node_maintenance.observed import (
    forget_observed_maintenance,
    observed_maintenance_by_node,
    record_observed_maintenance,
)
from control_plane.inference_node_administrative_state import (
    InferenceNodeAdministrativeState,
    transition_inference_node_administrative_state,
)
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.outbound_proxy import operator_proxy_settings, through_the_outbound_proxy
from control_plane.permissions import Permission
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.store import (
    latest_error_report_event_sequence,
    ErrorReportIngestOutcome,
    record_error_report_from_inference_node,
)
from control_plane.hardware_fingerprint import (
    HardwareFingerprintProposalView,
    hardware_fingerprint_proposal_of,
    record_hardware_identity,
)
from control_plane.inference_node_liveness import (
    LastConnectionFailure,
    connection_status_of_inference_node,
    last_connection_failure_of_inference_node,
)
from control_plane.hardware_inventory import (
    ComputeDeviceKind,
    NodeHardwareInventory,
    gpu_uuid_of,
    node_hardware_inventory_from_protobuf,
    node_hardware_inventory_from_storage,
)
from control_plane.provider_detections import (
    ProviderDetection,
    node_provider_detections_from_protobuf,
    node_provider_detections_from_storage,
    nvidia_driver_versions_of,
    provider_detections_to_storage,
)
from control_plane.inference_engine_detections import (
    InferenceEngineDetection,
    inference_engine_detections_to_storage,
    node_inference_engine_detections_from_protobuf,
    node_inference_engine_detections_from_storage,
)
from control_plane.inference_node_addresses import (
    ObservedPublicAddress,
    observed_public_address_from_protobuf,
)
from control_plane.inference_node_data_directories import (
    InferenceNodeDataDirectories,
    inference_node_data_directories_from_protobuf,
)
from control_plane.inference_service_replica_ingest import (
    ReplicaStatusOutcome,
    apply_inference_service_replica_resource_result,
    apply_inference_service_replica_status,
    latest_inference_service_replica_event_sequence,
    record_inference_service_replica_event,
    replace_inference_service_replica_statuses,
    replica_progress_snapshot,
)
from control_plane.build_version import installed_build_version
from control_plane.software_updates.compatibility import (
    CONTROL_PLANE_UPDATE_REQUIRED_CODE,
    CONTROL_PLANE_UPDATE_REQUIRED_END_REASON,
    VersionCompatibility,
    update_required_reason,
    update_required_refusal,
)
from control_plane.software_updates.update_api import latest_next_update_answer
from control_plane.software_updates.domain import software_update_unavailable_reason
from control_plane.software_updates.ingest import latest_software_update_event_sequence
from control_plane.software_updates.connection_status import (
    OperatorConnectionStatus,
    degraded_connections_of,
    operator_connection_status_of_inference_node,
)
from control_plane.stored_moments import as_utc
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ControlPlaneBackendInstanceRow,
    ControlPlaneSettingsRow,
    DesiredInferenceNodeModelImageRow,
    DesiredInferenceNodeCachedFileSetRow,
    InferenceNodeDeploymentPlanFormatVersionRow,
    InferenceNodeGpuRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    ObservedInferenceNodeModelImageRow,
    ObservedInferenceNodeCachedFileSetRow,
    ObservedInferenceNodeDiskUseRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.notifications import (
    INFERENCE_NODE_INFERENCE_SERVICE_REPLICA_PROGRESS,
    INFERENCE_NODE_TRANSFER_PROGRESS,
    ControlPlaneNotificationBus,
)
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    TransferProgressSnapshot,
    transfer_progress_from_protobuf,
)
from control_plane.protobuf_storage import (
    ERROR_MESSAGE_MAX_CHARACTERS,
    error_detail_to_storage,
    timestamp_to_datetime,
    validated_enum_name,
)
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui


def _enum_name(enum_class: type, value: int) -> str:
    """The validated name lookup: an out-of-range wire value answers the
    enum's unspecified member, logged, instead of raising past this read."""
    return validated_enum_name(
        enum_class, value, described_as="protobuf enum value"
    )

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference nodes"])


#: An observed cached file set's content kind as its row stores it; an unspecified kind
#: (a directory the lifecycle manager did not create) is NULL.
# The disk use types a node reports, by the name the control plane stores and answers.
DISK_USE_TYPE_NAMES = {
    pb.DISK_USE_TYPE_CONTAINER_IMAGES: "container-images",
    pb.DISK_USE_TYPE_CONTAINERS: "containers",
    pb.DISK_USE_TYPE_CONTAINER_VOLUMES: "container-volumes",
    pb.DISK_USE_TYPE_CONTAINER_BUILD_CACHE: "container-build-cache",
    pb.DISK_USE_TYPE_CONSOLE_LOGS: "console-logs",
    pb.DISK_USE_TYPE_INFERENCE_NODE_DATA: "inference-node-data",
}

_OBSERVED_CONTENT_KINDS = {
    pb.CONTENT_KIND_MODEL_WEIGHTS: "model-weights",
    pb.CONTENT_KIND_BENCHMARKS: "benchmarks",
}


def model_weight_directory_as_cached_file_set(directory: pb.ModelWeightDirectory) -> pb.CachedFileSet:
    """A model weight directory an inference node of an earlier release reported, as the
    cached file set it is: one of content kind model weights, or for a directory the
    lifecycle manager did not create (no resource id), one without a kind."""
    cached_file_set = pb.CachedFileSet(
        provider=directory.provider,
        cache_key=directory.resource_id,
        directory_name=directory.directory_name,
        content_kind=pb.CONTENT_KIND_MODEL_WEIGHTS if directory.resource_id else pb.CONTENT_KIND_UNSPECIFIED,
        size_bytes=directory.size_bytes,
        phase=directory.phase,
    )
    if directory.HasField("error"):
        cached_file_set.error.CopyFrom(directory.error)
    return cached_file_set


_STRICT = ConfigDict(extra="forbid", strict=True)


#: The longest nickname the column holds.
INFERENCE_NODE_NICKNAME_MAX_LENGTH = 255


class InferenceNodeNicknameRequest(BaseModel):
    """Give exactly one inference node a nickname, or take it away."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(
        strict=False,
        description=(
            "The inference node to name, as a UUID string; the inference node ids come from "
            "GET /api/v1/inference-nodes/list."
        ),
    )
    # The new nickname; None, or text that is only whitespace, removes it so the node is
    # named by its hostname again.
    nickname: str | None = Field(
        description=(
            "The name every surface shows for the inference node, at most "
            f"{INFERENCE_NODE_NICKNAME_MAX_LENGTH} characters after surrounding whitespace is "
            "trimmed. null, or text that is only whitespace, removes the nickname so the node "
            "is named by the hostname it reports again."
        )
    )


class InferenceNodeAdministrativeStateRequest(BaseModel):
    """Set the administrative state of exactly one inference node."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(
        strict=False,
        description=(
            "The inference node whose administrative state is set, as a UUID string; the "
            "inference node ids come from GET /api/v1/inference-nodes/list "
            "(include_removed=true also lists removed ones)."
        ),
    )
    administrative_state: Literal["active", "removed"] = Field(
        description=(
            "The administrative state the operator gives the inference node. \"active\": the "
            "node is in normal use. To stop a node taking work for a while, start its "
            "maintenance instead (POST /api/v1/inference-nodes/start-maintenance). "
            "\"removed\": the node is "
            "taken out of the control plane: its open connection sessions are ended, its "
            "certificates are revoked, it is hidden from GET /api/v1/inference-nodes/list "
            "unless include_removed=true, and this command can no longer change its "
            "administrative state. The one way back is joining it again with a new join "
            "token (POST /api/v1/inference-nodes/join-tokens/create)."
        )
    )


class InferenceNodeResponse(BaseModel):
    inference_node_id: uuid.UUID
    # The name every surface shows: the nickname, or the hostname when none was given.
    display_name: str
    # The name an operator gave the node; None when none was given.
    nickname: str | None
    hostname: str
    lifecycle_manager_version: str
    execution_class: str
    # The deployment plan formats the node's software runs, as its last hello reported
    # them (``NodeCapabilities.supported_deployment_plan_format_versions``); empty for a
    # node that runs none (no container runtime). A deploy needs the control plane's
    # format among them.
    supported_deployment_plan_format_versions: list[int]
    container_runtime: str
    container_runtime_version: str
    administrative_state: str
    administrative_state_changed_at: datetime
    # The raw connection status from the session lease (connected, disconnected, lost),
    # kept for diagnosis; what an operator reads is operator_connection_status.
    connection_status: str
    # The node's connection as the operator reads it: the raw status, reconnecting for
    # a connection that ended a moment ago, or updating / update_failed while a software update the operator requested explains a drop,
    # with the control plane's sentence (software_updates/connection_status.py).
    operator_connection_status: OperatorConnectionStatus
    scheduling_eligible: bool
    # The node's maintenance as it last reported it; null for a node that has not
    # reported one (it runs a release without maintenance, or has not connected since):
    # such a node takes work.
    maintenance: InferenceNodeMaintenanceView | None = None
    # What the node's card shows of its maintenance, and why each maintenance action is
    # unavailable now.
    maintenance_display: InferenceNodeMaintenanceDisplay | None = None
    active_control_plane_node_id: uuid.UUID | None
    active_cp_backend_instance_id: uuid.UUID | None
    active_inference_node_session_id: uuid.UUID | None
    session_lease_expires_at: datetime | None
    last_contact_at: datetime | None
    latest_snapshot_at: datetime | None
    observed_state_revision: int
    applied_desired_state_revision: int
    hardware_inventory: NodeHardwareInventory | None
    # None until the node has said hello, and when its hello carries none
    # (hardware discovery failed before any provider was probed), never an
    # empty list that would read as "no providers".
    provider_detections: list[ProviderDetection] | None = None
    # None until the node has said hello; then one check per engine the node
    # can start, as the node reported them.
    inference_engine_detections: list[InferenceEngineDetection] | None = None
    # The hardware fingerprint's stored first answer for this registration:
    # None until the node has answered its identity signals, and after that
    # the proposal the operator surface renders (its match, its candidates,
    # and the operator's resolution of it).
    hardware_fingerprint_proposal: HardwareFingerprintProposalView | None = None
    # What the node's container-runtime probe ran and what came back; None
    # until the node has said hello.
    container_runtime_probe: dict | None = None
    # How the node's software is running: installed (a release directory)
    # or development (a working tree); empty until the node has said hello.
    installation: str = ""
    # The node's GPU health monitoring state: "running", "not_applicable", or
    # "failed"; None until the node has reported one.
    gpu_health_monitoring_state: str | None = None
    # The complete operator-facing reason, including the exporter's own error,
    # when the state is "failed"; None otherwise.
    gpu_health_monitoring_failure_reason: str | None = None
    # The error report the failure wrote, to open from the Servers page; None
    # when the failure wrote none.
    gpu_health_monitoring_error_report_id: str | None = None
    # Why the node cannot be updated from the control plane, in operator words;
    # None when it can. The panel's software update action is always drawn and
    # disabled with this reason.
    software_update_unavailable_reason: str | None = None
    data_directories: InferenceNodeDataDirectories | None
    victoria_metrics_connection: dict | None
    inference_gateway_connection: dict | None
    # The node's own management-stream report (address dialed, phase at
    # reporting time); None until the node has reported it.
    management_connection: dict | None
    # The node's own report of its latest new connection to the control plane for a
    # file transfer (address dialed, phase, and the error when it failed); None until
    # the node has reported one.
    file_transfers_connection: dict | None = None
    # Why the node's connection runs through an address it used before instead of one the
    # control plane announces, as one sentence with the next step (the facts are under
    # management_connection.recovery_fallback); None while it runs through an announced
    # address, and while it is not connected.
    control_plane_address_fallback: str | None = None
    desired_state_error: dict | None
    # The source address of the node's current management stream as the control plane
    # saw it; None when the node holds no active session or the transport named no
    # network address. Labeled "as seen by the control plane": through port mapping or a
    # load balancer it can be a gateway's address.
    observed_lan_address: str | None = None
    # The address the license server saw for this node's egress, with when the node
    # received it; None when never observed. Diagnostic only.
    observed_public_address: ObservedPublicAddress | None = None
    # Why the node's newest session ended, when a failure ended it: the error code, the
    # operator's sentence, and the error report to open when one was written. None while
    # connected through a healthy session, and when the last session ended normally.
    last_connection_failure: LastConnectionFailure | None = None
    # The update_required state: the node's major version is older than this control
    # plane's, as judged at its latest hello. Its models keep running and serving; the
    # control plane changes nothing on it but its software update pin, and it is no
    # deploy target until it is updated.
    update_required: bool = False
    # What happened, why, and the next step for a node in the update_required state, in
    # operator words: update it under Servers, or, when no update from the control plane
    # can reach the release it needs, run the install command on that machine. None when
    # the node is not in the state.
    update_required_reason: str | None = None


class InferenceNodeListResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    inference_nodes: list[InferenceNodeResponse]


class InferenceNodeComputeDeviceOverview(BaseModel):
    """One compute device (a GPU, or a partition of one) of a node's hardware inventory,
    as the overview names it: the fields of ``hardware_inventory.compute_devices`` an
    operator scans."""

    model_config = ConfigDict(extra="forbid", strict=True)

    compute_device_id: str
    kind: ComputeDeviceKind | None
    display_name: str | None
    # The device this one is a partition of; None for a whole device.
    parent_compute_device_id: str | None
    # hardware_inventory.compute_devices[].memory.capacity_bytes; None when unread.
    memory_capacity_bytes: int | None


class InferenceNodeProviderDetectionOverview(BaseModel):
    """One provider's verdict from ``provider_detections``, without its devices,
    capabilities and probe evidence (GET the node for those)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider_name: str
    overall: str


class InferenceNodeInferenceEngineDetectionOverview(BaseModel):
    """One engine's verdict from ``inference_engine_detections``, without its reason and
    probe evidence (GET the node for those)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    engine_name: str
    status: str
    version: str


#: The raw connection status a session lease gives a node: the closed vocabulary
#: read_inference_nodes orders the list by.
ConnectionStatusName = Literal["connected", "disconnected", "lost"]
_CONNECTION_STATUS_NAMES: tuple[ConnectionStatusName, ...] = ("connected", "disconnected", "lost")


def _connection_status_name(value: str) -> ConnectionStatusName:
    for name in _CONNECTION_STATUS_NAMES:
        if name == value:
            return name
    raise RuntimeError(
        f"an inference node has the connection status {value!r}, outside "
        f"{', '.join(_CONNECTION_STATUS_NAMES)}; the overview cannot name it"
    )


class InferenceNodeOverview(BaseModel):
    """One inference node as the overview answers it: the facts an operator scans in a
    table, under the names the full record (``InferenceNodeResponse``) gives them.

    Every scalar here is the full record's own field. The hardware is the part of
    ``hardware_inventory`` a person reads first (operating system, CPUs, memory, compute
    devices), and the detections are one verdict per provider and per engine. The
    connections, the probes, the fingerprint and the detections' evidence are left to
    POST /api/v1/inference-nodes/get.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: uuid.UUID
    # The nickname, or the hostname when none was given, as every surface shows it.
    display_name: str
    nickname: str | None
    hostname: str
    lifecycle_manager_version: str
    # The full record's own values, typed here so an agent's filter sees the vocabulary.
    administrative_state: InferenceNodeAdministrativeState
    connection_status: ConnectionStatusName
    operator_connection_status: OperatorConnectionStatus
    scheduling_eligible: bool
    # maintenance_display.in_maintenance: whether the node is entering or in maintenance;
    # None for a node that has not reported its maintenance (it takes work).
    maintenance_display_in_maintenance: bool | None
    # maintenance_display.label: "Accepting work", "Entering maintenance" or "In
    # maintenance"; None for a node that has not reported its maintenance. The
    # sentence and why each maintenance action is unavailable: GET the node.
    maintenance_display_label: str | None
    last_contact_at: datetime | None
    last_connection_failure: LastConnectionFailure | None
    update_required: bool
    update_required_reason: str | None
    gpu_health_monitoring_state: str | None
    # hardware_inventory.operating_system.name, .version and .architecture; None until
    # the node has reported an inventory, and each None when the node could not read it.
    operating_system_name: str | None
    operating_system_version: str | None
    operating_system_architecture: str | None
    # hardware_inventory.operating_system.kernel_version, as the node read it.
    operating_system_kernel_version: str | None
    # The NVIDIA driver and the CUDA version it supports, from provider_detections
    # (as nvidia_driver_versions_of reads them); None when
    # the node reported no available version.
    nvidia_driver_version: str | None
    nvidia_cuda_version: str | None
    # hardware_inventory.processors[].display_name, one per socket; empty until reported.
    processor_display_names: list[str]
    # hardware_inventory.logical_cpu_count and .memory_total_bytes.
    logical_cpu_count: int | None
    memory_total_bytes: int | None
    compute_devices: list[InferenceNodeComputeDeviceOverview]
    # None until the node has said hello, as in the full record.
    provider_detections: list[InferenceNodeProviderDetectionOverview] | None
    inference_engine_detections: list[InferenceNodeInferenceEngineDetectionOverview] | None


class InferenceNodeOverviewResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    inference_nodes: list[InferenceNodeOverview]
    # How many nodes the overview answers: all of them, it has no paging.
    total: int


class GetInferenceNodeRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(
        strict=False,
        description="The node to read, from GET /api/v1/inference-nodes/overview or /list.",
    )


def inference_node_overview_of(node: InferenceNodeResponse) -> InferenceNodeOverview:
    """The overview row of one node, projected from its full record so the two can never
    disagree."""
    inventory = node.hardware_inventory
    operating_system = inventory.operating_system if inventory is not None else None
    driver_versions = nvidia_driver_versions_of(node.provider_detections or [])
    return InferenceNodeOverview(
        inference_node_id=node.inference_node_id,
        display_name=node.display_name,
        nickname=node.nickname,
        hostname=node.hostname,
        lifecycle_manager_version=node.lifecycle_manager_version,
        administrative_state=InferenceNodeAdministrativeState(node.administrative_state),
        connection_status=_connection_status_name(node.connection_status),
        operator_connection_status=node.operator_connection_status,
        scheduling_eligible=node.scheduling_eligible,
        maintenance_display_in_maintenance=(
            node.maintenance_display.in_maintenance
            if node.maintenance_display is not None
            else None
        ),
        maintenance_display_label=(
            node.maintenance_display.label if node.maintenance_display is not None else None
        ),
        last_contact_at=node.last_contact_at,
        last_connection_failure=node.last_connection_failure,
        update_required=node.update_required,
        update_required_reason=node.update_required_reason,
        gpu_health_monitoring_state=node.gpu_health_monitoring_state,
        operating_system_name=operating_system.name if operating_system else None,
        operating_system_version=operating_system.version if operating_system else None,
        operating_system_architecture=operating_system.architecture if operating_system else None,
        operating_system_kernel_version=(
            operating_system.kernel_version if operating_system else None
        ),
        nvidia_driver_version=driver_versions.nvidia_driver_version,
        nvidia_cuda_version=driver_versions.nvidia_cuda_version,
        processor_display_names=[
            processor.display_name
            for processor in (inventory.processors if inventory is not None else ())
            if processor.display_name is not None
        ],
        logical_cpu_count=inventory.logical_cpu_count if inventory is not None else None,
        memory_total_bytes=inventory.memory_total_bytes if inventory is not None else None,
        compute_devices=[
            InferenceNodeComputeDeviceOverview(
                compute_device_id=device.compute_device_id,
                kind=device.kind,
                display_name=device.display_name,
                parent_compute_device_id=device.parent_compute_device_id,
                memory_capacity_bytes=(
                    device.memory.capacity_bytes if device.memory is not None else None
                ),
            )
            for device in (inventory.compute_devices if inventory is not None else ())
        ],
        provider_detections=(
            None
            if node.provider_detections is None
            else [
                InferenceNodeProviderDetectionOverview(
                    provider_name=detection.provider_name, overall=detection.overall.value
                )
                for detection in node.provider_detections
            ]
        ),
        inference_engine_detections=(
            None
            if node.inference_engine_detections is None
            else [
                InferenceNodeInferenceEngineDetectionOverview(
                    engine_name=detection.engine_name,
                    status=detection.status.value,
                    version=detection.version,
                )
                for detection in node.inference_engine_detections
            ]
        ),
    )



def container_runtime_probe_from_protobuf(
    capabilities: pb.NodeCapabilities,
) -> dict:
    """Read the container-runtime probe's reason and evidence out of a hello.

    Every hello carries the probe: one evidence entry per ordered check it ran, and its
    reason (``container_runtime_error``) when it did not conclude that this node runs
    containers; ``error`` is None when the hello carries no reason. The error detail
    keeps its contract shape (code, message, retryable, context), so the panel's runtime
    dialog shows what ran and what came back exactly as the engine dialogs do.
    """
    error = (
        capabilities.container_runtime_error
        if capabilities.HasField("container_runtime_error")
        else None
    )
    evidence = [
        {
            "probe": entry.probe,
            "output": entry.output,
            "error": entry.error,
        }
        for entry in capabilities.container_runtime_probe_evidence
    ]
    return {
        "error": (
            {
                "code": error.code,
                "message": error.message,
                "retryable": error.retryable,
                "context": dict(error.context),
            }
            if error is not None
            else None
        ),
        "evidence": evidence,
    }


async def _replace_deployment_plan_format_versions(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    supported_deployment_plan_format_versions: Iterable[int],
) -> None:
    """Record the deployment plan format versions the node's hello says it runs.

    Replaced on every hello: a node's software update can add or drop a version, and a
    deploy is checked against what the running release said, never an earlier one.
    """
    await database_session.execute(
        delete(InferenceNodeDeploymentPlanFormatVersionRow).where(
            InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id == inference_node_id
        )
    )
    for deployment_plan_format_version in sorted(set(supported_deployment_plan_format_versions)):
        database_session.add(
            InferenceNodeDeploymentPlanFormatVersionRow(
                inference_node_id=inference_node_id,
                deployment_plan_format_version=deployment_plan_format_version,
            )
        )


async def _replace_inference_node_gpus(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    hardware_inventory: NodeHardwareInventory,
) -> None:
    """Record the GPUs of the node's latest hardware inventory, with the attributes a
    deploy checks.

    Replaced with every inventory: a GPU the node no longer reports is no longer
    offered to the check, and one it reports without a compute capability is NULL.
    """
    await database_session.execute(
        delete(InferenceNodeGpuRow).where(InferenceNodeGpuRow.inference_node_id == inference_node_id)
    )
    gpus = {
        gpu_uuid_of(compute_device): compute_device.compute_capability
        for compute_device in hardware_inventory.compute_devices
        if compute_device.kind == ComputeDeviceKind.GPU
    }
    for gpu_uuid, compute_capability in sorted(gpus.items()):
        database_session.add(
            InferenceNodeGpuRow(
                inference_node_id=inference_node_id,
                gpu_uuid=gpu_uuid,
                compute_capability=compute_capability,
            )
        )


class InferenceNodeEventSequences(BaseModel):
    """The highest event sequence the control plane holds for one inference node, per
    event stream; 0 for a stream it holds nothing of."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_service_replica_events: int = 0
    error_reports: int = 0
    software_updates: int = 0


class RunningInferenceServiceReplica(BaseModel):
    """One replica an inference node last reported READY."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_service_replica_id: str
    inference_service_id: str


class InferenceNodeDisconnectFacts(BaseModel):
    """What the control plane knows about an inference node at the end of one of its
    sessions: what a disconnect's error report needs, read where each fact lives."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    display_name: str
    # The replicas the node last reported READY, by replica id.
    running_replicas: list[RunningInferenceServiceReplica]
    # The node's own last report about its connection to the control plane (the
    # ConnectionPhase name and, when it reported one, its error message); None when the
    # node never reported one.
    last_connection_phase: str | None
    last_connection_error: str | None
    # When the ending session connected.
    connected_at: datetime | None
    # The node's previous session's end, when it ended with a failure code: the code
    # and the error report it wrote.
    previous_session_end_error_code: str | None
    previous_session_end_error_report_id: str | None


class InferenceNodeRegistry:
    def __init__(
        self,
        database_sessions: async_sessionmaker[AsyncSession],
        control_plane_notification_bus: ControlPlaneNotificationBus | None = None,
        observed_progress_cache: InferenceNodeObservedProgressCache | None = None,
    ) -> None:
        self._database_sessions = database_sessions
        self._control_plane_notification_bus = control_plane_notification_bus
        # Non-authoritative: without it phases still land in PostgreSQL and progress
        # stays blank, which is the documented behaviour during a Redis outage.
        self._observed_progress_cache = observed_progress_cache

    async def register_connection(
        self,
        inference_node_hello: pb.NodeHello,
        inference_node_session_id: uuid.UUID,
        control_plane_node_id: uuid.UUID,
        cp_backend_instance_id: uuid.UUID,
        observed_lan_address: str | None = None,
        version_compatibility: VersionCompatibility = VersionCompatibility.COMPATIBLE,
    ) -> None:
        """Register one connection of an inference node: its row (created for a node
        never seen before) with everything the hello reports, and a new session.

        ``version_compatibility`` is the verdict on the node's major version. An older
        major is stored as ``update_required`` (and a compatible one clears it). A
        newer major still registers the node, so its card shows the refused attempt,
        and ends the new session at once with the refusal's code and no error report:
        the attempt is recorded, and an operator updating the control plane resolves
        it.
        """
        current_time = datetime.now(UTC)
        lease_expires_at = current_time + timedelta(
            seconds=settings.inference_node_session_lease_duration_seconds
        )
        inference_node_id = uuid.UUID(inference_node_hello.inference_node_id)
        # The provider detections the node reports in every NodeHello: stored
        # verbatim — the control plane serves what the node's own detection
        # chain concluded, never a re-derivation of it. The engine presence
        # detections ride the same rule: one check per engine the node can
        # start as a host process, stored exactly as the node's own probes
        # answered. Provider detections the node reports none of (its hardware
        # discovery failed before any provider was probed) store NULL, never an empty
        # list that would read as "checked and found nothing". The engine detections
        # are stored as reported: the node checks every engine it can start.
        provider_detections = node_provider_detections_from_protobuf(
            inference_node_hello.capabilities
        )
        provider_detections_storage = provider_detections_to_storage(provider_detections) or None
        # The two versions a deploy compares with the deploy profile's minimums, typed
        # beside the verbatim detections they come from.
        nvidia_driver_versions = nvidia_driver_versions_of(provider_detections)
        inference_engine_detections = node_inference_engine_detections_from_protobuf(
            inference_node_hello.capabilities
        )
        inference_engine_detections_storage = inference_engine_detections_to_storage(
            inference_engine_detections
        )
        async with self._database_sessions() as database_session:
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                inference_node = InferenceNodeRow(
                    inference_node_id=inference_node_id,
                    nickname=None,
                    hostname=inference_node_hello.capabilities.hostname or str(inference_node_id),
                    latest_boot_id=inference_node_hello.boot_id,
                    lifecycle_manager_version=inference_node_hello.lifecycle_manager_version,
                    update_required=(
                        version_compatibility == VersionCompatibility.UPDATE_REQUIRED
                    ),
                    execution_class=_enum_name(pb.ExecutionClass, 
                        inference_node_hello.capabilities.execution_class
                    ),
                    container_runtime=inference_node_hello.capabilities.container_runtime,
                    container_runtime_version=(
                        inference_node_hello.capabilities.container_runtime_version
                    ),
                    supports_dynamic_mig=inference_node_hello.capabilities.supports_dynamic_mig,
                    provider_detections=provider_detections_storage,
                    nvidia_driver_version=nvidia_driver_versions.nvidia_driver_version,
                    nvidia_cuda_version=nvidia_driver_versions.nvidia_cuda_version,
                    inference_engine_detections=inference_engine_detections_storage,
                    container_runtime_probe=container_runtime_probe_from_protobuf(
                        inference_node_hello.capabilities
                    ),
                    installation=inference_node_hello.capabilities.installation,
                    software_update_unavailable_reason=(
                        inference_node_hello.capabilities.software_update_unavailable_reason
                        or None
                    ),
                    administrative_state="active",
                    administrative_state_changed_at=current_time,
                    observed_state_revision=inference_node_hello.observed_state_revision,
                    applied_desired_state_revision=(
                        inference_node_hello.applied_desired_state_revision
                    ),
                    first_seen_at=current_time,
                    latest_snapshot_at=None,
                )
                database_session.add(inference_node)
            else:
                if inference_node.administrative_state == InferenceNodeAdministrativeState.REMOVED:
                    raise inference_node_removed_refusal(inference_node_id)
                inference_node.hostname = inference_node_hello.capabilities.hostname or str(
                    inference_node_id
                )
                inference_node.latest_boot_id = inference_node_hello.boot_id
                inference_node.lifecycle_manager_version = (
                    inference_node_hello.lifecycle_manager_version
                )
                inference_node.update_required = (
                    version_compatibility == VersionCompatibility.UPDATE_REQUIRED
                )
                inference_node.execution_class = _enum_name(pb.ExecutionClass, 
                    inference_node_hello.capabilities.execution_class
                )
                inference_node.container_runtime = (
                    inference_node_hello.capabilities.container_runtime
                )
                inference_node.container_runtime_version = (
                    inference_node_hello.capabilities.container_runtime_version
                )
                inference_node.supports_dynamic_mig = (
                    inference_node_hello.capabilities.supports_dynamic_mig
                )
                inference_node.provider_detections = provider_detections_storage
                inference_node.nvidia_driver_version = (
                    nvidia_driver_versions.nvidia_driver_version
                )
                inference_node.nvidia_cuda_version = nvidia_driver_versions.nvidia_cuda_version
                inference_node.container_runtime_probe = (
                    container_runtime_probe_from_protobuf(
                        inference_node_hello.capabilities
                    )
                )
                inference_node.installation = (
                    inference_node_hello.capabilities.installation
                )
                inference_node.software_update_unavailable_reason = (
                    inference_node_hello.capabilities.software_update_unavailable_reason
                    or None
                )
                inference_node.inference_engine_detections = (
                    inference_engine_detections_storage
                )
                inference_node.observed_state_revision = (
                    inference_node_hello.observed_state_revision
                )
                inference_node.applied_desired_state_revision = (
                    inference_node_hello.applied_desired_state_revision
                )

            # The node row must exist before the rows naming it; the mappers carry no
            # relationship, so the unit of work would not order the inserts itself.
            await database_session.flush()
            await _replace_deployment_plan_format_versions(
                database_session,
                inference_node_id,
                inference_node_hello.capabilities.supported_deployment_plan_format_versions,
            )
            await database_session.execute(
                update(InferenceNodeSessionRow)
                .where(
                    InferenceNodeSessionRow.inference_node_id == inference_node_id,
                    InferenceNodeSessionRow.ended_at.is_(None),
                )
                .values(ended_at=current_time, end_reason="superseded_by_new_session")
            )
            database_session.add(
                InferenceNodeSessionRow(
                    inference_node_session_id=inference_node_session_id,
                    inference_node_id=inference_node_id,
                    control_plane_node_id=control_plane_node_id,
                    cp_backend_instance_id=cp_backend_instance_id,
                    inference_node_boot_id=inference_node_hello.boot_id,
                    connected_at=current_time,
                    lease_renewed_at=current_time,
                    lease_expires_at=lease_expires_at,
                    ended_at=None,
                    end_reason=None,
                    observed_lan_address=observed_lan_address,
                )
            )
            if version_compatibility == VersionCompatibility.CONTROL_PLANE_UPDATE_REQUIRED:
                # The refused attempt, recorded where every connection is: a session that
                # ended the moment it opened, with the refusal's code and no report.
                await database_session.flush()
                await database_session.execute(
                    update(InferenceNodeSessionRow)
                    .where(
                        InferenceNodeSessionRow.inference_node_session_id
                        == inference_node_session_id
                    )
                    .values(
                        ended_at=current_time,
                        end_reason=CONTROL_PLANE_UPDATE_REQUIRED_END_REASON,
                        end_error_code=CONTROL_PLANE_UPDATE_REQUIRED_CODE,
                        end_error_report_id=None,
                    )
                )
            await database_session.commit()
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type="inference_node.session_started",
                inference_node_id=inference_node_id,
                observed_state_revision=inference_node_hello.observed_state_revision,
            )

    async def record_snapshot(
        self,
        inference_node_snapshot: pb.NodeSnapshot,
        inference_node_session_id: uuid.UUID,
    ) -> None:
        current_time = datetime.now(UTC)
        inference_node_id = uuid.UUID(inference_node_snapshot.inference_node_id)
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                return
            inference_node.observed_state_revision = inference_node_snapshot.observed_state_revision
            inference_node.applied_desired_state_revision = (
                inference_node_snapshot.applied_desired_state_revision
            )
            inference_node.latest_snapshot_at = current_time
            if inference_node_snapshot.HasField("hardware_inventory"):
                hardware_inventory = node_hardware_inventory_from_protobuf(
                    inference_node_snapshot.hardware_inventory
                )
                inference_node.hardware_inventory = hardware_inventory.model_dump(mode="json")
                # The hardware fingerprint's signals ride the same inventory:
                # stored per registration, and on a registration's first answer
                # matched against every other registration's stored signals so
                # a machine that removed and reinstalled its node software is
                # recognized instead of appearing as a brand-new node.
                await record_hardware_identity(
                    database_session, inference_node_id, hardware_inventory, current_time
                )
                await _replace_inference_node_gpus(
                    database_session, inference_node_id, hardware_inventory
                )
            if inference_node_snapshot.HasField("data_directories"):
                # Where the node keeps its files, as it reports them. The data directory
                # is read-only here; a cached file set directory change goes to the node as
                # a command, and its next snapshot lands here like any other report.
                inference_node.data_directories = inference_node_data_directories_from_protobuf(
                    inference_node_snapshot.data_directories
                ).model_dump(mode="json")
            if inference_node_snapshot.HasField("gpu_health_monitoring"):
                # The GPU health monitoring state, as the node's snapshot
                # reported it: running, not applicable, or failed with the
                # complete reason and the error report the failure wrote. A
                # node that has not reported one keeps NULL: never read as
                # either, so a broken monitor cannot look like a node
                # without one. An unspecified state (a sender newer than this
                # build, or a sender that set the message without a state) is
                # the same: the stored value stays.
                reported = inference_node_snapshot.gpu_health_monitoring
                state = _enum_name(type(reported).State, reported.state)
                if state != "STATE_UNSPECIFIED":
                    inference_node.gpu_health_monitoring_state = state.lower()
                    inference_node.gpu_health_monitoring_failure_reason = (
                        reported.failure_reason or None
                    )
                    inference_node.gpu_health_monitoring_error_report_id = (
                        reported.error_report_id or None
                    )
            observed_public_address = observed_public_address_from_protobuf(
                inference_node_snapshot
            )
            if observed_public_address is not None:
                # A snapshot without one (the node has had no answer since it started)
                # keeps the stored value: its observation time already says how old it is.
                inference_node.observed_public_address = observed_public_address.address
                inference_node.observed_public_address_observed_at = (
                    observed_public_address.observed_at
                )
            victoria_metrics_connections = [
                connection
                for connection in inference_node_snapshot.connections
                if connection.kind == pb.CONNECTION_KIND_VICTORIA_METRICS
            ]
            if victoria_metrics_connections:
                inference_node.victoria_metrics_connection = self.connection_status_to_storage(
                    victoria_metrics_connections[-1]
                )
            inference_gateway_connections = [
                connection
                for connection in inference_node_snapshot.connections
                if connection.kind == pb.CONNECTION_KIND_INFERENCE_GATEWAY
            ]
            if inference_gateway_connections:
                inference_node.inference_gateway_connection = self.connection_status_to_storage(
                    inference_gateway_connections[-1]
                )
            management_connections = [
                connection
                for connection in inference_node_snapshot.connections
                if connection.kind == pb.CONNECTION_KIND_MANAGEMENT
            ]
            if management_connections:
                management_connection = self.connection_status_to_storage(
                    management_connections[-1]
                )
                # The recovery-list fallback rides the node's management connection
                # report, the one echo of how that connection runs.
                management_connection["recovery_fallback"] = recovery_fallback_to_storage(
                    inference_node_snapshot
                )
                inference_node.management_connection = management_connection
            file_transfers_connections = [
                connection
                for connection in inference_node_snapshot.connections
                if connection.kind == pb.CONNECTION_KIND_FILE_TRANSFERS
            ]
            if file_transfers_connections:
                inference_node.file_transfers_connection = self.connection_status_to_storage(
                    file_transfers_connections[-1]
                )
            inference_node.storage_inventory = [
                self.storage_inventory_to_storage(storage)
                for storage in inference_node_snapshot.storage
            ]
            snapshot_observed_at = (
                timestamp_to_datetime(inference_node_snapshot.observed_at) or current_time
            )
            # The node's maintenance: a snapshot without one is a node of a release
            # without maintenance (one with it always reports it, its last report
            # again when it cannot read it), which takes work and has no row.
            if inference_node_snapshot.HasField("maintenance"):
                await record_observed_maintenance(
                    database_session,
                    inference_node_id,
                    inference_node_snapshot.maintenance,
                    snapshot_observed_at,
                )
            elif not node_has_maintenance(inference_node.lifecycle_manager_version):
                # Only a node without maintenance (back on an earlier release) reports
                # none; a node with it reports its last maintenance even when it cannot
                # read the current one, so its row is never forgotten on a guess.
                await forget_observed_maintenance(database_session, inference_node_id)
            # A snapshot is the node's complete view: replace every observed row.
            await database_session.execute(
                delete(ObservedInferenceNodeCachedFileSetRow).where(
                    ObservedInferenceNodeCachedFileSetRow.inference_node_id
                    == inference_node_id
                )
            )
            # A node of this release reports every cached file set; one of an earlier
            # release reports only its model weights, which are cached file sets of
            # content kind model weights.
            observed_sets = (
                list(inference_node_snapshot.cached_file_sets)
                if len(inference_node_snapshot.cached_file_sets) > 0
                else [
                    model_weight_directory_as_cached_file_set(directory)
                    for directory in inference_node_snapshot.model_weights
                ]
            )
            sets_by_key = {
                (cached_file_set.provider, cached_file_set.directory_name): cached_file_set
                for cached_file_set in observed_sets
            }
            for cached_file_set in sets_by_key.values():
                database_session.add(
                    self.cached_file_set_to_row(
                        inference_node_id, cached_file_set, snapshot_observed_at
                    )
                )
            await database_session.execute(
                delete(ObservedInferenceNodeModelImageRow).where(
                    ObservedInferenceNodeModelImageRow.inference_node_id == inference_node_id
                )
            )
            model_images_by_reference = {
                model_image.image_reference: model_image
                for model_image in inference_node_snapshot.model_images
            }
            for model_image in model_images_by_reference.values():
                database_session.add(
                    self.model_image_to_row(inference_node_id, model_image, snapshot_observed_at)
                )
            await database_session.execute(
                delete(ObservedInferenceNodeDiskUseRow).where(
                    ObservedInferenceNodeDiskUseRow.inference_node_id == inference_node_id
                )
            )
            disk_uses_by_type = {
                row.type: row
                for row in (
                    self.disk_use_to_row(inference_node_id, disk_use, snapshot_observed_at)
                    for disk_use in inference_node_snapshot.disk_use
                )
                if row is not None
            }
            database_session.add_all(disk_uses_by_type.values())
            await replace_inference_service_replica_statuses(
                database_session,
                inference_node_id,
                inference_node_snapshot.inference_service_replicas,
                snapshot_observed_at,
            )
            await database_session.commit()
        # A snapshot is the node's complete view of its own progress too.
        if self._observed_progress_cache is not None:
            await self._observed_progress_cache.replace_transfer_progress(
                inference_node_id,
                [
                    self.transfer_progress_snapshot(transfer)
                    for transfer in {
                        transfer.transfer_id: transfer
                        for transfer in inference_node_snapshot.transfers
                    }.values()
                ],
            )
            await self._observed_progress_cache.replace_replica_progress(
                inference_node_id,
                [
                    replica_progress_snapshot(status, snapshot_observed_at)
                    for status in inference_node_snapshot.inference_service_replicas
                ],
            )
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type="inference_node.snapshot_updated",
                inference_node_id=inference_node_id,
                observed_state_revision=inference_node_snapshot.observed_state_revision,
                desired_state_revision=(inference_node_snapshot.applied_desired_state_revision),
            )

    async def record_connection_status(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        connection_status: pb.ConnectionStatus,
    ) -> None:
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                return
            if connection_status.kind == pb.CONNECTION_KIND_VICTORIA_METRICS:
                inference_node.victoria_metrics_connection = self.connection_status_to_storage(
                    connection_status
                )
                event_type = "inference_node.metrics_connection_changed"
            elif connection_status.kind == pb.CONNECTION_KIND_INFERENCE_GATEWAY:
                inference_node.inference_gateway_connection = self.connection_status_to_storage(
                    connection_status
                )
                event_type = "inference_node.inference_gateway_connection_changed"
            elif connection_status.kind == pb.CONNECTION_KIND_MANAGEMENT:
                management_connection = self.connection_status_to_storage(connection_status)
                previous = inference_node.management_connection or {}
                if "recovery_fallback" in previous:
                    # A status event carries no fallback; the latest snapshot's stays.
                    management_connection["recovery_fallback"] = previous["recovery_fallback"]
                inference_node.management_connection = management_connection
                event_type = "inference_node.management_connection_changed"
            elif connection_status.kind == pb.CONNECTION_KIND_FILE_TRANSFERS:
                inference_node.file_transfers_connection = self.connection_status_to_storage(
                    connection_status
                )
                event_type = "inference_node.file_transfers_connection_changed"
            else:
                logger.warning(
                    "Ignoring unsupported connection status kind %s from inference node %s",
                    connection_status.kind,
                    inference_node_id,
                )
                return
            await database_session.commit()
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type=event_type,
                inference_node_id=inference_node_id,
            )

    async def record_transfer_progress(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        transfer_progress: pb.TransferProgress,
    ) -> None:
        """Cache one transfer reported through ``NodeEvent.transfer``.

        Transfer progress is high-frequency and worthless a minute later, so it lives in
        Redis with a short TTL. The transfer's existence and its phase
        changes still reach PostgreSQL through the model weight directory and model image
        rows the same node reports.
        """
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
        if self._observed_progress_cache is not None:
            await self._observed_progress_cache.store_transfer_progress(
                inference_node_id, self.transfer_progress_snapshot(transfer_progress)
            )
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type=INFERENCE_NODE_TRANSFER_PROGRESS,
                inference_node_id=inference_node_id,
            )

    async def record_inference_service_replica_status(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        inference_service_replica_status: pb.InferenceServiceReplicaStatus,
    ) -> None:
        """Ingest one ``NodeEvent.inference_service_replica``.

        The durable half is written only when it changed; the progress half always goes
        to Redis, so an operator sees a live status line without a write per two seconds.
        A status the control plane ignores outright -- a replica no longer desired on
        this node, or one too malformed to store -- reaches neither Redis nor the
        notification bus; the log is the only trace.
        """
        current_time = datetime.now(UTC)
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
            outcome = await apply_inference_service_replica_status(
                database_session,
                inference_node_id,
                inference_service_replica_status,
                current_time,
            )
            await database_session.commit()
        if outcome is ReplicaStatusOutcome.IGNORED:
            return
        if self._observed_progress_cache is not None:
            await self._observed_progress_cache.store_replica_progress(
                inference_node_id,
                replica_progress_snapshot(inference_service_replica_status, current_time),
            )
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type=INFERENCE_NODE_INFERENCE_SERVICE_REPLICA_PROGRESS,
                inference_node_id=inference_node_id,
            )

    async def record_inference_service_replica_event(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        inference_service_replica_event: pb.InferenceServiceReplicaEvent,
    ) -> None:
        """Ingest one ``NodeEvent.inference_service_replica_event`` into the event log."""
        current_time = datetime.now(UTC)
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
            await record_inference_service_replica_event(
                database_session,
                inference_node_id,
                inference_service_replica_event,
                current_time,
            )
            await database_session.commit()

    async def record_error_report_from_inference_node(
        self,
        *,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        error_report: pb.ErrorReport,
    ) -> ErrorReportIngestOutcome:
        """Store one error report an inference node wrote (docs/architecture/error-reports.md, "Ingest on the control plane").

        The package stays on the node; this plane stores the row and collects nothing of
        its own. Idempotent on the report id, because a replay after a reconnect is
        expected.

        The outcome is returned rather than acted on here: a node that evicted a package
        this plane is retrieving has ended a file transfer, and a file transfer belongs to
        the coordinator, which the caller holds and this registry does not.
        """
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                # Expected after a reconnect: the node replays from its outbox while the
                # session it replays into has already ended. Nothing is silently
                # discarded, so the drop leaves a line naming what was dropped.
                logger.debug(
                    "Dropping error report %s from inference node %s: inference node "
                    "session %s is not an open session of that node",
                    error_report.error_report_id,
                    inference_node_id,
                    inference_node_session_id,
                )
                return ErrorReportIngestOutcome(inserted=False)
            outcome = await record_error_report_from_inference_node(
                database_session, error_report, inference_node_id
            )
            await database_session.commit()
            return outcome

    async def latest_inference_node_event_sequences(
        self, inference_node_id: uuid.UUID
    ) -> InferenceNodeEventSequences:
        """The highest sequence the control plane holds of each of the node's event
        streams: what ``ControlHello`` hands back so each stream resumes on its own."""
        async with self._database_sessions() as database_session:
            return InferenceNodeEventSequences(
                inference_service_replica_events=(
                    await latest_inference_service_replica_event_sequence(
                        database_session, inference_node_id
                    )
                ),
                error_reports=await latest_error_report_event_sequence(
                    database_session, inference_node_id
                ),
                software_updates=await latest_software_update_event_sequence(
                    database_session, inference_node_id
                ),
            )

    async def record_desired_state_result(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        desired_state_result: pb.DesiredStateResult,
    ) -> None:
        current_time = datetime.now(UTC)
        async with self._database_sessions() as database_session:
            active_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            if (
                active_session is None
                or active_session.inference_node_id != inference_node_id
                or active_session.ended_at is not None
            ):
                return
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                return
            if desired_state_result.state == pb.APPLY_STATE_APPLIED:
                inference_node.applied_desired_state_revision = (
                    desired_state_result.desired_state_revision
                )
                inference_node.desired_state_error = None
            elif desired_state_result.HasField("error"):
                inference_node.desired_state_error = error_detail_to_storage(
                    desired_state_result.error
                )
            for resource_result in desired_state_result.resources:
                if resource_result.kind == pb.RESOURCE_KIND_MODEL_WEIGHT:
                    await self._apply_model_weight_resource_result(
                        database_session, inference_node_id, resource_result, current_time
                    )
                elif resource_result.kind == pb.RESOURCE_KIND_MODEL_IMAGE:
                    await self._apply_model_image_resource_result(
                        database_session, inference_node_id, resource_result, current_time
                    )
                elif resource_result.kind == pb.RESOURCE_KIND_INFERENCE_SERVICE_REPLICA:
                    await apply_inference_service_replica_resource_result(
                        database_session, inference_node_id, resource_result, current_time
                    )
            await database_session.commit()
        if self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type="inference_node.desired_state_changed",
                inference_node_id=inference_node_id,
                desired_state_revision=desired_state_result.desired_state_revision,
            )

    @staticmethod
    async def _apply_model_weight_resource_result(
        database_session: AsyncSession,
        inference_node_id: uuid.UUID,
        resource_result: pb.ResourceResult,
        current_time: datetime,
    ) -> None:
        """Reflect one model-weight ResourceResult on the node's directory rows.

        ``resource_id`` is the ``model_weights_cache_key``, which does not name a provider, so
        every directory row with that id is updated. When none exists yet (the node
        reports a failure before its first snapshot lists the directory) a row is created
        from each desired model weight with that id, in its provider directory, so the UI
        shows the failure immediately.
        """
        model_weights_cache_key = resource_result.resource_id
        directory_rows = list(
            await database_session.scalars(
                select(ObservedInferenceNodeCachedFileSetRow).where(
                    ObservedInferenceNodeCachedFileSetRow.inference_node_id
                    == inference_node_id,
                    ObservedInferenceNodeCachedFileSetRow.cache_key == model_weights_cache_key,
                )
            )
        )
        if not directory_rows:
            desired_providers = (
                await database_session.execute(
                    select(
                        DesiredInferenceNodeCachedFileSetRow.provider,
                        DesiredInferenceNodeCachedFileSetRow.content_kind,
                    ).where(
                        DesiredInferenceNodeCachedFileSetRow.inference_node_id == inference_node_id,
                        DesiredInferenceNodeCachedFileSetRow.cache_key == model_weights_cache_key,
                    )
                )
            ).tuples().all()
            if not desired_providers:
                logger.warning(
                    "Ignoring resource result for model weight %r that is not desired on "
                    "inference node %s (phase=%s)",
                    model_weights_cache_key,
                    inference_node_id,
                    _enum_name(pb.ResourcePhase, resource_result.phase),
                )
                return
            for provider, content_kind in desired_providers:
                # The id doubles as the directory name under the provider directory.
                directory_row = await database_session.get(
                    ObservedInferenceNodeCachedFileSetRow,
                    (inference_node_id, provider, model_weights_cache_key),
                )
                if directory_row is None:
                    directory_row = ObservedInferenceNodeCachedFileSetRow(
                        inference_node_id=inference_node_id,
                        provider=provider,
                        directory_name=model_weights_cache_key,
                        # What the desired set is used for, until the node's
                        # snapshot reports it.
                        content_kind=content_kind,
                        size_bytes=0,
                    )
                    database_session.add(directory_row)
                directory_row.cache_key = model_weights_cache_key
                directory_rows.append(directory_row)
        for directory_row in directory_rows:
            directory_row.phase = _enum_name(pb.ResourcePhase, resource_result.phase)
            directory_row.error = (
                error_detail_to_storage(resource_result.error)
                if resource_result.HasField("error")
                else None
            )
            directory_row.observed_at = current_time

    @staticmethod
    async def _apply_model_image_resource_result(
        database_session: AsyncSession,
        inference_node_id: uuid.UUID,
        resource_result: pb.ResourceResult,
        current_time: datetime,
    ) -> None:
        """Reflect one model-image ResourceResult on the node's observed image rows.

        ``resource_id`` is the ``model_image_id``. When no observed row carries it yet (the
        node reports a failure before its first snapshot lists the image) a row is created
        from the desired model image, keyed by its reference, so the UI shows the failure
        immediately.
        """
        model_image_id = resource_result.resource_id
        observed_rows = list(
            await database_session.scalars(
                select(ObservedInferenceNodeModelImageRow).where(
                    ObservedInferenceNodeModelImageRow.inference_node_id == inference_node_id,
                    ObservedInferenceNodeModelImageRow.model_image_id == model_image_id,
                )
            )
        )
        if not observed_rows:
            desired = await database_session.get(
                DesiredInferenceNodeModelImageRow, (inference_node_id, model_image_id)
            )
            if desired is None:
                logger.warning(
                    "Ignoring resource result for model image %r that is not desired on "
                    "inference node %s (phase=%s)",
                    model_image_id,
                    inference_node_id,
                    _enum_name(pb.ResourcePhase, resource_result.phase),
                )
                return
            observed_row = await database_session.get(
                ObservedInferenceNodeModelImageRow,
                (inference_node_id, desired.image_reference),
            )
            if observed_row is None:
                observed_row = ObservedInferenceNodeModelImageRow(
                    inference_node_id=inference_node_id,
                    image_reference=desired.image_reference,
                    digest=None,
                    size_bytes=0,
                )
                database_session.add(observed_row)
            observed_row.model_image_id = model_image_id
            observed_rows.append(observed_row)
        for observed_row in observed_rows:
            observed_row.phase = _enum_name(pb.ResourcePhase, resource_result.phase)
            observed_row.error = (
                error_detail_to_storage(resource_result.error)
                if resource_result.HasField("error")
                else None
            )
            observed_row.observed_at = current_time

    @classmethod
    def storage_inventory_to_storage(cls, storage: pb.StorageInventory) -> dict:
        return {
            "kind": _enum_name(pb.StorageKind, storage.kind),
            "storage_id": storage.storage_id,
            "capacity_bytes": storage.capacity_bytes,
            "used_bytes": storage.used_bytes,
            "available_bytes": storage.available_bytes,
            "writable": storage.writable,
            "error": (
                error_detail_to_storage(storage.error) if storage.HasField("error") else None
            ),
            "device": storage.device or None,
        }

    @classmethod
    def cached_file_set_to_row(
        cls,
        inference_node_id: uuid.UUID,
        cached_file_set: pb.CachedFileSet,
        observed_at: datetime,
    ) -> ObservedInferenceNodeCachedFileSetRow:
        return ObservedInferenceNodeCachedFileSetRow(
            inference_node_id=inference_node_id,
            provider=cached_file_set.provider,
            directory_name=cached_file_set.directory_name,
            # Directories the lifecycle manager did not create carry no cache key and
            # no content kind.
            cache_key=cached_file_set.cache_key or None,
            content_kind=_OBSERVED_CONTENT_KINDS.get(cached_file_set.content_kind),
            size_bytes=cached_file_set.size_bytes,
            unshared_size_bytes=(
                cached_file_set.unshared_size_bytes
                if cached_file_set.HasField("unshared_size_bytes")
                else None
            ),
            phase=_enum_name(pb.ResourcePhase, cached_file_set.phase),
            error=(
                error_detail_to_storage(cached_file_set.error) if cached_file_set.HasField("error") else None
            ),
            observed_at=observed_at,
            last_used_at=(
                timestamp_to_datetime(cached_file_set.last_used_at)
                if cached_file_set.HasField("last_used_at")
                else None
            ),
        )

    @classmethod
    def disk_use_to_row(
        cls,
        inference_node_id: uuid.UUID,
        disk_use: pb.DiskUse,
        observed_at: datetime,
    ) -> ObservedInferenceNodeDiskUseRow | None:
        """One type's row; None for a type this control plane does not know (a node
        of a later release), which it cannot name to anyone."""
        disk_use_type = DISK_USE_TYPE_NAMES.get(disk_use.type)
        if disk_use_type is None:
            return None
        return ObservedInferenceNodeDiskUseRow(
            inference_node_id=inference_node_id,
            type=disk_use_type,
            device=disk_use.device or None,
            size_bytes=disk_use.size_bytes,
            reclaimable_bytes=disk_use.reclaimable_bytes,
            error=error_detail_to_storage(disk_use.error) if disk_use.HasField("error") else None,
            # A measurement without its time is as old as the snapshot carrying it.
            measured_at=timestamp_to_datetime(disk_use.measured_at) or observed_at,
        )

    @classmethod
    def model_image_to_row(
        cls,
        inference_node_id: uuid.UUID,
        model_image: pb.ModelImage,
        observed_at: datetime,
    ) -> ObservedInferenceNodeModelImageRow:
        return ObservedInferenceNodeModelImageRow(
            inference_node_id=inference_node_id,
            image_reference=model_image.image_reference,
            # Images the lifecycle manager did not pull for us carry no resource_id.
            model_image_id=model_image.resource_id or None,
            digest=model_image.digest or None,
            size_bytes=model_image.size_bytes,
            phase=_enum_name(pb.ResourcePhase, model_image.phase),
            error=(
                error_detail_to_storage(model_image.error)
                if model_image.HasField("error")
                else None
            ),
            observed_at=observed_at,
            last_used_at=(
                timestamp_to_datetime(model_image.last_used_at)
                if model_image.HasField("last_used_at")
                else None
            ),
        )

    @classmethod
    def transfer_progress_snapshot(
        cls, transfer_progress: pb.TransferProgress
    ) -> TransferProgressSnapshot:
        return transfer_progress_from_protobuf(
            transfer_progress,
            error_detail_to_storage(transfer_progress.error)
            if transfer_progress.HasField("error")
            else None,
        )

    @classmethod
    def connection_status_to_storage(cls, connection_status: pb.ConnectionStatus) -> dict:
        # An unset endpoint or time is no value, stored as null: protobuf answers an
        # unset string as "" and an unset timestamp as 1970-01-01, and a file transfers
        # connection before the first transfer reports neither.
        value = {
            "kind": _enum_name(pb.ConnectionKind, connection_status.kind),
            "phase": _enum_name(pb.ConnectionPhase, connection_status.phase),
            "endpoint": connection_status.endpoint or None,
            "changed_at": (
                connection_status.changed_at.ToJsonString()
                if connection_status.HasField("changed_at")
                else None
            ),
        }
        if connection_status.HasField("error"):
            value["error"] = error_detail_to_storage(connection_status.error)
        if connection_status.api_gateway_control_plane_node_id:
            value["api_gateway_control_plane_node_id"] = (
                connection_status.api_gateway_control_plane_node_id
            )
        # The API gateway connection's entries, one per API gateway; an entry carries
        # no list of its own (the contract's rule), so one level is stored.
        if connection_status.inference_gateway_connections:
            value["inference_gateway_connections"] = [
                {
                    key: entry_value
                    for key, entry_value in cls.connection_status_to_storage(entry).items()
                    if key != "inference_gateway_connections"
                }
                for entry in connection_status.inference_gateway_connections
            ]
        return value

    async def checkpoint_session_lease(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
    ) -> bool:
        """Persist one durable lease checkpoint for a currently active session."""
        current_time = datetime.now(UTC)
        async with self._database_sessions() as database_session:
            update_result = await database_session.execute(
                update(InferenceNodeSessionRow)
                .where(
                    InferenceNodeSessionRow.inference_node_session_id == inference_node_session_id,
                    InferenceNodeSessionRow.inference_node_id == inference_node_id,
                    InferenceNodeSessionRow.ended_at.is_(None),
                    InferenceNodeSessionRow.lease_expires_at > current_time,
                    select(InferenceNodeRow.administrative_state)
                    .where(
                        InferenceNodeRow.inference_node_id == inference_node_id,
                        InferenceNodeRow.administrative_state
                        != InferenceNodeAdministrativeState.REMOVED,
                    )
                    .exists(),
                )
                .values(
                    lease_renewed_at=current_time,
                    lease_expires_at=current_time
                    + timedelta(seconds=settings.inference_node_session_lease_duration_seconds),
                )
            )
            await database_session.commit()
            return bool(getattr(update_result, "rowcount", 0))

    async def is_removed(self, inference_node_id: uuid.UUID) -> bool:
        """Whether the inference node's administrative state is removed."""
        async with self._database_sessions() as database_session:
            administrative_state = await database_session.scalar(
                select(InferenceNodeRow.administrative_state).where(
                    InferenceNodeRow.inference_node_id == inference_node_id
                )
            )
        return administrative_state == InferenceNodeAdministrativeState.REMOVED

    async def disconnect_facts(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
    ) -> InferenceNodeDisconnectFacts | None:
        """What a disconnect's error report needs about the node and the ending session;
        None when the node's row is gone (it was removed)."""
        async with self._database_sessions() as database_session:
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if inference_node is None:
                return None
            replica_rows = (
                await database_session.scalars(
                    select(ObservedInferenceServiceReplicaStatusRow)
                    .where(
                        ObservedInferenceServiceReplicaStatusRow.inference_node_id
                        == inference_node_id,
                        ObservedInferenceServiceReplicaStatusRow.phase
                        == "INFERENCE_SERVICE_REPLICA_PHASE_READY",
                    )
                    .order_by(ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id)
                )
            ).all()
            ending_session = await database_session.get(
                InferenceNodeSessionRow, inference_node_session_id
            )
            previous_session = (
                await database_session.scalars(
                    select(InferenceNodeSessionRow)
                    .where(
                        InferenceNodeSessionRow.inference_node_id == inference_node_id,
                        InferenceNodeSessionRow.inference_node_session_id
                        != inference_node_session_id,
                        InferenceNodeSessionRow.ended_at.is_not(None),
                    )
                    .order_by(InferenceNodeSessionRow.ended_at.desc())
                    .limit(1)
                )
            ).first()
        management_connection = inference_node.management_connection or {}
        last_error = management_connection.get("error")
        return InferenceNodeDisconnectFacts(
            display_name=inference_node.display_name,
            running_replicas=[
                RunningInferenceServiceReplica(
                    inference_service_replica_id=row.inference_service_replica_id,
                    inference_service_id=row.inference_service_id,
                )
                for row in replica_rows
            ],
            last_connection_phase=management_connection.get("phase"),
            last_connection_error=(
                str(last_error.get("message")) if isinstance(last_error, dict) else None
            ),
            connected_at=as_utc(ending_session.connected_at) if ending_session is not None else None,
            previous_session_end_error_code=(
                previous_session.end_error_code if previous_session is not None else None
            ),
            previous_session_end_error_report_id=(
                previous_session.end_error_report_id if previous_session is not None else None
            ),
        )

    async def end_session(
        self,
        inference_node_id: uuid.UUID,
        inference_node_session_id: uuid.UUID,
        end_reason: str,
        end_error_code: str | None = None,
        end_error_report_id: str | None = None,
    ) -> None:
        """End one session. The error code and report id are set only when a failure
        ended it; a normal end leaves both NULL."""
        async with self._database_sessions() as database_session:
            update_result = await database_session.execute(
                update(InferenceNodeSessionRow)
                .where(
                    InferenceNodeSessionRow.inference_node_session_id == inference_node_session_id,
                    InferenceNodeSessionRow.inference_node_id == inference_node_id,
                    InferenceNodeSessionRow.ended_at.is_(None),
                )
                .values(
                    ended_at=datetime.now(UTC),
                    end_reason=end_reason,
                    end_error_code=end_error_code,
                    end_error_report_id=end_error_report_id,
                )
            )
            await database_session.commit()
        if getattr(update_result, "rowcount", 0) and self._control_plane_notification_bus is not None:
            await self._control_plane_notification_bus.publish_inference_node_state_changed(
                event_type="inference_node.session_ended",
                inference_node_id=inference_node_id,
            )


def _update_required_reason_of(
    inference_node: InferenceNodeRow, control_plane_version: str
) -> str | None:
    """The card's sentence for a node in the update_required state; None otherwise.

    This list is the Servers page's live inventory and reads no network: the release
    server's answer is the one this control-plane backend instance read last.
    """
    if not inference_node.update_required:
        return None
    target, refusal = update_required_refusal(
        str(inference_node.inference_node_id),
        control_plane_version,
        latest_next_update_answer.latest(),
    )
    return update_required_reason(
        inference_node.display_name,
        inference_node.lifecycle_manager_version,
        control_plane_version,
        target,
        refusal,
    )


def recovery_fallback_to_storage(inference_node_snapshot: pb.NodeSnapshot) -> dict:
    """The snapshot's recovery-list fallback as the management connection report stores it.

    ``through_recovery_endpoint``; the latest check of each announced address
    (``announced_endpoint_checks``, by endpoint: ``endpoint``, ``checked_at`` and
    ``error`` with its ``code`` and ``message``, null when the check passed; empty before
    the node's first check); and while it runs through a recovery address the announced
    addresses it could not reach (``unreachable_announced_endpoints``) and since when
    (``unreachable_since``, null when the node named no time).
    """
    through_recovery = inference_node_snapshot.management_stream_through_recovery_endpoint
    unreachable_since = (
        timestamp_to_datetime(
            inference_node_snapshot.announced_control_plane_endpoints_unreachable_since
        )
        if through_recovery
        and inference_node_snapshot.HasField("announced_control_plane_endpoints_unreachable_since")
        else None
    )
    return {
        "through_recovery_endpoint": through_recovery,
        # What decides when an address announced before may be retired
        # (control_plane.control_plane_address_change), and why a node cannot reach one.
        "announced_endpoint_checks": announced_endpoint_checks_to_storage(
            inference_node_snapshot.announced_control_plane_endpoint_checks
        ),
        "unreachable_announced_endpoints": (
            list(inference_node_snapshot.unreachable_announced_control_plane_endpoints)
            if through_recovery
            else []
        ),
        "unreachable_since": (
            unreachable_since.isoformat() if unreachable_since is not None else None
        ),
    }


def announced_endpoint_checks_to_storage(
    checks: Iterable[pb.AnnouncedControlPlaneEndpointCheck],
) -> list[dict]:
    """The node's latest check of each announced address, sorted by endpoint.

    ``checked_at`` is null when the node sent no usable time; ``error`` is null when the
    check passed, and otherwise keeps the code and the complete reason.
    """
    stored: list[dict] = []
    for check in checks:
        checked_at = (
            timestamp_to_datetime(check.checked_at) if check.HasField("checked_at") else None
        )
        stored.append(
            {
                "endpoint": check.endpoint,
                "checked_at": checked_at.isoformat() if checked_at is not None else None,
                "error": (
                    {
                        "code": check.error.code,
                        "message": check.error.message[:ERROR_MESSAGE_MAX_CHARACTERS],
                    }
                    if check.HasField("error")
                    else None
                ),
            }
        )
    return sorted(stored, key=lambda check: check["endpoint"])


def _dialled_address(endpoint: str) -> str:
    """The address the node dials, without the gRPC scheme its report prefixes."""
    return endpoint.removeprefix("grpcs://")


def control_plane_address_fallback_of(
    management_connection: dict | None, connection_status: str
) -> str | None:
    """Why a connected node runs through an address it used before, in operator words.

    None while the node is connected through an address the control plane announces, and
    while it is not connected (its last report no longer describes a live connection).
    """
    if connection_status != "connected" or management_connection is None:
        return None
    fallback = management_connection.get("recovery_fallback")
    if not isinstance(fallback, dict) or not fallback.get("through_recovery_endpoint"):
        return None
    address = _dialled_address(str(management_connection.get("endpoint") or ""))
    unreachable = [str(endpoint) for endpoint in fallback.get("unreachable_announced_endpoints") or []]
    if len(unreachable) == 1:
        announced = f"the announced control-plane address {unreachable[0]} has"
    elif unreachable:
        announced = f"the announced control-plane addresses {', '.join(unreachable)} have"
    else:
        announced = "no announced control-plane address has"
    since_text = fallback.get("unreachable_since")
    since = (
        f" since {datetime.fromisoformat(since_text).astimezone(UTC).strftime('%Y-%m-%d %H:%M UTC')}"
        if isinstance(since_text, str)
        else ""
    )
    return (
        f"Connected through {address}, an address it used before, because {announced} not "
        f"been reachable{since}. Check the control-plane address for inference nodes under "
        "Configuration."
    )


def _observed_public_address_of(
    inference_node: InferenceNodeRow,
) -> ObservedPublicAddress | None:
    """The stored observed public address, or None when never observed."""
    if (
        inference_node.observed_public_address is None
        or inference_node.observed_public_address_observed_at is None
    ):
        return None
    observed_at = inference_node.observed_public_address_observed_at
    # SQLite hands back naive datetimes; the column is always written in UTC.
    if observed_at.tzinfo is None:
        observed_at = observed_at.replace(tzinfo=UTC)
    return ObservedPublicAddress(
        address=inference_node.observed_public_address, observed_at=observed_at
    )


async def read_inference_nodes(
    database_session: AsyncSession,
    *,
    include_removed: bool = False,
    inference_node_id: uuid.UUID | None = None,
    administrative_state: InferenceNodeAdministrativeState | None = None,
) -> list[InferenceNodeResponse]:
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError("the database did not answer its own clock (SELECT now()); the connection-status computation cannot continue")
    inference_node_query = select(InferenceNodeRow)
    if inference_node_id is not None:
        inference_node_query = inference_node_query.where(
            InferenceNodeRow.inference_node_id == inference_node_id
        )
    if administrative_state is not None:
        inference_node_query = inference_node_query.where(
            InferenceNodeRow.administrative_state == administrative_state.value
        )
    elif not include_removed:
        inference_node_query = inference_node_query.where(
            InferenceNodeRow.administrative_state != InferenceNodeAdministrativeState.REMOVED
        )
    inference_nodes = (
        await database_session.scalars(inference_node_query.order_by(InferenceNodeRow.display_name))
    ).all()
    control_plane_version = installed_build_version()
    format_versions_by_node: dict[uuid.UUID, list[int]] = {}
    for node_id, format_version in (
        await database_session.execute(
            select(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id,
                InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version,
            )
            .where(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id.in_(
                    [node.inference_node_id for node in inference_nodes]
                )
            )
            .order_by(InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version)
        )
    ).tuples():
        format_versions_by_node.setdefault(node_id, []).append(format_version)
    maintenance_by_node = await observed_maintenance_by_node(
        database_session, [node.inference_node_id for node in inference_nodes]
    )
    # The pinned updates that enter maintenance before their switch and have not
    # switched yet (nor rolled back): an operator's End then hands the node over to
    # the update's own maintenance, which the card says.
    maintenance_update_pins = {
        node_id: version
        for node_id, version in (
            await database_session.execute(
                select(
                    DesiredInferenceNodeLifecycleManagerReleaseRow.inference_node_id,
                    DesiredInferenceNodeLifecycleManagerReleaseRow.version,
                ).where(
                    DesiredInferenceNodeLifecycleManagerReleaseRow.enter_maintenance_before_switch.is_(True),
                    DesiredInferenceNodeLifecycleManagerReleaseRow.rolled_back_at.is_(None),
                )
            )
        ).tuples()
    }
    responses: list[InferenceNodeResponse] = []
    for inference_node in inference_nodes:
        maintenance = maintenance_by_node.get(inference_node.inference_node_id)
        connection_status, last_contact_at, active_inference_node_session = (
            await connection_status_of_inference_node(
                database_session, inference_node.inference_node_id, database_current_time
            )
        )
        hardware_inventory = (
            node_hardware_inventory_from_storage(inference_node.hardware_inventory)
            if inference_node.hardware_inventory is not None
            else None
        )
        provider_detections = (
            node_provider_detections_from_storage(inference_node.provider_detections)
            if inference_node.provider_detections is not None
            else None
        )
        inference_engine_detections = (
            node_inference_engine_detections_from_storage(
                inference_node.inference_engine_detections
            )
            if inference_node.inference_engine_detections is not None
            else None
        )
        responses.append(
            InferenceNodeResponse(
                inference_node_id=inference_node.inference_node_id,
                display_name=inference_node.display_name,
                nickname=inference_node.nickname,
                hostname=inference_node.hostname,
                lifecycle_manager_version=inference_node.lifecycle_manager_version,
                execution_class=inference_node.execution_class,
                supported_deployment_plan_format_versions=format_versions_by_node.get(
                    inference_node.inference_node_id, []
                ),
                container_runtime=inference_node.container_runtime,
                container_runtime_version=inference_node.container_runtime_version,
                administrative_state=inference_node.administrative_state,
                administrative_state_changed_at=(inference_node.administrative_state_changed_at),
                connection_status=connection_status,
                operator_connection_status=await operator_connection_status_of_inference_node(
                    database_session,
                    inference_node_id=inference_node.inference_node_id,
                    display_name=inference_node.display_name,
                    reported_version=inference_node.lifecycle_manager_version,
                    connection_status=connection_status,
                    database_current_time=database_current_time,
                    degraded_connections=degraded_connections_of(
                        management_connection=inference_node.management_connection,
                        inference_gateway_connection=inference_node.inference_gateway_connection,
                        victoria_metrics_connection=inference_node.victoria_metrics_connection,
                        file_transfers_connection=inference_node.file_transfers_connection,
                    ),
                ),
                # A hint, never a refusal: a deploy to a node in maintenance is
                # accepted and starts when the maintenance ends.
                scheduling_eligible=(
                    inference_node.administrative_state == InferenceNodeAdministrativeState.ACTIVE
                    and connection_status == "connected"
                    and not inference_node.update_required
                    and (maintenance is None or maintenance.phase == "accepting-work")
                ),
                maintenance=maintenance,
                maintenance_display=maintenance_display(
                    inference_node.display_name,
                    maintenance,
                    connected=connection_status == "connected",
                    update_waits=(
                        inference_node.inference_node_id in maintenance_update_pins
                        and maintenance_update_pins[inference_node.inference_node_id]
                        != inference_node.lifecycle_manager_version
                    ),
                    has_maintenance=node_has_maintenance(inference_node.lifecycle_manager_version),
                ),
                active_control_plane_node_id=(
                    active_inference_node_session.control_plane_node_id
                    if active_inference_node_session
                    else None
                ),
                active_cp_backend_instance_id=(
                    active_inference_node_session.cp_backend_instance_id
                    if active_inference_node_session
                    else None
                ),
                active_inference_node_session_id=(
                    active_inference_node_session.inference_node_session_id
                    if active_inference_node_session
                    else None
                ),
                session_lease_expires_at=(
                    active_inference_node_session.lease_expires_at
                    if active_inference_node_session
                    else None
                ),
                last_contact_at=last_contact_at,
                hardware_fingerprint_proposal=await hardware_fingerprint_proposal_of(
                    database_session, inference_node.inference_node_id
                ),
                latest_snapshot_at=inference_node.latest_snapshot_at,
                observed_state_revision=inference_node.observed_state_revision,
                applied_desired_state_revision=(inference_node.applied_desired_state_revision),
                hardware_inventory=hardware_inventory,
                provider_detections=provider_detections,
                inference_engine_detections=inference_engine_detections,
                container_runtime_probe=inference_node.container_runtime_probe,
                installation=inference_node.installation,
                gpu_health_monitoring_state=inference_node.gpu_health_monitoring_state,
                gpu_health_monitoring_failure_reason=(
                    inference_node.gpu_health_monitoring_failure_reason
                ),
                gpu_health_monitoring_error_report_id=(
                    inference_node.gpu_health_monitoring_error_report_id
                ),
                software_update_unavailable_reason=software_update_unavailable_reason(
                    inference_node.installation,
                    inference_node.display_name,
                    inference_node.software_update_unavailable_reason,
                ),
                data_directories=(
                    InferenceNodeDataDirectories.model_validate(inference_node.data_directories)
                    if inference_node.data_directories is not None
                    else None
                ),
                victoria_metrics_connection=inference_node.victoria_metrics_connection,
                inference_gateway_connection=inference_node.inference_gateway_connection,
                management_connection=inference_node.management_connection,
                file_transfers_connection=inference_node.file_transfers_connection,
                control_plane_address_fallback=control_plane_address_fallback_of(
                    inference_node.management_connection, connection_status
                ),
                desired_state_error=inference_node.desired_state_error,
                observed_lan_address=(
                    active_inference_node_session.observed_lan_address
                    if active_inference_node_session
                    else None
                ),
                observed_public_address=_observed_public_address_of(inference_node),
                last_connection_failure=(
                    None
                    if connection_status == "connected"
                    else await last_connection_failure_of_inference_node(
                        database_session,
                        inference_node.inference_node_id,
                        display_name=inference_node.display_name,
                        inference_node_version=inference_node.lifecycle_manager_version,
                        control_plane_version=control_plane_version,
                    )
                ),
                update_required=inference_node.update_required,
                update_required_reason=_update_required_reason_of(
                    inference_node, control_plane_version
                ),
            )
        )
    state_priority = {"connected": 0, "disconnected": 1, "lost": 2}
    return sorted(
        responses,
        key=lambda node: (
            state_priority[node.connection_status],
            node.administrative_state != InferenceNodeAdministrativeState.ACTIVE,
            node.display_name.casefold(),
        ),
    )


@router.get("/list", **admin_ui(replaced_for_agents("inference_nodes.overview")))
async def list_inference_nodes(
    include_removed: bool = Query(
        default=False,
        description=(
            "true also lists the inference nodes whose administrative state is \"removed\"; "
            "false (the default) lists only active nodes."
        ),
    ),
    administrative_state: InferenceNodeAdministrativeState | None = Query(
        default=None,
        description=(
            "Lists only the inference nodes in this administrative state (\"active\" or "
            "\"removed\"; \"removed\" is the list the Servers page "
            "shows under its page menu, List removed nodes). Omit to list by include_removed."
        ),
    ),
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeListResponse:
    """List the inference nodes registered with the control plane, each in full.

    Agents: start with GET /api/v1/inference-nodes/overview, one short row per node,
    and read one node in full with POST /api/v1/inference-nodes/get; a full entry is
    tens of thousands of characters.

    Read-only. Each entry carries the node's id, display name, hostname, software version,
    administrative state, connection status, and what it last reported about its hardware
    and connections. Connected nodes come first, then disconnected, then lost; within each,
    active nodes before the others, then by display name. This is where the inference node
    ids every other inference node operation takes come from.

    The machine's operating system is in hardware_inventory.operating_system, as the node
    last reported it: name and version (the distribution, "Ubuntu" and "24.04"),
    kernel_name and kernel_version, and architecture (the CPU architecture, "amd64" or
    "arm64"); each is null when the node could not read it, and hardware_inventory is
    null until the node has reported one. Where the node sits on the network:
    observed_lan_address (the source address of its connection as the control plane saw
    it), observed_public_address (as the license server saw it), and the machine's own
    addresses in hardware_inventory.network_interface_addresses: the addresses on its
    physical network interfaces that are up, in canonical text form (IPv4 dotted, IPv6 as
    RFC 5952 writes it), sorted, loopback and link-local excluded; an empty list when the
    node could read none. Which control-plane
    address its connection runs through: management_connection.endpoint; when that is an
    address it used before because no address the control plane announces could be
    reached, management_connection.recovery_fallback says so (through_recovery_endpoint,
    unreachable_announced_endpoints, unreachable_since) and control_plane_address_fallback
    is the sentence with the next step, null otherwise. Whether its metrics arrive:
    GET /api/v1/time-series/inference-nodes/list-latest-sample-times.
    """
    return InferenceNodeListResponse(
        inference_nodes=await read_inference_nodes(
            database_session,
            include_removed=include_removed,
            administrative_state=administrative_state,
        )
    )


@router.get("/overview", **shared_with_agents())
async def overview_inference_nodes(
    include_removed: bool = Query(
        default=False,
        description=(
            "true also answers the inference nodes whose administrative state is "
            "\"removed\"; false (the default) answers only active nodes."
        ),
    ),
    administrative_state: InferenceNodeAdministrativeState | None = Query(
        default=None,
        description=(
            "Answers only the inference nodes in this administrative state (\"active\" or "
            "\"removed\"). Omit to answer by include_removed."
        ),
    ),
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeOverviewResponse:
    """Every inference node in one short row. display_name is the nickname, else the
    hostname; connection_status says whether the node is connected now.

    Read-only. Each row carries the node's id, name, hostname and software version, its
    administrative state, its connection as the operator reads it (with the sentence and
    the next step), its maintenance, its last connection failure, whether it needs a
    software update, its operating system, CPUs, memory and compute devices (GPUs with
    their memory), and one verdict per hardware provider and per inference engine. The
    same nodes, filters and order as GET /api/v1/inference-nodes/list, under the same
    field names; the connections, probes, fingerprint and detection evidence that make
    a full entry long are left to POST /api/v1/inference-nodes/get for one node.
    """
    nodes = await read_inference_nodes(
        database_session,
        include_removed=include_removed,
        administrative_state=administrative_state,
    )
    return InferenceNodeOverviewResponse(
        inference_nodes=[inference_node_overview_of(node) for node in nodes],
        total=len(nodes),
    )


@router.post("/get", **shared_with_agents())
async def get_inference_node(
    get_request: GetInferenceNodeRequest,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeResponse:
    """Read one inference node: its full record, the shape of one entry of the list.

    Read-only. Answers the node whatever its administrative state, removed included.
    Refused (404) when no inference node has that id; the ids come from GET
    /api/v1/inference-nodes/overview.
    """
    nodes = await read_inference_nodes(
        database_session, include_removed=True, inference_node_id=get_request.inference_node_id
    )
    if not nodes:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No inference node has the id {get_request.inference_node_id}. GET "
                "/api/v1/inference-nodes/overview lists every node with its id."
            ),
        )
    return nodes[0]


@router.post("/set-administrative-state", **admin_ui(audited("inference-node.set-administrative-state")))
async def set_inference_node_administrative_state(
    state_change: InferenceNodeAdministrativeStateRequest,
    request: Request,
    _administrator: User = Depends(require_permission(Permission.INFERENCE_NODES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeResponse:
    """Set the administrative state of one inference node: active or removed.

    Administrators only. Records the new state and the time it changed, writes an audit
    record, and answers the node as GET /api/v1/inference-nodes/list shows it. Setting
    "removed" also ends the node's open connection sessions and revokes its certificates;
    this command cannot change a removed node again (joining it again with a new join
    token is the way back). Refused with 404 when the inference node is not registered and
    with 409 when it is already removed. The inference node ids come from
    GET /api/v1/inference-nodes/list.
    """
    inference_node_id = state_change.inference_node_id
    inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
    if inference_node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference node {inference_node_id} was not found",
        )
    if inference_node.administrative_state == "removed":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {inference_node_id} has been removed and cannot change "
                "administrative state"
            ),
        )
    await transition_inference_node_administrative_state(
        database_session,
        inference_node,
        InferenceNodeAdministrativeState(state_change.administrative_state),
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/set-administrative-state",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_administrator),
    )
    await database_session.commit()
    await request.app.state.control_plane_notification_bus.publish_inference_node_state_changed(
        event_type="inference_node.administrative_state_changed",
        inference_node_id=inference_node_id,
    )
    if state_change.administrative_state == InferenceNodeAdministrativeState.REMOVED:
        # A stream this instance holds ends now; the node's reconnect is refused with
        # inference-node-removed. A stream another instance holds ends at its next
        # session lease checkpoint.
        inference_management_service = getattr(
            request.app.state, "inference_management_service", None
        )
        if inference_management_service is not None:
            inference_management_service.close_inference_node_stream(inference_node_id)
    responses = await read_inference_nodes(database_session, include_removed=True)
    return next(node for node in responses if node.inference_node_id == inference_node_id)


@router.post("/set-nickname", **admin_ui(audited("inference-node.set-nickname")))
async def set_inference_node_nickname(
    nickname_change: InferenceNodeNicknameRequest,
    request: Request,
    administrator: User = Depends(require_permission(Permission.INFERENCE_NODES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeResponse:
    """Name an inference node for every surface, or remove its nickname so it is named
    by the hostname it reports again. The hostname itself never changes here: it is the
    node's own report."""
    inference_node_id = nickname_change.inference_node_id
    inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
    if inference_node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference node {inference_node_id} was not found",
        )
    if inference_node.administrative_state == "removed":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {inference_node_id} has been removed; a removed inference "
                "node cannot be renamed."
            ),
        )
    nickname = (nickname_change.nickname or "").strip() or None
    if nickname is not None and len(nickname) > INFERENCE_NODE_NICKNAME_MAX_LENGTH:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The nickname is {len(nickname)} characters long; a nickname has at most "
                f"{INFERENCE_NODE_NICKNAME_MAX_LENGTH}. Choose a shorter one."
            ),
        )
    previous_nickname = inference_node.nickname
    inference_node.nickname = nickname
    # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="inference-node.set-nickname",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/set-nickname",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(administrator),
        inference_node_id=inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node_id))],
        parameters={"previous_nickname": previous_nickname, "nickname": nickname},
        outcome="succeeded",
    )
    await database_session.commit()
    logger.info(
        "Inference node nickname set: inference_node_id=%s previous_nickname=%r nickname=%r",
        inference_node_id,
        previous_nickname,
        nickname,
    )
    await request.app.state.control_plane_notification_bus.publish_inference_node_state_changed(
        event_type="inference_node.nickname_changed",
        inference_node_id=inference_node_id,
    )
    responses = await read_inference_nodes(database_session, include_removed=True)
    return next(node for node in responses if node.inference_node_id == inference_node_id)


class JoinTokenMachineAddress(BaseModel):
    """One control-plane machine's address in the install and connect commands."""

    model_config = _STRICT

    control_plane_node_id: uuid.UUID
    hostname: str
    #: The address inference nodes dial for every connection to this machine, joining
    #: included: the host, with the machine's inference port only when it is not 443,
    #: an IPv6 address bracketed.
    management_address: str
    #: Where the address came from: ``manual`` (NODE_CONNECT_ADDRESS in the machine's
    #: config file) or ``machine-lan-address`` (the machine's own network address,
    #: detected).
    address_source: ControlPlaneAddressSource


class InferenceNodeJoinTokenResponse(BaseModel):
    """One new join token and the two commands that use it, assembled by the control
    plane: the install command for a new machine, and the connect command for an
    inference node already installed (adding a removed node back).
    """

    model_config = _STRICT

    #: The single-use join token, shown once; the control plane keeps only its digest.
    join_token: str
    #: When the token stops being accepted: 15 minutes after its creation.
    expires_at: datetime
    #: The lowercase hex SHA-256 of the root certificate the commands pin.
    ca_sha256: str
    management_addresses: list[JoinTokenMachineAddress] = Field(
        description=(
            "The address of every control-plane machine that has one, this machine "
            "first, then by hostname; the install and connect commands name them all, "
            "comma-separated, in this order. The inference node checks each against the "
            "pinned root, joins through the first that works, and later learns every "
            "machine's address from the control plane."
        )
    )
    install_command: str = Field(
        description="Installs the inference node software on a new machine and joins it."
    )
    install_command_with_outbound_proxy: str | None = Field(
        description=(
            "The install command for a new machine that reaches the internet through the "
            "same outbound proxy as this control plane: a first line sets the proxy and "
            "its exceptions for the shell, and the installer saves them on the machine. "
            "A proxy that asks for a sign-in has <user>:<password> in its place, to "
            "replace before running it. Null when this control plane has no outbound proxy."
        )
    )
    connect_command: str = Field(
        description=(
            "Joins an inference node that is already installed on its machine. It keeps "
            "the outbound proxy saved there. Node software before release 5.10.9 knows "
            "--control-plane-addresses as --control-plane-gateway-address: write that "
            "name in its place."
        )
    )


async def _join_addresses(database_session: AsyncSession) -> list[JoinTokenMachineAddress]:
    """Every control-plane machine's address inference nodes dial, this machine first,
    or a refusal naming why there is none and where to set one. Always the addresses
    in effect (``control_plane.control_plane_address``), never the address the
    administrator's browser opened the page on."""
    machines = await every_machine_address_in_effect(database_session)
    machines.sort(key=lambda machine: machine.control_plane_node_id != settings.control_plane_node_id)
    addresses = [
        JoinTokenMachineAddress(
            control_plane_node_id=machine.control_plane_node_id,
            hostname=machine.hostname,
            management_address=host_with_port(machine.in_effect.address, machine.inference_port),
            address_source=machine.in_effect.source,
        )
        for machine in machines
        if machine.in_effect.address is not None
        and machine.in_effect.source is not None
        and machine.inference_port is not None
    ]
    if addresses:
        return addresses
    # One machine's reason fits the message; with several, each one is on the
    # Configuration page beside its machine.
    reason = (
        f"{machines[0].in_effect.unavailable_reason} "
        if len(machines) == 1 and machines[0].in_effect.unavailable_reason is not None
        else ""
    )
    detail = (
        f"No control-plane machine has an address for inference nodes. {reason}Set "
        f"{where_to_set('NODE_CONNECT_ADDRESS', 'a control-plane machine')}, and create "
        "the command again."
    )
    raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=detail)


@router.post(
    "/join-tokens/create",
    **admin_ui(audited("inference-node.create-join-token")),
)
async def create_inference_node_join_token(
    request: Request,
    administrator: User = Depends(require_permission(Permission.INFERENCE_NODES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> InferenceNodeJoinTokenResponse:
    """Create a join token and the commands that add an inference node with it.

    Administrators only. The token is single use and valid for 15 minutes; creating
    another does not cancel earlier ones. The control plane keeps only its SHA-256
    digest, so the token is shown in this answer and nowhere else. The install command
    installs the inference node software on a new machine and joins it; the connect
    command joins an inference node already installed (one that was removed). Both pin
    the root certificate by its fingerprint, and both name the control plane's address
    with its inference port only when that port is not 443: the inference node opens
    every connection there, joining included. The address is the control-plane address
    for inference nodes in effect (NODE_CONNECT_ADDRESS in the machine's config file, or
    its detected network address); with none, refused with 409 naming why and where to
    set it.
    """
    management_addresses = await _join_addresses(database_session)
    dialled = ",".join(address.management_address for address in management_addresses)
    created = await create_join_token(
        database_session,
        created_by_user_id=administrator.user_id,
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/join-tokens/create",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(administrator),
    )
    await database_session.commit()
    new_machine_command = install_command(
        settings.software_release_url, dialled, created.ca_sha256, created.join_token
    )
    return InferenceNodeJoinTokenResponse(
        join_token=created.join_token.get_secret_value(),
        expires_at=created.expires_at,
        ca_sha256=created.ca_sha256,
        management_addresses=management_addresses,
        install_command=new_machine_command,
        install_command_with_outbound_proxy=through_the_outbound_proxy(
            new_machine_command, operator_proxy_settings()
        ),
        connect_command=connect_command(dialled, created.ca_sha256, created.join_token),
    )
