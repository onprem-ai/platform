from typing import Any

import json
from datetime import datetime
from enum import StrEnum
from typing import Annotated

from pydantic import AfterValidator, BaseModel, ConfigDict, Field

from onprem_ai.platform.v1 import inference_management_pb2 as pb


def _not_missing_sentinel(value: str) -> str:
    if value.strip().lower() in {"", "unknown", "n/a"}:
        raise ValueError("missing values must be represented by None")
    return value


CanonicalId = Annotated[
    str,
    Field(pattern=r"^[a-z0-9]+(?:-[a-z0-9]+)*$"),
    AfterValidator(_not_missing_sentinel),
]
ObservedText = Annotated[str, AfterValidator(_not_missing_sentinel)]
NonNegativeInt = Annotated[int, Field(ge=0)]
NonNegativeFloat = Annotated[float, Field(ge=0)]


class HardwareInventoryModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)


class ComputeDeviceKind(StrEnum):
    GPU = "gpu"
    CPU = "cpu"
    NPU = "npu"
    HPU = "hpu"
    TPU = "tpu"
    OTHER = "other"


class MemoryModel(StrEnum):
    DEDICATED = "dedicated"
    UNIFIED = "unified"
    HOST = "host"


class AccessBackendStatus(StrEnum):
    AVAILABLE = "available"
    UNAVAILABLE = "unavailable"
    MISCONFIGURED = "misconfigured"


class IdentityConfidence(StrEnum):
    EXACT = "exact"
    MAPPED = "mapped"
    INFERRED = "inferred"


class EnvironmentType(StrEnum):
    PHYSICAL = "physical"
    VIRTUAL_MACHINE = "virtual-machine"
    CONTAINER = "container"


class IdentitySource(HardwareInventoryModel):
    provider: CanonicalId
    confidence: IdentityConfidence


class OperatingSystemIdentity(HardwareInventoryModel):
    id: CanonicalId | None
    name: ObservedText | None
    version: ObservedText | None
    build_id: ObservedText | None
    architecture: CanonicalId | None
    # Opaque diagnostic metadata; the control plane never parses this field.
    description: ObservedText | None
    kernel_name: ObservedText | None = None
    kernel_version: ObservedText | None = None
    libc_name: CanonicalId | None = None
    libc_version: ObservedText | None = None
    # The operating system installation's identity, a hardware-fingerprint
    # signal: survives a node reinstall, changes on an OS reinstall.
    machine_id: ObservedText | None = None


class SystemIdentity(HardwareInventoryModel):
    vendor: CanonicalId | None
    model: CanonicalId | None
    model_identifier: ObservedText | None
    display_name: ObservedText | None
    sku: ObservedText | None
    environment_type: EnvironmentType | None
    identity_source: IdentitySource | None
    vendor_display_name: ObservedText | None = None
    product_name: ObservedText | None = None
    product_version: ObservedText | None = None
    product_family: ObservedText | None = None
    # The DMI identity facts of the hardware fingerprint: they identify one
    # machine, not just its model. Root-only reads on Linux; absences without
    # the install-time grant.
    product_uuid: ObservedText | None = None
    serial: ObservedText | None = None
    chassis_serial: ObservedText | None = None


class BaseboardIdentity(HardwareInventoryModel):
    vendor: CanonicalId | None
    vendor_display_name: ObservedText | None
    model: CanonicalId | None
    model_identifier: ObservedText | None
    version: ObservedText | None
    # The board serial, a hardware-fingerprint signal.
    serial: ObservedText | None = None


class FirmwareIdentity(HardwareInventoryModel):
    vendor: CanonicalId | None
    vendor_display_name: ObservedText | None
    version: ObservedText | None
    release_date: ObservedText | None


class ProcessorIdentity(HardwareInventoryModel):
    processor_id: ObservedText | None
    kind: ComputeDeviceKind | None
    vendor: CanonicalId | None
    model: CanonicalId | None
    display_name: ObservedText | None
    architecture: CanonicalId | None
    instruction_set: CanonicalId | None
    identity_source: IdentitySource | None


class PciIdentity(HardwareInventoryModel):
    address: ObservedText | None
    vendor_id: ObservedText | None
    device_id: ObservedText | None
    subsystem_vendor_id: ObservedText | None
    subsystem_device_id: ObservedText | None


class ComputeDeviceMemory(HardwareInventoryModel):
    model: MemoryModel | None
    capacity_bytes: NonNegativeInt | None
    #: The part of capacity_bytes the driver keeps for itself, which no program can
    #: allocate; None when the node did not read it (an older node, the nvidia-smi
    #: fallback, another vendor). capacity_bytes minus this is what an engine's share
    #: of the GPU's memory is taken of (CUDA's total).
    driver_reserved_bytes: NonNegativeInt | None = None


class ComputeDeviceAccessBackend(HardwareInventoryModel):
    id: CanonicalId
    status: AccessBackendStatus
    version: ObservedText | None


class ComputeDevice(HardwareInventoryModel):
    compute_device_id: ObservedText
    kind: ComputeDeviceKind | None
    vendor: CanonicalId | None
    model: CanonicalId | None
    display_name: ObservedText | None
    provider: CanonicalId
    provider_device_id: ObservedText | None
    pci: PciIdentity | None
    parent_compute_device_id: ObservedText | None
    partition_profile: ObservedText | None
    memory: ComputeDeviceMemory | None
    access_backends: tuple[ComputeDeviceAccessBackend, ...]
    capabilities: tuple[CanonicalId, ...]
    identity_source: IdentitySource | None
    # The GPU's CUDA compute capability, major.minor ("12.0"). None when the
    # provider has no such notion or the driver could not report it.
    compute_capability: ObservedText | None = None
    # The GPU's fixed limits, each None when the node did not report it (an
    # older node, a GPU without the value). The power limits are in watts: the
    # one the GPU starts with and the range an administrator may set; the
    # limit enforced now is in the live stats (power_limit_enforced_watts).
    power_limit_default_watts: NonNegativeFloat | None = None
    power_limit_settable_min_watts: NonNegativeFloat | None = None
    power_limit_settable_max_watts: NonNegativeFloat | None = None
    # Where the driver slows the GPU down and where it shuts it off, in Celsius.
    temperature_slowdown_celsius: float | None = None
    temperature_shutdown_celsius: float | None = None
    vbios_version: ObservedText | None = None
    # The highest clocks the GPU can run at, in MHz: the top of the live clocks.
    sm_clock_max_megahertz: NonNegativeInt | None = None
    memory_clock_max_megahertz: NonNegativeInt | None = None
    # How the GPU is attached to the machine, each None (or empty) when the node
    # did not report it: an older node, the nvidia-smi fallback, a GPU without
    # the fact. The contract's ComputeDevice fields carry each value's meaning.
    numa_node_ids: tuple[NonNegativeInt, ...] = ()
    cpu_affinity_list: ObservedText | None = None
    nvlink_link_count: NonNegativeInt | None = None
    nvlink_active_link_count: NonNegativeInt | None = None
    nvlink_version: ObservedText | None = None
    nvlink_active_links_to_nvswitch: NonNegativeInt | None = None
    nvlink_active_links_to_gpu: NonNegativeInt | None = None
    nvlink_fabric_state: CanonicalId | None = None
    nvlink_fabric_health: CanonicalId | None = None
    nvlink_fabric_error: ObservedText | None = None
    iommu_mode: CanonicalId | None = None


class GpuPairConnection(HardwareInventoryModel):
    """How two GPUs of the machine are connected, as the driver reports it: one per
    unordered pair. Inside a virtual machine, the hypervisor's layout."""

    compute_device_id_a: ObservedText
    compute_device_id_b: ObservedText
    # nvidia-smi topo's PIX/PXB/PHB/NODE/SYS as words: single-pcie-switch,
    # multiple-pcie-switches, host-bridge, numa-node-interconnect, cpu-interconnect,
    # or same-board.
    pcie_path: CanonicalId | None = None
    nvlink_direct_link_count: NonNegativeInt | None = None
    nvlink_through_nvswitch: bool | None = None
    # Whether the driver allows direct copies from a to b by kind: "ok" or the
    # driver's reason. The driver's view only (see ComputeDevice.iommu_mode).
    p2p_read: CanonicalId | None = None
    p2p_write: CanonicalId | None = None
    p2p_atomics: CanonicalId | None = None
    p2p_nvlink: CanonicalId | None = None
    p2p_pcie: CanonicalId | None = None


class DiskIdentity(HardwareInventoryModel):
    """One local whole disk (never a partition or a logical volume)."""

    # The kernel's name for it ("nvme0n1", "sda").
    name: ObservedText
    model: ObservedText | None = None
    vendor: ObservedText | None = None
    size_bytes: NonNegativeInt | None = None
    # "nvme", "ssd", or "hdd"; None when the node cannot tell.
    media: CanonicalId | None = None
    removable: bool | None = None


class FilesystemIdentity(HardwareInventoryModel):
    """One local filesystem, once however many times it is mounted."""

    # The device it lives on; the key its usage in the node's telemetry names.
    device: ObservedText
    type: ObservedText
    # The mount point an operator reads it by: the shortest it is mounted at.
    mount_point: ObservedText
    other_mount_points: tuple[ObservedText, ...] = ()
    read_only: bool = False
    # The disk it lives on, by DiskIdentity.name; None when not traceable.
    disk_name: ObservedText | None = None
    # The Kubernetes volume's name when the filesystem is a volume Kubernetes
    # mounted for one of its pods; None for the machine's own filesystems.
    kubernetes_volume_name: ObservedText | None = None


class NodeHardwareInventory(HardwareInventoryModel):
    schema_version: int = Field(ge=1)
    observed_at: datetime
    operating_system: OperatingSystemIdentity
    system: SystemIdentity
    baseboard: BaseboardIdentity | None = None
    firmware: FirmwareIdentity | None = None
    processors: tuple[ProcessorIdentity, ...]
    compute_devices: tuple[ComputeDevice, ...]
    # The hardware fingerprint's machine-identity signals: the TPM endorsement
    # key's public half (one opaque string), the physical interfaces' MAC
    # addresses, the local disks' serials. Each sorted, each an honest absence.
    tpm_ek_public_key: ObservedText | None = None
    network_interface_mac_addresses: tuple[ObservedText, ...] = ()
    disk_serial_numbers: tuple[ObservedText, ...] = ()
    # The machine's local disks and the filesystems on them; how full each
    # filesystem is rides the node's telemetry. Empty on a platform the node
    # cannot read.
    disks: tuple[DiskIdentity, ...] = ()
    filesystems: tuple[FilesystemIdentity, ...] = ()
    # The machine's CPUs and memory as installed: hardware threads, physical cores,
    # memory, and swap space. None when the node could not read one.
    logical_cpu_count: int | None = None
    physical_cpu_core_count: int | None = None
    memory_total_bytes: int | None = None
    swap_total_bytes: int | None = None
    # The addresses on the machine's network interfaces, in canonical text form (IPv4
    # dotted, IPv6 as RFC 5952 writes it), sorted: the physical interfaces that are up,
    # loopback and link-local excluded. Empty when the node could read none.
    network_interface_addresses: tuple[ObservedText, ...] = ()
    # How the machine's GPUs are connected to each other, one entry per pair; empty
    # with fewer than two GPUs and when the node could not read it.
    gpu_pair_connections: tuple[GpuPairConnection, ...] = ()


def gpu_uuid_of(compute_device: ComputeDevice) -> str:
    """The key an operator selects a GPU by: the provider's own device id (the GPU UUID
    NVIDIA reports), or the inventory's device id when the provider reports none."""
    return compute_device.provider_device_id or compute_device.compute_device_id


def _optional_scalar(message: Any, field_name: str) -> str | None:
    return getattr(message, field_name) if message.HasField(field_name) else None


def _optional_int(message: Any, field_name: str) -> int | None:
    return int(getattr(message, field_name)) if message.HasField(field_name) else None


def _optional_float(message: Any, field_name: str) -> float | None:
    return float(getattr(message, field_name)) if message.HasField(field_name) else None


def _optional_bool(message: Any, field_name: str) -> bool | None:
    return bool(getattr(message, field_name)) if message.HasField(field_name) else None


def _identity_source_from_protobuf(message: Any, field_name: str) -> IdentitySource | None:
    if not message.HasField(field_name):
        return None
    source = getattr(message, field_name)
    return IdentitySource(
        provider=source.provider,
        confidence=IdentityConfidence(source.confidence),
    )


def node_hardware_inventory_from_storage(value: dict) -> NodeHardwareInventory:
    return NodeHardwareInventory.model_validate_json(json.dumps(value))


def node_hardware_inventory_from_protobuf(
    inventory: pb.NodeHardwareInventory,
) -> NodeHardwareInventory:
    return NodeHardwareInventory(
        schema_version=inventory.schema_version,
        observed_at=inventory.observed_at.ToDatetime(),
        operating_system=OperatingSystemIdentity(
            id=_optional_scalar(inventory.operating_system, "id"),
            name=_optional_scalar(inventory.operating_system, "name"),
            version=_optional_scalar(inventory.operating_system, "version"),
            build_id=_optional_scalar(inventory.operating_system, "build_id"),
            architecture=_optional_scalar(inventory.operating_system, "architecture"),
            description=_optional_scalar(inventory.operating_system, "description"),
            kernel_name=_optional_scalar(inventory.operating_system, "kernel_name"),
            kernel_version=_optional_scalar(inventory.operating_system, "kernel_version"),
            libc_name=_optional_scalar(inventory.operating_system, "libc_name"),
            libc_version=_optional_scalar(inventory.operating_system, "libc_version"),
            machine_id=_optional_scalar(inventory.operating_system, "machine_id"),
        ),
        system=SystemIdentity(
            vendor=_optional_scalar(inventory.system, "vendor"),
            model=_optional_scalar(inventory.system, "model"),
            model_identifier=_optional_scalar(inventory.system, "model_identifier"),
            display_name=_optional_scalar(inventory.system, "display_name"),
            sku=_optional_scalar(inventory.system, "sku"),
            environment_type=(
                EnvironmentType(inventory.system.environment_type)
                if inventory.system.HasField("environment_type")
                else None
            ),
            identity_source=_identity_source_from_protobuf(
                inventory.system, "identity_source"
            ),
            vendor_display_name=_optional_scalar(inventory.system, "vendor_display_name"),
            product_name=_optional_scalar(inventory.system, "product_name"),
            product_version=_optional_scalar(inventory.system, "product_version"),
            product_family=_optional_scalar(inventory.system, "product_family"),
            product_uuid=_optional_scalar(inventory.system, "product_uuid"),
            serial=_optional_scalar(inventory.system, "serial"),
            chassis_serial=_optional_scalar(inventory.system, "chassis_serial"),
        ),
        baseboard=(
            BaseboardIdentity(
                vendor=_optional_scalar(inventory.baseboard, "vendor"),
                vendor_display_name=_optional_scalar(
                    inventory.baseboard, "vendor_display_name"
                ),
                model=_optional_scalar(inventory.baseboard, "model"),
                model_identifier=_optional_scalar(
                    inventory.baseboard, "model_identifier"
                ),
                version=_optional_scalar(inventory.baseboard, "version"),
                serial=_optional_scalar(inventory.baseboard, "serial"),
            )
            if inventory.HasField("baseboard")
            else None
        ),
        firmware=(
            FirmwareIdentity(
                vendor=_optional_scalar(inventory.firmware, "vendor"),
                vendor_display_name=_optional_scalar(
                    inventory.firmware, "vendor_display_name"
                ),
                version=_optional_scalar(inventory.firmware, "version"),
                release_date=_optional_scalar(inventory.firmware, "release_date"),
            )
            if inventory.HasField("firmware")
            else None
        ),
        processors=tuple(
            ProcessorIdentity(
                processor_id=_optional_scalar(processor, "processor_id"),
                kind=(
                    ComputeDeviceKind(processor.kind)
                    if processor.HasField("kind")
                    else None
                ),
                vendor=_optional_scalar(processor, "vendor"),
                model=_optional_scalar(processor, "model"),
                display_name=_optional_scalar(processor, "display_name"),
                architecture=_optional_scalar(processor, "architecture"),
                instruction_set=_optional_scalar(processor, "instruction_set"),
                identity_source=_identity_source_from_protobuf(
                    processor, "identity_source"
                ),
            )
            for processor in inventory.processors
        ),
        compute_devices=tuple(
            ComputeDevice(
                compute_device_id=device.compute_device_id,
                kind=(
                    ComputeDeviceKind(device.kind) if device.HasField("kind") else None
                ),
                vendor=_optional_scalar(device, "vendor"),
                model=_optional_scalar(device, "model"),
                display_name=_optional_scalar(device, "display_name"),
                provider=device.provider,
                provider_device_id=_optional_scalar(device, "provider_device_id"),
                pci=(
                    PciIdentity(
                        address=_optional_scalar(device.pci, "address"),
                        vendor_id=_optional_scalar(device.pci, "vendor_id"),
                        device_id=_optional_scalar(device.pci, "device_id"),
                        subsystem_vendor_id=_optional_scalar(
                            device.pci, "subsystem_vendor_id"
                        ),
                        subsystem_device_id=_optional_scalar(
                            device.pci, "subsystem_device_id"
                        ),
                    )
                    if device.HasField("pci")
                    else None
                ),
                parent_compute_device_id=_optional_scalar(
                    device, "parent_compute_device_id"
                ),
                partition_profile=_optional_scalar(device, "partition_profile"),
                memory=(
                    ComputeDeviceMemory(
                        model=(
                            MemoryModel(device.memory.model)
                            if device.memory.HasField("model")
                            else None
                        ),
                        capacity_bytes=(
                            device.memory.capacity_bytes
                            if device.memory.HasField("capacity_bytes")
                            else None
                        ),
                        driver_reserved_bytes=(
                            device.memory.driver_reserved_bytes
                            if device.memory.HasField("driver_reserved_bytes")
                            else None
                        ),
                    )
                    if device.HasField("memory")
                    else None
                ),
                access_backends=tuple(
                    ComputeDeviceAccessBackend(
                        id=backend.id,
                        status=AccessBackendStatus(backend.status),
                        version=_optional_scalar(backend, "version"),
                    )
                    for backend in device.access_backends
                ),
                capabilities=tuple(device.capabilities),
                identity_source=_identity_source_from_protobuf(
                    device, "identity_source"
                ),
                compute_capability=_optional_scalar(device, "compute_capability"),
                power_limit_default_watts=_optional_float(device, "power_limit_default_watts"),
                power_limit_settable_min_watts=_optional_float(device, "power_limit_settable_min_watts"),
                power_limit_settable_max_watts=_optional_float(device, "power_limit_settable_max_watts"),
                temperature_slowdown_celsius=_optional_float(
                    device, "temperature_slowdown_celsius"
                ),
                temperature_shutdown_celsius=_optional_float(
                    device, "temperature_shutdown_celsius"
                ),
                vbios_version=_optional_scalar(device, "vbios_version"),
                sm_clock_max_megahertz=_optional_int(device, "sm_clock_max_megahertz"),
                memory_clock_max_megahertz=_optional_int(device, "memory_clock_max_megahertz"),
                numa_node_ids=tuple(int(node) for node in device.numa_node_ids),
                cpu_affinity_list=_optional_scalar(device, "cpu_affinity_list"),
                nvlink_link_count=_optional_int(device, "nvlink_link_count"),
                nvlink_active_link_count=_optional_int(device, "nvlink_active_link_count"),
                nvlink_version=_optional_scalar(device, "nvlink_version"),
                nvlink_active_links_to_nvswitch=_optional_int(
                    device, "nvlink_active_links_to_nvswitch"
                ),
                nvlink_active_links_to_gpu=_optional_int(device, "nvlink_active_links_to_gpu"),
                nvlink_fabric_state=_optional_scalar(device, "nvlink_fabric_state"),
                nvlink_fabric_health=_optional_scalar(device, "nvlink_fabric_health"),
                nvlink_fabric_error=_optional_scalar(device, "nvlink_fabric_error"),
                iommu_mode=_optional_scalar(device, "iommu_mode"),
            )
            for device in inventory.compute_devices
        ),
        gpu_pair_connections=tuple(
            GpuPairConnection(
                compute_device_id_a=pair.compute_device_id_a,
                compute_device_id_b=pair.compute_device_id_b,
                pcie_path=_optional_scalar(pair, "pcie_path"),
                nvlink_direct_link_count=_optional_int(pair, "nvlink_direct_link_count"),
                nvlink_through_nvswitch=_optional_bool(pair, "nvlink_through_nvswitch"),
                p2p_read=_optional_scalar(pair, "p2p_read"),
                p2p_write=_optional_scalar(pair, "p2p_write"),
                p2p_atomics=_optional_scalar(pair, "p2p_atomics"),
                p2p_nvlink=_optional_scalar(pair, "p2p_nvlink"),
                p2p_pcie=_optional_scalar(pair, "p2p_pcie"),
            )
            for pair in inventory.gpu_pair_connections
        ),
        tpm_ek_public_key=_optional_scalar(inventory, "tpm_ek_public_key"),
        network_interface_mac_addresses=tuple(inventory.network_interface_mac_addresses),
        network_interface_addresses=tuple(inventory.network_interface_addresses),
        disk_serial_numbers=tuple(inventory.disk_serial_numbers),
        disks=tuple(
            DiskIdentity(
                name=disk.name,
                model=_optional_scalar(disk, "model"),
                vendor=_optional_scalar(disk, "vendor"),
                size_bytes=_optional_int(disk, "size_bytes"),
                media=_optional_scalar(disk, "media"),
                removable=_optional_bool(disk, "removable"),
            )
            for disk in inventory.disks
        ),
        filesystems=tuple(
            FilesystemIdentity(
                device=filesystem.device,
                type=filesystem.type,
                mount_point=filesystem.mount_point,
                other_mount_points=tuple(filesystem.other_mount_points),
                read_only=filesystem.read_only,
                disk_name=_optional_scalar(filesystem, "disk_name"),
                kubernetes_volume_name=_optional_scalar(filesystem, "kubernetes_volume_name"),
            )
            for filesystem in inventory.filesystems
        ),
        logical_cpu_count=_optional_int(inventory, "logical_cpu_count"),
        physical_cpu_core_count=_optional_int(inventory, "physical_cpu_core_count"),
        memory_total_bytes=_optional_int(inventory, "memory_total_bytes"),
        swap_total_bytes=_optional_int(inventory, "swap_total_bytes"),
    )
