import asyncio
import logging
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from typing import NoReturn
from datetime import UTC, datetime

import grpc
from google.protobuf.timestamp_pb2 import Timestamp
from grpc import aio

from pydantic import BaseModel, ConfigDict

from control_plane.compute_device_processes.broker import ComputeDeviceProcessBroker
from control_plane.grpc_transport import enrollment_server_options, management_server_options
from control_plane.config import settings
from control_plane.database_schema_errors import (
    SCHEMA_MISMATCH_CODE,
    SCHEMA_MISMATCH_OPERATOR_MESSAGE,
    schema_mismatch_sqlstate,
)
from control_plane.console_logs.archive import (
    CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON,
    ConsoleLogArchiveCoordinator,
    is_archived_console_log_source,
)
from control_plane.console_logs.follows import ConsoleLogFollow, console_log_follow_request
from control_plane.console_logs.ingest import ConsoleLogIngester
from control_plane.build_version import installed_build_version
from control_plane.software_updates.compatibility import (
    CONTROL_PLANE_UPDATE_REQUIRED_CODE,
    VersionCompatibility,
    control_plane_update_required_message,
    judge_version_compatibility,
)
from control_plane.software_updates.ingest import (
    SoftwareUpdateIngester,
    occurred_on_the_control_planes_clock,
)
from control_plane.deployment_plan_transfers import (
    DEPLOYMENT_PLAN_FETCH_FAILED_CODE,
    DeploymentPlanTransfers,
    is_deployment_plan_resource_name,
)
from control_plane.desired_state import DesiredStateBuilder
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.seed import connection_message_ring, record_error_report
from control_plane.error_reports.store import UNEXPLAINED_NODE_EVICTION
from control_plane.file_transfers.bytestream_server import ByteStreamServicer
from control_plane.file_transfers.coordinator import FileTransferCoordinator
from control_plane.file_transfers.domain import is_console_log_archive_resource_name
from control_plane.inference_node_addresses import (
    FORWARDED_FOR_METADATA_KEY,
    observed_lan_address_from_forwarded_for,
)
from control_plane.inference_nodes import InferenceNodeEventSequences, InferenceNodeRegistry
from control_plane.inference_node_liveness import (
    INFERENCE_NODE_CONNECTION_LOST_CODE,
    inference_node_connection_lost_message,
    inference_node_disconnect_cause,
)
from control_plane.inference_node_membership import (
    InferenceNodeMembership,
    MembershipRefusal,
    abort_with_membership_refusal,
    authenticate_inference_node_call,
    first_metadata_value,
    inference_node_removed_refusal,
    presented_inference_node_certificate_of_call,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.inference_node_maintenance.broker import InferenceNodeMaintenanceBroker
from control_plane.inference_node_restart.broker import InferenceNodeRestartBroker
from control_plane.container_inspect.broker import ContainerInspectBroker
from control_plane.host_log_read.broker import HostLogReadBroker
from control_plane.replica_jobs.broker import ReplicaJobBroker
from control_plane.cached_file_set_directory.broker import CachedFileSetDirectoryBroker
from control_plane.model_storage import ModelStorageBroker
from control_plane.disk_usage_prune import AutomaticDiskCleanup
from control_plane.inference_node_requests import InferenceNodeDidNotAccept
from control_plane.untracked_cached_fileset_directories import UntrackedCachedFilesetDirectoryBroker
from control_plane.protobuf_storage import validated_enum_name, timestamp_to_datetime
from control_plane.telemetry import InferenceNodeTelemetryCache
from onprem_ai.platform.v1 import bytestream_pb2_grpc as bs_grpc
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from onprem_ai.platform.v1 import inference_management_pb2_grpc as pb_grpc


def _enum_name(enum_class: type, value: int) -> str:
    """The validated name lookup: an out-of-range wire value answers the
    enum's unspecified member, logged, instead of raising past this read."""
    return validated_enum_name(
        enum_class, value, described_as="protobuf enum value"
    )

logger = logging.getLogger("uvicorn.error")

#: The management stream's liveness, at the application layer: once the hello exchange
#: is done, each side sends a ``ManagementStreamHeartbeat`` every interval whatever
#: else it sends, and a side that receives no message of any kind from its peer for
#: ``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals treats the peer as gone and ends the
#: stream. HTTP/2 PING frames cannot carry this: the control plane's edge proxy
#: terminates the node's connection, and a PING ends at the edge.
#: docs/architecture/timeouts-and-liveness.md.
HEARTBEAT_INTERVAL_SECONDS = 3.0
HEARTBEAT_MISSES_BEFORE_DEAD = 3

#: The session end reason of a stream the heartbeat check ended: the node sent nothing
#: for ``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals.
CONNECTION_LOST_END_REASON = "connection_lost"

#: A disconnect streak: a node that disconnects again before it stayed connected this
#: long since its previous disconnect report continues that report (its occurrence
#: count grows) instead of writing a new one.
DISCONNECT_STREAK_SECONDS = 15 * 60


def _timestamp() -> Timestamp:
    value = Timestamp()
    value.GetCurrentTime()
    return value


def _desired_state_message(desired_state: pb.DesiredState) -> pb.ControlPlaneMessage:
    return pb.ControlPlaneMessage(
        message_id=str(uuid.uuid4()),
        sent_at=_timestamp(),
        desired_state=desired_state,
    )


def _model_storage_response_message(
    model_storage_response: pb.ModelStorageResponse,
) -> pb.ControlPlaneMessage:
    return pb.ControlPlaneMessage(
        message_id=str(uuid.uuid4()),
        sent_at=_timestamp(),
        model_storage_response=model_storage_response,
    )


def _hello_node_id(first: pb.InferenceNodeMessage) -> uuid.UUID | None:
    """The node id a hello names, or None when there is no hello or no valid id."""
    if first.WhichOneof("payload") != "hello":
        return None
    try:
        return uuid.UUID(first.hello.inference_node_id)
    except ValueError:
        return None


class _InboundStreamState(BaseModel):
    """What every inbound payload handler needs about the stream it serves.

    One object on purpose: each handler stays independently callable (a test
    builds a state and calls one), and the session-lease deadline has the
    mutable home the telemetry handler renews.
    """

    model_config = ConfigDict(arbitrary_types_allowed=True)

    inference_node_hello: pb.NodeHello
    inference_node_id: uuid.UUID
    inference_node_session_id: uuid.UUID
    outbound: asyncio.Queue[pb.ControlPlaneMessage | None]
    inbound_payload_tasks: set[asyncio.Task[None]]
    session_lease_expires_at_monotonic: float
    # The inference node the stream's certificate names: the stream's node, or, after a
    # hardware fingerprint identity adoption, the registration the machine was adopted
    # from (its next certificate renewal names the stream's node). None only when the
    # service runs without connection authentication (tests driving it directly).
    certificate_inference_node_id: uuid.UUID | None = None
    # Set when the node was removed while this stream was open: the stream ends with
    # the inference-node-removed refusal.
    removed: bool = False
    # When the last message of any kind arrived from the node, on the service's
    # monotonic clock: the heartbeat check ends the stream when it is too long ago.
    last_message_received_at_monotonic: float = 0.0
    # Set when the heartbeat check found the node silent for too long: the stream ends
    # as connection lost.
    connection_lost: bool = False
    # Set only when a failure ended the stream: its error code and the error report
    # written for it, recorded on the session row (the Servers page shows them).
    end_error_code: str | None = None
    end_error_report_id: str | None = None
    # The node's major version is older than this control plane's (the update_required
    # state): the only desired state it is sent is the pin-only kind
    # (DesiredState.lifecycle_manager_release_only), and only once an operator requested
    # the update.
    update_required: bool = False
    # The highest sequence the control plane holds of each of the node's event streams:
    # read for ControlHello, read again after each durable event this stream stored, and
    # sent on every heartbeat, so the node learns an event arrived while the stream
    # stays up rather than only at its next handshake.
    event_sequences: InferenceNodeEventSequences = InferenceNodeEventSequences()


async def _report_unprocessable_payload(
    exc: BaseException, *, inference_node_id: uuid.UUID, payload_kind: str
) -> None:
    """One inbound payload the control plane could not process, with the whole reason.

    The management stream carries everything an inference node reports. A single payload
    the control plane cannot handle -- a value no column can hold, an enum this build has
    never seen, or a defect in the ingest itself -- must cost that payload and nothing
    else: dropping the stream would take the node's telemetry, its snapshots, and its
    model storage requests down with it, and reconnecting would replay the same payload.
    The complete reason is logged with the traceback, and an error report is written so an
    operator sees the defect without reading the log.
    """
    logger.exception(
        "Ignoring %s from inference node %s that this control plane could not process "
        "(%s: %s); the management stream stays open and the next message is processed",
        payload_kind,
        inference_node_id,
        type(exc).__name__,
        exc,
    )
    await record_error_report(
        domain="inference-nodes",
        operation=f"management stream: {payload_kind}",
        error=ErrorDetailView(
            code=UNEXPECTED_EXCEPTION_CODE,
            message=f"{type(exc).__name__}: {exc}",
            retryable=False,
            context={},
        ),
        exception=exc,
        involved_object_ids={"inference_node_id": str(inference_node_id)},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


async def _report_unreadable_event_sequences(
    exc: BaseException, *, inference_node_id: uuid.UUID
) -> None:
    """The control plane stored a node's event and then could not read how far it holds
    the node's event streams, with the whole reason.

    The heartbeat keeps the last sequences it read, which stay true: the event is
    stored, the node is only told later, on the next event this stream stores or at its
    next handshake. Until then the node counts the event as undelivered, so the reason
    is logged with the traceback and an error report is written.
    """
    logger.exception(
        "Stored an event from inference node %s but could not read the highest event "
        "sequences this control plane holds for it (%s: %s); its heartbeat keeps "
        "confirming the last sequences read, and the node hears of this event on the "
        "next one this stream stores or at its next handshake",
        inference_node_id,
        type(exc).__name__,
        exc,
    )
    await record_error_report(
        domain="inference-nodes",
        operation="management stream: confirm stored events",
        error=ErrorDetailView(
            code=UNEXPECTED_EXCEPTION_CODE,
            message=f"{type(exc).__name__}: {exc}",
            retryable=False,
            context={},
        ),
        exception=exc,
        involved_object_ids={"inference_node_id": str(inference_node_id)},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


#: The event payloads that are one of the node's durable event streams: storing one
#: moves a cursor the heartbeat carries.
_EVENT_STREAM_PAYLOADS = frozenset(
    ("inference_service_replica_event", "software_update", "error_report")
)

# The payloads the ring skips. Telemetry and heartbeats arrive from every connected
# inference node every few seconds and add nothing to a timeline, and ``ByteSize()``
# walks the whole message to answer -- which is work on the busiest path this service
# has.
TELEMETRY_PAYLOAD = "telemetry"
HEARTBEAT_PAYLOAD = "management_stream_heartbeat"
_PAYLOADS_THE_RING_SKIPS = frozenset((TELEMETRY_PAYLOAD, HEARTBEAT_PAYLOAD))


def _record_connection_message(
    inference_node_id: uuid.UUID,
    direction: str,
    message: pb.InferenceNodeMessage | pb.ControlPlaneMessage,
) -> None:
    """Type, direction and size of one message; never a payload (docs/architecture/error-reports.md, "The package").

    The message itself is passed in rather than its size, so nothing is measured for a
    payload the ring does not keep or when no ring is installed in this process.
    """
    payload_type = message.WhichOneof("payload") or "unknown"
    if payload_type in _PAYLOADS_THE_RING_SKIPS:
        return
    ring = connection_message_ring()
    if ring is not None:
        ring.record(
            occurred_at=datetime.now(UTC),
            inference_node_id=str(inference_node_id),
            direction=direction,
            payload_type=payload_type,
            byte_size=message.ByteSize(),
        )


def _model_storage_error_response(
    request_id: str, *, code: str, message: str, retryable: bool
) -> pb.ModelStorageResponse:
    return pb.ModelStorageResponse(
        request_id=request_id,
        error=pb.ErrorDetail(code=code, message=message, retryable=retryable),
    )


class InferenceManagementService(pb_grpc.InferenceManagementServiceServicer):
    """Serves the management stream of every connected inference node.

    Each stream has an outbound ``asyncio.Queue``; the inbound loop runs as a task so the
    control plane can send a ``DesiredState`` at any time (``push_desired_state``).

    ``ControlHello`` tells a reconnecting node the highest event sequence the control
    plane holds of each of its event streams, so the node replays exactly the events
    that were lost. Every heartbeat repeats those sequences as they stand, so the node
    learns that an event arrived while the stream stays up.
    """

    def __init__(
        self,
        inference_node_registry: InferenceNodeRegistry | None = None,
        *,
        desired_state_builder: DesiredStateBuilder,
        control_plane_topology_reader: Callable[
            [], Awaitable[pb.ControlPlaneTopology]
        ]
        | None = None,
        inference_node_telemetry_cache: InferenceNodeTelemetryCache | None = None,
        model_storage_broker: ModelStorageBroker | None = None,
        file_transfer_coordinator: FileTransferCoordinator | None = None,
        compute_device_process_broker: ComputeDeviceProcessBroker | None = None,
        cached_file_set_directory_broker: CachedFileSetDirectoryBroker | None = None,
        untracked_cached_fileset_directory_broker: UntrackedCachedFilesetDirectoryBroker | None = None,
        inference_node_restart_broker: InferenceNodeRestartBroker | None = None,
        inference_node_maintenance_broker: InferenceNodeMaintenanceBroker | None = None,
        container_inspect_broker: ContainerInspectBroker | None = None,
        host_log_read_broker: HostLogReadBroker | None = None,
        replica_job_broker: ReplicaJobBroker | None = None,
        inference_node_event_cursor_reader: Callable[
            [uuid.UUID], Awaitable[InferenceNodeEventSequences]
        ]
        | None = None,
        console_log_ingester: ConsoleLogIngester | None = None,
        software_update_ingester: "SoftwareUpdateIngester | None" = None,
        deployment_plan_transfers: DeploymentPlanTransfers | None = None,
        console_log_archive_coordinator: ConsoleLogArchiveCoordinator | None = None,
        live_console_log_follows_reader: Callable[
            [uuid.UUID], Awaitable[list[ConsoleLogFollow]]
        ]
        | None = None,
        inference_node_membership: InferenceNodeMembership | None = None,
        automatic_disk_cleanup: AutomaticDiskCleanup | None = None,
        heartbeat_interval_seconds: float = HEARTBEAT_INTERVAL_SECONDS,
        wait_for_next_heartbeat: Callable[[float], Awaitable[None]] = asyncio.sleep,
        monotonic_clock: Callable[[], float] | None = None,
        control_plane_version: str | None = None,
    ) -> None:
        self._inference_node_registry = inference_node_registry
        self._automatic_disk_cleanup = automatic_disk_cleanup
        # Held so a running cleanup is not collected before it ends.
        self._disk_cleanup_tasks: set[asyncio.Task[None]] = set()
        # The release this control plane runs: the major version every node's is
        # compared with, and the version ControlHello reports. Tests name one.
        self._control_plane_version = (
            control_plane_version
            if control_plane_version is not None
            else installed_build_version()
        )
        # The heartbeat's timing: the interval, what waits one interval, and the clock
        # silence is measured on (the event loop's, by default). Tests drive all three.
        self._heartbeat_interval_seconds = heartbeat_interval_seconds
        self._wait_for_next_heartbeat = wait_for_next_heartbeat
        self._monotonic_clock = monotonic_clock
        # Authenticates every stream by its inference node certificate and answers
        # certificate renewals. The management server refuses to serve a service
        # without it; only tests that drive the handlers directly leave it out.
        self.inference_node_membership = inference_node_membership
        self._desired_state_builder = desired_state_builder
        self._control_plane_topology_reader = control_plane_topology_reader
        self._inference_node_telemetry_cache = inference_node_telemetry_cache
        self._model_storage_broker = model_storage_broker
        self._file_transfer_coordinator = file_transfer_coordinator
        self._compute_device_process_broker = compute_device_process_broker
        self._cached_file_set_directory_broker = cached_file_set_directory_broker
        self._untracked_cached_fileset_directory_broker = untracked_cached_fileset_directory_broker
        self._inference_node_restart_broker = inference_node_restart_broker
        self._inference_node_maintenance_broker = inference_node_maintenance_broker
        self._container_inspect_broker = container_inspect_broker
        self._host_log_read_broker = host_log_read_broker
        self._replica_job_broker = replica_job_broker
        self._inference_node_event_cursor_reader = inference_node_event_cursor_reader
        self._console_log_ingester = console_log_ingester
        self._software_update_ingester = software_update_ingester
        self._console_log_archive_coordinator = console_log_archive_coordinator
        self._live_console_log_follows_reader = live_console_log_follows_reader
        # One per backend instance, shared with its ByteStream service, which asks it
        # whether a Read is authorized; a fresh one when none is given, for tests that
        # never read a plan.
        self.deployment_plan_transfers = deployment_plan_transfers or DeploymentPlanTransfers()
        # Bounds concurrent license-server round trips across all connected streams.
        self._model_storage_request_semaphore = asyncio.Semaphore(
            settings.model_storage_request_concurrency
        )
        self._connected_streams: dict[uuid.UUID, asyncio.Queue[pb.ControlPlaneMessage | None]] = {}
        self._connected_stream_states: dict[uuid.UUID, _InboundStreamState] = {}
        # Set when this control-plane backend instance stops serving: the streams it
        # ends then are its own planned shutdown, and the nodes connect again to an
        # instance that runs, so no disconnect report is written for them.
        self._stopping = False
        self.last_hello: pb.NodeHello | None = None
        self.last_snapshot: pb.NodeSnapshot | None = None
        self.hello_received = asyncio.Event()
        self.snapshot_received = asyncio.Event()

    def _now_monotonic(self) -> float:
        if self._monotonic_clock is not None:
            return self._monotonic_clock()
        return asyncio.get_running_loop().time()

    def has_connected_stream(self, inference_node_id: uuid.UUID) -> bool:
        return inference_node_id in self._connected_streams

    def mark_stopping(self) -> None:
        """This control-plane backend instance stops serving: the streams it ends from
        now on are its own shutdown, not a node's failure."""
        self._stopping = True

    def close_inference_node_stream(self, inference_node_id: uuid.UUID) -> bool:
        """End a removed inference node's stream, if this instance holds it: the node is
        answered with the inference-node-removed refusal. Returns whether it was held
        here; a stream another instance holds ends at its next session lease
        checkpoint."""
        state = self._connected_stream_states.get(inference_node_id)
        if state is None:
            return False
        state.removed = True
        state.outbound.put_nowait(None)
        return True

    def connected_inference_node_ids(self) -> list[uuid.UUID]:
        """The inference nodes with a live management stream on this backend instance."""
        return list(self._connected_streams)

    async def send_file_transfer_request(
        self, inference_node_id: uuid.UUID, file_transfer_request: pb.FileTransferRequest
    ) -> bool:
        """Ask one connected inference node for a file (error-reports.md, "Inference node file transfer").

        Returns whether the request reached a management stream on this backend instance.
        Only the small control message goes here; the bytes take their own connection,
        which the node opens.
        """
        outbound = self._connected_streams.get(inference_node_id)
        if outbound is None:
            logger.info(
                "File transfer %s was not sent: inference node %s holds no management "
                "stream on this control-plane backend instance",
                file_transfer_request.file_transfer_id,
                inference_node_id,
            )
            return False
        outbound.put_nowait(
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                file_transfer_request=file_transfer_request,
            )
        )
        return True

    def send_compute_device_process_request(
        self, inference_node_id: uuid.UUID, compute_device_process_request: pb.ComputeDeviceProcessRequest
    ) -> bool:
        """Ask one connected inference node which processes hold its compute devices.

        Returns whether the question reached a management stream on this control-plane
        backend instance. An inference node's stream is held by exactly one instance, so a
        request that lands elsewhere is not a failure to retry blindly -- the caller says
        so, because an operator waiting on an answer that will never come needs to know
        that the answer is not late, only misplaced.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                compute_device_process_request=compute_device_process_request,
            ),
            what=f"compute-device process inspection {compute_device_process_request.request_id}",
        )

    def send_terminate_compute_device_process_request(
        self,
        inference_node_id: uuid.UUID,
        terminate_compute_device_process_request: pb.TerminateComputeDeviceProcessRequest,
    ) -> bool:
        """Ask one connected inference node to stop a process holding a compute device."""
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                terminate_compute_device_process_request=terminate_compute_device_process_request,
            ),
            what=(
                "request to stop compute-device process "
                f"{terminate_compute_device_process_request.process_id} "
                f"(command {terminate_compute_device_process_request.request_id})"
            ),
        )

    def send_change_cached_file_set_directory_request(
        self,
        inference_node_id: uuid.UUID,
        change_cached_file_set_directory_request: pb.ChangeCachedFileSetDirectoryRequest,
    ) -> bool:
        """Ask one connected inference node to keep its model weights in another directory.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                change_cached_file_set_directory_request=change_cached_file_set_directory_request,
            ),
            what=(
                "request to change the cached file set directory to "
                f"{change_cached_file_set_directory_request.cached_file_set_directory!r} "
                f"(command {change_cached_file_set_directory_request.request_id})"
            ),
        )

    def send_remove_untracked_cached_fileset_directory_request(
        self,
        inference_node_id: uuid.UUID,
        request: pb.RemoveUntrackedCachedFilesetDirectoryRequest,
    ) -> bool:
        """Ask one connected inference node to delete a directory it does not track.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                remove_untracked_cached_fileset_directory_request=request,
            ),
            what=(
                f"request to delete the untracked directory {request.provider}/"
                f"{request.directory_name} (command {request.request_id})"
            ),
        )

    async def remove_untracked_cached_fileset_directory(
        self, inference_node_id: uuid.UUID, provider: str, directory_name: str
    ) -> pb.ErrorDetail | None:
        """Delete one untracked directory on a node whose stream this instance holds;
        None when it is gone. Raises as ``UntrackedCachedFilesetDirectoryBroker.remove``."""
        broker = self._untracked_cached_fileset_directory_broker
        if broker is None:
            raise InferenceNodeDidNotAccept(
                "this control-plane backend instance runs without the untracked directory "
                "removal broker, so nothing was sent"
            )
        return await broker.remove(
            self, inference_node_id, provider=provider, directory_name=directory_name
        )

    def send_restart_lifecycle_manager_request(
        self,
        inference_node_id: uuid.UUID,
        restart_lifecycle_manager_request: pb.RestartLifecycleManagerRequest,
    ) -> bool:
        """Ask one connected inference node to restart its lifecycle manager.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                restart_lifecycle_manager_request=restart_lifecycle_manager_request,
            ),
            what=f"restart request {restart_lifecycle_manager_request.request_id}",
        )

    def send_maintenance_request(
        self,
        inference_node_id: uuid.UUID,
        maintenance_request: pb.MaintenanceRequest,
    ) -> bool:
        """Ask one connected inference node to start or end its maintenance.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        command = maintenance_request.WhichOneof("command")
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                maintenance_request=maintenance_request,
            ),
            what=f"maintenance {command} command {maintenance_request.request_id}",
        )

    def send_container_inspect_request(
        self,
        inference_node_id: uuid.UUID,
        container_inspect_request: pb.ContainerInspectRequest,
    ) -> bool:
        """Ask one connected inference node to inspect one container of a replica.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                container_inspect_request=container_inspect_request,
            ),
            what=(
                f"request to inspect container {container_inspect_request.container_name!r} of "
                f"replica {container_inspect_request.inference_service_replica_id} "
                f"(command {container_inspect_request.request_id})"
            ),
        )

    def send_host_log_read_request(
        self,
        inference_node_id: uuid.UUID,
        host_log_read_request: pb.HostLogReadRequest,
    ) -> bool:
        """Ask one connected inference node to read one log of its machine.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                host_log_read_request=host_log_read_request,
            ),
            what=(
                f"request to read the {pb.HostLog.Name(host_log_read_request.host_log)} log "
                f"(command {host_log_read_request.request_id})"
            ),
        )

    def send_inference_service_replica_job_request(
        self,
        inference_node_id: uuid.UUID,
        inference_service_replica_job_request: pb.InferenceServiceReplicaJobRequest,
    ) -> bool:
        """Send one replica job command (start, read or cancel) to a connected node; a
        start also requests the files of its plan the node does not hold.

        Returns whether the request reached a management stream on this control-plane
        backend instance.
        """
        command = inference_service_replica_job_request.WhichOneof("command")
        sent = self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                inference_service_replica_job_request=inference_service_replica_job_request,
            ),
            what=(
                f"replica job {command} command (command "
                f"{inference_service_replica_job_request.request_id})"
            ),
        )
        if sent and command == "start":
            # Behind the start, so the node knows why the files arrive; it holds the job
            # until they do.
            self._request_deployment_plan_files(
                inference_node_id,
                self.deployment_plan_transfers.want_job_plan(
                    inference_node_id, inference_service_replica_job_request.start.deployment_plan
                ),
            )
        return sent

    def send_snapshot_request(self, inference_node_id: uuid.UUID, reason: str) -> bool:
        """Ask one connected inference node for a fresh snapshot.

        The periodic pull that makes reports periodic: a node sends a full
        snapshot when it connects and answers this request whenever asked, so
        `observed_at` advances on a known cadence for every connected node --
        the prerequisite the replica deploy stage's report freshness check builds on. A
        node that is connected but never answers is exactly the wedged
        reporter that leg exists to catch.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                snapshot_request=pb.SnapshotRequest(
                    request_id=str(uuid.uuid4()), reason=reason
                ),
            ),
            what=f"snapshot request ({reason})",
        )

    def send_adopt_identity(
        self, inference_node_id: uuid.UUID, adopt_identity: pb.AdoptIdentity
    ) -> bool:
        """Hand one connected inference node its previous identity to re-adopt.

        The hardware fingerprint matched this registration's signals to a dead
        registration and an operator confirmed; this message tells the node to
        persist and use the previous id, and its reconnecting hello naming that
        id is the completion signal. Returns whether the message reached a
        management stream on this control-plane backend instance — an inference
        node's stream is held by exactly one instance, so a send that lands
        elsewhere is not a failure to retry blindly; the caller says so.
        """
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                adopt_identity=adopt_identity,
            ),
            what=(
                "request to re-adopt the inference node identity "
                f"{adopt_identity.inference_node_id} "
                f"(currently {inference_node_id})"
            ),
        )

    def send_console_log_follow_request(
        self,
        inference_node_id: uuid.UUID,
        console_log_follow_request: pb.ConsoleLogFollowRequest,
    ) -> bool:
        """Ask one connected inference node to stream a target's output, or renew the
        lease of a follow it already streams. Whether it reached a stream here."""
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                console_log_follow_request=console_log_follow_request,
            ),
            what=(
                "console log follow request "
                f"{console_log_follow_request.console_log_stream_id}"
            ),
        )

    def send_console_log_follow_stop(
        self, inference_node_id: uuid.UUID, console_log_stream_id: uuid.UUID
    ) -> bool:
        """Tell one connected inference node to end a followed stream STOPPED."""
        return self._put_on_stream(
            inference_node_id,
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                console_log_follow_stop=pb.ConsoleLogFollowStop(
                    console_log_stream_id=str(console_log_stream_id)
                ),
            ),
            what=f"console log follow stop {console_log_stream_id}",
        )

    def send_console_log_follow(self, follow: ConsoleLogFollow, *, now: datetime) -> bool:
        """What the follow row says the node should do now: stream it, or stop it."""
        if follow.is_live(now):
            return self.send_console_log_follow_request(
                follow.inference_node_id, console_log_follow_request(follow)
            )
        return self.send_console_log_follow_stop(
            follow.inference_node_id, follow.console_log_stream_id
        )

    def _request_deployment_plan_files(
        self,
        inference_node_id: uuid.UUID,
        file_transfer_requests: list[pb.FileTransferRequest],
    ) -> None:
        """Queue one request per plan file the node still needs, behind what is queued.

        Behind the desired state that names the plan, so the node knows why the files
        arrive; the node holds a replica waiting for its plan until they do.
        """
        for file_transfer_request in file_transfer_requests:
            self._put_on_stream(
                inference_node_id,
                pb.ControlPlaneMessage(
                    message_id=str(uuid.uuid4()),
                    sent_at=_timestamp(),
                    file_transfer_request=file_transfer_request,
                ),
                what=f"deployment plan file request {file_transfer_request.resource_name}",
            )

    def _put_on_stream(self, inference_node_id: uuid.UUID, message: pb.ControlPlaneMessage, *, what: str) -> bool:
        outbound = self._connected_streams.get(inference_node_id)
        if outbound is None:
            logger.info(
                "%s was not sent: inference node %s holds no management stream on this "
                "control-plane backend instance",
                what,
                inference_node_id,
            )
            return False
        outbound.put_nowait(message)
        return True

    async def push_desired_state(
        self,
        inference_node_id: uuid.UUID,
        *,
        force_new_revision: bool = False,
    ) -> bool:
        """Build the node's desired state (persisting its revision) and send it if connected.

        Returns whether the state was handed to a connected management stream.

        A node in the update_required state is never sent a desired state that would
        replace what it runs: it is sent the pin-only kind, and only when an operator
        requested an update to a newer release (``_send_software_update_pin_only``).
        """
        stream_state = self._connected_stream_states.get(inference_node_id)
        if stream_state is not None and stream_state.update_required:
            return await self._send_software_update_pin_only(stream_state)
        desired_state = await self._desired_state_builder.build(
            inference_node_id, force_new_revision=force_new_revision
        )
        outbound = self._connected_streams.get(inference_node_id)
        if outbound is None:
            logger.info(
                "Desired state revision %d built for inference node %s, which holds no "
                "management stream on this control-plane backend instance",
                desired_state.desired_state_revision,
                inference_node_id,
            )
            return False
        await self._send_control_plane_topology(outbound)
        outbound.put_nowait(_desired_state_message(desired_state))
        self._request_deployment_plan_files(
            inference_node_id,
            self.deployment_plan_transfers.desire(inference_node_id, desired_state),
        )
        logger.info(
            "Desired state revision %d pushed to inference node %s",
            desired_state.desired_state_revision,
            inference_node_id,
        )
        return True

    async def _send_control_plane_topology(
        self, outbound: asyncio.Queue[pb.ControlPlaneMessage | None]
    ) -> None:
        """Send the control-plane topology on one stream: when it opens, and with every
        desired state push, so a connected node learns an address change while its
        stream stays up (the change waits for it to check the new address). The node
        ignores a revision it already holds.

        A topology with no enabled endpoint is not sent: it is a control plane whose
        address for inference nodes is not stored yet (a fresh install), which has no
        address to announce. The node keeps the addresses it has (its bootstrap
        address, the one it reached this machine on) and refuses a topology without
        one, by the rule that it keeps the last usable list, so sending it would end
        every stream of a fresh install the moment it opened.
        """
        if self._control_plane_topology_reader is None:
            return
        control_plane_topology = await self._control_plane_topology_reader()
        if not any(endpoint.enabled for endpoint in control_plane_topology.endpoints):
            return
        outbound.put_nowait(
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                topology=control_plane_topology,
            )
        )

    async def _send_software_update_pin_only(self, state: _InboundStreamState) -> bool:
        """Send a node in the update_required state its software update pin alone.

        The pin-only desired state (``lifecycle_manager_release_only``) changes nothing on
        the node but the pin; it is sent only when an operator requested an update to a
        release newer than the one the node runs (a pin left from an earlier update is
        already satisfied and is not sent again). Returns whether one was sent.
        """
        pin_only = await self._desired_state_builder.build_software_update_pin_only(
            state.inference_node_id,
            running_version=state.inference_node_hello.lifecycle_manager_version,
        )
        if pin_only is None:
            logger.info(
                "Inference node %s is in the update_required state and no software update "
                "to a newer release is requested; nothing is sent to it",
                state.inference_node_id,
            )
            return False
        state.outbound.put_nowait(_desired_state_message(pin_only))
        logger.info(
            "Software update pin %s sent alone to inference node %s, which is in the "
            "update_required state",
            pin_only.lifecycle_manager_release.version,
            state.inference_node_id,
        )
        return True

    async def Connect(
        self,
        request_iterator: AsyncIterator[pb.InferenceNodeMessage],
        context: aio.ServicerContext,
    ) -> AsyncIterator[pb.ControlPlaneMessage]:
        certificate_inference_node_id: uuid.UUID | None = None
        if self.inference_node_membership is not None:
            # Before anything is read: a connection without a valid certificate, or of
            # a removed node, is refused before it can send a byte of payload.
            certificate_inference_node_id, _named = await authenticate_inference_node_call(
                self.inference_node_membership, context, None
            )
        try:
            first = await anext(request_iterator)
        except StopAsyncIteration:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "NodeHello must be the first message")

        try:
            (
                inference_node_hello,
                inference_node_id,
                inference_node_session_id,
                version_compatibility,
            ) = await self._admit_inference_node(first, context, certificate_inference_node_id)
        except (asyncio.CancelledError, aio.AbortError):
            raise
        except Exception as error:
            # Admission failed before a session exists: reported and answered the same
            # way, with nothing to tear down.
            await self._abort_with_reported_failure(
                context, error, inference_node_id=_hello_node_id(first), state=None
            )

        outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()
        # A newer stream for the same node replaces the entry; the older stream's
        # session was already superseded by register_connection.
        self._connected_streams[inference_node_id] = outbound
        # Payloads whose answer is slow -- a model storage request waiting on the license
        # server, a file transfer completion hashing and unpacking a package -- are
        # answered by per-payload tasks so the inbound loop never waits on them; any still
        # pending are cancelled with the stream.
        inbound_payload_tasks: set[asyncio.Task[None]] = set()
        state = _InboundStreamState(
            inference_node_hello=inference_node_hello,
            inference_node_id=inference_node_id,
            inference_node_session_id=inference_node_session_id,
            outbound=outbound,
            inbound_payload_tasks=inbound_payload_tasks,
            session_lease_expires_at_monotonic=(
                asyncio.get_running_loop().time()
                + settings.inference_node_session_lease_duration_seconds
            ),
            certificate_inference_node_id=certificate_inference_node_id,
            last_message_received_at_monotonic=self._now_monotonic(),
            update_required=version_compatibility == VersionCompatibility.UPDATE_REQUIRED,
        )
        self._connected_stream_states[inference_node_id] = state
        inbound_task = asyncio.create_task(
            self._receive_inference_node_messages(request_iterator, context, state),
            name=f"inference-node-inbound-{inference_node_id}",
        )
        heartbeat_task: asyncio.Task[None] | None = None
        try:
            await self._announce_initial_stream_state(state)
            # Packages the node wrote while it was not connected travel now; a task of
            # the stream's, so it ends with it.
            retrieval_task = asyncio.create_task(
                self._retrieve_next_error_report_package(inference_node_id),
                name=f"error-report-package-retrieval-{inference_node_id}",
            )
            inbound_payload_tasks.add(retrieval_task)
            retrieval_task.add_done_callback(inbound_payload_tasks.discard)
            heartbeat_task = asyncio.create_task(
                self._keep_heartbeat(state), name=f"inference-node-heartbeat-{inference_node_id}"
            )
            while (message := await outbound.get()) is not None:
                _record_connection_message(inference_node_id, "outbound", message)
                yield message
            if state.removed:
                inbound_task.cancel()
                await abort_with_membership_refusal(
                    context, inference_node_removed_refusal(inference_node_id)
                )
            if state.connection_lost:
                inbound_task.cancel()
                try:
                    await context.abort(
                        grpc.StatusCode.UNAVAILABLE,
                        "The control plane received nothing from this inference node for "
                        f"{self._silence_limit_seconds():g} seconds and ended its connection; "
                        "the inference node connects again on its own.",
                    )
                except aio.AbortError:
                    raise
                except Exception as error:
                    # The node usually ended the call first: it watches the same silence
                    # (a paused or overloaded control plane is silent to both sides), and
                    # grpcio then fails to send the status (ExecuteBatchError). The stream
                    # still ends as connection lost, recorded on the session; a status
                    # nobody can read is not a defect and writes no error report.
                    logger.info(
                        "Could not tell inference node %s why its silent stream ended: the "
                        "node had already ended the call (%s: %s); the stream ends as "
                        "connection lost",
                        inference_node_id,
                        type(error).__name__,
                        error,
                    )
                    return
            # The inbound loop ended (stream closed by the node or aborted); surface its
            # failure, if any, as the outcome of this RPC.
            await inbound_task
        except (asyncio.CancelledError, aio.AbortError):
            # The node went away (cancellation), or a handler already chose the node's
            # status with context.abort: both are the stream's normal ends.
            raise
        except Exception as error:
            # The error boundary of the stream: nothing of ours sits above it, and an
            # exception that leaves here reaches the node as a bare "Unknown" and the
            # operator as nothing at all. It is classified, reported, and answered.
            await self._abort_with_reported_failure(
                context, error, inference_node_id=inference_node_id, state=state
            )
        finally:
            if heartbeat_task is not None:
                heartbeat_task.cancel()
                await asyncio.gather(heartbeat_task, return_exceptions=True)
            await self._close_inference_node_stream(state, inbound_task)

    def _silence_limit_seconds(self) -> float:
        return self._heartbeat_interval_seconds * HEARTBEAT_MISSES_BEFORE_DEAD

    async def _keep_heartbeat(self, state: _InboundStreamState) -> None:
        """Send a heartbeat every interval, and end the stream as connection lost once
        the node has sent nothing for ``HEARTBEAT_MISSES_BEFORE_DEAD`` intervals.

        Runs from the end of the hello exchange to the end of the stream. Any message
        from the node counts as a sign of life, not only its heartbeats."""
        sequence = 0
        silence_limit_seconds = self._silence_limit_seconds()
        while True:
            await self._wait_for_next_heartbeat(self._heartbeat_interval_seconds)
            silent_for_seconds = (
                self._now_monotonic() - state.last_message_received_at_monotonic
            )
            if silent_for_seconds >= silence_limit_seconds:
                logger.warning(
                    "Inference node %s sent nothing on its management stream for %.1f "
                    "seconds (%d heartbeat intervals of %g seconds); the stream is ended "
                    "as connection lost",
                    state.inference_node_id,
                    silent_for_seconds,
                    HEARTBEAT_MISSES_BEFORE_DEAD,
                    self._heartbeat_interval_seconds,
                )
                state.connection_lost = True
                state.outbound.put_nowait(None)
                return
            sequence += 1
            state.outbound.put_nowait(
                pb.ControlPlaneMessage(
                    message_id=str(uuid.uuid4()),
                    sent_at=_timestamp(),
                    management_stream_heartbeat=pb.ManagementStreamHeartbeat(
                        sequence=sequence,
                        last_received_inference_service_replica_event_sequence=(
                            state.event_sequences.inference_service_replica_events
                        ),
                        last_received_error_report_event_sequence=(
                            state.event_sequences.error_reports
                        ),
                        last_received_software_update_event_sequence=(
                            state.event_sequences.software_updates
                        ),
                    ),
                )
            )

    async def _abort_with_reported_failure(
        self,
        context: aio.ServicerContext,
        error: Exception,
        *,
        inference_node_id: uuid.UUID | None,
        state: "_InboundStreamState | None",
    ) -> NoReturn:
        """Report a failure that ended a node's stream, and tell the node why.

        Every such failure writes an error report (repeats of the same failure for the
        same node coalesce into one) and is logged with its traceback. A schema mismatch
        -- a database this code cannot query -- carries the operator's next step; anything
        else is a defect whose report id the node's own log then names, so an operator
        looking at either side reaches the same report.

        The failure's code and report id are recorded on the state (when a session exists)
        before the abort, which raises: the teardown in Connect's ``finally`` writes them to
        the session row. ``inference_node_id`` is None only for a hello too malformed to name
        one.
        """
        sqlstate = schema_mismatch_sqlstate(error)
        if sqlstate is not None:
            code = SCHEMA_MISMATCH_CODE
            operator_message = SCHEMA_MISMATCH_OPERATOR_MESSAGE
            status = grpc.StatusCode.FAILED_PRECONDITION
        else:
            code = UNEXPECTED_EXCEPTION_CODE
            operator_message = (
                "The control plane failed while serving this inference node's connection. "
                "This is a defect, not something the node or its operator caused."
            )
            status = grpc.StatusCode.INTERNAL
        logger.exception(
            "The management stream of inference node %s ended on a failure (%s: %s)",
            inference_node_id,
            type(error).__name__,
            error,
        )
        error_report_id = await record_error_report(
            domain="inference-nodes",
            operation="management stream: connect",
            error=ErrorDetailView(
                code=code,
                message=f"{operator_message} Technical detail: {type(error).__name__}: {error}",
                retryable=sqlstate is not None,
                context={"sqlstate": sqlstate} if sqlstate is not None else {},
            ),
            exception=error,
            involved_object_ids=(
                {"inference_node_id": str(inference_node_id)}
                if inference_node_id is not None
                else {}
            ),
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        if state is not None:
            state.end_error_code = code
            state.end_error_report_id = error_report_id
        await context.abort(
            status,
            f"{operator_message}\nReport: {error_report_id}",
        )

    async def _admit_inference_node(
        self,
        first: pb.InferenceNodeMessage,
        context: aio.ServicerContext,
        certificate_inference_node_id: uuid.UUID | None = None,
    ) -> tuple[pb.NodeHello, uuid.UUID, uuid.UUID, VersionCompatibility]:
        """Validate the first message and register the connection it opens.

        The certificate is the connection's credential: the hello must name the node
        the certificate names (or the registration an operator confirmed it to be),
        the registry assigns the session, and a refusal aborts the RPC with its own
        reason.

        The node's major version is compared with this control plane's
        (docs/architecture/inference-mesh-connectivity.md, Version compatibility). An
        older one is admitted in the update_required state. A newer one is registered
        (so a node never seen before appears on the Servers page), its attempt recorded
        on the node's record, and the connection refused with the reason and the next
        step: an expected error, so no error report is written.
        """
        if first.WhichOneof("payload") != "hello":
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "NodeHello must be the first message")
        inference_node_hello = first.hello
        inference_node_id = _hello_node_id(first)
        if inference_node_id is None:
            await context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                f"NodeHello.inference_node_id {inference_node_hello.inference_node_id!r} is not a "
                "UUID; the inference node's identity is damaged",
            )
        if (
            self.inference_node_membership is not None
            and inference_node_id != certificate_inference_node_id
        ):
            await authenticate_inference_node_call(
                self.inference_node_membership, context, inference_node_id
            )
        inference_node_session_id = uuid.uuid4()
        # The stream's source address, as the control plane's edge proxy saw it and
        # forwarded it: the node's LAN address unless a port mapping or a load balancer
        # stands in between. The gRPC peer is the edge itself and says nothing.
        observed_lan_address = observed_lan_address_from_forwarded_for(
            first_metadata_value(context.invocation_metadata(), FORWARDED_FOR_METADATA_KEY)
        )
        version_compatibility = judge_version_compatibility(
            inference_node_hello.lifecycle_manager_version, self._control_plane_version
        )
        if self._inference_node_registry is not None:
            try:
                await self._inference_node_registry.register_connection(
                    inference_node_hello=inference_node_hello,
                    inference_node_session_id=inference_node_session_id,
                    control_plane_node_id=settings.control_plane_node_id,
                    cp_backend_instance_id=settings.cp_backend_instance_id,
                    observed_lan_address=observed_lan_address,
                    version_compatibility=version_compatibility,
                )
            except MembershipRefusal as refusal:
                await abort_with_membership_refusal(context, refusal)
        if version_compatibility == VersionCompatibility.CONTROL_PLANE_UPDATE_REQUIRED:
            await self._refuse_inference_node_of_newer_major(
                context, inference_node_hello, inference_node_id
            )
        if version_compatibility == VersionCompatibility.UPDATE_REQUIRED:
            logger.warning(
                "Inference node %s runs %s, an older major version than this control plane "
                "(%s): it is admitted in the update_required state and is sent nothing but "
                "a software update pin an operator requests",
                inference_node_id,
                inference_node_hello.lifecycle_manager_version,
                self._control_plane_version,
            )

        hello = pb.NodeHello()
        hello.CopyFrom(inference_node_hello)
        self.last_hello = hello
        self.hello_received.set()
        logger.info(
            "Inference node connected: inference_node_id=%s boot_id=%s "
            "lifecycle_manager_version=%s observed_lan_address=%s",
            inference_node_hello.inference_node_id,
            inference_node_hello.boot_id,
            inference_node_hello.lifecycle_manager_version,
            observed_lan_address,
        )
        return (
            inference_node_hello,
            inference_node_id,
            inference_node_session_id,
            version_compatibility,
        )

    async def _refuse_inference_node_of_newer_major(
        self,
        context: aio.ServicerContext,
        inference_node_hello: pb.NodeHello,
        inference_node_id: uuid.UUID,
    ) -> NoReturn:
        """End the connection of a node whose major version is newer than this control
        plane's, with the operator's reason and next step and the
        CONTROL_PLANE_UPDATE_REQUIRED refusal reason (contracts/management.md,
        "Refusals"). Its attempt is already on the node's record; nothing else is
        written, because updating the control plane resolves it."""
        display_name = inference_node_hello.capabilities.hostname or str(inference_node_id)
        message = control_plane_update_required_message(
            display_name,
            inference_node_hello.lifecycle_manager_version,
            self._control_plane_version,
        )
        logger.warning(
            "Refused the connection of inference node %s: it runs %s, a newer major version "
            "than this control plane (%s); updating the control plane resolves it",
            inference_node_id,
            inference_node_hello.lifecycle_manager_version,
            self._control_plane_version,
        )
        await abort_with_membership_refusal(
            context,
            MembershipRefusal(
                CONTROL_PLANE_UPDATE_REQUIRED_CODE,
                "failed-precondition",
                message,
                {
                    "inference_node_id": str(inference_node_id),
                    "inference_node_version": inference_node_hello.lifecycle_manager_version,
                    "control_plane_version": self._control_plane_version,
                },
            ),
        )

    async def _announce_initial_stream_state(self, state: _InboundStreamState) -> None:
        """The three messages every stream opens with.

        The control hello answers the node's hello with the session id and the
        highest event sequence the control plane holds of each of its event
        streams (so the node replays exactly what was lost, stream by stream), the topology tells it which control
        planes exist, and the desired state is the first thing it applies.

        A node in the update_required state gets no desired state that would replace
        what it runs: only the pin-only kind, when an operator requested an update.
        """
        desired_state: pb.DesiredState | None = None
        if state.update_required:
            desired_state_revision = await self._desired_state_builder.current_revision(
                state.inference_node_id
            )
        else:
            built = await self._desired_state_builder.build(state.inference_node_id)
            desired_state = built
            desired_state_revision = built.desired_state_revision
        event_sequences = InferenceNodeEventSequences()
        if self._inference_node_event_cursor_reader is not None:
            event_sequences = await self._inference_node_event_cursor_reader(
                state.inference_node_id
            )
        state.event_sequences = event_sequences
        state.outbound.put_nowait(
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                hello=pb.ControlHello(
                    inference_node_session_id=str(state.inference_node_session_id),
                    desired_state_revision=desired_state_revision,
                    control_plane_node_id=str(settings.control_plane_node_id),
                    cp_backend_instance_id=str(settings.cp_backend_instance_id),
                    last_received_inference_service_replica_event_sequence=(
                        event_sequences.inference_service_replica_events
                    ),
                    last_received_error_report_event_sequence=event_sequences.error_reports,
                    last_received_software_update_event_sequence=(
                        event_sequences.software_updates
                    ),
                    control_plane_version=self._control_plane_version,
                ),
            )
        )
        await self._send_control_plane_topology(state.outbound)
        if desired_state is None:
            await self._send_software_update_pin_only(state)
        else:
            state.outbound.put_nowait(_desired_state_message(desired_state))
            # Nothing is requested yet: the node's first snapshot says which plans it
            # holds.
            self.deployment_plan_transfers.desire(state.inference_node_id, desired_state)
        await self._resend_live_console_log_follows(state)

    async def _resend_live_console_log_follows(self, state: _InboundStreamState) -> None:
        """Ask the node again for every follow of it that is still live.

        A follow survives a management-stream redial and a notification the bus lost:
        the row is authoritative, and the node treats a repeated request as a renewal.
        Guarded -- a follow is observation only and must never cost the node its stream.
        """
        if self._live_console_log_follows_reader is None:
            return
        try:
            follows = await self._live_console_log_follows_reader(state.inference_node_id)
        except Exception as exc:
            log_expected_exception(
                "The live console log follows of inference node %s could not be read "
                "when its management stream connected (%s): %s; open live logs resume "
                "with their next renewal",
                state.inference_node_id,
                type(exc).__name__,
                exc,
            )
            return
        for follow in follows:
            state.outbound.put_nowait(
                pb.ControlPlaneMessage(
                    message_id=str(uuid.uuid4()),
                    sent_at=_timestamp(),
                    console_log_follow_request=console_log_follow_request(follow),
                )
            )

    async def _close_inference_node_stream(
        self, state: _InboundStreamState, inbound_task: asyncio.Task[None]
    ) -> None:
        """The teardown every stream end runs, in one place.

        Cancels the inbound loop and any still-pending slow-payload tasks,
        surfaces the inbound loop's failure (a defect worth a log line, never
        a swallowed exception), writes the disconnect's error report when
        replicas were running on the node, ends the registry session, and logs
        the disconnect.
        """
        # Read before anything is cancelled: whether the node closed its side itself
        # (its messages ended without a failure), and whether this stream is still the
        # node's current one (a newer stream of the same node replaced it: no
        # disconnect).
        closed_by_inference_node = (
            inbound_task.done()
            and not inbound_task.cancelled()
            and inbound_task.exception() is None
        )
        still_current = self._connected_streams.get(state.inference_node_id) is state.outbound
        silent_for_seconds = self._now_monotonic() - state.last_message_received_at_monotonic
        if self._connected_stream_states.get(state.inference_node_id) is state:
            del self._connected_stream_states[state.inference_node_id]
        if self._connected_streams.get(state.inference_node_id) is state.outbound:
            del self._connected_streams[state.inference_node_id]
            self.deployment_plan_transfers.forget(state.inference_node_id)
        if not inbound_task.done():
            inbound_task.cancel()
        for inbound_payload_task in state.inbound_payload_tasks:
            inbound_payload_task.cancel()
        if state.inbound_payload_tasks:
            await asyncio.gather(*state.inbound_payload_tasks, return_exceptions=True)
        inbound_results = await asyncio.gather(inbound_task, return_exceptions=True)
        inbound_error = inbound_results[0]
        if isinstance(inbound_error, BaseException) and not isinstance(
            inbound_error, asyncio.CancelledError
        ):
            logger.error(
                "Inbound management stream for inference node %s ended with %s: %s",
                state.inference_node_id,
                type(inbound_error).__name__,
                inbound_error,
            )
        if self._inference_node_registry is not None:
            end_reason = (
                "inference_node_removed"
                if state.removed
                else CONNECTION_LOST_END_REASON
                if state.connection_lost
                else "stream_failed"
                if state.end_error_code
                else "stream_closed"
            )
            if (
                still_current
                and not state.removed
                and state.end_error_code is None
                and not self._stopping
            ):
                try:
                    await self._report_disconnect(
                        state,
                        end_reason=end_reason,
                        closed_by_inference_node=closed_by_inference_node,
                        silent_for_seconds=silent_for_seconds,
                    )
                except Exception as error:
                    # The session must still end: the failure to report the
                    # disconnect is logged with its complete reason instead.
                    logger.exception(
                        "Could not write the disconnect error report of inference node %s "
                        "(%s: %s); its session ends without one",
                        state.inference_node_id,
                        type(error).__name__,
                        error,
                    )
            await self._inference_node_registry.end_session(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                end_reason=end_reason,
                end_error_code=state.end_error_code,
                end_error_report_id=state.end_error_report_id,
            )
        logger.info(
            "Inference node disconnected: inference_node_id=%s",
            state.inference_node_hello.inference_node_id,
        )

    async def _report_disconnect(
        self,
        state: _InboundStreamState,
        *,
        end_reason: str,
        closed_by_inference_node: bool,
        silent_for_seconds: float,
    ) -> None:
        """Write the error report of a node that disconnected while replicas were running
        on it, and record it on the state for the session row.

        Expected: the node connects again on its own, or its restart resolves it. One
        report per disconnect streak: a node that disconnects again before it stayed
        connected ``DISCONNECT_STREAK_SECONDS`` since its previous disconnect report
        counts onto that report instead of writing another. A node with nothing running
        writes none: no replica's service was interrupted, and a node's planned restart
        with nothing on it is not a failure. The failure to write it is logged with its
        complete reason and never stops the teardown.
        """
        assert self._inference_node_registry is not None  # the caller checked
        facts = await self._inference_node_registry.disconnect_facts(
            state.inference_node_id, state.inference_node_session_id
        )
        if facts is None or not facts.running_replicas:
            return
        cause = inference_node_disconnect_cause(
            end_reason,
            closed_by_inference_node=closed_by_inference_node,
            silent_for_seconds=silent_for_seconds,
        )
        message = inference_node_connection_lost_message(facts.display_name, cause)
        now = datetime.now(UTC)
        connected_for_seconds = (
            (now - facts.connected_at).total_seconds() if facts.connected_at is not None else None
        )
        continues_streak = (
            facts.previous_session_end_error_code == INFERENCE_NODE_CONNECTION_LOST_CODE
            and facts.previous_session_end_error_report_id is not None
            and connected_for_seconds is not None
            and connected_for_seconds < DISCONNECT_STREAK_SECONDS
        )
        context = {
            "inference_node_session_id": str(state.inference_node_session_id),
            "session_end_reason": end_reason,
            "running_replicas": "\n".join(
                f"{replica.inference_service_replica_id} "
                f"(inference service {replica.inference_service_id})"
                for replica in facts.running_replicas
            ),
            "seconds_since_last_message": f"{silent_for_seconds:.1f}",
        }
        if facts.last_connection_phase is not None:
            context["last_connection_phase"] = facts.last_connection_phase
        if facts.last_connection_error is not None:
            context["last_connection_error"] = facts.last_connection_error
        if connected_for_seconds is not None:
            context["connected_for_seconds"] = f"{connected_for_seconds:.1f}"
        logger.warning(
            "Inference node %s disconnected while %d replicas were running on it: %s",
            state.inference_node_id,
            len(facts.running_replicas),
            cause,
        )
        error_report_id = await record_error_report(
            domain="inference-nodes",
            operation="inference node connection",
            error=ErrorDetailView(
                code=INFERENCE_NODE_CONNECTION_LOST_CODE,
                message=message,
                retryable=True,
                context=context,
            ),
            exception=None,
            involved_object_ids={"inference_node_id": str(state.inference_node_id)},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
            coalesce_across_starts=continues_streak,
        )
        state.end_error_code = INFERENCE_NODE_CONNECTION_LOST_CODE
        state.end_error_report_id = error_report_id

    async def _receive_inference_node_messages(
        self,
        request_iterator: AsyncIterator[pb.InferenceNodeMessage],
        context: aio.ServicerContext,
        state: _InboundStreamState,
    ) -> None:
        """Route every inbound payload to its handler, one message at a time.

        The routing is a flat dispatch on purpose: each payload kind's logic
        lives in its own handler below, independently callable and testable,
        and this loop only owns the iteration and the stream's end.
        """
        try:
            async for message in request_iterator:
                state.last_message_received_at_monotonic = self._now_monotonic()
                _record_connection_message(state.inference_node_id, "inbound", message)
                await self._receive_inbound_message(message, context, state)
        finally:
            # Ends the outbound loop whether the node closed the stream or the
            # inbound loop failed (for example context.abort); Connect re-raises
            # the failure.
            state.outbound.put_nowait(None)

    async def _receive_inbound_message(
        self,
        message: pb.InferenceNodeMessage,
        context: aio.ServicerContext,
        state: _InboundStreamState,
    ) -> None:
        """One dispatch step: the payload's kind decides the handler."""
        payload = message.WhichOneof("payload")
        if payload == HEARTBEAT_PAYLOAD:
            # A sign of life and nothing else: the inbound loop already noted when it
            # arrived.
            return
        if payload == "snapshot":
            await self._receive_snapshot(message, state)
        elif payload == "telemetry":
            await self._receive_telemetry(message, context, state)
        elif payload == "event":
            await self._receive_event(message, state)
        elif payload == "desired_state_result":
            await self._receive_desired_state_result(message, state)
        elif payload == "console_log_chunk":
            await self._receive_console_log_chunk(message, state)
        elif payload == "model_storage_request":
            self._receive_model_storage_request(message, state)
        elif payload in (
            "compute_device_process_result",
            "terminate_compute_device_process_result",
        ):
            self._receive_compute_device_process_result(message, state)
        elif payload == "change_cached_file_set_directory_result":
            self._receive_change_cached_file_set_directory_result(message, state)
        elif payload == "remove_untracked_cached_fileset_directory_result":
            broker = self._untracked_cached_fileset_directory_broker
            if broker is None or not broker.resolve(message):
                logger.warning(
                    "Inference node %s answered an untracked directory removal (%s) nobody on "
                    "this control-plane backend instance waits for; the caller is told by its "
                    "own deadline",
                    state.inference_node_id,
                    message.remove_untracked_cached_fileset_directory_result.request_id,
                )
        elif payload == "restart_lifecycle_manager_result":
            self._receive_restart_lifecycle_manager_result(message, state)
        elif payload == "maintenance_result":
            self._receive_maintenance_result(message, state)
        elif payload == "container_inspect_result":
            self._receive_container_inspect_result(message, state)
        elif payload == "host_log_read_result":
            self._receive_host_log_read_result(message, state)
        elif payload == "inference_service_replica_job_result":
            self._receive_replica_job_result(message, state)
        elif payload == "inference_node_certificate_renewal":
            self._receive_inference_node_certificate_renewal(message, state)
        elif payload == "file_transfer_completed":
            if is_deployment_plan_resource_name(
                message.file_transfer_completed.resource_name
            ):
                await self._receive_deployment_plan_file_completed(message, state)
            elif is_console_log_archive_resource_name(
                message.file_transfer_completed.resource_name
            ) or (
                self._console_log_archive_coordinator is not None
                and self._console_log_archive_coordinator.holds_file_transfer(
                    message.file_transfer_completed.file_transfer_id
                )
            ):
                self._receive_console_log_archive_completed(message, state)
            else:
                self._receive_file_transfer_completed(message, state)
        else:
            logger.debug(
                "Ignoring payload %s from inference node %s: this control plane "
                "build has no handler for it",
                payload,
                state.inference_node_id,
            )

    async def _clean_up_disk(self, inference_node_id: uuid.UUID) -> None:
        """The automatic disk cleanup after one snapshot, beside the receive loop: the
        node's answer to an untracked directory removal arrives through that loop."""
        cleanup = self._automatic_disk_cleanup
        if cleanup is None:
            return
        if not await cleanup.after_snapshot(inference_node_id, self.remove_untracked_cached_fileset_directory):
            return
        try:
            await self.push_desired_state(inference_node_id)
        except Exception:
            # The cleanup's change is committed: the node gets it with the next desired
            # state it is sent, at the latest when it connects again.
            logger.exception(
                "The automatic disk cleanup changed inference node %s's desired state, but "
                "pushing it failed; the node receives it with its next desired state",
                inference_node_id,
            )

    async def _receive_snapshot(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Record one snapshot: the node's full observed state."""
        try:
            if self._inference_node_registry is not None:
                await self._inference_node_registry.record_snapshot(
                    inference_node_snapshot=message.snapshot,
                    inference_node_session_id=state.inference_node_session_id,
                )
            self._request_deployment_plan_files(
                state.inference_node_id,
                self.deployment_plan_transfers.observe_held(
                    state.inference_node_id, message.snapshot.held_deployment_plan_digests
                ),
            )
            snapshot = pb.NodeSnapshot()
            snapshot.CopyFrom(message.snapshot)
            self.last_snapshot = snapshot
            self.snapshot_received.set()
            logger.info(
                "Received inference-node snapshot: inference_node_id=%s snapshot_id=%s",
                message.snapshot.inference_node_id,
                message.snapshot.snapshot_id,
            )
            ingester = self._console_log_ingester
            if ingester is not None:
                # A deployment stream whose node process died never gets its terminal
                # chunk; the next snapshot no longer names it. It ends INTERRUPTED, and
                # its log file, still on the node, is asked for like any finished one's.
                interrupted = await ingester.interrupt_deployment_streams_of_ended_processes(
                    inference_node_id=state.inference_node_id,
                    inference_node_snapshot=message.snapshot,
                )
                for console_log_stream_id in interrupted:
                    self._schedule_console_log_archive_request(console_log_stream_id, state)
            if self._automatic_disk_cleanup is not None:
                task = asyncio.create_task(self._clean_up_disk(state.inference_node_id))
                self._disk_cleanup_tasks.add(task)
                task.add_done_callback(self._disk_cleanup_tasks.discard)
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=state.inference_node_id,
                payload_kind="snapshot",
            )

    async def _receive_telemetry(
        self,
        message: pb.InferenceNodeMessage,
        context: aio.ServicerContext,
        state: _InboundStreamState,
    ) -> None:
        """Cache one telemetry sample and renew the session lease when due."""
        if (
            message.telemetry.inference_node_id
            != state.inference_node_hello.inference_node_id
        ):
            await context.abort(
                grpc.StatusCode.PERMISSION_DENIED,
                "Telemetry inference_node_id does not match this inference-node session",
            )
        if self._inference_node_telemetry_cache is not None:
            try:
                await self._inference_node_telemetry_cache.store_latest_telemetry(
                    message.telemetry
                )
            except Exception:
                logger.exception(
                    "Could not cache inference-node telemetry: "
                    "inference_node_id=%s telemetry_sequence=%d",
                    state.inference_node_hello.inference_node_id,
                    message.telemetry.telemetry_sequence,
                )
        await self._renew_session_lease_if_due(context, state)

    async def _renew_session_lease_if_due(
        self, context: aio.ServicerContext, state: _InboundStreamState
    ) -> None:
        """Checkpoint the session lease once less than the renewal margin is left.

        Telemetry arrives on a steady cadence, so its handler is where the lease
        renewal rides; a checkpoint that answers the session is gone aborts
        the stream with the registry's own refusal.
        """
        if self._inference_node_registry is None:
            return
        session_lease_seconds_left = (
            state.session_lease_expires_at_monotonic
            - asyncio.get_running_loop().time()
        )
        if (
            session_lease_seconds_left
            >= settings.inference_node_session_lease_renewal_seconds_left
        ):
            return
        session_is_active = await self._inference_node_registry.checkpoint_session_lease(
            inference_node_id=state.inference_node_id,
            inference_node_session_id=state.inference_node_session_id,
        )
        if not session_is_active:
            if await self._inference_node_registry.is_removed(state.inference_node_id):
                await abort_with_membership_refusal(
                    context, inference_node_removed_refusal(state.inference_node_id)
                )
            await context.abort(
                grpc.StatusCode.PERMISSION_DENIED,
                "This inference node's session with the control plane is no longer "
                "active (a newer connection of the same node replaced it, or it expired); "
                "the node reconnects on its own.",
            )
        state.session_lease_expires_at_monotonic = (
            asyncio.get_running_loop().time()
            + settings.inference_node_session_lease_duration_seconds
        )

    async def _receive_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Route one node event to its handler; an unprocessable one is
        reported whole and costs only that event."""
        event_payload = message.event.WhichOneof("payload")
        try:
            if event_payload == "connection":
                await self._receive_connection_event(message, state)
            elif event_payload == "transfer":
                await self._receive_transfer_event(message, state)
            elif event_payload == "inference_service_replica":
                await self._receive_inference_service_replica_status_event(
                    message, state
                )
            elif event_payload == "inference_service_replica_event":
                await self._receive_inference_service_replica_event(message, state)
            elif event_payload == "software_update":
                await self._receive_software_update_event(message, state)
            elif event_payload == "error_report":
                await self._receive_error_report_event(message, state)
            else:
                logger.debug(
                    "Ignoring event payload %s from inference node %s: this "
                    "control plane build has no handler for it",
                    event_payload,
                    state.inference_node_id,
                )
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=state.inference_node_id,
                payload_kind=f"{event_payload} event",
            )
            return
        if event_payload in _EVENT_STREAM_PAYLOADS:
            await self._read_event_sequences_again(state)

    async def _read_event_sequences_again(self, state: _InboundStreamState) -> None:
        """After an event of one of the node's event streams was handled, read what the
        control plane now holds, for the next heartbeat to confirm.

        Read from the database, never taken from the event: a handler may hold an event
        back without storing it (a session that is no longer the node's active one), and
        the node must only ever be told what a handshake would tell it. The read runs
        here, on the inbound path that just stored the event, never in the heartbeat
        loop, so a slow database cannot delay a heartbeat. A sequence never moves back.
        """
        if self._inference_node_event_cursor_reader is None:
            return
        try:
            held = await self._inference_node_event_cursor_reader(state.inference_node_id)
        except Exception as exc:
            await _report_unreadable_event_sequences(
                exc, inference_node_id=state.inference_node_id
            )
            return
        confirmed = state.event_sequences
        state.event_sequences = InferenceNodeEventSequences(
            inference_service_replica_events=max(
                confirmed.inference_service_replica_events,
                held.inference_service_replica_events,
            ),
            error_reports=max(confirmed.error_reports, held.error_reports),
            software_updates=max(confirmed.software_updates, held.software_updates),
        )

    async def _receive_connection_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        if self._inference_node_registry is not None:
            await self._inference_node_registry.record_connection_status(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                connection_status=message.event.connection,
            )

    async def _receive_transfer_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        if self._inference_node_registry is not None:
            await self._inference_node_registry.record_transfer_progress(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                transfer_progress=message.event.transfer,
            )

    async def _receive_inference_service_replica_status_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        if self._inference_node_registry is not None:
            await self._inference_node_registry.record_inference_service_replica_status(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                inference_service_replica_status=message.event.inference_service_replica,
            )

    async def _receive_inference_service_replica_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """One durable replica event: the ordered stream the control plane
        holds for replay after a reconnect."""
        if self._inference_node_registry is not None:
            await self._inference_node_registry.record_inference_service_replica_event(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                inference_service_replica_event=message.event.inference_service_replica_event,
            )

    async def _receive_software_update_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        if self._software_update_ingester is not None:
            occurred_at = occurred_on_the_control_planes_clock(
                message.event.occurred_at.ToDatetime(tzinfo=UTC)
                if message.event.HasField("occurred_at")
                else None,
                message.sent_at.ToDatetime(tzinfo=UTC) if message.HasField("sent_at") else None,
                datetime.now(UTC),
            )
            withdrawn = await self._software_update_ingester.record_software_update_notice(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                notice=message.event.software_update,
                occurred_at=occurred_at,
                event_id=message.event.event_id,
            )
            if withdrawn:
                # The rolled-back pin is no longer sent: the node receives a desired
                # state without it, so it does not take that release again by itself.
                await self.push_desired_state(state.inference_node_id, force_new_revision=True)

    async def _receive_error_report_event(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Record one error report from the node, and end the retrieval of a
        package that was evicted while the node was still downloading it."""
        if self._inference_node_registry is None:
            return
        outcome = await self._inference_node_registry.record_error_report_from_inference_node(
            inference_node_id=state.inference_node_id,
            inference_node_session_id=state.inference_node_session_id,
            error_report=message.event.error_report,
        )
        if outcome.package_evicted_during_retrieval:
            await self._end_a_retrieval_of_an_evicted_package(
                inference_node_id=state.inference_node_id,
                error_report_id=message.event.error_report.error_report_id,
                reason=outcome.package_eviction_reason,
            )
        await self._retrieve_next_error_report_package(state.inference_node_id)

    async def _receive_desired_state_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        try:
            if self._inference_node_registry is not None:
                await self._inference_node_registry.record_desired_state_result(
                    inference_node_id=state.inference_node_id,
                    inference_node_session_id=state.inference_node_session_id,
                    desired_state_result=message.desired_state_result,
                )
            logger.info(
                "Inference node reported desired state: inference_node_id=%s desired_state_revision=%d state=%s",
                state.inference_node_hello.inference_node_id,
                message.desired_state_result.desired_state_revision,
                _enum_name(pb.ApplyState, message.desired_state_result.state),
            )
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=state.inference_node_id,
                payload_kind="desired-state result",
            )

    async def _receive_console_log_chunk(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        try:
            if self._console_log_ingester is None:
                return
            record = await self._console_log_ingester.record_console_log_chunk(
                inference_node_id=state.inference_node_id,
                inference_node_session_id=state.inference_node_session_id,
                console_log_chunk=message.console_log_chunk,
                occurred_at=(
                    timestamp_to_datetime(message.sent_at) or datetime.now(UTC)
                ),
            )
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=state.inference_node_id,
                payload_kind="console log chunk",
            )
            return
        if (
            record is not None
            and record.stream_finished is not None
            and is_archived_console_log_source(record.console_log_source)
        ):
            self._schedule_console_log_archive_request(record.console_log_stream_id, state)

    def _schedule_console_log_archive_request(
        self, console_log_stream_id: uuid.UUID, state: _InboundStreamState
    ) -> None:
        """Ask for a finished stream's archive in its own task, after the registry
        commit: chunk ingest never waits on it."""
        if self._console_log_archive_coordinator is None:
            logger.info(
                "Console log stream %s of inference node %s finished, but this "
                "control-plane backend instance has no console log archive coordinator; "
                "it is not archived",
                console_log_stream_id,
                state.inference_node_id,
            )
            return
        archive_request_task = asyncio.create_task(
            self._request_console_log_archive(console_log_stream_id, state.inference_node_id),
            name=f"console-log-archive-request-{console_log_stream_id}",
        )
        state.inbound_payload_tasks.add(archive_request_task)
        archive_request_task.add_done_callback(state.inbound_payload_tasks.discard)

    async def _request_console_log_archive(
        self, console_log_stream_id: uuid.UUID, inference_node_id: uuid.UUID
    ) -> None:
        coordinator = self._console_log_archive_coordinator
        if coordinator is None:
            return
        try:
            file_transfer_request = await coordinator.request_console_log_archive(
                inference_node_id=inference_node_id,
                console_log_stream_id=console_log_stream_id,
            )
            if file_transfer_request is None:
                return
            if not await self.send_file_transfer_request(
                inference_node_id, file_transfer_request
            ):
                await coordinator.fail_console_log_archive(
                    file_transfer_request.file_transfer_id,
                    CONSOLE_LOG_ARCHIVE_NOT_REQUESTED_REASON,
                )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            log_expected_exception(
                "The console log archive of stream %s could not be requested from "
                "inference node %s (%s): %s; the stream's registry row keeps no archive",
                console_log_stream_id,
                inference_node_id,
                type(exc).__name__,
                exc,
            )

    def _receive_console_log_archive_completed(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Spawn the completion task: hashing and storing a log file is slow, so it
        never blocks the inbound loop."""
        coordinator = self._console_log_archive_coordinator
        if coordinator is None:
            logger.warning(
                "Inference node %s completed console log archive transfer %s, but this "
                "control-plane backend instance has no console log archive coordinator; "
                "the completion is not processed",
                state.inference_node_id,
                message.file_transfer_completed.file_transfer_id,
            )
            return
        file_transfer_completed = pb.FileTransferCompleted()
        file_transfer_completed.CopyFrom(message.file_transfer_completed)
        inference_node_id = state.inference_node_id

        async def _complete() -> None:
            try:
                await coordinator.complete_console_log_archive(
                    inference_node_id, file_transfer_completed
                )
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                await _report_unprocessable_payload(
                    exc,
                    inference_node_id=inference_node_id,
                    payload_kind="console log archive transfer completion",
                )

        completion_task = asyncio.create_task(
            _complete(),
            name=(
                f"console-log-archive-completed-{inference_node_id}-"
                f"{file_transfer_completed.file_transfer_id}"
            ),
        )
        state.inbound_payload_tasks.add(completion_task)
        completion_task.add_done_callback(state.inbound_payload_tasks.discard)

    def _receive_model_storage_request(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Spawn the answer task: the license-server round trip is slow, so it
        never blocks the inbound loop."""
        model_storage_request = pb.ModelStorageRequest()
        model_storage_request.CopyFrom(message.model_storage_request)
        model_storage_request_task = asyncio.create_task(
            self._answer_model_storage_request(
                model_storage_request, state.inference_node_id, state.outbound
            ),
            name=(
                f"model-storage-request-{state.inference_node_id}-"
                f"{model_storage_request.request_id}"
            ),
        )
        state.inbound_payload_tasks.add(model_storage_request_task)
        model_storage_request_task.add_done_callback(
            state.inbound_payload_tasks.discard
        )

    def _receive_inference_node_certificate_renewal(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Spawn the answer task: signing reads PostgreSQL and decrypts the root key, so
        it never blocks the inbound loop."""
        renewal = pb.InferenceNodeCertificateRenewal()
        renewal.CopyFrom(message.inference_node_certificate_renewal)
        renewal_task = asyncio.create_task(
            self._answer_inference_node_certificate_renewal(renewal, state),
            name=f"inference-node-certificate-renewal-{state.inference_node_id}",
        )
        state.inbound_payload_tasks.add(renewal_task)
        renewal_task.add_done_callback(state.inbound_payload_tasks.discard)

    async def _answer_inference_node_certificate_renewal(
        self, renewal: pb.InferenceNodeCertificateRenewal, state: _InboundStreamState
    ) -> None:
        """Issue the stream's node a new certificate, or say why not, under the request's
        own id. A refusal the node can act on carries its code in ``ErrorDetail.code``
        and the operator's message, without the code, in ``ErrorDetail.message``; a
        defect writes an error report and names its id."""
        issued = pb.InferenceNodeCertificateIssued(request_id=renewal.request_id)
        if self.inference_node_membership is None:
            issued.error.CopyFrom(
                pb.ErrorDetail(
                    code="inference-node-certificate-renewal-unavailable",
                    message=(
                        "This control-plane backend instance cannot issue certificates; "
                        "the inference node keeps its current certificate and asks again."
                    ),
                    retryable=True,
                )
            )
        else:
            try:
                issued.inference_node_certificate_pem = (
                    await self.inference_node_membership.renew(
                        state.inference_node_id,
                        renewal.certificate_signing_request_pem,
                        certificate_inference_node_id=state.certificate_inference_node_id,
                    )
                )
            except asyncio.CancelledError:
                raise
            except MembershipRefusal as refusal:
                issued.error.CopyFrom(
                    pb.ErrorDetail(code=refusal.code, message=refusal.message, retryable=False)
                )
            except Exception as error:
                logger.exception(
                    "Renewing the certificate of inference node %s failed (%s: %s)",
                    state.inference_node_id,
                    type(error).__name__,
                    error,
                )
                error_report_id = await record_error_report(
                    domain="inference-nodes",
                    operation="management stream: inference node certificate renewal",
                    error=ErrorDetailView(
                        code=UNEXPECTED_EXCEPTION_CODE,
                        message=f"{type(error).__name__}: {error}",
                        retryable=False,
                        context={},
                    ),
                    exception=error,
                    involved_object_ids={"inference_node_id": str(state.inference_node_id)},
                    request_capture=None,
                    authenticated_user_id=None,
                    client_ip=None,
                )
                issued.error.CopyFrom(
                    pb.ErrorDetail(
                        code=UNEXPECTED_EXCEPTION_CODE,
                        message=(
                            "The control plane failed to issue this inference node a new "
                            "certificate: a defect, not caused by the node or its operator. "
                            "The node keeps its current certificate and asks again.\n"
                            f"Report: {error_report_id}"
                        ),
                        retryable=True,
                    )
                )
        state.outbound.put_nowait(
            pb.ControlPlaneMessage(
                message_id=str(uuid.uuid4()),
                sent_at=_timestamp(),
                inference_node_certificate_issued=issued,
            )
        )

    def _receive_compute_device_process_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a command's waiter: bounded in-memory work on this loop, so
        it is done here rather than costing a task per answer."""
        if self._compute_device_process_broker is None:
            logger.warning(
                "Inference node %s answered a compute-device process command, but "
                "this control-plane backend instance has no process request broker; "
                "the operator who asked is told by its own deadline",
                state.inference_node_id,
            )
            return
        self._compute_device_process_broker.resolve(message)

    def _receive_change_cached_file_set_directory_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a cached file set directory change's waiter: bounded in-memory work."""
        if self._cached_file_set_directory_broker is None:
            logger.warning(
                "Inference node %s answered a cached file set directory change (%s), but "
                "this control-plane backend instance has no cached file set directory "
                "broker; the operator who asked is told by its own deadline",
                state.inference_node_id,
                message.change_cached_file_set_directory_result.request_id,
            )
            return
        self._cached_file_set_directory_broker.resolve(message)

    def _receive_restart_lifecycle_manager_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a restart request's waiter: bounded in-memory work."""
        if self._inference_node_restart_broker is None:
            logger.warning(
                "Inference node %s answered a restart request (%s), but this control-plane "
                "backend instance has no inference node restart broker; the operator who "
                "asked is told by their own deadline",
                state.inference_node_id,
                message.restart_lifecycle_manager_result.request_id,
            )
            return
        self._inference_node_restart_broker.resolve(message)

    def _receive_container_inspect_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a container inspection's waiter: bounded in-memory work."""
        if self._container_inspect_broker is None:
            logger.warning(
                "Inference node %s answered a container inspection (%s), but this "
                "control-plane backend instance has no container inspect broker; the "
                "operator who asked is told by their own deadline",
                state.inference_node_id,
                message.container_inspect_result.request_id,
            )
            return
        self._container_inspect_broker.resolve(message)

    def _receive_host_log_read_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a host log read's waiter: bounded in-memory work."""
        if self._host_log_read_broker is None:
            logger.warning(
                "Inference node %s answered a host log read (%s), but this control-plane "
                "backend instance has no host log read broker; the operator who asked is "
                "told by their own deadline",
                state.inference_node_id,
                message.host_log_read_result.request_id,
            )
            return
        self._host_log_read_broker.resolve(message)

    def _receive_maintenance_result(self, message: pb.InferenceNodeMessage, state: _InboundStreamState) -> None:
        """Resolve a maintenance command's waiter: bounded in-memory work."""
        if self._inference_node_maintenance_broker is None:
            logger.warning(
                "Inference node %s answered a maintenance command (%s), but this "
                "control-plane backend instance has no maintenance broker; the caller "
                "who asked is told by their own deadline",
                state.inference_node_id,
                message.maintenance_result.request_id,
            )
            return
        self._inference_node_maintenance_broker.resolve(message)

    def _receive_replica_job_result(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Resolve a replica job command's waiter: bounded in-memory work."""
        if self._replica_job_broker is None:
            logger.warning(
                "Inference node %s answered a replica job command (%s), but this "
                "control-plane backend instance has no replica job broker; the caller "
                "who asked is told by their own deadline",
                state.inference_node_id,
                message.inference_service_replica_job_result.request_id,
            )
            return
        self._replica_job_broker.resolve(message)

    async def _receive_deployment_plan_file_completed(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """A plan file fetched, or not: bounded bookkeeping, done inline. A failed fetch
        that starts a streak writes the streak's one error report: the node retries on
        its own, and the operator can see the replica wait meanwhile."""
        try:
            failure = self.deployment_plan_transfers.complete(
                state.inference_node_id, message.file_transfer_completed
            )
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=state.inference_node_id,
                payload_kind="deployment plan file transfer completion",
            )
            return
        if failure is None:
            return
        error_report_id = await record_error_report(
            domain="inference-nodes",
            operation="fetch a deployment plan file",
            error=ErrorDetailView(
                code=DEPLOYMENT_PLAN_FETCH_FAILED_CODE,
                message=(
                    f"Inference node {failure.inference_node_id} could not fetch the "
                    f"deployment plan file {failure.resource.relative_path!r} of plan "
                    f"{failure.resource.deployment_plan_digest} ({failure.code}): "
                    f"{failure.message} The control plane asks for it again with the "
                    "node's next report; the replicas that run this plan wait until it "
                    "arrives."
                ),
                retryable=True,
                context={
                    "deployment_plan_digest": failure.resource.deployment_plan_digest,
                    "relative_path": failure.resource.relative_path,
                    "file_transfer_id": failure.file_transfer_id,
                    "node_error_code": failure.code,
                },
            ),
            exception=None,
            involved_object_ids={"inference_node_id": str(failure.inference_node_id)},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        self.deployment_plan_transfers.record_streak_report(
            state.inference_node_id, error_report_id
        )

    def _receive_file_transfer_completed(
        self, message: pb.InferenceNodeMessage, state: _InboundStreamState
    ) -> None:
        """Spawn the completion task: hashing and unpacking a package is slow,
        so it never blocks the inbound loop."""
        if self._file_transfer_coordinator is None:
            logger.warning(
                "Inference node %s completed file transfer %s, but this "
                "control-plane backend instance has no file transfer "
                "coordinator; the error report row keeps its state until the "
                "transfer's deadline passes",
                state.inference_node_id,
                message.file_transfer_completed.file_transfer_id,
            )
            return
        file_transfer_completed = pb.FileTransferCompleted()
        file_transfer_completed.CopyFrom(message.file_transfer_completed)
        file_transfer_completed_task = asyncio.create_task(
            self._complete_file_transfer(
                file_transfer_completed, state.inference_node_id
            ),
            name=(
                f"file-transfer-completed-{state.inference_node_id}-"
                f"{file_transfer_completed.file_transfer_id}"
            ),
        )
        state.inbound_payload_tasks.add(file_transfer_completed_task)
        file_transfer_completed_task.add_done_callback(
            state.inbound_payload_tasks.discard
        )

    async def _retrieve_next_error_report_package(self, inference_node_id: uuid.UUID) -> None:
        """Bring the node's next error report package to this plane, without anyone asking.

        An inference node is disposable: a package left on it is lost with it, so every
        package travels here soon after the failure that wrote it. The upload takes the
        file transfer connection, apart from the management stream and the inference API
        tunnel, and the node caps its rate; one package per node at a time, oldest first.
        Called when a report arrives, when the node connects and when a transfer
        completes. It never raises: a failure costs this retrieval and is reported.
        """
        if self._file_transfer_coordinator is None or not self.has_connected_stream(
            inference_node_id
        ):
            return
        try:
            file_transfer_request = (
                await self._file_transfer_coordinator.request_next_error_report_package(
                    inference_node_id
                )
            )
            if file_transfer_request is None:
                return
            if not await self.send_file_transfer_request(inference_node_id, file_transfer_request):
                await self._file_transfer_coordinator.fail_transfer(
                    file_transfer_request.file_transfer_id,
                    "The inference node's connection to the control plane ended before it "
                    "could be asked for this error report package. It is retrieved when the "
                    "node is connected again.",
                )
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=inference_node_id,
                payload_kind="automatic error report package retrieval",
            )

    async def _end_a_retrieval_of_an_evicted_package(
        self,
        *,
        inference_node_id: uuid.UUID,
        error_report_id: str,
        reason: str | None,
    ) -> None:
        """The node's report says it deleted a package this instance is retrieving.

        The ingest stores rows and cannot end a file transfer; the coordinator owns every
        transition a transfer causes, so the eviction is handed to its failure path here,
        where the coordinator is. It never raises, so this costs the node's payload
        nothing.
        """
        if self._file_transfer_coordinator is None:
            logger.info(
                "Inference node %s evicted error report package %s while it was being "
                "retrieved, but this control-plane backend instance has no file transfer "
                "coordinator; the row keeps its state until the transfer's deadline "
                "passes. The node's reason: %s",
                inference_node_id,
                error_report_id,
                reason,
            )
            return
        await self._file_transfer_coordinator.fail_transfer_for_evicted_package(
            inference_node_id=inference_node_id,
            error_report_id=error_report_id,
            reason=reason or UNEXPLAINED_NODE_EVICTION,
        )

    async def _complete_file_transfer(
        self,
        file_transfer_completed: pb.FileTransferCompleted,
        inference_node_id: uuid.UUID,
    ) -> None:
        """Hand one `FileTransferCompleted` to the coordinator, in its own task.

        Its own task because verifying and unpacking an error report package of up to
        200 MiB must not stall everything else that node is sending. A failure costs this
        payload only: it is recorded as an error report naming the node and what it sent,
        exactly as an inline failure would be.
        """
        if self._file_transfer_coordinator is None:
            logger.warning(
                "file transfer completion arrived with no coordinator configured; "
                "the completion is dropped"
            )
            return
        try:
            package_retrieved = await self._file_transfer_coordinator.complete_file_transfer(
                inference_node_id, file_transfer_completed
            )
            # Only after a success: a failed transfer returned its row to the node's
            # keeping, and asking now would pick the same package again at once. It is
            # asked for again after its backoff (`next_package_to_retrieve`).
            if package_retrieved:
                await self._retrieve_next_error_report_package(inference_node_id)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            await _report_unprocessable_payload(
                exc,
                inference_node_id=inference_node_id,
                payload_kind="file transfer completion",
            )

    async def _answer_model_storage_request(
        self,
        model_storage_request: pb.ModelStorageRequest,
        inference_node_id: uuid.UUID,
        outbound: asyncio.Queue[pb.ControlPlaneMessage | None],
    ) -> None:
        """Resolve one ModelStorageRequest through the broker and queue the response.

        Runs as its own task; the stream's inbound loop keeps processing telemetry and
        snapshots while the license server is consulted. Signed URLs in the response are
        never logged.
        """
        request_id = model_storage_request.request_id
        if not request_id:
            model_storage_response = _model_storage_error_response(
                request_id,
                code="invalid-model-storage-request",
                message="ModelStorageRequest.request_id must not be empty",
                retryable=False,
            )
            logger.warning(
                "Model storage request rejected: inference_node_id=%s code=%s message=%s",
                inference_node_id,
                model_storage_response.error.code,
                model_storage_response.error.message,
            )
        elif self._model_storage_broker is None:
            model_storage_response = _model_storage_error_response(
                request_id,
                code="model-storage-broker-unavailable",
                message=(
                    "This control-plane backend instance has no model storage broker, so it "
                    "cannot resolve model storage requests; retry once the control plane is "
                    "fully started"
                ),
                retryable=True,
            )
            logger.warning(
                "Model storage request answered with error: inference_node_id=%s "
                "request_id=%s code=%s message=%s",
                inference_node_id,
                request_id,
                model_storage_response.error.code,
                model_storage_response.error.message,
            )
        else:
            async with self._model_storage_request_semaphore:
                model_storage_response = await self._model_storage_broker.serve(
                    model_storage_request
                )
        outbound.put_nowait(_model_storage_response_message(model_storage_response))


class InferenceNodeEnrollmentServicer(pb_grpc.InferenceNodeEnrollmentServiceServicer):
    """Joining and leaving: an inference node's membership in the control plane.

    ``EnrollInferenceNode`` is served on the enrollment port, the one listener the edge
    proxy forwards calls to without an inference node certificate (the join token is
    the proof); ``LeaveInferenceNode`` on the management port, where the edge forwards
    the certificate that names the caller. Each listener refuses the other's calls.
    """

    def __init__(
        self, inference_node_membership: InferenceNodeMembership, *, serves_enrollment: bool
    ) -> None:
        self._inference_node_membership = inference_node_membership
        self._serves_enrollment = serves_enrollment

    async def EnrollInferenceNode(
        self, request: pb.EnrollInferenceNodeRequest, context: aio.ServicerContext
    ) -> pb.EnrollInferenceNodeResponse:
        if not self._serves_enrollment:
            await context.abort(
                grpc.StatusCode.UNIMPLEMENTED,
                "Joining is served on the control plane's enrollment listener, which the "
                "edge proxy forwards EnrollInferenceNode to, not on this one.",
            )
        try:
            enrolled = await self._inference_node_membership.enroll(
                join_token=request.join_token,
                certificate_signing_request_pem=request.certificate_signing_request_pem,
                previous_inference_node_id=request.previous_inference_node_id,
                previous_inference_node_certificate_pem=(
                    request.previous_inference_node_certificate_pem
                ),
                previous_inference_node_proof=request.previous_inference_node_proof,
            )
        except MembershipRefusal as refusal:
            await abort_with_membership_refusal(context, refusal)
        except Exception as error:
            await _abort_with_reported_membership_failure(context, error, "join")
        return pb.EnrollInferenceNodeResponse(
            inference_node_id=str(enrolled.inference_node_id),
            inference_node_certificate_pem=enrolled.inference_node_certificate_pem,
            trust_bundle_pem=enrolled.trust_bundle_pem,
        )

    async def LeaveInferenceNode(
        self, request: pb.LeaveInferenceNodeRequest, context: aio.ServicerContext
    ) -> pb.LeaveInferenceNodeResponse:
        if self._serves_enrollment:
            await context.abort(
                grpc.StatusCode.UNIMPLEMENTED,
                "Leaving is served on the control plane's management listener, where the "
                "inference node certificate names the caller, not on this one.",
            )
        try:
            presented = presented_inference_node_certificate_of_call(context)
            await self._inference_node_membership.leave(presented)
        except MembershipRefusal as refusal:
            await abort_with_membership_refusal(context, refusal)
        except Exception as error:
            await _abort_with_reported_membership_failure(context, error, "leave")
        return pb.LeaveInferenceNodeResponse()


async def _abort_with_reported_membership_failure(
    context: aio.ServicerContext, error: Exception, what: str, *, party: str = "inference node"
) -> NoReturn:
    """A defect while joining or leaving: logged, reported, and answered with the report
    id, never the technical detail. ``party`` names the caller in operator words."""
    logger.exception(
        "The %s's %s failed on the control plane (%s: %s)",
        party,
        what,
        type(error).__name__,
        error,
    )
    error_report_id = await record_error_report(
        domain="inference-nodes",
        operation=f"{party} membership: {what}",
        error=ErrorDetailView(
            code=UNEXPECTED_EXCEPTION_CODE,
            message=f"{type(error).__name__}: {error}",
            retryable=False,
            context={},
        ),
        exception=error,
        involved_object_ids={},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )
    await context.abort(
        grpc.StatusCode.INTERNAL,
        f"The control plane failed while handling the {party}'s {what}: a defect, not "
        f"caused by the {party} or its operator.\nReport: {error_report_id}",
    )
    raise AssertionError("context.abort returned")  # pragma: no cover - abort raises


class ManagementServer:
    """The gRPC listeners behind the control plane's edge proxy, in plaintext HTTP/2.

    An inference node dials the edge proxy on the inference port; the edge terminates
    TLS, verifies the node's client certificate against the trust bundle, and forwards
    each call by its path to one of these two listeners on the compose network, with the
    certificate in the ``x-inference-node-certificate`` metadata and the node's address
    in ``x-forwarded-for``. No compose file publishes either port, so only the edge
    reaches them, and the metadata is trusted on that ground.

    The management port carries the management stream (`InferenceManagementService`),
    the inference node file transfer (`google.bytestream.ByteStream`), and leaving;
    every call is bound to the node the forwarded certificate names, checked against
    PostgreSQL. The management stream and the file transfer are separate logical
    connections -- a node opens its own channel for a transfer -- so bulk bytes never
    delay desired state or telemetry.

    The enrollment port serves joining only, the one call that comes without a
    certificate (the join token is its proof), with the tighter limits of a listener
    that serves only short join calls (``grpc_transport.enrollment_server_options``).
    """

    def __init__(
        self,
        service: InferenceManagementService,
        host: str | None = None,
        port: int | None = None,
        *,
        byte_stream_servicer: ByteStreamServicer,
        enrollment_port: int | None = None,
    ) -> None:
        membership = service.inference_node_membership
        if membership is None or byte_stream_servicer.inference_node_membership is None:
            raise ValueError(
                "the management server serves inference nodes only with connection "
                "authentication: the management service and the file transfer service "
                "both need the inference node membership"
            )
        self.service = service
        self.byte_stream_servicer = byte_stream_servicer
        bind_host = host if host is not None else settings.grpc_host
        bind_port = port if port is not None else settings.grpc_port
        bind_enrollment_port = (
            enrollment_port if enrollment_port is not None else settings.grpc_enrollment_port
        )
        # The complete transport policy, every value written down: see grpc_transport.py
        # for why no gRPC default is left to decide how this connection behaves.
        self._server = aio.server(options=management_server_options())
        pb_grpc.add_InferenceManagementServiceServicer_to_server(self.service, self._server)
        bs_grpc.add_ByteStreamServicer_to_server(self.byte_stream_servicer, self._server)
        pb_grpc.add_InferenceNodeEnrollmentServiceServicer_to_server(
            InferenceNodeEnrollmentServicer(membership, serves_enrollment=False), self._server
        )
        self._address = f"{bind_host}:{bind_port}"
        self.port = self._server.add_insecure_port(self._address)
        if self.port == 0:
            raise RuntimeError(f"Could not bind management gRPC server to {self._address}")
        self._enrollment_server = aio.server(options=enrollment_server_options())
        pb_grpc.add_InferenceNodeEnrollmentServiceServicer_to_server(
            InferenceNodeEnrollmentServicer(membership, serves_enrollment=True),
            self._enrollment_server,
        )
        self._enrollment_address = f"{bind_host}:{bind_enrollment_port}"
        self.enrollment_port = self._enrollment_server.add_insecure_port(
            self._enrollment_address
        )
        if self.enrollment_port == 0:
            raise RuntimeError(
                f"Could not bind the inference node enrollment gRPC server to "
                f"{self._enrollment_address}"
            )

    async def start(self) -> None:
        await self._server.start()
        await self._enrollment_server.start()
        logger.info(
            "Management gRPC server listening on %s and inference node enrollment on %s "
            "(plaintext HTTP/2 behind the edge proxy)",
            self._address,
            self._enrollment_address,
        )

    async def stop(self) -> None:
        self.service.mark_stopping()
        await self._enrollment_server.stop(grace=settings.grpc_shutdown_grace_seconds)
        await self._server.stop(grace=settings.grpc_shutdown_grace_seconds)


class SnapshotRequestRunner:
    """The periodic snapshot pull: every connected node, every interval.

    Started in the backend's lifespan beside the smoke test runner and
    stopped with it. One cycle asks every inference node whose management
    stream this backend instance holds for a fresh snapshot -- the instance
    affinity the rest of the stream machinery already accepts, so with
    several backend instances every connected node is asked by exactly the
    one holding its stream. A cycle that fails is logged with its complete
    reason and the next cycle runs anyway.
    """

    def __init__(self, service: InferenceManagementService) -> None:
        self._service = service

    async def run(self) -> None:
        """The periodic loop; one cycle per interval, forever."""
        while True:
            try:
                await self._cycle_once()
            except Exception as exc:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                log_expected_exception(
                    "The snapshot request cycle failed (%s): %s; the next "
                    "cycle runs on schedule",
                    type(exc).__name__,
                    exc,
                )
            await asyncio.sleep(settings.snapshot_request_interval_seconds)

    async def _cycle_once(self) -> None:
        for inference_node_id in self._service.connected_inference_node_ids():
            self._service.send_snapshot_request(
                inference_node_id, "periodic report freshness"
            )


def start_snapshot_request_runner(
    service: InferenceManagementService,
) -> asyncio.Task[None]:
    """Start the periodic snapshot pull as a lifespan task."""
    runner = SnapshotRequestRunner(service)
    return asyncio.create_task(runner.run(), name="snapshot-request-runner")
