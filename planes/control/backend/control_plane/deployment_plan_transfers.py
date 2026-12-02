"""Uploading deployment plans to the inference nodes that run them.

A replica's spec, and a replica job's start, names its plan by digest and lists every
file with its size and SHA-256; the node fetches each file with ``ByteStream.Read`` after the control plane
sends a ``FileTransferRequest`` for it (``contracts/file-transfer.md``). This module
decides which files to request, and it is what authorizes a ``Read``: exactly like an
upload, the open transfer is the capability, so a node reads only a file this
control-plane backend instance asked it to fetch, before that transfer's deadline.

Which plans a node still needs is the difference of two facts this instance already
holds for every management stream it serves: the plans it wants on the node (the desired
state it last sent the node, and the jobs it started there), and the
``held_deployment_plan_digests`` of the node's latest snapshot. Nothing here is
durable. A backend instance that restarts loses its open transfers; the node reconnects
to some instance, reports what it holds, and that instance requests the rest. A plan's
bytes live in object storage and its file index in PostgreSQL, so any instance can
serve it.
"""

import logging
import re
import time
import uuid
from collections.abc import Callable, Iterable
from datetime import UTC, datetime, timedelta

import uuid6
from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import BaseModel, ConfigDict, Field

from control_plane.deployment_plans import deployment_plan_object_key
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

#: How long a node has to fetch one plan file. Plans are small (a compose file, a
#: marker, a few container files), so a transfer still open after this is stuck, not slow; the
#: file is requested again on the node's next snapshot.
DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS = 600.0

RESOURCE_NAME_GRAMMAR = (
    "inference-nodes/<inference_node_id>/deployment-plans/<deployment_plan_digest>/"
    "<relative_path>"
)
_RESOURCE_NAME = re.compile(
    r"^inference-nodes/(?P<inference_node_id>[0-9a-fA-F-]{36})"
    r"/deployment-plans/(?P<deployment_plan_digest>tree-[0-9a-f]{64})"
    r"/(?P<relative_path>[^\x00]+)\Z"
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class DeploymentPlanFileResource(BaseModel):
    """One plan file's ``resource_name``, parsed."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    deployment_plan_digest: str
    relative_path: str
    resource_name: str

    @classmethod
    def parse(cls, resource_name: str) -> "DeploymentPlanFileResource":
        match = _RESOURCE_NAME.match(resource_name)
        if match is None:
            raise ValueError(
                f"The resource name {resource_name!r} is not a deployment plan file. "
                f"This control plane serves {RESOURCE_NAME_GRAMMAR}."
            )
        relative_path = match["relative_path"]
        if any(segment in ("", ".", "..") for segment in relative_path.split("/")):
            raise ValueError(
                f"The resource name {resource_name!r} names the plan file path "
                f"{relative_path!r}, which is not a plain relative path; a plan file "
                "path has no empty, '.' or '..' segment."
            )
        try:
            inference_node_id = uuid.UUID(match["inference_node_id"])
        except ValueError as exc:
            raise ValueError(
                f"The resource name {resource_name!r} does not name an inference node "
                f"id ({type(exc).__name__}): {exc}. This control plane serves "
                f"{RESOURCE_NAME_GRAMMAR}."
            ) from exc
        return cls(
            inference_node_id=inference_node_id,
            deployment_plan_digest=match["deployment_plan_digest"],
            relative_path=relative_path,
            resource_name=resource_name,
        )

    @classmethod
    def of(
        cls, inference_node_id: uuid.UUID, deployment_plan_digest: str, relative_path: str
    ) -> "DeploymentPlanFileResource":
        return cls.parse(
            f"inference-nodes/{inference_node_id}/deployment-plans/"
            f"{deployment_plan_digest}/{relative_path}"
        )

    @property
    def object_key(self) -> str:
        return deployment_plan_object_key(self.deployment_plan_digest, self.relative_path)


class OpenDeploymentPlanFileTransfer(BaseModel):
    """One plan file a node was asked to fetch and may read until the deadline."""

    model_config = _STRICT

    file_transfer_id: str
    resource: DeploymentPlanFileResource
    size_bytes: int
    sha256: str
    # Monotonic seconds; the wall-clock deadline sent to the node is derived from the
    # same duration when the request is built.
    expires_at_monotonic: float


class _InferenceNodePlans(BaseModel):
    """What this instance knows about one connected node's plans."""

    model_config = ConfigDict(extra="forbid", strict=True, arbitrary_types_allowed=True)

    desired: dict[str, pb.DeploymentPlanReference] = Field(default_factory=dict)
    # The plans of the jobs this instance started on the node, by digest: wanted until
    # the node holds them, like the desired state's.
    jobs: dict[str, pb.DeploymentPlanReference] = Field(default_factory=dict)
    # None until the node's first snapshot: before it, nothing says what the node holds,
    # and requesting every desired file would re-send plans a reconnecting node has.
    held: frozenset[str] | None = None
    open_transfers: dict[str, OpenDeploymentPlanFileTransfer] = Field(default_factory=dict)
    # The error report of the node's current streak of failed plan file fetches: one
    # report per streak, whatever the number of files and retries. A fetch that
    # succeeds ends the streak; a node that reconnects starts without one.
    failure_streak_error_report_id: str | None = None


#: The error code of the report a streak of failed plan file fetches writes.
#: Contract vocabulary.
DEPLOYMENT_PLAN_FETCH_FAILED_CODE = "deployment-plan-fetch-failed"


class DeploymentPlanFetchFailure(BaseModel):
    """A failed plan file fetch that starts a streak: the caller writes its report."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    resource: DeploymentPlanFileResource
    file_transfer_id: str
    code: str
    message: str


class DeploymentPlanTransfers:
    """The plan files each connected node still needs, and the transfers open for them.

    Owned by one control-plane backend instance and shared by its management service
    (which learns desired state and snapshots) and its ByteStream service (which asks
    whether a ``Read`` is authorized). All methods are in-memory and bounded, so they
    are synchronous.
    """

    def __init__(self, monotonic: Callable[[], float] = time.monotonic) -> None:
        self._monotonic = monotonic
        self._inference_nodes: dict[uuid.UUID, _InferenceNodePlans] = {}

    def desire(
        self, inference_node_id: uuid.UUID, desired_state: pb.DesiredState
    ) -> list[pb.FileTransferRequest]:
        """Record the plans a desired state names; request any the node does not hold."""
        plans = self._inference_nodes.setdefault(inference_node_id, _InferenceNodePlans())
        plans.desired = {
            replica.deployment_plan.deployment_plan_digest: replica.deployment_plan
            for replica in desired_state.inference_service_replicas
            if replica.WhichOneof("execution") == "deployment_plan"
        }
        return self._missing_file_requests(inference_node_id, plans)

    def want_job_plan(
        self, inference_node_id: uuid.UUID, reference: pb.DeploymentPlanReference
    ) -> list[pb.FileTransferRequest]:
        """A job started on the node runs this plan: request its files unless the node
        holds them. Before the node's first snapshot nothing is requested; the snapshot
        that follows requests it."""
        plans = self._inference_nodes.setdefault(inference_node_id, _InferenceNodePlans())
        plans.jobs[reference.deployment_plan_digest] = reference
        return self._missing_file_requests(inference_node_id, plans)

    def observe_held(
        self, inference_node_id: uuid.UUID, held_deployment_plan_digests: Iterable[str]
    ) -> list[pb.FileTransferRequest]:
        """Record what the node's snapshot says it holds; request what it still lacks."""
        plans = self._inference_nodes.setdefault(inference_node_id, _InferenceNodePlans())
        plans.held = frozenset(held_deployment_plan_digests)
        # A job's plan the node holds is wanted no longer: the job runs from it.
        plans.jobs = {
            digest: reference for digest, reference in plans.jobs.items() if digest not in plans.held
        }
        return self._missing_file_requests(inference_node_id, plans)

    def forget(self, inference_node_id: uuid.UUID) -> None:
        """The node's management stream on this instance ended; its transfers end too."""
        self._inference_nodes.pop(inference_node_id, None)

    def open_transfer(self, resource_name: str) -> OpenDeploymentPlanFileTransfer | None:
        """The transfer that authorizes a ``Read`` of ``resource_name``, if one is open."""
        try:
            resource = DeploymentPlanFileResource.parse(resource_name)
        except ValueError:
            return None
        plans = self._inference_nodes.get(resource.inference_node_id)
        if plans is None:
            return None
        transfer = plans.open_transfers.get(resource_name)
        if transfer is None or transfer.expires_at_monotonic <= self._monotonic():
            return None
        return transfer

    def complete(
        self, inference_node_id: uuid.UUID, completed: pb.FileTransferCompleted
    ) -> DeploymentPlanFetchFailure | None:
        """One ``FileTransferCompleted`` for a plan file.

        A delivered file keeps its transfer open until the deadline, so a desired-state
        push before the node's next snapshot does not request it again; a failed one is
        closed, so the next snapshot requests it again. Raises ``ValueError`` for a
        completion this instance never asked for, which the caller records as an error
        report: a node answering a request nobody sent is a defect.

        Answers the failure when it starts a streak of failed fetches for this node, for
        the caller to write the streak's one error report (``record_streak_report``);
        None for a delivered file and for a failure inside a streak that has its report.
        """
        plans = self._inference_nodes.get(inference_node_id)
        transfer = (
            plans.open_transfers.get(completed.resource_name) if plans is not None else None
        )
        if plans is None or transfer is None or (
            transfer.file_transfer_id != completed.file_transfer_id
        ):
            raise ValueError(
                f"Inference node {inference_node_id} completed file transfer "
                f"{completed.file_transfer_id} for {completed.resource_name!r}, which this "
                "control-plane backend instance did not ask for or has already closed."
            )
        if completed.HasField("error"):
            del plans.open_transfers[completed.resource_name]
            logger.warning(
                "Inference node %s could not fetch deployment plan file %s (file transfer "
                "%s): %s: %s; it is requested again with the node's next snapshot%s",
                inference_node_id,
                completed.resource_name,
                completed.file_transfer_id,
                completed.error.code,
                completed.error.message,
                (
                    f" (error report {plans.failure_streak_error_report_id})"
                    if plans.failure_streak_error_report_id is not None
                    else ""
                ),
            )
            if plans.failure_streak_error_report_id is not None:
                return None
            return DeploymentPlanFetchFailure(
                inference_node_id=inference_node_id,
                resource=transfer.resource,
                file_transfer_id=completed.file_transfer_id,
                code=completed.error.code,
                message=completed.error.message,
            )
        if plans.failure_streak_error_report_id is not None:
            logger.info(
                "Inference node %s fetches deployment plan files again (the failure was "
                "error report %s)",
                inference_node_id,
                plans.failure_streak_error_report_id,
            )
            plans.failure_streak_error_report_id = None
        logger.info(
            "Inference node %s fetched deployment plan file %s (%d bytes, sha256 %s)",
            inference_node_id,
            completed.resource_name,
            completed.byte_size,
            completed.sha256,
        )
        return None

    def record_streak_report(self, inference_node_id: uuid.UUID, error_report_id: str) -> None:
        """The streak's report is written: later failures of the streak coalesce into it."""
        plans = self._inference_nodes.get(inference_node_id)
        if plans is not None:
            plans.failure_streak_error_report_id = error_report_id

    def _missing_file_requests(
        self, inference_node_id: uuid.UUID, plans: _InferenceNodePlans
    ) -> list[pb.FileTransferRequest]:
        if plans.held is None:
            return []
        now = self._monotonic()
        wanted = {**plans.jobs, **plans.desired}
        plans.open_transfers = {
            resource_name: transfer
            for resource_name, transfer in plans.open_transfers.items()
            if transfer.expires_at_monotonic > now
            and transfer.resource.deployment_plan_digest in wanted
        }
        requests: list[pb.FileTransferRequest] = []
        deadline = Timestamp()
        deadline.FromDatetime(
            datetime.now(UTC) + timedelta(seconds=DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS)
        )
        for deployment_plan_digest, reference in sorted(wanted.items()):
            if deployment_plan_digest in plans.held:
                continue
            for plan_file in reference.files:
                resource = DeploymentPlanFileResource.of(
                    inference_node_id, deployment_plan_digest, plan_file.relative_path
                )
                if resource.resource_name in plans.open_transfers:
                    continue
                file_transfer_id = str(uuid6.uuid7())
                plans.open_transfers[resource.resource_name] = OpenDeploymentPlanFileTransfer(
                    file_transfer_id=file_transfer_id,
                    resource=resource,
                    size_bytes=plan_file.size_bytes,
                    sha256=plan_file.sha256,
                    expires_at_monotonic=now + DEPLOYMENT_PLAN_FILE_TRANSFER_DEADLINE_SECONDS,
                )
                requests.append(
                    pb.FileTransferRequest(
                        file_transfer_id=file_transfer_id,
                        direction=pb.FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE,
                        resource_name=resource.resource_name,
                        deadline=deadline,
                        expected_size_bytes=plan_file.size_bytes,
                        expected_sha256=plan_file.sha256,
                    )
                )
        return requests


def is_deployment_plan_resource_name(resource_name: str) -> bool:
    """Whether a completion names a plan file rather than an error report package.

    A predicate probe: a name that does not parse is simply not a plan file, and the
    error report path that receives it next refuses it with its own complete reason.
    """
    return _RESOURCE_NAME.match(resource_name) is not None
