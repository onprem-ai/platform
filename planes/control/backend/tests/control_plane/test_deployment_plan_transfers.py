"""Which deployment plan files a connected inference node is asked to fetch.

A node is asked for exactly the files of the plans its desired state names and its
latest snapshot does not report holding, once per open transfer; the open transfer is
what authorizes its ``ByteStream.Read``.
"""

import hashlib
import uuid

import pytest

from control_plane.deployment_plan_transfers import (
    DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS,
    DeploymentPlanFileResource,
    DeploymentPlanTransfers,
    is_deployment_plan_resource_name,
)
from control_plane.deployment_plans import deployment_plan_object_key
from onprem_ai.platform.v1 import inference_management_pb2 as pb

INFERENCE_NODE_ID = uuid.UUID("f1ff3c16-cd5b-460d-8816-e3cb9a15a18b")
OTHER_INFERENCE_NODE_ID = uuid.UUID("0b8f2f63-4f5e-4a38-9d7e-7f0c6a8e2d11")
PLAN_A = "tree-" + hashlib.sha256(b"___probe___ plan a").hexdigest()
PLAN_B = "tree-" + hashlib.sha256(b"___probe___ plan b").hexdigest()
FILES = {"compose.yaml": b"___probe___ compose", "ai-deploy.yaml": b"___probe___ marker"}


class _Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


def _desired_state(*deployment_plan_digests: str) -> pb.DesiredState:
    desired_state = pb.DesiredState()
    for deployment_plan_digest in deployment_plan_digests:
        replica = desired_state.inference_service_replicas.add()
        replica.deployment_plan.deployment_plan_digest = deployment_plan_digest
        for relative_path, data in FILES.items():
            replica.deployment_plan.files.add(
                relative_path=relative_path,
                size_bytes=len(data),
                sha256=hashlib.sha256(data).hexdigest(),
            )
    return desired_state


def _requested(requests: list[pb.FileTransferRequest]) -> set[str]:
    return {request.resource_name for request in requests}


def _names(deployment_plan_digest: str) -> set[str]:
    return {
        f"inference-nodes/{INFERENCE_NODE_ID}/deployment-plans/{deployment_plan_digest}/{path}"
        for path in FILES
    }


def test_nothing_is_requested_before_the_node_says_what_it_holds() -> None:
    """A reconnecting node may hold every plan already; its first snapshot says."""
    transfers = DeploymentPlanTransfers()

    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []


def test_the_first_snapshot_requests_every_file_of_every_plan_the_node_lacks() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A, PLAN_B))

    requests = transfers.observe_held(INFERENCE_NODE_ID, [PLAN_B])

    assert _requested(requests) == _names(PLAN_A)
    compose = next(r for r in requests if r.resource_name.endswith("/compose.yaml"))
    assert compose.direction == pb.FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE
    assert compose.expected_size_bytes == len(FILES["compose.yaml"])
    assert compose.expected_sha256 == hashlib.sha256(FILES["compose.yaml"]).hexdigest()
    assert compose.HasField("deadline")
    assert len({request.file_transfer_id for request in requests}) == len(requests)


def test_a_file_with_an_open_transfer_is_not_requested_twice() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    assert _requested(transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))) == _names(
        PLAN_A
    )

    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []
    assert transfers.observe_held(INFERENCE_NODE_ID, []) == []


def test_a_file_is_requested_again_once_its_transfer_deadline_passed() -> None:
    clock = _Clock()
    transfers = DeploymentPlanTransfers(monotonic=clock)
    transfers.observe_held(INFERENCE_NODE_ID, [])
    transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))
    resource_name = sorted(_names(PLAN_A))[0]
    assert transfers.open_transfer(resource_name) is not None

    clock.now += DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS

    assert transfers.open_transfer(resource_name) is None
    assert _requested(transfers.observe_held(INFERENCE_NODE_ID, [])) == _names(PLAN_A)


def test_a_plan_no_longer_desired_closes_its_transfers() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))

    assert transfers.desire(INFERENCE_NODE_ID, _desired_state()) == []

    assert all(transfers.open_transfer(name) is None for name in _names(PLAN_A))


def test_a_held_plan_is_never_requested() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [PLAN_A])

    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []


def test_a_delivered_file_stays_authorized_and_unrequested_until_its_deadline() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    [compose, _marker] = sorted(
        transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)),
        key=lambda request: request.resource_name,
        reverse=True,
    )

    transfers.complete(
        INFERENCE_NODE_ID,
        pb.FileTransferCompleted(
            file_transfer_id=compose.file_transfer_id,
            resource_name=compose.resource_name,
            byte_size=compose.expected_size_bytes,
            sha256=compose.expected_sha256,
        ),
    )

    assert transfers.open_transfer(compose.resource_name) is not None
    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []


def test_a_failed_fetch_closes_the_transfer_so_the_next_snapshot_requests_it() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    requests = transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))
    failed = requests[0]

    transfers.complete(
        INFERENCE_NODE_ID,
        pb.FileTransferCompleted(
            file_transfer_id=failed.file_transfer_id,
            resource_name=failed.resource_name,
            error=pb.ErrorDetail(code="___probe___-failure", message="___probe___ reason"),
        ),
    )

    assert transfers.open_transfer(failed.resource_name) is None
    assert _requested(transfers.observe_held(INFERENCE_NODE_ID, [])) == {failed.resource_name}


def test_a_completion_nobody_asked_for_is_refused_with_its_names() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    [request, *_rest] = transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))

    for completed_by, file_transfer_id in (
        (OTHER_INFERENCE_NODE_ID, request.file_transfer_id),
        (INFERENCE_NODE_ID, "___probe___-file-transfer"),
    ):
        with pytest.raises(ValueError) as refusal:
            transfers.complete(
                completed_by,
                pb.FileTransferCompleted(
                    file_transfer_id=file_transfer_id, resource_name=request.resource_name
                ),
            )
        assert str(completed_by) in str(refusal.value)
        assert file_transfer_id in str(refusal.value)
        assert request.resource_name in str(refusal.value)


def test_a_node_whose_stream_ended_authorizes_nothing() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))

    transfers.forget(INFERENCE_NODE_ID)

    assert all(transfers.open_transfer(name) is None for name in _names(PLAN_A))
    # And the next connection waits for its own first snapshot again.
    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []


def test_a_resource_name_is_parsed_into_its_object_key() -> None:
    resource = DeploymentPlanFileResource.of(INFERENCE_NODE_ID, PLAN_A, "container-files/chat.jinja")

    assert resource.inference_node_id == INFERENCE_NODE_ID
    assert resource.object_key == deployment_plan_object_key(PLAN_A, "container-files/chat.jinja")
    assert is_deployment_plan_resource_name(resource.resource_name)
    assert not is_deployment_plan_resource_name(
        f"inference-nodes/{INFERENCE_NODE_ID}/error-reports/x/package.zip"
    )


@pytest.mark.parametrize(
    "relative_path", ["../escape", "container-files//x", "./compose.yaml", "container-files/.."]
)
def test_a_path_that_is_not_plainly_relative_is_refused(relative_path: str) -> None:
    resource_name = (
        f"inference-nodes/{INFERENCE_NODE_ID}/deployment-plans/{PLAN_A}/{relative_path}"
    )

    with pytest.raises(ValueError) as refusal:
        DeploymentPlanFileResource.parse(resource_name)

    assert repr(resource_name) in str(refusal.value)
    assert "no empty, '.' or '..' segment" in str(refusal.value)


def _fail(transfers: DeploymentPlanTransfers, request: pb.FileTransferRequest, reason: str):
    return transfers.complete(
        INFERENCE_NODE_ID,
        pb.FileTransferCompleted(
            file_transfer_id=request.file_transfer_id,
            resource_name=request.resource_name,
            error=pb.ErrorDetail(code="___probe___-transfer-failed", message=reason),
        ),
    )


def test_a_streak_of_failed_fetches_asks_for_one_error_report() -> None:
    """A node that cannot fetch its plan files (a certificate that no longer names the
    address it dials, for example) fails every retry the same way: the first failure
    asks for the streak's report, the rest coalesce into it, and a fetch that works
    ends the streak, so the next failure asks for a new one."""
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [])
    first, other = transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))
    reason = "___probe___ the certificate does not name 192.0.2.10"

    failure = _fail(transfers, first, reason)
    assert failure is not None
    assert failure.inference_node_id == INFERENCE_NODE_ID
    assert failure.resource.resource_name == first.resource_name
    assert failure.message == reason
    transfers.record_streak_report(INFERENCE_NODE_ID, "___probe___-report")

    # The file is requested again, and fails again: nothing new to report.
    [again] = transfers.observe_held(INFERENCE_NODE_ID, [])
    assert _fail(transfers, again, reason) is None

    # A fetch that works ends the streak.
    [retried] = transfers.observe_held(INFERENCE_NODE_ID, [])
    transfers.complete(
        INFERENCE_NODE_ID,
        pb.FileTransferCompleted(
            file_transfer_id=retried.file_transfer_id,
            resource_name=retried.resource_name,
            byte_size=retried.expected_size_bytes,
            sha256=retried.expected_sha256,
        ),
    )
    # The plan's other file, still open since the first request, fails now: a new
    # streak, so a new report.
    assert _fail(transfers, other, reason) is not None


def _job_plan(deployment_plan_digest: str) -> pb.DeploymentPlanReference:
    return _desired_state(deployment_plan_digest).inference_service_replicas[0].deployment_plan


def test_a_jobs_plan_is_requested_with_its_start_and_kept_until_the_node_holds_it() -> None:
    """A job is not in the desired state: its start makes its plan wanted on the node."""
    transfers = DeploymentPlanTransfers()
    transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A))
    transfers.observe_held(INFERENCE_NODE_ID, [PLAN_A])

    assert _requested(transfers.want_job_plan(INFERENCE_NODE_ID, _job_plan(PLAN_B))) == _names(PLAN_B)
    # A new desired state does not drop the job's plan or its open transfers.
    assert transfers.desire(INFERENCE_NODE_ID, _desired_state(PLAN_A)) == []
    assert transfers.open_transfer(next(iter(_names(PLAN_B)))) is not None
    # Once the node holds it, it is wanted no longer.
    assert transfers.observe_held(INFERENCE_NODE_ID, [PLAN_A, PLAN_B]) == []
    assert transfers.observe_held(INFERENCE_NODE_ID, [PLAN_A]) == []


def test_a_jobs_plan_the_node_holds_is_not_requested() -> None:
    transfers = DeploymentPlanTransfers()
    transfers.observe_held(INFERENCE_NODE_ID, [PLAN_B])

    assert transfers.want_job_plan(INFERENCE_NODE_ID, _job_plan(PLAN_B)) == []


def test_a_jobs_plan_before_the_first_snapshot_waits_for_it() -> None:
    transfers = DeploymentPlanTransfers()

    assert transfers.want_job_plan(INFERENCE_NODE_ID, _job_plan(PLAN_B)) == []
    assert _requested(transfers.observe_held(INFERENCE_NODE_ID, [])) == _names(PLAN_B)
