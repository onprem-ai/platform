"""What each inference node's RAM has promised, what its replicas hold, and what is left:
the host RAM ledger.

Every replica books host RAM on its inference node when it is deployed (its replica
row's ``host_ram_allocated_bytes``, the deploy profile's ``hardware.memory.host_bytes``).
The booking is a record; what the replica's containers hold is a measurement the
inference node reports. Planning reads both, the way it reads VRAM
(``control_plane.gpu_memory_allocation``):

    free host RAM = total host RAM
                  - the sum over the node's replicas of
                    max(allocated host RAM, container memory used)

- The booking protects the headroom a replica grows into; the measurement protects
  against what a replica holds above its booking. The larger of the two is taken per
  replica, never once for the whole node.
- A replica whose containers are not measured counts at its booking; a replica whose
  profile states no booking counts at its measured use, or not at all.
- Container memory used is the container's own memory accounting as the node reports
  it (``ContainerTelemetry.memory_used_bytes``). Memory the kernel does not charge to the
  container (driver-mapped memory, docs/proposals/host-ram-booking.md) is not in it, so a
  replica can hold more than either figure says.
- Not counted yet: a host RAM reserve for the operating system and the platform, and the
  memory programs outside the replicas hold. Free host RAM is therefore what the
  bookings leave of the total, not what the machine can still give.

The ledger is advice and never refuses: a deploy that books more than a node's RAM goes
ahead with a warning (docs/architecture/host-ram-allocation.md).
"""

import logging
import uuid
from collections.abc import Collection, Iterable
from typing import Any

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.ai_deploy_compose import ComposeProfileDocument, compose_memory_bytes
from control_plane.catalog import (
    DeployProfileError,
    DeployProfileReference,
    LoadedAiDeployProfile,
    deployed_service_profile_reference,
    load_snapshot_profile,
)
from control_plane.document_object_store import DocumentObjectStore, DocumentObjectStoreError
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.gpu_memory_allocation import free_bytes, gib_words, held_bytes
from control_plane.hardware_inventory import node_hardware_inventory_from_storage
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
)
from control_plane.replica_reasons import (
    CONTAINER_MEMORY_LIMIT_ABOVE_HOST_RAM,
    HOST_RAM_INSUFFICIENT,
    HOST_RAM_SIZE_UNREPORTED,
    ReplicaWarning,
    placement_warning,
)

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)


class ReplicaHostRamBooking(BaseModel):
    """One replica's host RAM booking on its node, beside what its containers hold."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_service_id: str
    # The host RAM the replica booked at deploy; None when its profile states none.
    host_ram_allocated_bytes: int | None
    # What the replica's containers hold now by their own memory accounting, summed;
    # None when the node reports no container of the replica (not running).
    container_memory_used_bytes: int | None
    # The largest memory limit one of the replica's containers runs with, as the node
    # reports it; None when no container of the replica reports a limit.
    container_memory_limit_bytes: int | None


class HostRamLedger(BaseModel):
    """One inference node's host RAM: its total, its bookings, what the replicas'
    containers hold, and what is free.

    The host RAM reserve for the operating system and the platform, and the memory
    programs outside the replicas hold, are not counted: free host RAM is what the
    bookings and the measured container memory leave of the total.
    """

    model_config = _STRICT

    # The node's RAM as installed: its hardware inventory's memory_total_bytes, under
    # the same name, so the two never read as two facts; None when the node reported
    # none.
    memory_total_bytes: int | None
    # The sum of every replica's booking on this node; a replica without one adds 0.
    host_ram_allocated_bytes: int
    # The sum of the measured container memory of the node's replicas; None when no
    # replica's containers are measured.
    container_memory_used_by_replicas_bytes: int | None
    # What planning may still book here; None when the total is unknown. Negative when
    # the node has promised or holds more than its RAM: overbooked by that much.
    free_host_ram_bytes: int | None
    # The largest memory limit a container of the node's replicas runs with; None when
    # none reports a limit.
    largest_container_memory_limit_bytes: int | None
    # Whether that limit is larger than the node's RAM, so the kernel, not the limit,
    # stops the container when memory runs out. False when either is unknown.
    container_memory_limit_above_total_host_ram: bool
    replica_bookings: list[ReplicaHostRamBooking]


class ReplicaHostRam(BaseModel):
    """One replica's booking as the ledger reads it from its row."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_service_id: str
    host_ram_allocated_bytes: int | None


class ReplicaContainerMemory(BaseModel):
    """One container's memory as the node's telemetry reports it."""

    model_config = _STRICT

    inference_service_replica_id: str
    memory_used_bytes: int | None
    memory_limit_bytes: int | None


def held_host_ram_bytes(booking: ReplicaHostRamBooking) -> int:
    """What one replica takes of its node's RAM in the ledger: the larger of its booking
    and its containers' measured memory, 0 when it has neither (``held_bytes``, the rule
    the VRAM ledger applies to each GPU)."""
    return held_bytes(booking.host_ram_allocated_bytes, booking.container_memory_used_bytes)


def container_memory_limit_above_total_host_ram(
    container_memory_limit_bytes: int | None, memory_total_bytes: int | None
) -> bool:
    """Whether a container memory limit is larger than the node's RAM, so the kernel,
    not the limit, stops the container when memory runs out. False when either is
    unknown. The one test behind the ledger's flag, the deploy's warning and the
    placement view's flag."""
    return (
        container_memory_limit_bytes is not None
        and memory_total_bytes is not None
        and container_memory_limit_bytes > memory_total_bytes
    )


def free_host_ram_after_draft_bytes(
    ledger: HostRamLedger | None, drafted_host_ram_bytes: int
) -> int | None:
    """What a node's RAM has left once a request's replicas listed before this one have
    booked (``drafted_host_ram_bytes``, negative for what leaving replicas give back);
    None when the ledger or the node's total is unknown."""
    if ledger is None or ledger.free_host_ram_bytes is None:
        return None
    return ledger.free_host_ram_bytes - drafted_host_ram_bytes


def host_ram_drafted_by_leaving_replicas(
    ledgers: dict[uuid.UUID, HostRamLedger],
    leaving_inference_service_replica_ids: Collection[str],
) -> dict[uuid.UUID, int]:
    """What the replicas leaving in a request give back of each node's RAM, as the
    request's drafted host RAM by node: each counts minus what it holds
    (``held_host_ram_bytes``). The VRAM side is ``vram_drafted_by_leaving_replicas``."""
    drafted: dict[uuid.UUID, int] = {}
    for inference_node_id, ledger in ledgers.items():
        for booking in ledger.replica_bookings:
            if booking.inference_service_replica_id in leaving_inference_service_replica_ids:
                drafted[inference_node_id] = drafted.get(inference_node_id, 0) - held_host_ram_bytes(
                    booking
                )
    return drafted


def _largest(values: Iterable[int | None]) -> int | None:
    known = [value for value in values if value is not None]
    return max(known) if known else None


def host_ram_ledger(
    *,
    memory_total_bytes: int | None,
    replicas: Iterable[ReplicaHostRam],
    containers: Iterable[ReplicaContainerMemory],
) -> HostRamLedger:
    """One inference node's ledger, from its replica rows and its latest telemetry."""
    containers_by_replica: dict[str, list[ReplicaContainerMemory]] = {}
    for container in containers:
        containers_by_replica.setdefault(container.inference_service_replica_id, []).append(
            container
        )
    bookings: list[ReplicaHostRamBooking] = []
    for replica in sorted(replicas, key=lambda row: row.inference_service_replica_id):
        own = containers_by_replica.get(replica.inference_service_replica_id, [])
        used = [container.memory_used_bytes for container in own if container.memory_used_bytes is not None]
        bookings.append(
            ReplicaHostRamBooking(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_service_id=replica.inference_service_id,
                host_ram_allocated_bytes=replica.host_ram_allocated_bytes,
                container_memory_used_bytes=sum(used) if used else None,
                container_memory_limit_bytes=_largest(
                    container.memory_limit_bytes for container in own
                ),
            )
        )
    measured = [
        booking.container_memory_used_bytes
        for booking in bookings
        if booking.container_memory_used_bytes is not None
    ]
    largest_limit = _largest(booking.container_memory_limit_bytes for booking in bookings)
    return HostRamLedger(
        memory_total_bytes=memory_total_bytes,
        host_ram_allocated_bytes=sum(booking.host_ram_allocated_bytes or 0 for booking in bookings),
        container_memory_used_by_replicas_bytes=sum(measured) if measured else None,
        free_host_ram_bytes=free_bytes(
            memory_total_bytes, (held_host_ram_bytes(booking) for booking in bookings)
        ),
        largest_container_memory_limit_bytes=largest_limit,
        container_memory_limit_above_total_host_ram=container_memory_limit_above_total_host_ram(
            largest_limit, memory_total_bytes
        ),
        replica_bookings=bookings,
    )


def memory_total_bytes_of(inference_node: InferenceNodeRow) -> int | None:
    """The node's RAM as its hardware inventory reports it; None when it reported none."""
    if inference_node.hardware_inventory is None:
        return None
    return node_hardware_inventory_from_storage(
        inference_node.hardware_inventory
    ).memory_total_bytes


def _optional_int(value: object) -> int | None:
    return value if isinstance(value, int) and not isinstance(value, bool) else None


async def read_host_ram_ledgers(
    database_session: AsyncSession,
    inference_nodes: list[InferenceNodeRow],
    latest_telemetry: list[dict[str, Any]],
) -> dict[uuid.UUID, HostRamLedger]:
    """The host RAM ledger of every named inference node.

    ``latest_telemetry`` is every node's newest telemetry sample, read once per request
    (``read_latest_telemetry``) and shared with the GPU ledger. Without any (a
    control-plane backend instance running without Redis, a test), no container is
    measured and the ledger rests on the bookings alone.
    """
    inference_node_ids = [node.inference_node_id for node in inference_nodes]
    if not inference_node_ids:
        return {}
    rows = (
        await database_session.execute(
            select(
                DesiredInferenceServiceReplicaRow.inference_node_id,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                DesiredInferenceServiceReplicaRow.inference_service_id,
                DesiredInferenceServiceReplicaRow.host_ram_allocated_bytes,
            ).where(DesiredInferenceServiceReplicaRow.inference_node_id.in_(inference_node_ids))
        )
    ).tuples().all()
    replicas_by_node: dict[uuid.UUID, list[ReplicaHostRam]] = {}
    for inference_node_id, replica_id, service_id, allocated in rows:
        replicas_by_node.setdefault(inference_node_id, []).append(
            ReplicaHostRam(
                inference_service_replica_id=replica_id,
                inference_service_id=service_id,
                host_ram_allocated_bytes=allocated,
            )
        )
    containers_by_node: dict[str, list[ReplicaContainerMemory]] = {
        str(telemetry["inference_node_id"]): [
            ReplicaContainerMemory(
                inference_service_replica_id=str(container["inference_service_replica_id"]),
                memory_used_bytes=_optional_int(container.get("memory_used_bytes")),
                memory_limit_bytes=_optional_int(container.get("memory_limit_bytes")),
            )
            for container in telemetry.get("containers", [])
        ]
        for telemetry in latest_telemetry
    }
    return {
        node.inference_node_id: host_ram_ledger(
            memory_total_bytes=memory_total_bytes_of(node),
            replicas=replicas_by_node.get(node.inference_node_id, []),
            containers=containers_by_node.get(str(node.inference_node_id), []),
        )
        for node in inference_nodes
    }


# -- the profile's figures and the deploy's warnings ---------------------------------------


def profile_host_ram_allocated_bytes(loaded: LoadedAiDeployProfile) -> int | None:
    """What one replica of the profile books of its node's RAM: the profile's
    ``hardware.memory.host_bytes``; None when the profile states none."""
    memory = loaded.document.hardware.memory
    return memory.host_bytes if memory is not None else None


def profile_largest_container_memory_limit_bytes(compose_profile: ComposeProfileDocument) -> int | None:
    """The largest ``deploy.resources.limits.memory`` a service of the compose file sets;
    None when none sets one."""
    return _largest(
        compose_memory_bytes(
            service.deploy.resources.limits.memory, "the deploy.resources memory value"
        )
        if service.deploy is not None
        and service.deploy.resources is not None
        and service.deploy.resources.limits is not None
        and service.deploy.resources.limits.memory is not None
        else None
        for service in compose_profile.services.values()
    )


def host_ram_warnings(
    *,
    label: str,
    inference_node: InferenceNodeRow,
    host_ram_allocated_bytes: int | None,
    container_memory_limit_bytes: int | None,
    ledger: HostRamLedger | None,
    drafted_host_ram_bytes: int,
) -> list[ReplicaWarning]:
    """The warnings about one replica's host RAM on its node: the node's RAM does not
    hold the booking, or the profile's container memory limit is above the node's RAM.

    Free host RAM already counts the replicas earlier in the same list
    (``drafted_host_ram_bytes``) at their bookings. Advice, never a refusal.
    """
    node_name = inference_node.display_name
    total = ledger.memory_total_bytes if ledger is not None else None
    warnings: list[ReplicaWarning] = []
    if host_ram_allocated_bytes is not None and host_ram_allocated_bytes > 0:
        free = free_host_ram_after_draft_bytes(ledger, drafted_host_ram_bytes)
        if ledger is None or free is None:
            warnings.append(
                placement_warning(
                    HOST_RAM_SIZE_UNREPORTED,
                    f"{node_name}: host RAM size unknown.\n"
                    f"Cause: the node did not report its RAM; the "
                    f"{gib_words(host_ram_allocated_bytes)} {label} allocates could not be "
                    "checked\n"
                    "Fix:   1. Place this replica on a node that reports its RAM.\n"
                    "       2. Or deploy here, and watch the node's RAM on Servers.",
                )
            )
        elif free < host_ram_allocated_bytes:
            after = free - host_ram_allocated_bytes
            warnings.append(
                placement_warning(
                    HOST_RAM_INSUFFICIENT,
                    f"{node_name}: not enough host RAM for {label}.\n"
                    f"Cause: {_free_words(free)} of {gib_words(total or 0)} host RAM; "
                    f"{label} allocates {gib_words(host_ram_allocated_bytes)}\n"
                    f"       {gib_words(ledger.host_ram_allocated_bytes + drafted_host_ram_bytes)} "
                    "allocated to other replicas; with this one the node is overbooked by "
                    f"{gib_words(-after)}\n"
                    "       the kernel stops a replica's process when the RAM runs out\n"
                    "Fix:   1. Place this replica on another inference node.\n"
                    "       2. Or undeploy a replica on this node (Servers).",
                )
            )
    if (
        container_memory_limit_bytes is not None
        and total is not None
        and container_memory_limit_above_total_host_ram(container_memory_limit_bytes, total)
    ):
        warnings.append(
            placement_warning(
                CONTAINER_MEMORY_LIMIT_ABOVE_HOST_RAM,
                f"{node_name}: container memory limit above the node's RAM.\n"
                f"Cause: a container of {label} may use up to "
                f"{gib_words(container_memory_limit_bytes)}; the node has "
                f"{gib_words(total)} of RAM\n"
                "       the limit does not stop the container before the RAM runs out; "
                "the kernel does\n"
                "Fix:   1. Place this replica on a node with more RAM.\n"
                "       2. Or deploy here, and watch the node's RAM on Servers.",
            )
        )
    return warnings


def _free_words(free: int) -> str:
    return f"{gib_words(free)} free" if free >= 0 else f"overbooked by {gib_words(-free)}"


# -- the bookings of replicas deployed before the column -----------------------------------

#: The error report code of a deployed profile snapshot the fill could not read.
HOST_RAM_BOOKING_FILL_FAILED_CODE = "host-ram-booking-fill-failed"


async def fill_host_ram_allocated_from_snapshots(
    session_factory: async_sessionmaker[AsyncSession],
    object_store: DocumentObjectStore,
) -> int:
    """Write the booking of every replica whose row has none, from the deployed profile
    snapshot its service runs; how many rows were written.

    Migration 0133 added the column, and a migration cannot reach object storage, so the
    replicas deployed before it get their booking here, at the control plane's start.
    A snapshot whose profile states no ``hardware.memory.host_bytes`` leaves its
    replicas NULL: nothing is booked, and nothing is invented. Every control-plane
    backend instance may run it at once: a row is written only while it is NULL, with
    the one value its snapshot holds. A snapshot that cannot be read gets one error
    report naming its service, and its replicas stay NULL until the next start.
    """
    async with session_factory() as database_session:
        rows = (
            await database_session.execute(
                select(
                    DesiredInferenceServiceRow,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
                .join(
                    DesiredInferenceServiceReplicaRow,
                    DesiredInferenceServiceReplicaRow.inference_service_id
                    == DesiredInferenceServiceRow.inference_service_id,
                )
                .where(DesiredInferenceServiceReplicaRow.host_ram_allocated_bytes.is_(None))
            )
        ).tuples().all()
    replica_ids_by_service: dict[str, list[str]] = {}
    reference_by_service: dict[str, tuple[str, DeployProfileReference]] = {}
    for inference_service, replica_id in rows:
        inference_service_id = inference_service.inference_service_id
        replica_ids_by_service.setdefault(inference_service_id, []).append(replica_id)
        reference_by_service[inference_service_id] = (
            inference_service.deployed_profile_snapshot_digest,
            deployed_service_profile_reference(inference_service),
        )
    allocated_by_snapshot: dict[str, int | None] = {}
    written = 0
    for inference_service_id, replica_ids in sorted(replica_ids_by_service.items()):
        snapshot_digest, reference = reference_by_service[inference_service_id]
        if snapshot_digest not in allocated_by_snapshot:
            try:
                loaded = await load_snapshot_profile(object_store, snapshot_digest, reference)
            except (DeployProfileError, DocumentObjectStoreError) as exc:
                message = (
                    f"The host RAM booking of inference service {inference_service_id} "
                    "could not be read.\n"
                    f"Cause: its deployed deploy profile could not be read: {exc}\n"
                    "Fix:   1. Check that the control plane's object storage is reachable, "
                    "then restart the control plane.\n"
                    "       2. Until then its replicas count as booking no host RAM on "
                    "Servers and on the deploy page."
                )
                logger.warning("%s", message)
                await record_error_report(
                    domain="inference-services",
                    operation="start: fill host RAM bookings from deployed profiles",
                    error=ErrorDetailView(
                        code=HOST_RAM_BOOKING_FILL_FAILED_CODE,
                        message=message,
                        retryable=True,
                        context={"inference_service_id": inference_service_id},
                    ),
                    exception=exc,
                    involved_object_ids={"inference_service_id": inference_service_id},
                    request_capture=None,
                    authenticated_user_id=None,
                    client_ip=None,
                )
                continue
            allocated_by_snapshot[snapshot_digest] = profile_host_ram_allocated_bytes(loaded)
        allocated = allocated_by_snapshot[snapshot_digest]
        if allocated is None:
            continue
        async with session_factory() as database_session, database_session.begin():
            result = await database_session.execute(
                update(DesiredInferenceServiceReplicaRow)
                .where(
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id.in_(replica_ids),
                    DesiredInferenceServiceReplicaRow.host_ram_allocated_bytes.is_(None),
                )
                .values(host_ram_allocated_bytes=allocated)
            )
            written += int(getattr(result, "rowcount", 0) or 0)
    if written:
        logger.info(
            "Filled the host RAM booking of %d replicas from their deployed profiles", written
        )
    return written


__all__ = [
    "HostRamLedger",
    "ReplicaContainerMemory",
    "ReplicaHostRam",
    "ReplicaHostRamBooking",
    "HOST_RAM_BOOKING_FILL_FAILED_CODE",
    "container_memory_limit_above_total_host_ram",
    "fill_host_ram_allocated_from_snapshots",
    "free_host_ram_after_draft_bytes",
    "held_host_ram_bytes",
    "host_ram_drafted_by_leaving_replicas",
    "host_ram_ledger",
    "host_ram_warnings",
    "profile_host_ram_allocated_bytes",
    "profile_largest_container_memory_limit_bytes",
    "read_host_ram_ledgers",
    "memory_total_bytes_of",
]
