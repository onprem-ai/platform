import asyncio
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta
import logging
import platform
import socket

from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.build_version import installed_build_version
from control_plane.atomicity import insert_if_absent, rowcount_of
from control_plane.config import settings
from control_plane.control_plane_machine_disk import read_machine_id
from control_plane.control_plane_address_change import retire_previous_endpoints_when_reached
from control_plane.control_plane_address import (
    LanAddressDetection,
    address_in_effect_of,
    detect_lan_address,
    lan_addresses_of,
    record_lan_address_detection,
    reported_config_file_addresses,
    stored_detection_reason,
)
from control_plane.inference_node_liveness import CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE
from control_plane.log_expectations import log_expected_exception
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneTopologyRow,
)

logger = logging.getLogger("uvicorn.error")


async def _reconcile_management_endpoint_rows(
    database_session: AsyncSession, management_address: str, current_time: datetime
) -> bool:
    """Enable this machine's (address, node connect port) endpoint row and report whether
    anything changed. This machine's other enabled rows stay enabled: they are retired
    only once every inference node that is not removed reaches the new address
    (``control_plane.control_plane_address_change``), so a node never loses the address
    it uses before it has proven it can reach the new one. The port is the one inference
    nodes dial this machine on: ``NODE_CONNECT_HTTPS_PORT``, or the API port.
    """
    port = settings.node_connect_https_port_in_effect
    control_plane_endpoint = (
        await database_session.scalars(
            select(ControlPlaneEndpointRow).where(
                ControlPlaneEndpointRow.control_plane_node_id
                == settings.control_plane_node_id,
                ControlPlaneEndpointRow.management_address == management_address,
                ControlPlaneEndpointRow.management_port == port,
            )
        )
    ).one_or_none()
    if control_plane_endpoint is None:
        database_session.add(
            ControlPlaneEndpointRow(
                control_plane_node_id=settings.control_plane_node_id,
                management_address=management_address,
                management_port=port,
                enabled=True,
                updated_at=current_time,
            )
        )
        return True
    if not control_plane_endpoint.enabled:
        control_plane_endpoint.enabled = True
        control_plane_endpoint.updated_at = current_time
        return True
    return False


async def set_control_plane_address_endpoint(
    database_session: AsyncSession, management_address: str
) -> bool:
    """Record the control-plane address for inference nodes in effect on the topology.

    Called when the address in effect may have changed (this machine's detected network
    address moved): it enables this machine's (address, node connect port) endpoint row
    beside the ones the nodes use now, which are retired once every inference node that
    is not removed reaches it (``control_plane.control_plane_address_change``). The
    topology revision advances when anything changed, and connected nodes learn the new
    endpoints on their next reconnect or push. Returns whether anything changed.
    """
    current_time = datetime.now(UTC)
    # The endpoint row points at this machine's control-plane node row; the
    # row exists once the instance has registered, but the store must not
    # depend on that ordering, so it is created here if it is missing.
    await insert_if_absent(
        database_session, ControlPlaneNodeRow, new_machine_row_values(current_time)
    )
    if not await _reconcile_management_endpoint_rows(
        database_session, management_address, current_time
    ):
        return False
    control_plane_topology = await database_session.get(ControlPlaneTopologyRow, 1)
    if control_plane_topology is None:
        database_session.add(
            ControlPlaneTopologyRow(
                singleton_key=1,
                topology_revision=1,
                updated_at=current_time,
            )
        )
    else:
        control_plane_topology.topology_revision += 1
        control_plane_topology.updated_at = current_time
    return True


#: The error code of the report a streak of failures to follow the control-plane
#: address for inference nodes writes. Contract vocabulary.
MANAGEMENT_ADDRESS_FOLLOW_FAILED_CODE = "control-plane-address-follow-failed"


async def _report_management_address_failure(
    exc: Exception, announcement_due: bool
) -> str:
    """Log the first failure of a streak and write its one error report; returns the id.

    Expected: the control plane tries again at every heartbeat on its own, and a
    database or notification bus coming back resolves it."""
    from control_plane.error_detail import ErrorDetailView
    from control_plane.error_reports.seed import record_error_report

    what = (
        "telling the inference nodes about the moved control-plane address"
        if announcement_due
        else "checking the control-plane address for inference nodes"
    )
    message = (
        f"The control plane failed {what} ({type(exc).__name__}): {exc}. It tries again "
        "every heartbeat on its own; until then, inference nodes keep the address they "
        "have."
    )
    log_expected_exception("%s", message)
    return await record_error_report(
        domain="inference-nodes",
        operation="follow the control-plane address for inference nodes",
        error=ErrorDetailView(
            code=MANAGEMENT_ADDRESS_FOLLOW_FAILED_CODE,
            message=message,
            retryable=True,
            context={"announcement_due": str(announcement_due).lower()},
        ),
        exception=exc,
        involved_object_ids={},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


#: The report's operation, as the error report list shows it.
LEASE_RENEWAL_OPERATION = "record that the control plane is running"


class CpBackendInstanceRowEndedError(RuntimeError):
    """The renewal ran, but this instance's row accepted none."""


def lease_renewal_failure_message(exc: Exception) -> str:
    """The operator's sentence for a failed renewal, with the complete reason."""
    return (
        f"The control plane could not record that it is still running "
        f"({type(exc).__name__}): {exc}. Until it can, every inference node connected to "
        "it shows Disconnected, although the nodes keep their connection. It tries again "
        f"every {settings.cp_backend_instance_heartbeat_seconds} seconds on its own. Check "
        "that the control plane's database runs and has free disk space on its machine."
    )


async def _report_lease_renewal_failure(exc: Exception) -> str:
    """Log the first failure of a streak and write its one error report; returns the id.

    Expected: the control plane tries again at every heartbeat on its own, and a database
    that comes back (disk space freed, the database restarted) resolves it."""
    from control_plane.error_detail import ErrorDetailView
    from control_plane.error_reports.seed import record_error_report

    message = lease_renewal_failure_message(exc)
    log_expected_exception("%s", message)
    return await record_error_report(
        domain="control-plane",
        operation=LEASE_RENEWAL_OPERATION,
        error=ErrorDetailView(
            code=CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE,
            message=message,
            retryable=True,
            context={},
        ),
        exception=exc,
        involved_object_ids={"cp_backend_instance_id": str(settings.cp_backend_instance_id)},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=None,
    )


#: The kernel's machine names that the release targets spell otherwise
#: (``uname -m`` says x86_64 and aarch64; Go and the release say amd64 and arm64).
_RELEASE_TARGET_ARCHITECTURES = {"x86_64": "amd64", "aarch64": "arm64"}


def process_architecture() -> str | None:
    """The processor architecture this process runs on, as the release targets and the
    inference nodes' inventory spell it (amd64, arm64); any other machine name as the
    kernel reports it, lowercase. None when the platform reports no machine name."""
    machine = platform.machine().strip().lower()
    if not machine:
        return None
    return _RELEASE_TARGET_ARCHITECTURES.get(machine, machine)


def new_machine_row_values(current_time: datetime) -> dict[str, object]:
    """The row of this machine when it registers for the first time. Its detector's answer
    replaces the hostname, which is this process's container's here."""
    return {
        "control_plane_node_id": settings.control_plane_node_id,
        "hostname": socket.gethostname(),
        "first_registered_at": current_time,
        "last_registered_at": current_time,
        **reported_config_file_addresses(),
    }


def _detection_changed(machine: ControlPlaneNodeRow, detection: LanAddressDetection) -> bool:
    """Whether the detector answers something else than the machine's row reports, the
    reason compared as it is stored (cropped)."""
    return (
        machine.lan_address_reported_at is None
        or machine.lan_address_detected != detection.lan_address
        or machine.other_lan_addresses_detected != detection.other_lan_addresses
        or (detection.hostname is not None and machine.hostname != detection.hostname)
        or machine.lan_address_detection_unavailable_reason
        != stored_detection_reason(detection)
        or (detection.detector_answered and machine.api_http_port != detection.api_http_port)
    )


class ControlPlaneInstanceRegistry:
    def __init__(self, database_sessions: async_sessionmaker[AsyncSession]) -> None:
        self._database_sessions = database_sessions
        self._stop_requested = asyncio.Event()

    async def register_cp_backend_instance(self) -> None:
        current_time = datetime.now(UTC)
        # Read before the transaction: the detector's file and the machine's id
        # are real disk I/O.
        detection = await detect_lan_address()
        machine_id = await read_machine_id()
        async with self._database_sessions() as database_session:
            control_plane_node = await database_session.get(
                ControlPlaneNodeRow, settings.control_plane_node_id
            )
            if control_plane_node is None:
                control_plane_node = ControlPlaneNodeRow(**new_machine_row_values(current_time))
                database_session.add(control_plane_node)
            else:
                control_plane_node.last_registered_at = current_time
                # The config file is the one home of the machine's addresses and
                # ports: every start reports the ones it gives now.
                for column, value in reported_config_file_addresses().items():
                    setattr(control_plane_node, column, value)
            record_lan_address_detection(control_plane_node, detection, current_time)
            control_plane_node.machine_id = machine_id
            await database_session.flush()

            # This machine's control-plane address for inference nodes in effect
            # (its config file's, or its detected network address). Without one no
            # endpoint row is recorded: nodes dial the addresses they know.
            management_address = address_in_effect_of(control_plane_node).address
            topology_changed = False
            if management_address is not None:
                topology_changed = await _reconcile_management_endpoint_rows(
                    database_session, management_address, current_time
                )

            control_plane_topology = await database_session.get(ControlPlaneTopologyRow, 1)
            if control_plane_topology is None:
                database_session.add(
                    ControlPlaneTopologyRow(
                        singleton_key=1,
                        topology_revision=1,
                        updated_at=current_time,
                    )
                )
            elif topology_changed:
                control_plane_topology.topology_revision += 1
                control_plane_topology.updated_at = current_time

            database_session.add(
                ControlPlaneBackendInstanceRow(
                    cp_backend_instance_id=settings.cp_backend_instance_id,
                    control_plane_node_id=settings.control_plane_node_id,
                    process_started_at=current_time,
                    lease_renewed_at=current_time,
                    lease_expires_at=current_time
                    + timedelta(seconds=settings.cp_backend_instance_lease_seconds),
                    process_ended_at=None,
                    control_plane_version=installed_build_version(),
                    architecture=process_architecture(),
                )
            )
            await database_session.commit()

    async def read_control_plane_topology(self) -> pb.ControlPlaneTopology:
        """The topology as inference nodes take it: every address and port once. Two
        machines can have the same one, by a mistake in a config file or while one replaces
        the other, and a node refuses a topology that names an address twice. The entry
        names the machine that answers there, because a connection that names another one is
        refused: the machine that has the address on its own network, else the newest."""
        async with self._database_sessions() as database_session:
            control_plane_topology = await database_session.get(ControlPlaneTopologyRow, 1)
            endpoints_with_machines = (
                (
                    await database_session.execute(
                        select(ControlPlaneEndpointRow, ControlPlaneNodeRow)
                        .join(
                            ControlPlaneNodeRow,
                            ControlPlaneNodeRow.control_plane_node_id
                            == ControlPlaneEndpointRow.control_plane_node_id,
                        )
                        .order_by(
                            ControlPlaneEndpointRow.management_address,
                            ControlPlaneEndpointRow.management_port,
                            ControlPlaneEndpointRow.enabled.desc(),
                            ControlPlaneEndpointRow.updated_at.desc(),
                        )
                    )
                )
                .tuples()
                .all()
            )
        each_once: dict[tuple[str, int], ControlPlaneEndpointRow] = {}
        # Stable, so within each group the order above stays.
        for endpoint, _ in sorted(
            endpoints_with_machines,
            key=lambda pair: (
                pair[0].management_address,
                pair[0].management_port,
                not pair[0].enabled,
                pair[0].management_address not in lan_addresses_of(pair[1]),
            ),
        ):
            each_once.setdefault((endpoint.management_address, endpoint.management_port), endpoint)
        return pb.ControlPlaneTopology(
            topology_revision=(
                control_plane_topology.topology_revision if control_plane_topology else 0
            ),
            endpoints=[
                pb.ControlPlaneEndpoint(
                    control_plane_node_id=str(control_plane_endpoint.control_plane_node_id),
                    address=control_plane_endpoint.management_address,
                    management_port=control_plane_endpoint.management_port,
                    enabled=control_plane_endpoint.enabled,
                )
                for control_plane_endpoint in each_once.values()
            ],
        )

    async def _renew_cp_backend_instance_lease(self) -> None:
        """Move this instance's lease forward by one lease duration, or raise why not.

        A renewal that changes no row is a failure too: the row was ended (``stop``) or
        is gone, and every inference node session this instance holds stops counting as
        connected. The row is never re-opened here: an ended process stays ended.
        """
        current_time = datetime.now(UTC)
        async with self._database_sessions() as database_session:
            renewed = await database_session.execute(
                update(ControlPlaneBackendInstanceRow)
                .where(
                    ControlPlaneBackendInstanceRow.cp_backend_instance_id
                    == settings.cp_backend_instance_id,
                    ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                )
                .values(
                    lease_renewed_at=current_time,
                    lease_expires_at=current_time
                    + timedelta(seconds=settings.cp_backend_instance_lease_seconds),
                )
            )
            await database_session.commit()
        # ``stop`` ends the row after it sets the stop event: a renewal that raced it
        # changes nothing, and that is the shutdown, not a failure.
        if rowcount_of(renewed) == 0 and not self._stop_requested.is_set():
            raise CpBackendInstanceRowEndedError(
                f"the database records control-plane process "
                f"{settings.cp_backend_instance_id} as stopped, or has no record of it; "
                "restart the control plane so it registers again"
            )

    async def maintain_cp_backend_instance_lease(self) -> None:
        """Renew this instance's lease at every heartbeat until the instance stops.

        Every inference node session this instance holds counts as connected only while
        this lease is current (``control_plane.inference_node_liveness``). A renewal that
        fails (the database is full, restarting or unreachable) is tried again at the
        next heartbeat: the loop ends only when ``stop`` is called or the task is
        cancelled. A streak of failed renewals writes one error report, its repeats
        logged against it; the next success ends the streak.

        Resuming after a lease that ran out is safe: this lease does not own any
        inference node by itself. Each node session is fenced on its own session id and
        session lease (``InferenceNodeRegistry.checkpoint_session_lease``), and a node
        that connected elsewhere in the meantime ended this instance's session for it
        (``register_connection`` supersedes it), so a renewal here brings back only the
        sessions nobody took over.
        """
        failure_streak_report_id: str | None = None
        while not self._stop_requested.is_set():
            try:
                await asyncio.wait_for(
                    self._stop_requested.wait(),
                    timeout=settings.cp_backend_instance_heartbeat_seconds,
                )
                continue
            except TimeoutError:
                pass
            try:
                await self._renew_cp_backend_instance_lease()
            except Exception as exc:
                if failure_streak_report_id is None:
                    failure_streak_report_id = await _report_lease_renewal_failure(exc)
                else:
                    log_expected_exception(
                        "Recording that control-plane backend instance %s is running failed "
                        "again (%s): %s; error report %s stands, and it is tried again at "
                        "the next heartbeat",
                        settings.cp_backend_instance_id,
                        type(exc).__name__,
                        exc,
                        failure_streak_report_id,
                    )
                continue
            if failure_streak_report_id is not None:
                logger.info(
                    "Control-plane backend instance %s records that it is running again "
                    "(the failure was error report %s)",
                    settings.cp_backend_instance_id,
                    failure_streak_report_id,
                )
                failure_streak_report_id = None

    async def follow_management_address(
        self, on_management_address_moved: Callable[[], Awaitable[None]]
    ) -> None:
        """Keep this machine's endpoint row on the address in effect while it runs.

        Without a NODE_CONNECT_ADDRESS the address is this machine's own network
        address, which the machine-address-detector service re-detects on its own: a
        machine that moves to another address (a new DHCP lease, a changed network) gets
        an endpoint row for it here, beside the address the nodes use, and
        ``on_management_address_moved`` announces the new topology to every inference
        node. The addresses announced before are retired at the heartbeat after every
        inference node that is not removed reported it reaches the new one
        (``control_plane.control_plane_address_change``). Checked at the lease heartbeat.

        With no address in effect (the detector's file is missing or names no address)
        the rows stay as they are: a detector that restarts must not retire the address
        the inference nodes know. An announcement that fails stays due and is tried again
        at every heartbeat until it succeeds, so a moved address always reaches the
        nodes. A streak of failed checks or announcements writes one error report, its
        repeats coalesced into it; the next success ends the streak.
        """
        announcement_due = False
        failure_streak_report_id: str | None = None
        while not self._stop_requested.is_set():
            try:
                await asyncio.wait_for(
                    self._stop_requested.wait(),
                    timeout=settings.cp_backend_instance_heartbeat_seconds,
                )
                continue
            except TimeoutError:
                pass
            try:
                detection = await detect_lan_address()
                async with self._database_sessions() as database_session:
                    control_plane_node = await database_session.get(
                        ControlPlaneNodeRow, settings.control_plane_node_id
                    )
                    reported = False
                    if control_plane_node is not None and _detection_changed(
                        control_plane_node, detection
                    ):
                        record_lan_address_detection(
                            control_plane_node, detection, datetime.now(UTC)
                        )
                        reported = True
                    in_effect = address_in_effect_of(control_plane_node)
                    moved = False
                    if in_effect.address is not None:
                        moved = await set_control_plane_address_endpoint(
                            database_session, in_effect.address
                        )
                        # The previous address is retired once every inference node
                        # that is not removed reaches this one: a topology change the nodes are told of.
                        if await retire_previous_endpoints_when_reached(
                            database_session, in_effect.address
                        ):
                            logger.info(
                                "Every inference node reaches %s; the addresses "
                                "announced before it are retired",
                                in_effect.address,
                            )
                            moved = True
                    if moved or reported:
                        await database_session.commit()
                if moved:
                    logger.info(
                        "The control-plane address for inference nodes moved to %s; "
                        "every inference node receives it",
                        in_effect.address,
                    )
                    announcement_due = True
                if announcement_due:
                    await on_management_address_moved()
                    announcement_due = False
                if failure_streak_report_id is not None:
                    logger.info(
                        "The control-plane address for inference nodes is followed again "
                        "(the failure was error report %s)",
                        failure_streak_report_id,
                    )
                    failure_streak_report_id = None
            except Exception as exc:
                if failure_streak_report_id is None:
                    failure_streak_report_id = await _report_management_address_failure(
                        exc, announcement_due
                    )
                else:
                    log_expected_exception(
                        "Following the control-plane address for inference nodes failed "
                        "again (%s): %s; error report %s stands, and it is tried again at "
                        "the next heartbeat",
                        type(exc).__name__,
                        exc,
                        failure_streak_report_id,
                    )

    async def stop(self) -> None:
        self._stop_requested.set()
        async with self._database_sessions() as database_session:
            await database_session.execute(
                update(ControlPlaneBackendInstanceRow)
                .where(
                    ControlPlaneBackendInstanceRow.cp_backend_instance_id
                    == settings.cp_backend_instance_id,
                    ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                )
                .values(process_ended_at=datetime.now(UTC))
            )
            await database_session.commit()
