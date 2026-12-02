"""What an operator is told about a download, and where each deploy profile stands.

The display state of a model artifact and the per-profile verdict across inference
nodes are the control plane's decisions; the page renders them. These tests pin every
state the page can show, which errors an operator may hide, the size worth showing, and
the downloaded / downloading / failed verdict of a deploy profile.
"""

import uuid

import pytest

from control_plane.model_artifact_states import (
    FAILED_WITHOUT_MESSAGE,
    RESOURCE_PHASE_FAILED,
    RESOURCE_PHASE_IN_PROGRESS,
    RESOURCE_PHASE_PENDING,
    RESOURCE_PHASE_READY,
    RESOURCE_PHASE_REMOVING,
    TRANSFER_PHASE_CANCEL_REQUESTED,
    TRANSFER_PHASE_CANCELLED,
    TRANSFER_PHASE_COMPLETED,
    TRANSFER_PHASE_DOWNLOADING,
    TRANSFER_PHASE_FAILED,
    TRANSFER_PHASE_QUEUED,
    TRANSFER_PHASE_VERIFYING,
    ArtifactTransferFacts,
    ModelArtifactDisplayState,
    ProfileArtifactsOnNode,
    deploy_profile_download_statuses,
    describe_model_artifact,
    transfer_eta_seconds,
)

LICENSE_SERVER_UNAVAILABLE_MESSAGE = (
    "Cannot reach the license server (ConnectError): connection refused by "
    "license.api.onprem.ai:443"
)


def _transfer(
    phase: str,
    status_message: str = "Downloading 3 of 12 files",
    error_message: str | None = None,
    total_bytes: int = 1000,
) -> ArtifactTransferFacts:
    return ArtifactTransferFacts(
        transfer_id="t-1",
        phase=phase,
        status_message=status_message,
        total_bytes=total_bytes,
        error_message=error_message,
    )


@pytest.mark.parametrize(
    ("phase", "transfer", "kind", "label", "active"),
    [
        (None, None, "waiting_for_inference_node", "Waiting for inference node", True),
        (RESOURCE_PHASE_PENDING, None, "queued", "Queued", True),
        (RESOURCE_PHASE_IN_PROGRESS, None, "downloading", "Downloading", True),
        (RESOURCE_PHASE_READY, None, "downloaded", "Downloaded", False),
        (RESOURCE_PHASE_FAILED, None, "failed", "Failed", True),
        (RESOURCE_PHASE_REMOVING, None, "removing", "Removing", True),
        (RESOURCE_PHASE_IN_PROGRESS, _transfer(TRANSFER_PHASE_QUEUED), "queued", "Queued", True),
        (
            RESOURCE_PHASE_IN_PROGRESS,
            _transfer(TRANSFER_PHASE_DOWNLOADING),
            "downloading",
            "Downloading",
            True,
        ),
        (
            RESOURCE_PHASE_IN_PROGRESS,
            _transfer(TRANSFER_PHASE_DOWNLOADING, "Waiting to retry: refused"),
            "retry_wait",
            "Waiting to retry",
            True,
        ),
        (RESOURCE_PHASE_IN_PROGRESS, _transfer(TRANSFER_PHASE_VERIFYING), "verifying", "Verifying", True),
        (
            RESOURCE_PHASE_IN_PROGRESS,
            _transfer(TRANSFER_PHASE_CANCEL_REQUESTED),
            "cancelling",
            "Cancelling",
            True,
        ),
        # A failed transfer is a failed download, whatever the artifact's own phase.
        (RESOURCE_PHASE_IN_PROGRESS, _transfer(TRANSFER_PHASE_FAILED), "failed", "Failed", True),
        # A settled transfer leaves the state to the artifact's own phase.
        (RESOURCE_PHASE_READY, _transfer(TRANSFER_PHASE_COMPLETED), "downloaded", "Downloaded", False),
        (None, _transfer(TRANSFER_PHASE_CANCELLED), "waiting_for_inference_node", "Waiting for inference node", True),
        # A running transfer on a READY artifact (a download started again) is active.
        (RESOURCE_PHASE_READY, _transfer(TRANSFER_PHASE_DOWNLOADING), "downloading", "Downloading", True),
    ],
)
def test_every_state_the_page_shows(
    phase: str | None,
    transfer: ArtifactTransferFacts | None,
    kind: str,
    label: str,
    active: bool,
) -> None:
    state = describe_model_artifact(phase, None, None, transfer)
    assert (state.kind, state.label, state.active) == (kind, label, active)
    assert state.latest_transfer_id == (transfer.transfer_id if transfer is not None else None)


def test_the_transfer_error_wins_and_a_running_downloads_leftover_may_be_hidden() -> None:
    running = describe_model_artifact(
        RESOURCE_PHASE_IN_PROGRESS,
        None,
        "the artifact's own error",
        _transfer(TRANSFER_PHASE_DOWNLOADING, error_message=LICENSE_SERVER_UNAVAILABLE_MESSAGE),
    )
    # The complete message, never shortened: an operator acts on it.
    assert running.error_message == LICENSE_SERVER_UNAVAILABLE_MESSAGE
    assert running.error_dismissible is True


@pytest.mark.parametrize(
    ("phase", "transfer"),
    [
        (RESOURCE_PHASE_FAILED, None),
        (RESOURCE_PHASE_IN_PROGRESS, _transfer(TRANSFER_PHASE_DOWNLOADING, "Waiting to retry: x")),
        (RESOURCE_PHASE_REMOVING, None),
        (None, None),
    ],
)
def test_an_error_that_is_the_rows_condition_can_never_be_hidden(
    phase: str | None, transfer: ArtifactTransferFacts | None
) -> None:
    state = describe_model_artifact(phase, None, LICENSE_SERVER_UNAVAILABLE_MESSAGE, transfer)
    assert state.error_message == LICENSE_SERVER_UNAVAILABLE_MESSAGE
    assert state.error_dismissible is False


def test_the_error_report_id_names_exactly_the_error_shown() -> None:
    """The id comes from the same error the message comes from: the transfer's when it
    carries one, else the artifact's own; never the other's id beside this message."""
    from_transfer = describe_model_artifact(
        RESOURCE_PHASE_IN_PROGRESS,
        None,
        "the artifact's own error",
        ArtifactTransferFacts(
            transfer_id="t-1",
            phase=TRANSFER_PHASE_DOWNLOADING,
            status_message="Waiting to retry: refused",
            total_bytes=1000,
            error_message=LICENSE_SERVER_UNAVAILABLE_MESSAGE,
            error_report_id="report-of-the-transfer",
        ),
        "report-of-the-artifact",
    )
    assert from_transfer.error_message == LICENSE_SERVER_UNAVAILABLE_MESSAGE
    assert from_transfer.error_report_id == "report-of-the-transfer"

    from_artifact = describe_model_artifact(
        RESOURCE_PHASE_FAILED, None, LICENSE_SERVER_UNAVAILABLE_MESSAGE, None, "report-of-the-artifact"
    )
    assert from_artifact.error_report_id == "report-of-the-artifact"

    no_report = describe_model_artifact(RESOURCE_PHASE_FAILED, None, LICENSE_SERVER_UNAVAILABLE_MESSAGE, None)
    assert no_report.error_report_id is None
    no_error = describe_model_artifact(
        RESOURCE_PHASE_IN_PROGRESS, None, None, None, "report-of-the-artifact"
    )
    assert no_error.error_report_id is None


def test_no_error_is_never_dismissible() -> None:
    state = describe_model_artifact(RESOURCE_PHASE_IN_PROGRESS, None, None, _transfer(TRANSFER_PHASE_DOWNLOADING))
    assert state.error_message is None
    assert state.error_dismissible is False


def test_the_size_is_the_artifacts_once_downloaded_and_the_downloads_total_before() -> None:
    assert describe_model_artifact(RESOURCE_PHASE_READY, 500, None, None).size_bytes == 500
    assert (
        describe_model_artifact(RESOURCE_PHASE_IN_PROGRESS, None, None, _transfer(TRANSFER_PHASE_DOWNLOADING, total_bytes=900)).size_bytes
        == 900
    )
    assert describe_model_artifact(None, None, None, None).size_bytes is None
    # A transfer that reports no total leaves the artifact's own size, or nothing.
    assert (
        describe_model_artifact(RESOURCE_PHASE_IN_PROGRESS, 0, None, _transfer(TRANSFER_PHASE_DOWNLOADING, total_bytes=0)).size_bytes
        is None
    )


def test_the_eta_is_unknown_without_throughput_or_total() -> None:
    assert transfer_eta_seconds(400, 1000, 100) == 6
    assert transfer_eta_seconds(401, 1000, 100) == 6
    assert transfer_eta_seconds(0, 1000, 0) is None
    assert transfer_eta_seconds(0, 0, 100) is None
    assert transfer_eta_seconds(1200, 1000, 100) == 0


NODE_A = uuid.UUID("11111111-1111-4111-8111-111111111111")
NODE_B = uuid.UUID("22222222-2222-4222-8222-222222222222")
PROFILE = ("onprem-ai", "rtx6k/model-a")
WEIGHT = "onprem-ai/org--model-a--model"
IMAGE = "vllm/vllm-openai:v1"


def _state(phase: str | None, error: str | None = None) -> ModelArtifactDisplayState:
    return describe_model_artifact(phase, None, error, None)


def _on_node(
    node: uuid.UUID,
    weight_phase: str | None,
    image_phase: str | None = RESOURCE_PHASE_READY,
    weight_error: str | None = None,
) -> ProfileArtifactsOnNode:
    return ProfileArtifactsOnNode(
        inference_node_id=node,
        display_name=f"gpu-{str(node)[0]}",
        model_catalog_id=PROFILE[0],
        deploy_profile_path=PROFILE[1],
        weights=[("org--model-a--model", WEIGHT, _state(weight_phase, weight_error))],
        images=[(IMAGE, IMAGE, _state(image_phase))] if image_phase is not None else [],
    )


def test_a_profile_is_downloaded_only_where_everything_it_lists_is() -> None:
    expected = {PROFILE: ({WEIGHT}, {IMAGE})}
    (status,) = deploy_profile_download_statuses(
        [_on_node(NODE_A, RESOURCE_PHASE_READY), _on_node(NODE_B, RESOURCE_PHASE_READY, image_phase=None)],
        expected,
    )
    # Node B holds the weight but was never asked for the image: not downloaded there.
    assert [node.display_name for node in status.downloaded_on] == ["gpu-1"]
    assert status.downloading_on == [] and status.failed_on == []


def test_failed_wins_over_downloading_and_keeps_the_complete_message() -> None:
    expected = {PROFILE: ({WEIGHT}, {IMAGE})}
    (status,) = deploy_profile_download_statuses(
        [
            _on_node(NODE_A, RESOURCE_PHASE_FAILED, image_phase=RESOURCE_PHASE_IN_PROGRESS, weight_error=LICENSE_SERVER_UNAVAILABLE_MESSAGE),
            _on_node(NODE_B, RESOURCE_PHASE_IN_PROGRESS),
        ],
        expected,
    )
    assert [(failure.display_name, failure.message) for failure in status.failed_on] == [
        ("gpu-1", LICENSE_SERVER_UNAVAILABLE_MESSAGE)
    ]
    assert [node.display_name for node in status.downloading_on] == ["gpu-2"]


def test_several_failures_are_listed_by_artifact_and_a_silent_one_says_so() -> None:
    on_node = ProfileArtifactsOnNode(
        inference_node_id=NODE_A,
        display_name="gpu-1",
        model_catalog_id=PROFILE[0],
        deploy_profile_path=PROFILE[1],
        weights=[("org--model-a--model", WEIGHT, _state(RESOURCE_PHASE_FAILED, "disk full"))],
        images=[(IMAGE, IMAGE, _state(RESOURCE_PHASE_FAILED))],
    )
    (status,) = deploy_profile_download_statuses([on_node], {PROFILE: ({WEIGHT}, {IMAGE})})
    assert status.failed_on[0].message == (
        f"org--model-a--model: disk full\n{IMAGE}: {FAILED_WITHOUT_MESSAGE}"
    )


def test_a_profile_its_catalog_no_longer_lists_is_never_judged_downloaded() -> None:
    assert deploy_profile_download_statuses([_on_node(NODE_A, RESOURCE_PHASE_READY)], {}) == []


def test_a_download_in_flight_carries_its_progress_on_the_artifact() -> None:
    """One read of the artifact answers "how far is it": the bytes done, the throughput
    and the seconds left, without matching transfers by resource id (issue #154, 18)."""
    transfer = ArtifactTransferFacts(
        transfer_id="t-1",
        phase=TRANSFER_PHASE_DOWNLOADING,
        status_message="Downloading 3 of 12 files",
        total_bytes=1000,
        error_message=None,
        completed_bytes=400,
        bytes_per_second=100,
    )
    state = describe_model_artifact(RESOURCE_PHASE_IN_PROGRESS, None, None, transfer)
    assert (state.completed_bytes, state.bytes_per_second, state.eta_seconds) == (400, 100, 6)
    assert state.size_bytes == 1000


def test_no_progress_is_shown_when_nothing_is_in_flight_or_unmeasured() -> None:
    settled = ArtifactTransferFacts(
        transfer_id="t-1",
        phase=TRANSFER_PHASE_COMPLETED,
        status_message="Done",
        total_bytes=1000,
        error_message=None,
        completed_bytes=1000,
        bytes_per_second=0,
    )
    downloaded = describe_model_artifact(RESOURCE_PHASE_READY, 1000, None, settled)
    assert (downloaded.completed_bytes, downloaded.bytes_per_second, downloaded.eta_seconds) == (
        None,
        None,
        None,
    )
    # A throughput of 0 is no measurement: the bytes are known, the rate and the time
    # left are not.
    unmeasured = describe_model_artifact(
        RESOURCE_PHASE_IN_PROGRESS,
        None,
        None,
        settled.model_copy(update={"phase": TRANSFER_PHASE_DOWNLOADING, "completed_bytes": 10}),
    )
    assert (unmeasured.completed_bytes, unmeasured.bytes_per_second, unmeasured.eta_seconds) == (
        10,
        None,
        None,
    )
    failed = describe_model_artifact(
        RESOURCE_PHASE_FAILED,
        None,
        "the disk is full",
        settled.model_copy(update={"phase": TRANSFER_PHASE_FAILED, "completed_bytes": 10}),
    )
    assert failed.completed_bytes is None
