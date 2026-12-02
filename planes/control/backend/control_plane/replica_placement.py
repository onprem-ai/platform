"""Where the replicas of one inference service go, and what about each deserves a warning.

A replica is one inference node and its GPUs. The operator builds the list, one by one
or by asking for a number of replicas placed automatically; the deploy writes it. Both
judge each entry by the one set of rules here, so what the deploy page shows before
the deploy is what the deploy says after it.

The rules (``docs/architecture/gpu-memory-allocation.md``):

- Every GPU choice is advice, never a refusal: a GPU of another product than the deploy
  profile is qualified on, another GPU count, a GPU without enough free VRAM for the
  booking, a GPU or node below the profile's minimums, an engine not held to its
  booking -- each is a warning naming the replica.
- One rule refuses: a GPU runs at most one replica of a service.
- A GPU is **eligible** for a replica when it is of the profile's product, meets the
  profile's minimums, has free VRAM of at least the booking, and runs no replica of this
  service -- counting the entries already in the list. Automatic placement uses only
  eligible GPUs, so it never makes a warning of its own.
- A node whose host RAM does not hold the replica's booking, or whose RAM is below the
  profile's container memory limit, is a warning naming the replica; automatic placement
  does not look at host RAM (docs/architecture/host-ram-allocation.md).
- Automatic placement spreads replicas across as many inference nodes as possible, and
  within a node takes GPUs with nothing allocated first.
"""

import uuid

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.ai_deploy_compose import ComposeProfileDocument
from control_plane.ai_deploy_profiles import dotted_version_is_below, dotted_version_numbers
from control_plane.catalog import LoadedAiDeployProfile
from control_plane.gpu_memory_allocation import (
    GpuVramLedgerEntry,
    gib_words,
    unlimited_gpu_memory_subject,
)
from control_plane.host_ram_allocation import (
    HostRamLedger,
    host_ram_warnings,
    profile_host_ram_allocated_bytes,
    profile_largest_container_memory_limit_bytes,
)
from control_plane.hardware_inventory import (
    ComputeDeviceKind,
    gpu_uuid_of,
    node_hardware_inventory_from_storage,
)
from control_plane.hardware_catalog import HardwareCatalog
from control_plane.models import InferenceNodeGpuRow, InferenceNodeRow
from control_plane.replica_reasons import (
    CUDA_VERSION_TOO_OLD,
    CUDA_VERSION_UNREPORTED,
    GPU_PRODUCT_MISMATCH,
    GPU_PRODUCT_UNKNOWN,
    GPU_VRAM_INSUFFICIENT,
    GPU_VRAM_SIZE_UNREPORTED,
    NVIDIA_DRIVER_TOO_OLD,
    NVIDIA_DRIVER_UNREPORTED,
    ReplicaWarning,
    placement_warning,
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class InferenceNodeGpu(BaseModel):
    """One GPU an inference node's hardware inventory reports, resolved to its product."""

    model_config = _STRICT

    gpu_uuid: str
    # The name the GPU's driver reports, exactly; None when the node reports none.
    display_name: str | None
    # The hardware catalog's product whose driver names list ``display_name``; None
    # when no product does, and the GPU is an unknown product.
    hardware_product_id: str | None
    # The GPU's memory as the node reports it; None when it reports none.
    memory_bytes: int | None
    # The GPU's CUDA compute capability as the node's latest inventory states it.
    compute_capability: str | None


def inference_node_gpus(
    inference_node: InferenceNodeRow, hardware_catalog: HardwareCatalog
) -> list[InferenceNodeGpu]:
    """Every GPU the node's hardware inventory reports, in the inventory's order, each
    resolved to its product by the name its driver reports."""
    if inference_node.hardware_inventory is None:
        return []
    inventory = node_hardware_inventory_from_storage(inference_node.hardware_inventory)
    gpus: list[InferenceNodeGpu] = []
    for device in inventory.compute_devices:
        if device.kind != ComputeDeviceKind.GPU:
            continue
        product = hardware_catalog.resolve(device.display_name)
        gpus.append(
            InferenceNodeGpu(
                gpu_uuid=gpu_uuid_of(device),
                display_name=device.display_name,
                hardware_product_id=None if product is None else product.hardware_product_id,
                memory_bytes=device.memory.capacity_bytes if device.memory is not None else None,
                compute_capability=device.compute_capability,
            )
        )
    return gpus


def replica_label(position: int, inference_node: InferenceNodeRow) -> str:
    """How a deploy names one of its replicas to the operator: its place in the list
    they built, and the inference node it runs on."""
    return f"replica {position + 1} on {inference_node.display_name}"


def gpu_hardware_product_matches(qualified_product: str, gpu: InferenceNodeGpu) -> bool | None:
    """Whether a GPU is the product a profile is qualified on, by exact equality of the
    product ids; None when the GPU resolves to no catalog product."""
    if gpu.hardware_product_id is None:
        return None
    return gpu.hardware_product_id == qualified_product


def _below_minimum_or_unreadable(reported: str, minimum: str) -> bool | None:
    """Whether a reported version is below the profile's minimum; None when the reported
    spelling is not a version of numbers and cannot be compared at all."""
    reported_numbers = dotted_version_numbers(reported)
    minimum_numbers = dotted_version_numbers(minimum)
    if reported_numbers is None or minimum_numbers is None:
        return None
    return dotted_version_is_below(reported_numbers, minimum_numbers)


async def compute_capability_by_gpu_uuid(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> dict[str, str | None]:
    """Each GPU's compute capability as the node's latest inventory stored it."""
    return {
        row.gpu_uuid: row.compute_capability
        for row in await database_session.scalars(
            select(InferenceNodeGpuRow).where(
                InferenceNodeGpuRow.inference_node_id == inference_node_id
            )
        )
    }


def gpu_product_warnings(
    gpus: list[InferenceNodeGpu],
    loaded: LoadedAiDeployProfile,
    inference_node: InferenceNodeRow,
    where: str,
) -> list[ReplicaWarning]:
    """A warning for every GPU of another product than the deploy profile is qualified on.
    A mismatch is advice, never a refusal: the operator may know the model runs there."""
    gpu = loaded.document.hardware.gpu
    if gpu is None:
        return []
    qualified_product: str = gpu.product
    node_name = inference_node.display_name
    warnings: list[ReplicaWarning] = []
    for selected in gpus:
        matches = gpu_hardware_product_matches(qualified_product, selected)
        if matches is None:
            reported = (
                "reported without a name"
                if selected.display_name is None
                else f"reported as {selected.display_name!r}, not in the hardware catalog"
            )
            warnings.append(
                placement_warning(
                    GPU_PRODUCT_UNKNOWN,
                    f"GPU {selected.gpu_uuid} on {node_name}: unknown GPU model.\n"
                    f"Cause: {reported}; {where} is qualified on {qualified_product} GPUs\n"
                    f"Fix:   1. Select {qualified_product} GPUs.\n"
                    "       2. Or deploy here, and undeploy if the service fails to start.",
                )
            )
        elif not matches:
            warnings.append(
                placement_warning(
                    GPU_PRODUCT_MISMATCH,
                    f"GPU {selected.gpu_uuid} on {node_name} is a "
                    f"{selected.hardware_product_id}, not a {qualified_product}.\n"
                    f"Cause: {where} is qualified on {qualified_product} GPUs; the service "
                    "may fail to start or run slower\n"
                    f"Fix:   1. Select {qualified_product} GPUs.\n"
                    "       2. Or choose a deploy profile qualified on "
                    f"{selected.hardware_product_id}.",
                )
            )
    return warnings


def gpu_attribute_warnings(
    gpus: list[InferenceNodeGpu],
    loaded: LoadedAiDeployProfile,
    inference_node: InferenceNodeRow,
    compute_capabilities: dict[str, str | None],
    where: str,
) -> list[ReplicaWarning]:
    """A warning for every minimum version the deploy profile asks of the inference node
    that the node misses, or did not report: its NVIDIA driver and CUDA versions.

    Versions compare number by number ("12.0" is above "9.0"). A miss is advice, never a
    refusal, exactly as a product mismatch is. A GPU's compute capability is not checked
    here: it is a fact of the GPU's product, named by ``hardware.gpu.product`` and
    compared with what each GPU reports on the Servers page.
    """
    gpu = loaded.document.hardware.gpu
    if gpu is None or not gpus:
        return []
    node_name = inference_node.display_name
    warnings: list[ReplicaWarning] = []
    for minimum, reported, subject, codes, next_step in (
        (
            gpu.min_driver_version,
            inference_node.nvidia_driver_version,
            "NVIDIA driver",
            (NVIDIA_DRIVER_TOO_OLD, NVIDIA_DRIVER_UNREPORTED),
            "Update the NVIDIA driver on {node} to {minimum} or later.",
        ),
        (
            gpu.min_cuda_version,
            inference_node.nvidia_cuda_version,
            "CUDA version",
            (CUDA_VERSION_TOO_OLD, CUDA_VERSION_UNREPORTED),
            "Update the NVIDIA driver on {node} to one that supports CUDA {minimum}.",
        ),
    ):
        if minimum is None:
            continue
        below = None if reported is None else _below_minimum_or_unreadable(reported, minimum)
        remedy = next_step.format(node=node_name, minimum=minimum)
        too_old_code, unreported_code = codes
        if below is None:
            what = (
                "not reported"
                if reported is None
                else f"reported as {reported!r}, not a version number"
            )
            warnings.append(
                placement_warning(
                    unreported_code,
                    f"{subject} on {node_name} is unknown.\n"
                    f"Cause: {what}; {where} needs {minimum} or later\n"
                    f"Fix:   1. {remedy}\n"
                    "       2. Or deploy on another inference node.",
                )
            )
        elif below:
            warnings.append(
                placement_warning(
                    too_old_code,
                    f"{subject} on {node_name} is too old.\n"
                    f"Cause: {reported} reported; {where} needs {minimum} or later; the "
                    "service may fail to start\n"
                    f"Fix:   1. {remedy}\n"
                    "       2. Or deploy on another inference node.",
                )
            )
    return warnings


def vram_warnings(
    label: str,
    inference_node: InferenceNodeRow,
    gpu_uuids: list[str],
    vram_allocated_bytes: int,
    ledger: dict[str, GpuVramLedgerEntry],
    drafted_vram_bytes_by_gpu_uuid: dict[str, int],
) -> list[ReplicaWarning]:
    """A warning for every GPU of this replica without enough free VRAM for its booking.

    Free VRAM already counts the replicas earlier in the same list
    (``drafted_vram_bytes_by_gpu_uuid``) at their bookings.
    """
    if vram_allocated_bytes <= 0:
        return []
    node_name = inference_node.display_name
    warnings: list[ReplicaWarning] = []
    for gpu_uuid in gpu_uuids:
        entry = ledger.get(gpu_uuid)
        if entry is None or entry.free_vram_bytes is None:
            warnings.append(
                placement_warning(
                    GPU_VRAM_SIZE_UNREPORTED,
                    f"GPU {gpu_uuid} on {node_name}: VRAM size unknown.\n"
                    f"Cause: the node did not report it; the {gib_words(vram_allocated_bytes)} "
                    f"{label} books could not be checked\n"
                    "Fix:   1. Select GPUs the node reports in full.\n"
                    "       2. Or deploy here, and undeploy if the replica runs out of memory.",
                )
            )
            continue
        drafted = drafted_vram_bytes_by_gpu_uuid.get(gpu_uuid, 0)
        free = entry.free_vram_bytes - drafted
        if free >= vram_allocated_bytes:
            continue
        held = []
        if entry.vram_allocated_bytes + drafted > 0:
            held.append(
                f"{gib_words(entry.vram_allocated_bytes + drafted)} allocated to other replicas"
            )
        if entry.vram_used_by_other_programs_bytes:
            held.append(
                f"{gib_words(entry.vram_used_by_other_programs_bytes)} used by other programs"
            )
        held_words = ", ".join(held) if held else "memory in use"
        warnings.append(
            placement_warning(
                GPU_VRAM_INSUFFICIENT,
                f"GPU {gpu_uuid} on {node_name}: not enough VRAM for {label}.\n"
                f"Cause: {gib_words(max(free, 0))} free of {gib_words(entry.total_vram_bytes or 0)}, "
                f"needs {gib_words(vram_allocated_bytes)}\n"
                f"       {held_words}\n"
                "       the replicas on this GPU may run out of memory\n"
                "Fix:   1. Select another GPU for this replica.\n"
                "       2. Or undeploy a replica on this GPU (Servers).",
            )
        )
    return warnings


def unlimited_engine_memory_warning(
    compose_profile: ComposeProfileDocument, vram_allocated_bytes: int, label: str | None
) -> str | None:
    """The warning that something in a profile sets no GPU memory limit, or None.

    ``label`` names the replica; None says it once for the whole model (the deploy
    page's banner). The one sentence for both, so the two never drift apart.
    """
    if vram_allocated_bytes <= 0:
        return None
    subject = unlimited_gpu_memory_subject(compose_profile, label)
    if subject is None:
        return None
    owner = "its replicas" if label is None else "it"
    return (
        f"{subject} sets no GPU memory limit of its own, so {owner} may use more than "
        f"the {gib_words(vram_allocated_bytes)} allocated on each GPU and crowd out other "
        "replicas there. Deploy it on GPUs nothing else runs on to be safe."
    )


def replica_warnings(
    *,
    label: str,
    inference_node: InferenceNodeRow,
    gpus: list[InferenceNodeGpu],
    loaded: LoadedAiDeployProfile,
    compute_capabilities: dict[str, str | None],
    ledger: dict[str, GpuVramLedgerEntry],
    drafted_vram_bytes_by_gpu_uuid: dict[str, int],
    where: str,
    host_ram_ledger: HostRamLedger | None,
    drafted_host_ram_bytes: int,
) -> list[ReplicaWarning]:
    """Every warning about where one replica of the list lands, in the order an operator
    reads them: the GPUs themselves, then their free memory, then the node's host RAM.

    What the profile itself says about the replica's GPUs (their count, the memory its
    engine takes on them) is the deploy profile checker's, judged per replica by its
    replica rules; this judges only what the inference node reports now.
    """
    gpu_uuids = [gpu.gpu_uuid for gpu in gpus]
    booking = profile_vram_allocated_bytes(loaded)
    return [
        *gpu_product_warnings(gpus, loaded, inference_node, where),
        *gpu_attribute_warnings(gpus, loaded, inference_node, compute_capabilities, where),
        *vram_warnings(label, inference_node, gpu_uuids, booking, ledger, drafted_vram_bytes_by_gpu_uuid),
        *host_ram_warnings(
            label=label,
            inference_node=inference_node,
            host_ram_allocated_bytes=profile_host_ram_allocated_bytes(loaded),
            container_memory_limit_bytes=profile_largest_container_memory_limit_bytes(
                loaded.compose_profile
            ),
            ledger=host_ram_ledger,
            drafted_host_ram_bytes=drafted_host_ram_bytes,
        ),
    ]


def profile_vram_allocated_bytes(loaded: LoadedAiDeployProfile) -> int:
    """What one replica of the profile books on each of its GPUs; 0 without a GPU."""
    gpu = loaded.document.hardware.gpu
    return gpu.memory_bytes_per_device if gpu is not None else 0


def profile_gpu_count(loaded: LoadedAiDeployProfile) -> int:
    """How many GPUs one replica of the profile is qualified on; 0 without a GPU."""
    gpu = loaded.document.hardware.gpu
    return gpu.count if gpu is not None else 0


def gpu_ineligibility_reasons(
    gpu: InferenceNodeGpu,
    loaded: LoadedAiDeployProfile,
    inference_node: InferenceNodeRow,
    compute_capabilities: dict[str, str | None],
    ledger_entry: GpuVramLedgerEntry | None,
    drafted_vram_bytes: int,
    drafted_by_this_service: bool,
) -> list[str]:
    """Every reason automatic placement will not put a replica of this profile on this
    GPU, in operator words; empty when the GPU is eligible.

    A GPU that is not eligible can still be chosen by hand, with the matching warning.
    """
    reasons: list[str] = []
    if drafted_by_this_service:
        reasons.append("Already used by a replica in the Replicas list")
    profile_gpu = loaded.document.hardware.gpu
    if profile_gpu is not None:
        matches = gpu_hardware_product_matches(profile_gpu.product, gpu)
        if matches is None:
            reasons.append(
                "An unknown hardware product: the hardware catalog does not list "
                + ("a GPU without a name" if gpu.display_name is None else repr(gpu.display_name))
            )
        elif not matches:
            reasons.append(
                f"A {gpu.hardware_product_id}, not the {profile_gpu.product} this model is qualified on"
            )
        if gpu_attribute_warnings([gpu], loaded, inference_node, compute_capabilities, ""):
            reasons.append("Below this model's minimum GPU, driver or CUDA version")
    booking = profile_vram_allocated_bytes(loaded)
    if booking > 0:
        if ledger_entry is None or ledger_entry.free_vram_bytes is None:
            reasons.append("The inference node did not report this GPU's memory size")
        else:
            free = ledger_entry.free_vram_bytes - drafted_vram_bytes
            if free < booking:
                reasons.append(
                    f"{gib_words(max(free, 0))} free, this model allocates {gib_words(booking)}"
                )
    return reasons


__all__ = [
    "InferenceNodeGpu",
    "compute_capability_by_gpu_uuid",
    "gpu_ineligibility_reasons",
    "inference_node_gpus",
    "profile_gpu_count",
    "profile_vram_allocated_bytes",
    "replica_label",
    "replica_warnings",
    "unlimited_engine_memory_warning",
]
