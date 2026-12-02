"""The shapes of inspecting one container of a replica on an inference node.

The node is authoritative: it reads the container from its container runtime, lists the
processes running in it, and measures the host filesystem under each mount itself. These
models carry the operator's request to it and its answer back, field for field with
``ContainerInspectRequest`` / ``ContainerInspectResult``. Where the contract marks a size
optional, "not measured" is ``None``, never zero; the reason is ``filesystem_error``.
"""

import uuid
from datetime import datetime

from pydantic import BaseModel, ConfigDict, Field

from control_plane.inference_node_requests import (
    InferenceNodeReportedFailure,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.protobuf_storage import timestamp_to_datetime
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The node answers from its container runtime and a statfs per mount: seconds, even on
#: a busy machine, and an operator is watching a dialog for it.
INSPECT_DEADLINE_SECONDS = 30.0

# The node's refusal codes (contract vocabulary, contracts/management.md).
CONTAINER_NOT_FOUND_CODE = "container-inspect-container-not-found"
RUNTIME_UNREACHABLE_CODE = "container-inspect-runtime-unreachable"


class InspectContainerRequest(BaseModel):
    """Inspect one container of one replica on one inference node."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(strict=False, description="The inference node's id, as GET /api/v1/inference-nodes/list answers it (inference_node_id).")
    inference_service_replica_id: str = Field(
        min_length=1,
        max_length=128,
        description=(
            "The replica whose container is inspected, as GET "
            "/api/v1/inference-services/list answers it (inference_service_replica_id)."
        ),
    )
    # The compose service name of the container: ContainerStatus.name.
    container_name: str = Field(
        min_length=1,
        max_length=256,
        description=(
            "The container's name within its replica, as the replica's containers list "
            "names it (the inference_service_inventory live snapshot carries it)."
        ),
    )


class ContainerMountView(BaseModel):
    """One mount of the container, with the host filesystem its source lives on."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    source: str
    destination: str
    read_only: bool
    type: str
    filesystem_device: str
    filesystem_mount_point: str
    filesystem_total_bytes: int | None
    filesystem_available_bytes: int | None
    filesystem_error: str


class ContainerInspectView(BaseModel):
    """What the node read about the container, when it read it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    observed_at: datetime
    # The container runtime's inspect as JSON text, every environment variable value
    # already replaced by "<redacted>" on the node.
    inspect_json: str
    process_titles: list[str]
    processes: list[list[str]]
    mounts: list[ContainerMountView]


class ContainerInspectRefused(InferenceNodeReportedFailure):
    """The node could not inspect the container, with its code and complete reason."""


def container_inspect_from_protobuf(result: pb.ContainerInspectResult) -> ContainerInspectView:
    """Decode the node's answer; a refusal raises."""
    if result.HasField("error"):
        raise ContainerInspectRefused(result.error.code, result.error.message)
    observed_at = timestamp_to_datetime(result.observed_at)
    if observed_at is None:
        raise UnsupportedInferenceNodeAnswer(
            f"container inspect answer {result.request_id} carries no usable observed_at "
            f"({result.observed_at.seconds}s), which the contract says it always carries"
        )
    return ContainerInspectView(
        observed_at=observed_at,
        inspect_json=result.inspect_json,
        process_titles=list(result.process_titles),
        processes=[list(row.values) for row in result.processes],
        mounts=[_mount_from_protobuf(mount) for mount in result.mounts],
    )


def _mount_from_protobuf(mount: pb.ContainerMount) -> ContainerMountView:
    return ContainerMountView(
        source=mount.source,
        destination=mount.destination,
        read_only=mount.read_only,
        type=mount.type,
        filesystem_device=mount.filesystem_device,
        filesystem_mount_point=mount.filesystem_mount_point,
        filesystem_total_bytes=(
            mount.filesystem_total_bytes if mount.HasField("filesystem_total_bytes") else None
        ),
        filesystem_available_bytes=(
            mount.filesystem_available_bytes
            if mount.HasField("filesystem_available_bytes")
            else None
        ),
        filesystem_error=mount.filesystem_error,
    )
