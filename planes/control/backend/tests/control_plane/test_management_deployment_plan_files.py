"""The management stream asks a node for the deployment plan files it lacks.

Driven through ``InferenceManagementService.Connect`` the way a node drives it: the
first snapshot says which plans the node holds, the control plane answers with one
``FileTransferRequest`` per missing file, and the node's ``FileTransferCompleted`` for a
plan file reaches the plan bookkeeping, never the error report path.
"""

import asyncio
import hashlib
import uuid
from collections.abc import AsyncIterator
from unittest.mock import AsyncMock

from control_plane.deployment_plan_transfers import DeploymentPlanTransfers
from control_plane.management import InferenceManagementService
from onprem_ai.platform.v1 import inference_management_pb2 as pb

PLAN_DIGEST = "tree-" + hashlib.sha256(b"___probe___ deployment plan").hexdigest()
COMPOSE = b"___probe___ compose"


class _ContextStub:
    async def abort(self, code, detail) -> None:
        raise RuntimeError(f"unexpected abort {code}: {detail}")

    def invocation_metadata(self) -> list[tuple[str, str]]:
        # What the edge proxy forwards with every call: the node's address.
        return [("x-forwarded-for", "192.0.2.10")]


class _DesiredStateBuilderStub:
    """One replica running ``PLAN_DIGEST``."""

    async def current_revision(self, inference_node_id: uuid.UUID) -> int:
        return 1

    async def build(
        self, inference_node_id: uuid.UUID, *, force_new_revision: bool = False
    ) -> pb.DesiredState:
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id), desired_state_revision=1
        )
        replica = desired_state.inference_service_replicas.add()
        replica.deployment_plan.deployment_plan_digest = PLAN_DIGEST
        replica.deployment_plan.files.add(
            relative_path="compose.yaml",
            size_bytes=len(COMPOSE),
            sha256=hashlib.sha256(COMPOSE).hexdigest(),
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


class _RecordingPlanTransfers(DeploymentPlanTransfers):
    def __init__(self) -> None:
        super().__init__()
        self.completions: list[tuple[uuid.UUID, pb.FileTransferCompleted]] = []
        self.observed: list[tuple[list[str], list[pb.FileTransferRequest]]] = []

    def observe_held(self, inference_node_id, held_deployment_plan_digests):
        requests = super().observe_held(inference_node_id, held_deployment_plan_digests)
        self.observed.append((sorted(held_deployment_plan_digests), requests))
        return requests

    def complete(self, inference_node_id: uuid.UUID, completed: pb.FileTransferCompleted) -> None:
        self.completions.append((inference_node_id, completed))
        super().complete(inference_node_id, completed)


class _CoordinatorThatMustNotBeCalled:
    async def complete_file_transfer(self, inference_node_id, completed) -> None:
        raise AssertionError(f"a plan file completion reached the error report path: {completed}")


async def _connect(
    held_deployment_plan_digests: list[str], *, expected_requests: int
) -> tuple[list[pb.ControlPlaneMessage], _RecordingPlanTransfers, uuid.UUID]:
    """Hello and one snapshot; the node then completes every file it was asked for.

    The node's stream stays open until the control plane has sent the requests the
    snapshot is expected to produce (none when it holds the plan), so nothing is timed.
    """
    inference_node_id = uuid.uuid4()
    plan_transfers = _RecordingPlanTransfers()
    service = InferenceManagementService(
        inference_node_registry=AsyncMock(),
        desired_state_builder=_DesiredStateBuilderStub(),
        file_transfer_coordinator=_CoordinatorThatMustNotBeCalled(),
        deployment_plan_transfers=plan_transfers,
    )
    requests_sent = asyncio.Event()
    requests: list[pb.FileTransferRequest] = []

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            snapshot=pb.NodeSnapshot(
                snapshot_id="s1",
                inference_node_id=str(inference_node_id),
                held_deployment_plan_digests=held_deployment_plan_digests,
            )
        )
        if expected_requests:
            await asyncio.wait_for(requests_sent.wait(), timeout=5)
        for request in requests:
            yield pb.InferenceNodeMessage(
                file_transfer_completed=pb.FileTransferCompleted(
                    file_transfer_id=request.file_transfer_id,
                    resource_name=request.resource_name,
                    byte_size=request.expected_size_bytes,
                    sha256=request.expected_sha256,
                )
            )

    sent: list[pb.ControlPlaneMessage] = []
    async for message in service.Connect(messages(), _ContextStub()):
        sent.append(message)
        if message.WhichOneof("payload") == "file_transfer_request":
            requests.append(message.file_transfer_request)
            if len(requests) == expected_requests:
                requests_sent.set()
    return sent, plan_transfers, inference_node_id


async def test_a_node_lacking_the_plan_is_asked_for_every_file_and_the_completion_is_routed() -> None:
    sent, plan_transfers, inference_node_id = await _connect([], expected_requests=1)

    payloads = [message.WhichOneof("payload") for message in sent]
    assert payloads == ["hello", "desired_state", "file_transfer_request"]
    request = sent[2].file_transfer_request
    assert plan_transfers.observed == [([], [request])]
    assert request.resource_name == (
        f"inference-nodes/{inference_node_id}/deployment-plans/{PLAN_DIGEST}/compose.yaml"
    )
    assert request.expected_sha256 == hashlib.sha256(COMPOSE).hexdigest()
    assert [completed.resource_name for _node, completed in plan_transfers.completions] == [
        request.resource_name
    ]
    # The stream ended, and with it every transfer it authorized.
    assert plan_transfers.open_transfer(request.resource_name) is None


async def test_a_node_holding_the_plan_is_asked_for_nothing() -> None:
    sent, plan_transfers, _inference_node_id = await _connect(
        [PLAN_DIGEST], expected_requests=0
    )

    assert plan_transfers.observed == [([PLAN_DIGEST], [])]
    assert [message.WhichOneof("payload") for message in sent] == ["hello", "desired_state"]
    assert plan_transfers.completions == []
