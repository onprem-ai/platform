"""What the control plane shows an operator about processes holding a compute device.

Every shape here mirrors a contract message field for field, so a value an operator reads
in the UI can be traced to the byte the inference node sent. Names follow the contract,
not the reverse. Where the contract uses field presence to distinguish "not measured" from
"measured as zero", these models use `None`, and the distinction survives the trip.
"""

from datetime import UTC, datetime
from enum import StrEnum
from typing import Annotated

from pydantic import BaseModel, ConfigDict, Field

from control_plane.inference_node_requests import UnsupportedInferenceNodeAnswer
from onprem_ai.platform.v1 import inference_management_pb2 as pb

INSPECT_DEADLINE_SECONDS = 30.0
#: A stop can legitimately take the whole grace period, the runtime's own kill, and a
#: second observation on top. Timing out earlier would tell an operator nothing while a
#: GPU is being cleared, which is the one moment they are watching for a response.
TERMINATE_DEADLINE_SECONDS = 180.0
DEFAULT_TERM_GRACE_SECONDS = 10.0
DEFAULT_KILL_GRACE_SECONDS = 10.0
MAX_GRACE_SECONDS = 300.0

InferenceNodeIdPath = Annotated[str, Field(min_length=1, max_length=64)]


class StrictModel(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)


class DeviceProcessAttribution(StrEnum):
    COMPUTE = "compute"
    MPS_COMPUTE = "mps_compute"
    GRAPHICS = "graphics"


class ComputeDeviceProcessOwnership(StrEnum):
    MANAGED_BY_THIS_NODE = "managed_by_this_node"
    UNTRACKED_BY_THIS_NODE = "untracked_by_this_node"
    OTHER_NODE = "other_node"
    OTHER_USER = "other_user"
    NOT_VISIBLE = "not_visible"


class TerminationOutcome(StrEnum):
    TERMINATED = "terminated"
    ALREADY_GONE = "already_gone"
    REFUSED = "refused"
    FAILED = "failed"


class TerminationMechanism(StrEnum):
    NONE = "none"
    SIGNAL = "signal"
    CONTAINER = "container"


_ATTRIBUTION_FROM_PROTO = {
    pb.DEVICE_PROCESS_ATTRIBUTION_COMPUTE: DeviceProcessAttribution.COMPUTE,
    pb.DEVICE_PROCESS_ATTRIBUTION_MPS_COMPUTE: DeviceProcessAttribution.MPS_COMPUTE,
    pb.DEVICE_PROCESS_ATTRIBUTION_GRAPHICS: DeviceProcessAttribution.GRAPHICS,
}
_OWNERSHIP_FROM_PROTO = {
    pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_MANAGED_BY_THIS_NODE: ComputeDeviceProcessOwnership.MANAGED_BY_THIS_NODE,
    pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_UNTRACKED_BY_THIS_NODE: ComputeDeviceProcessOwnership.UNTRACKED_BY_THIS_NODE,
    pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_NODE: ComputeDeviceProcessOwnership.OTHER_NODE,
    pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_OTHER_USER: ComputeDeviceProcessOwnership.OTHER_USER,
    pb.COMPUTE_DEVICE_PROCESS_OWNERSHIP_NOT_VISIBLE: ComputeDeviceProcessOwnership.NOT_VISIBLE,
}
_OUTCOME_FROM_PROTO = {
    pb.TERMINATION_OUTCOME_TERMINATED: TerminationOutcome.TERMINATED,
    pb.TERMINATION_OUTCOME_ALREADY_GONE: TerminationOutcome.ALREADY_GONE,
    pb.TERMINATION_OUTCOME_REFUSED: TerminationOutcome.REFUSED,
    pb.TERMINATION_OUTCOME_FAILED: TerminationOutcome.FAILED,
}
_MECHANISM_FROM_PROTO = {
    pb.TERMINATION_MECHANISM_NONE: TerminationMechanism.NONE,
    pb.TERMINATION_MECHANISM_SIGNAL: TerminationMechanism.SIGNAL,
    pb.TERMINATION_MECHANISM_CONTAINER: TerminationMechanism.CONTAINER,
}


class ComputeDeviceProcessView(StrictModel):
    """One process holding a compute device, as the inference node attributed it.

    `ownership_evidence` and `termination_blocker` are the node's own sentences and are
    shown rather than summarised. An operator deciding whether to kill something reads the
    evidence, and a class with no evidence behind it is an assertion.
    """

    compute_device_id: str
    attribution: DeviceProcessAttribution
    process_id: int
    used_device_memory_bytes: int | None = None
    reported_process_name: str | None = None
    effective_uid: int | None = None
    effective_user_name: str | None = None
    parent_process_id: int | None = None
    command_line: str | None = None
    container_id: str | None = None
    container_name: str | None = None
    container_state: str | None = None
    inference_service_replica_id: str | None = None
    started_at: datetime | None = None
    ownership: ComputeDeviceProcessOwnership
    ownership_evidence: str
    termination_blocker: str | None = None
    force_overridable: bool


class ComputeDeviceProcessInspectionView(StrictModel):
    # None when the node's answer carried no usable observation moment: a
    # fabricated "now" would name a moment the node never measured, and the
    # boundary of what was sampled is exactly what this view exists to state.
    observed_at: datetime | None
    processes: tuple[ComputeDeviceProcessView, ...] = ()
    source_notes: tuple[str, ...] = ()
    evidence_sources: tuple[str, ...] = ()


class TerminateComputeDeviceProcessView(StrictModel):
    process_id: int
    outcome: TerminationOutcome
    mechanism: TerminationMechanism
    signals_sent: tuple[str, ...] = ()
    message: str
    waited_seconds: float | None = None
    note: str | None = None
    device_after: ComputeDeviceProcessInspectionView | None = None


class InspectComputeDeviceProcessesRequest(StrictModel):
    inference_node_id: Annotated[
        InferenceNodeIdPath,
        Field(description="The inference node's id, as GET /api/v1/inference-nodes/list answers it (inference_node_id)."),
    ]
    compute_device_id: str | None = Field(
        default=None,
        max_length=128,
        description=(
            "Limit the answer to one GPU: its compute device id, as the inference node's "
            "hardware inventory in GET /api/v1/inference-nodes/list names it. Omit it for "
            "every GPU the node can see."
        ),
    )


class TerminateComputeDeviceProcessRequest(StrictModel):
    inference_node_id: Annotated[
        InferenceNodeIdPath,
        Field(description="The inference node's id, as GET /api/v1/inference-nodes/list answers it (inference_node_id)."),
    ]
    process_id: int = Field(
        ge=1,
        le=2**32 - 1,
        description=(
            "The operating system process id to stop, as inspect-processes lists it for "
            "this inference node."
        ),
    )
    force: bool = Field(
        default=False,
        description=(
            "Stop the process even though the inference node's policy refuses it (a "
            "process of another user, or one this node did not start). Never overrides "
            "a structural refusal: an ancestor of the node's own software, a kernel "
            "thread, or a process the node cannot identify is refused whatever this says."
        ),
    )
    #: Required. This stops a running workload, and the node records the reason with the
    #: outcome; an unexplained kill is an incident report with no author.
    reason: str = Field(
        min_length=3,
        max_length=500,
        description=(
            "Why the process is stopped, in words; the inference node records it with the "
            "outcome as the trace of who asked and why."
        ),
    )
    term_grace_seconds: float | None = Field(
        default=None,
        gt=0,
        le=MAX_GRACE_SECONDS,
        description=(
            "Seconds to wait after the polite stop signal before the forced one; omit it "
            "for the inference node's default. At most 300."
        ),
    )
    kill_grace_seconds: float | None = Field(
        default=None,
        gt=0,
        le=MAX_GRACE_SECONDS,
        description=(
            "Seconds to wait after the forced stop for the process to disappear before "
            "the answer reports it still running; omit it for the inference node's "
            "default. At most 300."
        ),
    )


def inspection_from_protobuf(message: pb.ComputeDeviceProcessResult) -> ComputeDeviceProcessInspectionView:
    """Decode the node's answer, keeping unknown fields unknown."""
    return ComputeDeviceProcessInspectionView(
        observed_at=_timestamp(message, "observed_at"),
        processes=tuple(_process_from_protobuf(process) for process in message.processes),
        source_notes=tuple(message.source_notes),
        evidence_sources=tuple(message.evidence_sources),
    )


def termination_from_protobuf(
    message: pb.TerminateComputeDeviceProcessResult,
) -> TerminateComputeDeviceProcessView:
    outcome = _OUTCOME_FROM_PROTO.get(message.outcome)
    mechanism = _MECHANISM_FROM_PROTO.get(message.mechanism)
    if outcome is None or mechanism is None:
        # An outcome the control plane cannot name is a version mismatch, and "the
        # inference node did something we cannot describe" must not be smoothed into a
        # blank row the UI would show as if the stop had never been attempted.
        raise UnsupportedInferenceNodeAnswer(
            f"the inference node reported termination outcome {message.outcome} and mechanism "
            f"{message.mechanism}, which this control plane does not understand; the lifecycle "
            "manager on that node is newer than the control plane reading it"
        )
    return TerminateComputeDeviceProcessView(
        process_id=message.process_id,
        outcome=outcome,
        mechanism=mechanism,
        signals_sent=tuple(message.signals_sent),
        message=message.message,
        waited_seconds=message.waited_seconds if message.HasField("waited_seconds") else None,
        note=message.note or None,
        device_after=(
            inspection_from_protobuf(message.device_after) if message.HasField("device_after") else None
        ),
    )


def _process_from_protobuf(process: pb.ComputeDeviceProcess) -> ComputeDeviceProcessView:
    ownership = _OWNERSHIP_FROM_PROTO.get(process.ownership)
    if ownership is None:
        raise UnsupportedInferenceNodeAnswer(
            f"the inference node described process {process.process_id} with ownership code "
            f"{process.ownership}, which this control plane does not understand"
        )

    return ComputeDeviceProcessView(
        compute_device_id=process.compute_device_id,
        attribution=_ATTRIBUTION_FROM_PROTO.get(
            process.attribution, DeviceProcessAttribution.COMPUTE
        ),
        process_id=process.process_id,
        used_device_memory_bytes=(
            process.used_device_memory_bytes if process.HasField("used_device_memory_bytes") else None
        ),
        reported_process_name=process.reported_process_name or None,
        effective_uid=process.effective_uid if process.HasField("effective_uid") else None,
        effective_user_name=process.effective_user_name or None,
        parent_process_id=process.parent_process_id if process.HasField("parent_process_id") else None,
        command_line=process.command_line or None,
        container_id=process.container_id or None,
        container_name=process.container_name or None,
        container_state=process.container_state or None,
        inference_service_replica_id=process.inference_service_replica_id or None,
        started_at=_timestamp(process, "started_at"),
        ownership=ownership,
        ownership_evidence=process.ownership_evidence,
        termination_blocker=process.termination_blocker or None,
        force_overridable=process.force_overridable,
    )


def _timestamp(message: object, field_name: str) -> datetime | None:
    if not hasattr(message, "HasField") or not message.HasField(field_name):  # type: ignore[attr-defined]
        return None
    value = getattr(message, field_name)
    if value.seconds == 0 and value.nanos == 0:
        return None
    return value.ToDatetime(tzinfo=UTC)
