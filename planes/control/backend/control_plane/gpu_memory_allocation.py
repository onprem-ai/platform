"""What each GPU has promised, what it holds, and what is left: the VRAM ledger.

Every replica books VRAM on each of its GPUs when it is deployed (its GPU assignment
row's ``vram_allocated_bytes``, the deploy profile's
``hardware.gpu.memory_bytes_per_device``). The booking is a record; what the replica's
processes use is a measurement the inference node reports. Planning reads both:

    free VRAM = total VRAM
              - the sum over the GPU's replicas of max(allocated VRAM, used VRAM)
              - VRAM used by other programs

The booking protects the headroom a replica will claim under load; the measurement
protects against what is really held -- a replica using more than it booked, and memory
programs outside the platform hold. The larger of the two is taken per replica, never
once for the whole GPU: a replica idle far below its booking grows back to it, while its
neighbour's excess use is held now.

The booking is enforced by the engine's own memory flag in the deployment plan, never
by the GPU: ``engine_gpu_memory_fraction`` reads that flag, so a deploy can say when a
profile's engine is not held to its booking at all, or is held to another amount.

The booking (``memory_bytes_per_device``, the hardware booking) and the engine booking
(``runtime.engine_memory_booking_bytes_per_device``) are stated in bytes; the flag is
never read as an amount. The flag is held to the engine booking, which is below the
hardware booking because engines take more than they are told under load. A flag is a
fraction, and SGLang's ``--mem-fraction-static`` is a fraction of the memory free when
the engine starts, so it means a different amount on every GPU another replica shares
(docs/architecture/gpu-memory-allocation.md).
"""

import math
import uuid
from collections.abc import Collection, Iterable
from typing import TYPE_CHECKING, Any

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.ai_deploy_compose import ComposeProfileDocument, ComposeService
from control_plane.engine_memory_settings import (
    EngineMemorySetting,
    memory_settings,
    replace_memory_settings,
)
from control_plane.hardware_inventory import (
    ComputeDeviceKind,
    gpu_uuid_of,
    node_hardware_inventory_from_storage,
)
from control_plane.models import (
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    InferenceNodeRow,
)
from control_plane.observed_progress import (
    InferenceNodeObservedProgressCache,
    InferenceServiceReplicaProgressSnapshot,
)

if TYPE_CHECKING:
    # Imported for its type only: the catalog module imports the models this one does.
    from control_plane.hardware_catalog import HardwareCatalog

_STRICT = ConfigDict(extra="forbid", strict=True)

GIB = 1 << 30

#: How far the engine's memory flag, applied to a GPU's capacity, may fall from the
#: booking before the checker says so, as a share of that GPU's capacity. The flag is a
#: fraction written to two decimals, so rounding alone misses by up to half a hundredth
#: of the GPU; one hundredth covers it on every size, from a MIG slice to an H200, and
#: more is a profile whose booking and engine disagree.
ENGINE_MEMORY_TOLERANCE_SHARE = 0.01


def engine_memory_tolerance_bytes(total_vram_bytes: int) -> int:
    """How far the engine's memory flag may miss the booking on a GPU of
    ``total_vram_bytes`` (``ENGINE_MEMORY_TOLERANCE_SHARE`` of it)."""
    return int(total_vram_bytes * ENGINE_MEMORY_TOLERANCE_SHARE)

#: Where a service tells its engine a share of GPU memory is ``engine_memory_settings``:
#: one scanner finds a setting for the checker and replaces it for the deploy.
#: PyTorch's caching allocator option ``per_process_memory_fraction`` (PyTorch 2.10 or
#: later) caps what the process allocates on each GPU, as a share of the GPU's memory:
#: the engines built directly on PyTorch (diffusers pipelines) are held to a share so.


def gib_words(size_bytes: int) -> str:
    """A VRAM size as an operator reads it: ``84 GiB``, ``81.3 GiB``."""
    in_gib = round(size_bytes / GIB, 1)
    return f"{int(in_gib)} GiB" if in_gib.is_integer() else f"{in_gib} GiB"


def _service_uses_gpus(service: ComposeService) -> bool:
    reservations = (
        service.deploy.resources.reservations
        if service.deploy is not None
        and service.deploy.resources is not None
        and service.deploy.resources.reservations is not None
        else None
    )
    return reservations is not None and bool(reservations.devices)


def _service_mapping(service: ComposeService) -> dict[str, Any]:
    return service.model_dump(include={"entrypoint", "command", "environment"}, exclude_none=True)


def _service_memory_fraction(service: ComposeService) -> float | None:
    """The memory share one service's engine is given: the last setting's, as an
    engine's parser takes the last of a repeated flag. None when it sets none, or when
    the last one is computed when the engine starts (a variable, an expression)."""
    settings = memory_settings(_service_mapping(service))
    return settings[-1].share if settings else None


def gpu_services_without_memory_limit(compose_profile: ComposeProfileDocument) -> list[str]:
    """The names of the GPU-using services that set no memory flag the platform knows,
    in compose order: each may take any amount of its replica's GPUs."""
    return [
        name
        for name, service in compose_profile.services.items()
        if _service_uses_gpus(service) and not memory_settings(_service_mapping(service))
    ]


def engine_gpu_memory_fraction(compose_profile: ComposeProfileDocument) -> float | None:
    """The share of each GPU's memory the profile's engines are held to, or None.

    The flag as written, for comparing it with ``memory_bytes_per_device``; never the
    amount a replica takes. Applied to a GPU's capacity, it is that amount only on an
    empty GPU: SGLang takes its fraction of the memory free at its start.

    Every GPU-using service of a replica shares the replica's GPUs, so the shares of
    several such services add up. None when any GPU-using service sets no memory flag
    the platform knows: one service held to nothing holds the replica to nothing, however
    its neighbours are held.
    """
    fractions = [
        _service_memory_fraction(service)
        for service in compose_profile.services.values()
        if _service_uses_gpus(service)
    ]
    if not fractions or any(fraction is None for fraction in fractions):
        return None
    return sum(fraction for fraction in fractions if fraction is not None)


def unlimited_gpu_memory_subject(
    compose_profile: ComposeProfileDocument, owner: str | None
) -> str | None:
    """Who in a profile sets no GPU memory limit, as the subject of an operator sentence;
    None when every GPU-using service sets one.

    ``owner`` names the replica (``replica 2 on gpu-node-1``); None speaks of the model.
    A profile with one GPU-using service speaks of its engine; one with several names the
    containers that set none, because the others do.
    """
    unlimited = gpu_services_without_memory_limit(compose_profile)
    if not unlimited:
        return None
    gpu_services = [
        name for name, service in compose_profile.services.items() if _service_uses_gpus(service)
    ]
    if len(gpu_services) == 1:
        return "This model's engine" if owner is None else f"The engine of {owner}"
    containers = (
        f"the {unlimited[0]} container"
        if len(unlimited) == 1
        else "the " + ", ".join(unlimited[:-1]) + f" and {unlimited[-1]} containers"
    )
    return (
        f"In this model, {containers}" if owner is None else f"In {owner}, {containers}"
    )


# -- the share the deploy writes ----------------------------------------------------------

#: How many decimals the written share has: a ten-thousandth of a 96 GiB GPU is under
#: 10 MiB.
_WRITTEN_SHARE_DECIMALS = 4


def _gpu_service_mappings(compose: dict[str, Any]) -> list[dict[str, Any]]:
    return [
        service
        for service in (compose.get("services") or {}).values()
        if (((service or {}).get("deploy") or {}).get("resources") or {}).get(
            "reservations", {}
        ).get("devices")
    ]


def _the_one_engines_settings(compose: dict[str, Any]) -> list[EngineMemorySetting]:
    """The memory settings of the compose file's one GPU-using service, or none: with
    several GPU-using services, how the booking divides between them is the profile
    author's."""
    gpu_services = _gpu_service_mappings(compose)
    return memory_settings(gpu_services[0]) if len(gpu_services) == 1 else []


def written_engine_memory_shares(compose: dict[str, Any]) -> list[float]:
    """The numbers the memory settings the deploy replaces spell, in order; empty when
    the deploy writes none, or when any of them is computed (a variable, an expression),
    which no number compares to."""
    if not deploy_writes_engine_memory_share(compose):
        return []
    shares = [setting.share for setting in _the_one_engines_settings(compose)]
    if any(share is None for share in shares):
        return []
    return [share for share in shares if share is not None]


def deploy_writes_engine_memory_share(compose: dict[str, Any]) -> bool:
    """Whether rendering a plan writes this compose file's engine memory share from the
    engine booking (``write_engine_memory_share``): for the one GPU-using service whose
    settings are each a share of the GPU's whole memory (vLLM's, PyTorch's) and each
    replaceable. SGLang's share is of the memory free when the engine starts, which only
    the inference node knows then."""
    settings = _the_one_engines_settings(compose)
    return bool(settings) and all(
        setting.engine != "sglang" and setting.writable for setting in settings
    )


def written_engine_memory_settings(compose: dict[str, Any]) -> list[str]:
    """The settings the deploy replaces in this compose file, as the profile's author
    would search for them, each once; empty when the deploy writes none."""
    if not deploy_writes_engine_memory_share(compose):
        return []
    return list(dict.fromkeys(setting.spelling for setting in _the_one_engines_settings(compose)))


def unwritable_engine_memory_settings(compose: dict[str, Any]) -> list[str]:
    """The settings of a vLLM or PyTorch engine whose value is an expression the deploy
    cannot replace (``gpu_memory_utilization=float(...)`` in Python code): the share
    then stays as the profile computes it, and the booking does not hold the engine."""
    settings = _the_one_engines_settings(compose)
    if any(setting.engine == "sglang" for setting in settings):
        return []
    return list(
        dict.fromkeys(setting.spelling for setting in settings if not setting.writable)
    )


def engine_memory_share(engine_booking_bytes: int, total_vram_bytes: int) -> float:
    """The share of a GPU of ``total_vram_bytes`` that tells an engine ``engine_booking_
    bytes``, rounded down, so the engine is never told more than its booking."""
    scale = 10**_WRITTEN_SHARE_DECIMALS
    return math.floor(engine_booking_bytes / total_vram_bytes * scale) / scale


def write_engine_memory_share(compose: dict[str, Any], share: float) -> bool:
    """Write ``share`` into every memory setting of the compose file's one GPU-using
    service, in place, replacing only each value; False, changing nothing, when the
    deploy does not write this file's share (``deploy_writes_engine_memory_share``)."""
    if not deploy_writes_engine_memory_share(compose):
        return False
    (service,) = _gpu_service_mappings(compose)
    replace_memory_settings(
        service, memory_settings(service), f"{share:.{_WRITTEN_SHARE_DECIMALS}f}"
    )
    return True


class ReplicaVramBooking(BaseModel):
    """One replica's booking on one GPU, beside what it is measured using there."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_service_id: str
    vram_allocated_bytes: int
    # None when the inference node has not measured it (not running yet, or the node
    # could not attribute per-process memory).
    vram_used_bytes: int | None


class GpuVramLedgerEntry(BaseModel):
    """One GPU's VRAM: its total, its bookings, what is measured, and what is free."""

    model_config = _STRICT

    gpu_uuid: str
    # From the inference node's hardware inventory; None when it reported none.
    total_vram_bytes: int | None
    # The sum of every replica's booking on this GPU.
    vram_allocated_bytes: int
    # The sum of the measured use of the replicas on it; None when none is measured.
    vram_used_by_replicas_bytes: int | None
    # Memory programs outside the platform's replicas hold; None when not measured.
    vram_used_by_other_programs_bytes: int | None
    # What planning may still place here; None when the total is unknown. Negative when
    # the GPU holds or has promised more than it has.
    free_vram_bytes: int | None
    replica_bookings: list[ReplicaVramBooking]
    # The hardware catalog's product this GPU is, by the name its driver reports;
    # None when no product lists that name.
    hardware_product_id: str | None = None
    # Why the GPU's reported memory disagrees with its catalog product's, in operator
    # words; None when they agree, or when the GPU is an unknown product. A catalog
    # entry that is wrong, or a product that needs splitting, shows here.
    hardware_product_memory_mismatch: str | None = None
    # Why the GPU's reported NVIDIA CUDA compute capability disagrees with its catalog
    # product's, in operator words; None when they agree, the product states none, or
    # the GPU is an unknown product.
    hardware_product_nvidia_cuda_compute_capability_mismatch: str | None = None


def hardware_product_nvidia_cuda_compute_capability_mismatch(
    gpu_uuid: str,
    reported: str | None,
    product_display_name: str,
    product_capabilities: tuple[str, ...] | None,
) -> str | None:
    """Why a GPU's reported CUDA compute capability is not one its catalog product lists,
    or None.

    A compute capability names an architecture, not a version, so it is compared as the
    driver prints it ("12.0"), for equality: never "this or higher". A value the product
    does not list is a disagreement, stated as reported.
    """
    if reported is None or product_capabilities is None:
        return None
    if reported in product_capabilities:
        return None
    listed = ", ".join(product_capabilities)
    return (
        f"GPU {gpu_uuid} reports CUDA compute capability {reported}, but the hardware "
        f"catalog lists {listed} for a {product_display_name}. Send this to support so the "
        "catalog can be corrected."
    )


def hardware_product_memory_mismatch(
    gpu_uuid: str,
    reported_memory_bytes: int | None,
    product_display_name: str,
    product_memory_bytes: int,
) -> str | None:
    """Why a GPU's reported memory is not its catalog product's, or None when it is.

    Exact equality: the catalog states the memory the driver reports, byte for byte.
    """
    if reported_memory_bytes is None or reported_memory_bytes == product_memory_bytes:
        return None
    return (
        f"GPU {gpu_uuid} reports {gib_words(reported_memory_bytes)} of memory, but the "
        f"hardware catalog says a {product_display_name} has "
        f"{gib_words(product_memory_bytes)}. Planning uses the reported size; send this to "
        "support so the catalog can be corrected."
    )


def held_bytes(allocated_bytes: int | None, used_bytes: int | None) -> int:
    """What one replica takes of a memory in a ledger (a GPU's VRAM, a node's RAM): the
    larger of its booking and its measured use, 0 when it has neither. The booking
    protects the headroom it grows into, the measurement what it holds above it."""
    return max(allocated_bytes or 0, used_bytes or 0)


def free_bytes(total_bytes: int | None, held: Iterable[int]) -> int | None:
    """What a ledger's memory has left: its total minus everything held of it; None when
    the total is unknown. Negative when more is held or promised than there is."""
    return None if total_bytes is None else total_bytes - sum(held)


def vram_drafted_by_leaving_replicas(
    ledgers: dict[uuid.UUID, dict[str, GpuVramLedgerEntry]],
    leaving_inference_service_replica_ids: Collection[str],
) -> dict[uuid.UUID, dict[str, int]]:
    """What the replicas leaving in a request give back of each GPU, as the request's
    drafted VRAM by node and GPU: each counts minus what it holds there (``held_bytes``),
    so the request's own replicas book against what is left after they go."""
    drafted: dict[uuid.UUID, dict[str, int]] = {}
    for inference_node_id, ledger in ledgers.items():
        for gpu_uuid, entry in ledger.items():
            for booking in entry.replica_bookings:
                if booking.inference_service_replica_id in leaving_inference_service_replica_ids:
                    freed = drafted.setdefault(inference_node_id, {})
                    freed[gpu_uuid] = freed.get(gpu_uuid, 0) - held_bytes(
                        booking.vram_allocated_bytes, booking.vram_used_bytes
                    )
    return drafted


class _GpuAssignment(BaseModel):
    model_config = _STRICT

    inference_service_replica_id: str
    inference_service_id: str
    inference_node_id: uuid.UUID
    gpu_uuid: str
    vram_allocated_bytes: int


def gpu_vram_ledger(
    *,
    gpu_uuids: Iterable[str],
    total_vram_bytes_by_gpu_uuid: dict[str, int | None],
    assignments: Iterable[_GpuAssignment],
    replica_progress_by_id: dict[str, InferenceServiceReplicaProgressSnapshot],
    telemetry_used_vram_bytes_by_gpu_uuid: dict[str, int],
) -> dict[str, GpuVramLedgerEntry]:
    """One inference node's ledger, from its records and its measurements.

    Memory used by other programs is the node's own figure when a replica on the GPU
    carries one (the node subtracts what it attributed to its replicas from what the GPU
    reports). A GPU no replica is booked on takes its whole measured use from telemetry:
    nothing on it is the platform's. A GPU with bookings but no such figure counts none,
    because its telemetry would count the replicas' own use a second time.
    """
    bookings_by_gpu_uuid: dict[str, list[ReplicaVramBooking]] = {}
    other_programs_by_gpu_uuid: dict[str, int] = {}
    for assignment in assignments:
        progress = replica_progress_by_id.get(assignment.inference_service_replica_id)
        measurement = (
            progress.gpu_measurements_by_uuid.get(assignment.gpu_uuid)
            if progress is not None
            else None
        )
        used = (
            measurement.vram_used_bytes
            if measurement is not None and measurement.vram_used_bytes > 0
            else None
        )
        if measurement is not None and measurement.vram_used_by_other_processes_bytes > 0:
            other_programs_by_gpu_uuid[assignment.gpu_uuid] = (
                measurement.vram_used_by_other_processes_bytes
            )
        bookings_by_gpu_uuid.setdefault(assignment.gpu_uuid, []).append(
            ReplicaVramBooking(
                inference_service_replica_id=assignment.inference_service_replica_id,
                inference_service_id=assignment.inference_service_id,
                vram_allocated_bytes=assignment.vram_allocated_bytes,
                vram_used_bytes=used,
            )
        )
    ledger: dict[str, GpuVramLedgerEntry] = {}
    for gpu_uuid in dict.fromkeys([*gpu_uuids, *bookings_by_gpu_uuid]):
        bookings = sorted(
            bookings_by_gpu_uuid.get(gpu_uuid, []),
            key=lambda booking: booking.inference_service_replica_id,
        )
        measured = [booking.vram_used_bytes for booking in bookings if booking.vram_used_bytes is not None]
        other_programs = other_programs_by_gpu_uuid.get(gpu_uuid)
        if other_programs is None and not bookings:
            other_programs = telemetry_used_vram_bytes_by_gpu_uuid.get(gpu_uuid)
        total = total_vram_bytes_by_gpu_uuid.get(gpu_uuid)
        ledger[gpu_uuid] = GpuVramLedgerEntry(
            gpu_uuid=gpu_uuid,
            total_vram_bytes=total,
            vram_allocated_bytes=sum(booking.vram_allocated_bytes for booking in bookings),
            vram_used_by_replicas_bytes=sum(measured) if measured else None,
            vram_used_by_other_programs_bytes=other_programs,
            free_vram_bytes=free_bytes(
                total,
                [
                    *(
                        held_bytes(booking.vram_allocated_bytes, booking.vram_used_bytes)
                        for booking in bookings
                    ),
                    other_programs or 0,
                ],
            ),
            replica_bookings=bookings,
        )
    return ledger


def total_vram_bytes_by_gpu_uuid(inference_node: InferenceNodeRow) -> dict[str, int | None]:
    """Every GPU the node's hardware inventory reports, with its memory capacity."""
    if inference_node.hardware_inventory is None:
        return {}
    inventory = node_hardware_inventory_from_storage(inference_node.hardware_inventory)
    return {
        gpu_uuid_of(device): (device.memory.capacity_bytes if device.memory is not None else None)
        for device in inventory.compute_devices
        if device.kind == ComputeDeviceKind.GPU
    }


def engine_usable_vram_bytes_by_gpu_uuid(inference_node: InferenceNodeRow) -> dict[str, int | None]:
    """Every GPU the node reports, with the memory an engine's share of it is taken of:
    its capacity minus what the driver reserves for itself, the total CUDA reports to
    the engine. A GPU whose reserved part the node did not report keeps its capacity: the
    share is then a little smaller than the booking (by the reserved part's share), never
    larger."""
    if inference_node.hardware_inventory is None:
        return {}
    inventory = node_hardware_inventory_from_storage(inference_node.hardware_inventory)
    usable: dict[str, int | None] = {}
    for device in inventory.compute_devices:
        if device.kind != ComputeDeviceKind.GPU:
            continue
        memory = device.memory
        if memory is None or memory.capacity_bytes is None:
            usable[gpu_uuid_of(device)] = None
            continue
        reserved = memory.driver_reserved_bytes or 0
        usable[gpu_uuid_of(device)] = (
            memory.capacity_bytes - reserved if reserved < memory.capacity_bytes else memory.capacity_bytes
        )
    return usable


async def read_gpu_vram_ledgers(
    database_session: AsyncSession,
    inference_nodes: list[InferenceNodeRow],
    observed_progress_cache: InferenceNodeObservedProgressCache | None,
    latest_telemetry: list[dict[str, Any]],
    hardware_catalog: "HardwareCatalog | None" = None,
) -> dict[uuid.UUID, dict[str, GpuVramLedgerEntry]]:
    """The ledger of every GPU of every named inference node.

    ``latest_telemetry`` is every node's newest telemetry sample, read once per request
    (``read_latest_telemetry``) and shared with the host RAM ledger. Without a progress
    cache or any telemetry (a control-plane backend instance running without Redis, a
    test), the measurements are unknown and planning rests on the bookings alone.
    """
    inference_node_ids = [node.inference_node_id for node in inference_nodes]
    if not inference_node_ids:
        return {}
    assignments = [
        _GpuAssignment(
            inference_service_replica_id=row.inference_service_replica_id,
            inference_service_id=row.inference_service_id,
            inference_node_id=row.inference_node_id,
            gpu_uuid=row.gpu_uuid,
            vram_allocated_bytes=row.vram_allocated_bytes,
        )
        for row in (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaGpuAssignmentRow).where(
                    DesiredInferenceServiceReplicaGpuAssignmentRow.inference_node_id.in_(
                        inference_node_ids
                    )
                )
            )
        ).all()
    ]
    progress_by_inference_node_id: dict[
        uuid.UUID, dict[str, InferenceServiceReplicaProgressSnapshot]
    ] = {}
    if observed_progress_cache is not None:
        progress_by_inference_node_id = await observed_progress_cache.read_replica_progress(
            sorted(inference_node_ids)
        )
    telemetry_used_by_node: dict[str, dict[str, int]] = {
        str(telemetry["inference_node_id"]): {
            str(gpu_device["gpu_uuid"]): int(gpu_device["vram_used_bytes"])
            for gpu_device in telemetry.get("gpu_devices", [])
        }
        for telemetry in latest_telemetry
    }
    ledgers: dict[uuid.UUID, dict[str, GpuVramLedgerEntry]] = {}
    for inference_node in inference_nodes:
        inference_node_id = inference_node.inference_node_id
        totals = total_vram_bytes_by_gpu_uuid(inference_node)
        ledgers[inference_node_id] = gpu_vram_ledger(
            gpu_uuids=totals,
            total_vram_bytes_by_gpu_uuid=totals,
            assignments=[
                assignment
                for assignment in assignments
                if assignment.inference_node_id == inference_node_id
            ],
            replica_progress_by_id=progress_by_inference_node_id.get(inference_node_id, {}),
            telemetry_used_vram_bytes_by_gpu_uuid=telemetry_used_by_node.get(
                str(inference_node_id), {}
            ),
        )
        if hardware_catalog is not None:
            _add_hardware_products(ledgers[inference_node_id], inference_node, hardware_catalog)
    return ledgers


def _add_hardware_products(
    ledger: dict[str, GpuVramLedgerEntry],
    inference_node: InferenceNodeRow,
    hardware_catalog: "HardwareCatalog",
) -> None:
    """Each GPU's catalog product, by its driver's name, and whether its reported memory
    and CUDA compute capability agree with the product's."""
    if inference_node.hardware_inventory is None:
        return
    inventory = node_hardware_inventory_from_storage(inference_node.hardware_inventory)
    for device in inventory.compute_devices:
        if device.kind != ComputeDeviceKind.GPU:
            continue
        gpu_uuid = gpu_uuid_of(device)
        entry = ledger.get(gpu_uuid)
        product = hardware_catalog.resolve(device.display_name)
        if entry is None or product is None:
            continue
        ledger[gpu_uuid] = entry.model_copy(
            update={
                "hardware_product_id": product.hardware_product_id,
                "hardware_product_memory_mismatch": hardware_product_memory_mismatch(
                    gpu_uuid,
                    entry.total_vram_bytes,
                    product.display_name,
                    product.memory_bytes,
                ),
                "hardware_product_nvidia_cuda_compute_capability_mismatch": (
                    hardware_product_nvidia_cuda_compute_capability_mismatch(
                        gpu_uuid,
                        device.compute_capability,
                        product.display_name,
                        product.nvidia.cuda_compute_capabilities if product.nvidia else None,
                    )
                ),
            }
        )


__all__ = [
    "ENGINE_MEMORY_TOLERANCE_SHARE",
    "GIB",
    "GpuVramLedgerEntry",
    "ReplicaVramBooking",
    "deploy_writes_engine_memory_share",
    "engine_usable_vram_bytes_by_gpu_uuid",
    "engine_gpu_memory_fraction",
    "engine_memory_share",
    "gib_words",
    "gpu_services_without_memory_limit",
    "free_bytes",
    "gpu_vram_ledger",
    "held_bytes",
    "read_gpu_vram_ledgers",
    "total_vram_bytes_by_gpu_uuid",
    "unlimited_gpu_memory_subject",
    "engine_memory_tolerance_bytes",
    "unwritable_engine_memory_settings",
    "vram_drafted_by_leaving_replicas",
    "write_engine_memory_share",
    "written_engine_memory_settings",
]
