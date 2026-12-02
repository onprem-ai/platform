"""The GPU attributes a deploy checks, from an inference node's reports into typed columns.

The NVIDIA driver and CUDA versions ride every NodeHello's provider detections and land
on ``inference_nodes``; each GPU's compute capability rides the snapshot's hardware
inventory and lands in ``inference_node_gpus``. Both are replaced by the next report,
and a value the node did not report is NULL, never a guess.
"""

import uuid
from datetime import UTC, datetime, timedelta

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from sqlalchemy import select

from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    InferenceNodeGpuRow,
    InferenceNodeRow,
)
from control_plane.provider_detections import (
    DependencyState,
    ProviderDependencyVersion,
    ProviderDetection,
    DetectionStatus,
    nvidia_driver_versions_of,
)
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

FIRST_GPU_UUID = "GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29"
SECOND_GPU_UUID = "GPU-2840592f-3edd-d008-659f-21fc44166d3a"


def _nvidia_detection(*dependency_versions: pb.ProviderDependencyVersion) -> pb.ProviderDetection:
    return pb.ProviderDetection(
        provider_name="nvidia",
        overall=pb.DETECTION_STATUS_FULLY_CAPABLE,
        dependency_versions=dependency_versions,
    )


async def _control_plane_backend_instance(sessions) -> tuple[uuid.UUID, uuid.UUID]:
    now = datetime.now(UTC)
    control_plane_node_id = uuid.uuid4()
    cp_backend_instance_id = uuid.uuid4()
    async with sessions() as session:
        session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname="control",
                first_registered_at=now,
                last_registered_at=now,
            )
        )
        await session.flush()
        session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=cp_backend_instance_id,
                control_plane_node_id=control_plane_node_id,
                process_started_at=now,
                lease_renewed_at=now,
                lease_expires_at=now + timedelta(minutes=1),
                process_ended_at=None,
            )
        )
        await session.commit()
    return control_plane_node_id, cp_backend_instance_id


@pytest.mark.asyncio
async def test_every_hello_replaces_the_nvidia_driver_and_cuda_versions(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "versions.sqlite")
    control_plane_node_id, cp_backend_instance_id = await _control_plane_backend_instance(
        sessions
    )
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)

    async def hello(*provider_detections: pb.ProviderDetection) -> tuple[str | None, str | None]:
        await registry.register_connection(
            inference_node_hello=pb.NodeHello(
                inference_node_id=str(inference_node_id),
                boot_id="boot",
                capabilities=pb.NodeCapabilities(
                    hostname="versions-node", provider_detections=provider_detections
                ),
            ),
            inference_node_session_id=uuid.uuid4(),
            control_plane_node_id=control_plane_node_id,
            cp_backend_instance_id=cp_backend_instance_id,
        )
        async with sessions() as session:
            inference_node = await session.get(InferenceNodeRow, inference_node_id)
            return inference_node.nvidia_driver_version, inference_node.nvidia_cuda_version

    # The first hello creates the row with the versions.
    assert await hello(
        _nvidia_detection(
            pb.ProviderDependencyVersion(name="driver", version="595.71.05"),
            pb.ProviderDependencyVersion(name="nvml-library", version="13.0.0"),
            pb.ProviderDependencyVersion(name="cuda", version="13.2"),
            pb.ProviderDependencyVersion(name="cuda-toolkit", version="12.4"),
        )
    ) == ("595.71.05", "13.2")
    # A later hello replaces them: a driver update is recorded, and a version the node
    # could no longer read is NULL rather than the previous value.
    assert await hello(
        _nvidia_detection(
            pb.ProviderDependencyVersion(name="driver", version="600.1"),
            pb.ProviderDependencyVersion(
                name="cuda",
                state=pb.PROVIDER_DEPENDENCY_STATE_UNAVAILABLE,
                reason="the NVIDIA driver did not answer",
            ),
        )
    ) == ("600.1", None)
    # A node with no NVIDIA detection at all reports neither.
    assert await hello() == (None, None)
    await engine.dispose()


def test_only_the_nvidia_providers_available_rows_carry_a_version() -> None:
    other = ProviderDetection(
        provider_name="___probe___-other",
        overall=DetectionStatus.FULLY_CAPABLE,
        dependency_versions=(ProviderDependencyVersion(name="driver", version="1.0"),),
    )
    not_checked = ProviderDetection(
        provider_name="nvidia",
        overall=DetectionStatus.FULLY_CAPABLE,
        dependency_versions=(
            ProviderDependencyVersion(
                name="driver", state=DependencyState.NOT_CHECKED, reason="not read"
            ),
            ProviderDependencyVersion(name="cuda", version="13.0"),
        ),
    )

    versions = nvidia_driver_versions_of([other, not_checked])

    assert versions.nvidia_driver_version is None
    assert versions.nvidia_cuda_version == "13.0"


def _inventory_snapshot(
    inference_node_id: uuid.UUID, *compute_devices: pb.ComputeDevice
) -> pb.NodeSnapshot:
    observed_at = Timestamp()
    observed_at.FromDatetime(datetime.now(UTC))
    return pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        hardware_inventory=pb.NodeHardwareInventory(
            schema_version=2,
            observed_at=observed_at,
            operating_system=pb.OperatingSystemIdentity(),
            system=pb.SystemIdentity(),
            compute_devices=compute_devices,
        ),
    )


def _gpu(gpu_uuid: str, compute_device_id: str, **fields: str) -> pb.ComputeDevice:
    return pb.ComputeDevice(
        compute_device_id=compute_device_id,
        kind="gpu",
        vendor="nvidia",
        provider="nvidia",
        provider_device_id=gpu_uuid,
        **fields,
    )


@pytest.mark.asyncio
async def test_every_inventory_replaces_the_nodes_gpus_and_their_compute_capability(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "gpus.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    async def gpus() -> list[tuple[str, str | None]]:
        async with sessions() as session:
            rows = await session.scalars(
                select(InferenceNodeGpuRow)
                .where(InferenceNodeGpuRow.inference_node_id == inference_node_id)
                .order_by(InferenceNodeGpuRow.gpu_uuid)
            )
            return [(row.gpu_uuid, row.compute_capability) for row in rows]

    # A node that has not reported its inventory has no rows.
    assert await gpus() == []

    await registry.record_snapshot(
        _inventory_snapshot(
            inference_node_id,
            _gpu(FIRST_GPU_UUID, "gpu-0", compute_capability="12.0"),
            # A GPU reported without a compute capability is NULL.
            _gpu(SECOND_GPU_UUID, "gpu-1"),
            pb.ComputeDevice(compute_device_id="npu-0", kind="npu", provider="test-provider"),
        ),
        session_id,
    )
    assert await gpus() == [(FIRST_GPU_UUID, "12.0"), (SECOND_GPU_UUID, None)]

    # A snapshot without an inventory leaves the GPUs as they were.
    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s2", inference_node_id=str(inference_node_id)), session_id
    )
    assert await gpus() == [(FIRST_GPU_UUID, "12.0"), (SECOND_GPU_UUID, None)]

    # The next inventory replaces them: a GPU no longer reported is gone.
    await registry.record_snapshot(
        _inventory_snapshot(
            inference_node_id, _gpu(SECOND_GPU_UUID, "gpu-1", compute_capability="12.1")
        ),
        session_id,
    )
    assert await gpus() == [(SECOND_GPU_UUID, "12.1")]
    await engine.dispose()
