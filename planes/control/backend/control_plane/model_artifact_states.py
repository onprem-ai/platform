"""What an operator is told about a model artifact's download, decided in one place.

A model weight or a model image arrives with the node's observed phase, the node's
transfers and whether an operator paused it; this module turns them into the one state
the page shows (queued, downloading, waiting to retry, verifying, paused, cancelling,
removing, failed, waiting for the inference node, downloaded), its label, whether it is still an active download, the
complete error text and whether that error is a leftover the operator may hide, and the
size worth showing. From those states it derives, across every inference node, whether
each deploy profile is downloaded, downloading, paused, or failed there -- the verdict the Models
page and the download dialog show.
"""

import uuid
from typing import Literal

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", strict=True)

RESOURCE_PHASE_PENDING = "RESOURCE_PHASE_PENDING"
RESOURCE_PHASE_IN_PROGRESS = "RESOURCE_PHASE_IN_PROGRESS"
RESOURCE_PHASE_READY = "RESOURCE_PHASE_READY"
RESOURCE_PHASE_REMOVING = "RESOURCE_PHASE_REMOVING"
RESOURCE_PHASE_FAILED = "RESOURCE_PHASE_FAILED"

TRANSFER_PHASE_QUEUED = "TRANSFER_PHASE_QUEUED"
TRANSFER_PHASE_DOWNLOADING = "TRANSFER_PHASE_DOWNLOADING"
TRANSFER_PHASE_VERIFYING = "TRANSFER_PHASE_VERIFYING"
TRANSFER_PHASE_COMPLETED = "TRANSFER_PHASE_COMPLETED"
TRANSFER_PHASE_CANCEL_REQUESTED = "TRANSFER_PHASE_CANCEL_REQUESTED"
TRANSFER_PHASE_CANCELLED = "TRANSFER_PHASE_CANCELLED"
TRANSFER_PHASE_FAILED = "TRANSFER_PHASE_FAILED"
TRANSFER_PHASE_PAUSED = "TRANSFER_PHASE_PAUSED"

#: The label of a download an operator paused that the inference node has not stopped
#: yet: it has not applied the pause (disconnected, or a release before the pause).
PAUSING_LABEL = "Pausing"

#: The node reports a retry backoff as a DOWNLOADING transfer whose status message
#: starts with this (the lifecycle manager's own wording).
WAITING_TO_RETRY_PREFIX = "Waiting to retry"

FAILED_WITHOUT_MESSAGE = (
    "The inference node reported the download as failed without an error message"
)

ModelArtifactDisplayKind = Literal[
    "queued",
    "downloading",
    "retry_wait",
    "verifying",
    "paused",
    "cancelling",
    "removing",
    "failed",
    "waiting_for_inference_node",
    "downloaded",
]

#: States in which the error text IS the row's current condition: the failure itself, a
#: node waiting to retry, a removal, or an artifact the node has not reported yet. Any
#: other state's error is a leftover of an attempt the node moved past.
_CURRENT_ERROR_KINDS: frozenset[str] = frozenset(
    {"failed", "retry_wait", "removing", "waiting_for_inference_node"}
)

_LABELS: dict[str, str] = {
    "queued": "Queued",
    "downloading": "Downloading",
    "retry_wait": "Waiting to retry",
    "verifying": "Verifying",
    "paused": "Paused",
    "cancelling": "Cancelling",
    "removing": "Removing",
    "failed": "Failed",
    "waiting_for_inference_node": "Waiting for inference node",
    "downloaded": "Downloaded",
}


class ModelArtifactDisplayState(BaseModel):
    """The one state the page shows for a model artifact, and what goes with it."""

    model_config = _STRICT

    kind: ModelArtifactDisplayKind
    label: str
    # An active download (progress, cancel, the error box) rather than a downloaded
    # artifact: anything not confirmed downloaded stays active, so an artifact never
    # silently disappears from the downloads the operator watches.
    active: bool
    # The node's most recently updated transfer of this artifact; None when it reports
    # none.
    latest_transfer_id: str | None
    # The complete error text: the latest transfer's, which is the most specific, else
    # the artifact's own; None when neither carries one.
    error_message: str | None
    # The error report the inference node wrote for exactly that error (the same
    # error the message is taken from), for the operator to open and send to support;
    # None when the error names none, and None with no error.
    error_report_id: str | None
    # Whether the error is a leftover of an attempt the node already moved past, which
    # the operator may hide from the page. Never true in a state whose meaning is the
    # error; False when there is no error.
    error_dismissible: bool
    # The size worth showing: the artifact's own once it is downloaded, the download's
    # total while it runs; None when neither is known.
    size_bytes: int | None
    # How far the download is, from the latest transfer while it is not settled
    # (queued, downloading, waiting to retry, verifying, cancelling): the bytes done,
    # the throughput and the seconds left, so one read of the artifact answers "how
    # far is it". None when no download is in flight, and None for a figure the node
    # did not report (a throughput of 0 is no measurement, not a stall).
    completed_bytes: int | None
    bytes_per_second: int | None
    eta_seconds: int | None


class ArtifactTransferFacts(BaseModel):
    """The transfer fields a display state is derived from."""

    model_config = ConfigDict(extra="forbid")

    transfer_id: str
    phase: str
    status_message: str
    total_bytes: int
    error_message: str | None
    error_report_id: str | None = None
    completed_bytes: int = 0
    bytes_per_second: int = 0


def _is_settled(phase: str) -> bool:
    return phase in (TRANSFER_PHASE_COMPLETED, TRANSFER_PHASE_CANCELLED)


def _kind(
    phase: str | None, transfer: ArtifactTransferFacts | None, paused: bool
) -> ModelArtifactDisplayKind:
    if phase == RESOURCE_PHASE_FAILED or (
        transfer is not None and transfer.phase == TRANSFER_PHASE_FAILED
    ):
        return "failed"
    if phase == RESOURCE_PHASE_REMOVING:
        return "removing"
    # An operator's pause holds whatever is not downloaded yet; a download that finished
    # before the node stopped it is downloaded.
    if paused and not (
        phase == RESOURCE_PHASE_READY
        and (transfer is None or _is_settled(transfer.phase))
    ):
        return "paused"
    if transfer is not None and not _is_settled(transfer.phase):
        # A paused transfer the control plane no longer pauses: resumed, and the node
        # has not applied it yet.
        if transfer.phase in (TRANSFER_PHASE_QUEUED, TRANSFER_PHASE_PAUSED):
            return "queued"
        if transfer.phase == TRANSFER_PHASE_VERIFYING:
            return "verifying"
        if transfer.phase == TRANSFER_PHASE_CANCEL_REQUESTED:
            return "cancelling"
        if transfer.status_message.startswith(WAITING_TO_RETRY_PREFIX):
            return "retry_wait"
        return "downloading"
    if phase == RESOURCE_PHASE_READY:
        return "downloaded"
    if phase == RESOURCE_PHASE_PENDING:
        return "queued"
    if phase == RESOURCE_PHASE_IN_PROGRESS:
        return "downloading"
    # No phase: the control plane wants the artifact, and the node has not reported it
    # yet (disconnected, or the revision is not applied).
    return "waiting_for_inference_node"


def describe_model_artifact(
    phase: str | None,
    size_bytes: int | None,
    artifact_error_message: str | None,
    transfer: ArtifactTransferFacts | None,
    artifact_error_report_id: str | None = None,
    paused: bool = False,
) -> ModelArtifactDisplayState:
    """The display state of one artifact from its phase, its latest transfer, and
    whether an operator paused its download (``paused``, the control plane's request).

    A paused download is "Paused" once the node reports its transfer paused, and
    "Pausing" until then.

    The error and its report id come from the same source: the latest transfer's
    error when it carries one, else the artifact's own, so the id shown always names
    the report of exactly the error shown beside it.
    """
    kind = _kind(phase, transfer, paused)
    label = _LABELS[kind]
    if kind == "paused" and (transfer is None or transfer.phase != TRANSFER_PHASE_PAUSED):
        label = PAUSING_LABEL
    if transfer is not None and transfer.error_message:
        error_message: str | None = transfer.error_message
        error_report_id = transfer.error_report_id
    else:
        error_message = artifact_error_message
        error_report_id = artifact_error_report_id if artifact_error_message else None
    transfer_total = transfer.total_bytes if transfer is not None and transfer.total_bytes > 0 else None
    if phase == RESOURCE_PHASE_READY and size_bytes:
        shown_size: int | None = size_bytes
    else:
        shown_size = transfer_total if transfer_total is not None else (size_bytes or None)
    in_flight = transfer if transfer is not None and not _is_settled(transfer.phase) and kind != "failed" else None
    return ModelArtifactDisplayState(
        kind=kind,
        label=label,
        active=kind != "downloaded",
        latest_transfer_id=transfer.transfer_id if transfer is not None else None,
        error_message=error_message,
        error_report_id=error_report_id,
        error_dismissible=error_message is not None and kind not in _CURRENT_ERROR_KINDS,
        size_bytes=shown_size,
        completed_bytes=in_flight.completed_bytes if in_flight is not None else None,
        bytes_per_second=(
            in_flight.bytes_per_second
            if in_flight is not None and in_flight.bytes_per_second > 0
            else None
        ),
        eta_seconds=(
            transfer_eta_seconds(
                in_flight.completed_bytes, in_flight.total_bytes, in_flight.bytes_per_second
            )
            if in_flight is not None
            else None
        ),
    )


def transfer_eta_seconds(completed_bytes: int, total_bytes: int, bytes_per_second: int) -> int | None:
    """Seconds until a transfer finishes at its current throughput; None when unknown."""
    if bytes_per_second <= 0 or total_bytes <= 0:
        return None
    remaining = max(total_bytes - completed_bytes, 0)
    return -(-remaining // bytes_per_second)


class InferenceNodeReference(BaseModel):
    """An inference node named by id, for links, and by display name, for text."""

    model_config = _STRICT

    inference_node_id: str
    display_name: str


class InferenceNodeDownloadFailure(BaseModel):
    """An inference node where a deploy profile's download failed, and why, in full."""

    model_config = _STRICT

    inference_node_id: str
    display_name: str
    message: str


class DeployProfileDownloadStatus(BaseModel):
    """Where one deploy profile's downloads stand, across every inference node."""

    model_config = _STRICT

    model_catalog_id: str
    deploy_profile_path: str
    # Nodes still acquiring any of its artifacts.
    downloading_on: list[InferenceNodeReference]
    # Nodes where an operator paused one of its downloads, and none failed: nothing
    # arrives there until it is resumed.
    paused_on: list[InferenceNodeReference]
    # Nodes where every weight and image the profile lists in its catalog is
    # downloaded.
    downloaded_on: list[InferenceNodeReference]
    # Nodes where one of its downloads failed; one failure's message verbatim, several
    # one per line, each after its artifact.
    failed_on: list[InferenceNodeDownloadFailure]


class ProfileArtifactsOnNode(BaseModel):
    """One deploy profile's artifacts on one node, as the verdict reads them."""

    model_config = ConfigDict(extra="forbid")

    inference_node_id: uuid.UUID
    display_name: str
    model_catalog_id: str
    deploy_profile_path: str
    # (artifact id as the operator reads it, weight key or image id, display state)
    weights: list[tuple[str, str, ModelArtifactDisplayState]]
    images: list[tuple[str, str, ModelArtifactDisplayState]]


def deploy_profile_download_statuses(
    profiles_on_nodes: list[ProfileArtifactsOnNode],
    expected_by_profile: dict[tuple[str, str], tuple[set[str], set[str]]],
) -> list[DeployProfileDownloadStatus]:
    """Judge every deploy profile on every node that holds any of its artifacts.

    - failed, when any of its artifacts failed there;
    - paused, when an operator paused any of its downloads there;
    - downloading, when any of them is not yet downloaded (queued, in progress, not
      reported yet);
    - downloaded, only when every weight and every image the catalog lists for the
      profile (``expected_by_profile``: weight keys and image ids) is downloaded there;
    - otherwise nothing: part of it is there with nothing in flight, and downloading it
      again fills the gap. A profile its catalog no longer lists has no expected set
      and is never judged downloaded.
    """
    statuses: dict[tuple[str, str], DeployProfileDownloadStatus] = {}

    def status_of(profile: tuple[str, str]) -> DeployProfileDownloadStatus:
        return statuses.setdefault(
            profile,
            DeployProfileDownloadStatus(
                model_catalog_id=profile[0],
                deploy_profile_path=profile[1],
                downloading_on=[],
                paused_on=[],
                downloaded_on=[],
                failed_on=[],
            ),
        )

    for on_node in profiles_on_nodes:
        profile = (on_node.model_catalog_id, on_node.deploy_profile_path)
        artifacts = on_node.weights + on_node.images
        if not artifacts:
            continue
        node_id, node_name = str(on_node.inference_node_id), on_node.display_name
        failures = [
            (artifact_id, state.error_message or FAILED_WITHOUT_MESSAGE)
            for artifact_id, _, state in artifacts
            if state.kind == "failed"
        ]
        if failures:
            message = (
                failures[0][1]
                if len(failures) == 1
                else "\n".join(f"{artifact_id}: {text}" for artifact_id, text in failures)
            )
            status_of(profile).failed_on.append(
                InferenceNodeDownloadFailure(
                    inference_node_id=node_id, display_name=node_name, message=message
                )
            )
        elif any(state.kind == "paused" for _, _, state in artifacts):
            status_of(profile).paused_on.append(
                InferenceNodeReference(inference_node_id=node_id, display_name=node_name)
            )
        elif any(state.kind != "downloaded" for _, _, state in artifacts):
            status_of(profile).downloading_on.append(
                InferenceNodeReference(inference_node_id=node_id, display_name=node_name)
            )
        else:
            expected = expected_by_profile.get(profile)
            if expected is not None and (
                expected[0] <= {key for _, key, _ in on_node.weights}
                and expected[1] <= {key for _, key, _ in on_node.images}
            ):
                status_of(profile).downloaded_on.append(
                    InferenceNodeReference(inference_node_id=node_id, display_name=node_name)
                )
    return sorted(
        statuses.values(),
        key=lambda status: (status.model_catalog_id, status.deploy_profile_path),
    )
