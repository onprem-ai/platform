"""The maintenance an inference node reports, as the control plane stores and answers it."""

import uuid
from datetime import datetime
from typing import Literal

from pydantic import BaseModel, ConfigDict, Field

from control_plane.protobuf_storage import timestamp_to_datetime
from control_plane.software_updates.release_version import ReleaseVersion
from onprem_ai.platform.v1 import inference_management_pb2 as pb

MaintenancePhase = Literal["accepting-work", "entering-maintenance", "in-maintenance"]
MaintenanceReason = Literal["operator-requested", "software-update", "machine-shutdown"]
MaintenanceRequesterKind = Literal["control-plane-request", "node-command-user", "node-automatic"]

#: The first release whose inference nodes have maintenance, by release order (its
#: first candidate was published before maintenance). A node before it ignores a
#: maintenance command, so the control plane refuses one for it at once.
FIRST_RELEASE_WITH_MAINTENANCE = ReleaseVersion(exact="5.4.0-rc.2")
#: The release an operator updates such a node to.
FIRST_STABLE_RELEASE_WITH_MAINTENANCE = "5.4.0"


def node_has_maintenance(lifecycle_manager_version: str) -> bool:
    """Whether a node of this release has maintenance; True for a version this control
    plane cannot order (a development build), which the node itself then answers."""
    try:
        return ReleaseVersion(exact=lifecycle_manager_version).release_order >= FIRST_RELEASE_WITH_MAINTENANCE.release_order
    except ValueError:
        return True


#: The grace period a start that names none gets, as the node applies it.
DEFAULT_GRACE_PERIOD_SECONDS = 180
#: The longest grace period the node accepts.
MAXIMUM_GRACE_PERIOD_SECONDS = 24 * 60 * 60
#: The note is cropped by the node at this length, never refused.
MAXIMUM_NOTE_CHARACTERS = 500

_PHASES: dict[int, MaintenancePhase] = {
    pb.MAINTENANCE_PHASE_ACCEPTING_WORK: "accepting-work",
    pb.MAINTENANCE_PHASE_ENTERING_MAINTENANCE: "entering-maintenance",
    pb.MAINTENANCE_PHASE_IN_MAINTENANCE: "in-maintenance",
}
_REASONS: dict[int, MaintenanceReason] = {
    pb.MAINTENANCE_REASON_OPERATOR_REQUESTED: "operator-requested",
    pb.MAINTENANCE_REASON_SOFTWARE_UPDATE: "software-update",
    pb.MAINTENANCE_REASON_MACHINE_SHUTDOWN: "machine-shutdown",
}


class MaintenanceRequesterView(BaseModel):
    """Who started a maintenance."""

    model_config = ConfigDict(extra="forbid", strict=True)

    kind: MaintenanceRequesterKind = Field(
        description=(
            "control-plane-request: a person through the control plane (the Servers page, the "
            "API, MCP); request_id is the request, and the audit log record "
            "inference-node.start-maintenance with the same request_id names the account and "
            "API key. node-command-user: a person on the machine with onprem-ai-node "
            "maintenance start; node_command_user is the user the command ran as. "
            "node-automatic: the inference node itself (its shutdown)."
        )
    )
    request_id: str | None = None
    node_command_user: str | None = None


class InferenceNodeMaintenanceView(BaseModel):
    """An inference node's maintenance as it last reported it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    phase: MaintenancePhase = Field(
        description=(
            "accepting-work: models run, jobs and downloads run, new work starts. "
            "entering-maintenance: downloads are paused; running models keep serving and running "
            "jobs keep running until grace_period_ends_at, when the node stops them; nothing new "
            "starts. in-maintenance: nothing runs; the deployed models stay deployed and start "
            "again when maintenance ends."
        )
    )
    reason: MaintenanceReason | None = Field(description="Why; null while accepting-work.")
    note: str | None = Field(description="The operator's note; null when none was given.")
    requester: MaintenanceRequesterView | None = Field(description="Who started it; null while accepting-work.")
    grace_period_ends_at: datetime | None = Field(
        description="While entering-maintenance: when the node stops the models and jobs still running."
    )
    changed_at: datetime | None = Field(description="When the phase last changed, on the node's clock.")
    observed_at: datetime | None = Field(
        default=None,
        description=(
            "When the control plane last heard this maintenance from the node. While the node "
            "is not connected, the maintenance may have changed on the machine since."
        ),
    )


class InferenceNodeMaintenanceDisplay(BaseModel):
    """What the node's card shows of its maintenance, decided by the control plane."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: Whether the node is entering or in maintenance: the card draws the maintenance
    #: badge beside the connection badge then, as it draws the update_required badge.
    in_maintenance: bool
    #: The badge: "Accepting work", "Entering maintenance", "In maintenance".
    label: str
    #: One sentence: why, who asked, since when, and what comes back.
    message: str
    #: Why Start maintenance is unavailable now; None when it is available.
    start_unavailable_reason: str | None
    #: Why End maintenance is unavailable now; None when it is available.
    end_unavailable_reason: str | None


_REASON_WORDS = {
    "operator-requested": "requested by an operator",
    "software-update": "for its software update",
    "machine-shutdown": "because its machine is shutting down",
}


def maintenance_display(
    display_name: str,
    maintenance: "InferenceNodeMaintenanceView | None",
    *,
    connected: bool,
    update_waits: bool = False,
    has_maintenance: bool = True,
) -> InferenceNodeMaintenanceDisplay:
    """The card's words for one node's maintenance; None is a node that reported none.
    ``update_waits``: a software update that needs maintenance is pinned on the node and
    has not switched yet, so an operator's End hands the node to the update's own
    maintenance."""
    not_connected = (
        f"{display_name} is not connected to the control plane. On the machine itself, use "
        "sudo onprem-ai-node maintenance."
    )
    if maintenance is None and not has_maintenance:
        return InferenceNodeMaintenanceDisplay(
            in_maintenance=False,
            label="Accepting work",
            message=f"{display_name} runs a release without maintenance: it takes work.",
            start_unavailable_reason=(
                f"{display_name} runs a release without maintenance. Update it to "
                f"{FIRST_STABLE_RELEASE_WITH_MAINTENANCE} or later from its menu (Software update)."
            ),
            end_unavailable_reason=f"{display_name} is not in maintenance.",
        )
    if maintenance is None:
        # A node with maintenance that has not reported it since it connected.
        return InferenceNodeMaintenanceDisplay(
            in_maintenance=False,
            label="Accepting work",
            message=f"{display_name} has not reported its maintenance since it connected.",
            start_unavailable_reason=None if connected else not_connected,
            end_unavailable_reason=f"{display_name} is not in maintenance.",
        )
    if maintenance.phase == "accepting-work":
        return InferenceNodeMaintenanceDisplay(
            in_maintenance=False,
            label="Accepting work",
            message=f"{display_name} takes work.",
            start_unavailable_reason=None if connected else not_connected,
            end_unavailable_reason=f"{display_name} is not in maintenance.",
        )
    reason = _REASON_WORDS.get(maintenance.reason or "", "")
    requester = ""
    if maintenance.requester is not None and maintenance.requester.kind == "node-command-user":
        user = maintenance.requester.node_command_user
        requester = f" on the machine{f' by {user}' if user else ''}"
    elif maintenance.requester is not None and maintenance.requester.kind == "control-plane-request":
        requester = " through the control plane"
    note = f' Note: "{maintenance.note}".' if maintenance.note else ""
    if maintenance.phase == "entering-maintenance":
        ends = (
            maintenance.grace_period_ends_at.strftime("%Y-%m-%d %H:%M:%S UTC")
            if maintenance.grace_period_ends_at is not None
            else "the end of its grace period"
        )
        message = (
            f"{display_name} enters maintenance, {reason}{requester}. Its downloads are paused; its "
            f"models keep serving and its jobs keep running until {ends}, then it stops them.{note}"
        )
        label = "Entering maintenance"
    else:
        message = (
            f"{display_name} is in maintenance, {reason}{requester}: nothing runs. Its deployed "
            f"models start again when maintenance ends.{note}"
        )
        label = "In maintenance"
    if update_waits and maintenance.reason != "software-update":
        message += (
            f" A software update of {display_name} waits for this maintenance; if you end it, the "
            "update starts its own maintenance and stops the models again."
        )
    if not connected:
        heard = (
            maintenance.observed_at.strftime("%Y-%m-%d %H:%M:%S UTC")
            if maintenance.observed_at is not None
            else "its last report"
        )
        message = (
            f"{display_name} is not connected; as it last reported at {heard}: {message} It may "
            "have changed on the machine since."
        )
    end_unavailable: str | None = None if connected else not_connected
    if maintenance.reason == "software-update":
        end_unavailable = "The software update ends this maintenance itself once it is installed."
    start_unavailable = f"{display_name} is {label.lower()} already."
    if maintenance.reason == "software-update":
        start_unavailable = f"{display_name} is {label.lower()} for its software update, which ends it itself."
    return InferenceNodeMaintenanceDisplay(
        in_maintenance=True,
        label=label,
        message=message,
        start_unavailable_reason=start_unavailable,
        end_unavailable_reason=end_unavailable,
    )


def maintenance_from_protobuf(maintenance: pb.NodeMaintenance) -> InferenceNodeMaintenanceView | None:
    """Decode the node's report; None for a phase this control plane cannot name (a node
    of an earlier release sends none at all)."""
    phase = _PHASES.get(maintenance.phase)
    if phase is None:
        return None
    requester: MaintenanceRequesterView | None = None
    which = maintenance.requester.WhichOneof("requester") if maintenance.HasField("requester") else None
    if which == "control_plane_request":
        requester = MaintenanceRequesterView(
            kind="control-plane-request", request_id=maintenance.requester.control_plane_request.request_id
        )
    elif which == "node_command_user":
        requester = MaintenanceRequesterView(
            kind="node-command-user", node_command_user=maintenance.requester.node_command_user or None
        )
    elif which == "node_automatic":
        requester = MaintenanceRequesterView(kind="node-automatic")
    return InferenceNodeMaintenanceView(
        phase=phase,
        reason=_REASONS.get(maintenance.reason),
        note=maintenance.note or None,
        requester=requester,
        grace_period_ends_at=(
            timestamp_to_datetime(maintenance.grace_period_ends_at)
            if maintenance.HasField("grace_period_ends_at")
            else None
        ),
        changed_at=timestamp_to_datetime(maintenance.changed_at) if maintenance.HasField("changed_at") else None,
    )


class StartMaintenanceRequest(BaseModel):
    """Start one inference node's maintenance."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: uuid.UUID = Field(
        strict=False,
        description="The inference node, as a UUID string; the ids come from GET /api/v1/inference-nodes/list.",
    )
    note: str | None = Field(
        default=None,
        description=(
            "Why the node is in maintenance, shown on its card (\"replacing GPU 2\"); cropped at "
            f"{MAXIMUM_NOTE_CHARACTERS} characters, never refused."
        ),
    )
    grace_period_seconds: int = Field(
        default=DEFAULT_GRACE_PERIOD_SECONDS,
        ge=0,
        le=MAXIMUM_GRACE_PERIOD_SECONDS,
        description=(
            "How long running models keep serving and running jobs (benchmarks) keep running "
            "before the node stops them. 0 stops them at once. Downloads pause at once whatever "
            "it is, and continue after maintenance."
        ),
    )


class EndMaintenanceRequest(BaseModel):
    """End one inference node's maintenance."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: uuid.UUID = Field(
        strict=False,
        description="The inference node, as a UUID string; the ids come from GET /api/v1/inference-nodes/list.",
    )


class InferenceNodeMaintenanceAnswer(BaseModel):
    """The node's maintenance after the command."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: uuid.UUID
    maintenance: InferenceNodeMaintenanceView


class InferenceNodeMaintenanceRefused(Exception):
    """The node refused the command; its code, complete reason and its maintenance."""

    def __init__(self, code: str, detail: str, maintenance: InferenceNodeMaintenanceView | None) -> None:
        super().__init__(f"{code}: {detail}")
        self.code = code
        self.detail = detail
        self.maintenance = maintenance


#: The node answers once the change is recorded and applied: an end waits until its
#: models' starts are under way.
MAINTENANCE_DEADLINE_SECONDS = 60.0
