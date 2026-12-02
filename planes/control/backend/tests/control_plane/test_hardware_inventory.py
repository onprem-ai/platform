from datetime import UTC, datetime

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import ValidationError

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.hardware_inventory import (
    node_hardware_inventory_from_protobuf,
    node_hardware_inventory_from_storage,
)


def _timestamp() -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(datetime.now(UTC))
    return timestamp


def test_validates_hardware_inventory_from_protobuf() -> None:
    inventory = node_hardware_inventory_from_protobuf(
        pb.NodeHardwareInventory(
            schema_version=1,
            observed_at=_timestamp(),
            operating_system=pb.OperatingSystemIdentity(
                id="macos",
                name="macOS",
                version="26.4.1",
                architecture="arm64",
                description="macOS-26.4.1-arm64",
                kernel_name="Darwin",
                kernel_version="25.4.0",
                libc_name="libsystem",
                libc_version="1439.141.1",
            ),
            system=pb.SystemIdentity(
                vendor="apple",
                model="apple-macbook-pro-14-2021",
                model_identifier="MacBookPro18,3",
                display_name="MacBook Pro",
                environment_type="physical",
                identity_source=pb.IdentitySource(
                    provider="apple-system-profiler",
                    confidence="mapped",
                ),
                vendor_display_name="Apple Inc.",
                product_name="MacBook Pro",
            ),
            baseboard=pb.BaseboardIdentity(
                vendor="asustek-computer-inc",
                vendor_display_name="ASUSTeK COMPUTER INC.",
                model="prime-b760-plus-d4",
                model_identifier="PRIME B760-PLUS D4",
                version="Rev 1.xx",
            ),
            firmware=pb.FirmwareIdentity(
                vendor="american-megatrends-inc",
                vendor_display_name="American Megatrends Inc.",
                version="1805",
                release_date="10/30/2024",
            ),
            processors=[
                pb.ProcessorIdentity(
                    processor_id="socket-0",
                    kind="cpu",
                    vendor="apple",
                    model="apple-m1-pro",
                    display_name="Apple M1 Pro",
                    architecture="arm64",
                    instruction_set="aarch64",
                    identity_source=pb.IdentitySource(
                        provider="apple-system-profiler",
                        confidence="mapped",
                    ),
                )
            ],
        )
    )

    assert inventory.system.model == "apple-macbook-pro-14-2021"
    assert inventory.processors[0].model == "apple-m1-pro"
    assert inventory.operating_system.kernel_name == "Darwin"
    assert inventory.operating_system.kernel_version == "25.4.0"
    assert inventory.operating_system.libc_name == "libsystem"
    assert inventory.operating_system.libc_version == "1439.141.1"
    assert inventory.system.vendor_display_name == "Apple Inc."
    assert inventory.system.product_name == "MacBook Pro"
    assert inventory.baseboard is not None
    assert inventory.baseboard.model_identifier == "PRIME B760-PLUS D4"
    assert inventory.firmware is not None
    assert inventory.firmware.vendor_display_name == "American Megatrends Inc."
    assert inventory.firmware.version == "1805"


def test_preserves_absent_hardware_facts_as_none() -> None:
    inventory = node_hardware_inventory_from_protobuf(
        pb.NodeHardwareInventory(
            schema_version=1,
            observed_at=_timestamp(),
            operating_system=pb.OperatingSystemIdentity(),
            system=pb.SystemIdentity(),
            compute_devices=[
                pb.ComputeDevice(
                    compute_device_id="stable-device-id",
                    provider="test-provider",
                )
            ],
        )
    )

    assert inventory.operating_system.id is None
    assert inventory.operating_system.kernel_name is None
    assert inventory.operating_system.kernel_version is None
    assert inventory.operating_system.libc_name is None
    assert inventory.operating_system.libc_version is None
    assert inventory.system.model is None
    assert inventory.baseboard is None
    assert inventory.firmware is None
    assert inventory.system.environment_type is None
    assert inventory.system.identity_source is None
    assert inventory.compute_devices[0].kind is None
    assert inventory.compute_devices[0].memory is None
    assert inventory.compute_devices[0].pci is None
    assert inventory.compute_devices[0].compute_capability is None


def test_rejects_noncanonical_hardware_identifier() -> None:
    with pytest.raises(ValidationError):
        node_hardware_inventory_from_protobuf(
            pb.NodeHardwareInventory(
                schema_version=1,
                observed_at=_timestamp(),
                operating_system=pb.OperatingSystemIdentity(
                    id="macos",
                    name="macOS",
                    architecture="arm64",
                    description="macOS",
                ),
                system=pb.SystemIdentity(
                    vendor="apple",
                    model="unknown",
                    display_name="Mac",
                    environment_type="physical",
                    identity_source=pb.IdentitySource(
                        provider="apple-system-profiler",
                        confidence="mapped",
                    ),
                ),
            )
        )


def _gpu_inventory(**device_fields: object) -> pb.NodeHardwareInventory:
    return pb.NodeHardwareInventory(
        schema_version=2,
        observed_at=_timestamp(),
        operating_system=pb.OperatingSystemIdentity(),
        system=pb.SystemIdentity(),
        compute_devices=[
            pb.ComputeDevice(
                compute_device_id="GPU-abc",
                kind="gpu",
                vendor="nvidia",
                provider="nvidia",
                **device_fields,
            )
        ],
    )


def test_carries_the_gpu_compute_capability_through_storage() -> None:
    inventory = node_hardware_inventory_from_protobuf(_gpu_inventory(compute_capability="12.0"))

    assert inventory.compute_devices[0].compute_capability == "12.0"
    stored = inventory.model_dump(mode="json")
    assert stored["compute_devices"][0]["compute_capability"] == "12.0"
    assert (
        node_hardware_inventory_from_storage(stored).compute_devices[0].compute_capability == "12.0"
    )


def test_reads_an_inventory_stored_before_compute_capability_was_reported() -> None:
    stored = node_hardware_inventory_from_protobuf(_gpu_inventory()).model_dump(mode="json")
    del stored["compute_devices"][0]["compute_capability"]

    inventory = node_hardware_inventory_from_storage(stored)

    assert inventory.compute_devices[0].compute_capability is None


def test_carries_the_gpu_limits_through_storage() -> None:
    inventory = node_hardware_inventory_from_protobuf(
        _gpu_inventory(
            power_limit_default_watts=600.0,
            power_limit_settable_min_watts=150.0,
            power_limit_settable_max_watts=600.0,
            temperature_slowdown_celsius=90.0,
            temperature_shutdown_celsius=95.0,
            vbios_version="98.02.2E.00.0B",
            sm_clock_max_megahertz=3090,
            memory_clock_max_megahertz=14001,
        )
    )

    stored = inventory.model_dump(mode="json")
    device = node_hardware_inventory_from_storage(stored).compute_devices[0]
    assert (device.power_limit_default_watts, device.power_limit_settable_min_watts, device.power_limit_settable_max_watts) == (
        600.0,
        150.0,
        600.0,
    )
    assert (device.temperature_slowdown_celsius, device.temperature_shutdown_celsius) == (90.0, 95.0)
    assert device.vbios_version == "98.02.2E.00.0B"
    assert (device.sm_clock_max_megahertz, device.memory_clock_max_megahertz) == (3090, 14001)


def test_reads_an_inventory_stored_before_the_gpu_limits_were_reported() -> None:
    stored = node_hardware_inventory_from_protobuf(_gpu_inventory()).model_dump(mode="json")
    for field in (
        "power_limit_default_watts",
        "power_limit_settable_min_watts",
        "power_limit_settable_max_watts",
        "temperature_slowdown_celsius",
        "temperature_shutdown_celsius",
        "vbios_version",
        "sm_clock_max_megahertz",
        "memory_clock_max_megahertz",
    ):
        del stored["compute_devices"][0][field]

    device = node_hardware_inventory_from_storage(stored).compute_devices[0]

    assert device.power_limit_settable_max_watts is None
    assert device.vbios_version is None


_TOPOLOGY_FIELDS = (
    "numa_node_ids",
    "cpu_affinity_list",
    "nvlink_link_count",
    "nvlink_active_link_count",
    "nvlink_version",
    "nvlink_active_links_to_nvswitch",
    "nvlink_active_links_to_gpu",
    "nvlink_fabric_state",
    "nvlink_fabric_health",
    "nvlink_fabric_error",
    "iommu_mode",
)


def test_carries_the_gpu_topology_and_the_pair_connections_through_storage() -> None:
    message = _gpu_inventory(
        numa_node_ids=[0, 1],
        cpu_affinity_list="0-23,48-71",
        nvlink_link_count=18,
        nvlink_active_link_count=0,
        nvlink_version="4.0",
        nvlink_active_links_to_nvswitch=0,
        nvlink_active_links_to_gpu=0,
        nvlink_fabric_state="in-progress",
        iommu_mode="passthrough",
    )
    message.gpu_pair_connections.append(
        pb.GpuPairConnection(
            compute_device_id_a="GPU-abc",
            compute_device_id_b="GPU-def",
            pcie_path="cpu-interconnect",
            nvlink_direct_link_count=0,
            nvlink_through_nvswitch=True,
            p2p_read="ok",
            p2p_atomics="not-supported",
        )
    )
    inventory = node_hardware_inventory_from_storage(
        node_hardware_inventory_from_protobuf(message).model_dump(mode="json")
    )

    device = inventory.compute_devices[0]
    assert device.numa_node_ids == (0, 1)
    assert device.cpu_affinity_list == "0-23,48-71"
    # Zero active links is a fact (the fabric did not finish), kept as zero.
    assert (device.nvlink_link_count, device.nvlink_active_link_count) == (18, 0)
    assert (device.nvlink_fabric_state, device.nvlink_fabric_health) == ("in-progress", None)
    assert device.iommu_mode == "passthrough"
    (pair,) = inventory.gpu_pair_connections
    assert (pair.compute_device_id_a, pair.compute_device_id_b) == ("GPU-abc", "GPU-def")
    assert (pair.pcie_path, pair.nvlink_direct_link_count, pair.nvlink_through_nvswitch) == (
        "cpu-interconnect",
        0,
        True,
    )
    assert (pair.p2p_read, pair.p2p_atomics, pair.p2p_write) == ("ok", "not-supported", None)


def test_an_unreported_topology_stays_absent() -> None:
    inventory = node_hardware_inventory_from_protobuf(_gpu_inventory())

    device = inventory.compute_devices[0]
    assert device.numa_node_ids == ()
    assert device.nvlink_active_link_count is None
    assert device.iommu_mode is None
    assert inventory.gpu_pair_connections == ()


def test_reads_an_inventory_stored_before_the_gpu_topology_was_reported() -> None:
    stored = node_hardware_inventory_from_protobuf(_gpu_inventory()).model_dump(mode="json")
    for field in _TOPOLOGY_FIELDS:
        del stored["compute_devices"][0][field]
    del stored["gpu_pair_connections"]

    inventory = node_hardware_inventory_from_storage(stored)

    assert inventory.compute_devices[0].nvlink_fabric_state is None
    assert inventory.gpu_pair_connections == ()


def test_rejects_a_placeholder_compute_capability() -> None:
    with pytest.raises(ValidationError):
        node_hardware_inventory_from_protobuf(_gpu_inventory(compute_capability="unknown"))


def _storage_inventory() -> pb.NodeHardwareInventory:
    return pb.NodeHardwareInventory(
        schema_version=3,
        observed_at=_timestamp(),
        operating_system=pb.OperatingSystemIdentity(),
        system=pb.SystemIdentity(),
        disks=[
            pb.DiskIdentity(
                name="nvme0n1",
                model="WD_BLACK SN7100 1TB",
                size_bytes=1_000_204_886_016,
                media="nvme",
                removable=False,
            ),
            # A disk the node could read nothing about but its name.
            pb.DiskIdentity(name="sdb"),
        ],
        filesystems=[
            pb.FilesystemIdentity(
                device="/dev/mapper/vg-data",
                type="xfs",
                mount_point="/persistent",
                other_mount_points=["/var/lib/kubelet/pods/abc/volumes/x"],
                read_only=False,
                disk_name="nvme0n1",
            ),
            # A filesystem the node could not trace to a disk.
            pb.FilesystemIdentity(device="/dev/nbd0", type="ext4", mount_point="/mnt/scratch"),
            # A volume Kubernetes mounted for one of its pods.
            pb.FilesystemIdentity(
                device="/dev/dm-9",
                type="ext4",
                mount_point="/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-1/mount",
                kubernetes_volume_name="pvc-1",
            ),
        ],
    )


def test_carries_disks_and_filesystems_through_storage() -> None:
    inventory = node_hardware_inventory_from_protobuf(_storage_inventory())

    nvme, bare = inventory.disks
    assert (nvme.name, nvme.model, nvme.size_bytes, nvme.media, nvme.removable) == (
        "nvme0n1", "WD_BLACK SN7100 1TB", 1_000_204_886_016, "nvme", False,
    )
    # What the node could not read is None, never a placeholder.
    assert (bare.model, bare.size_bytes, bare.media, bare.removable) == (None, None, None, None)
    data, scratch, pod_volume = inventory.filesystems
    assert pod_volume.kubernetes_volume_name == "pvc-1"
    assert data.kubernetes_volume_name is None
    assert data.mount_point == "/persistent"
    assert data.other_mount_points == ("/var/lib/kubelet/pods/abc/volumes/x",)
    assert data.disk_name == "nvme0n1"
    assert scratch.disk_name is None
    stored = inventory.model_dump(mode="json")
    assert node_hardware_inventory_from_storage(stored) == inventory


def test_reads_an_inventory_stored_before_disks_and_filesystems_were_reported() -> None:
    stored = node_hardware_inventory_from_protobuf(_storage_inventory()).model_dump(mode="json")
    del stored["disks"], stored["filesystems"]

    inventory = node_hardware_inventory_from_storage(stored)

    assert inventory.disks == () and inventory.filesystems == ()


def test_the_machines_cpus_and_memory_as_installed_are_kept_and_an_absent_one_stays_absent() -> None:
    """Threads, cores, memory, and swap arrive with the inventory; a count the node
    could not read is None, and a machine without swap has a real total of zero."""
    inventory = node_hardware_inventory_from_protobuf(
        pb.NodeHardwareInventory(
            schema_version=1,
            logical_cpu_count=32,
            physical_cpu_core_count=16,
            memory_total_bytes=128 << 30,
            swap_total_bytes=0,
        )
    )
    assert inventory.logical_cpu_count == 32
    assert inventory.physical_cpu_core_count == 16
    assert inventory.memory_total_bytes == 128 << 30
    assert inventory.swap_total_bytes == 0

    older = node_hardware_inventory_from_protobuf(pb.NodeHardwareInventory(schema_version=1))
    assert older.logical_cpu_count is None
    assert older.swap_total_bytes is None
