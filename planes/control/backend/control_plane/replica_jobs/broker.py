"""Sending a replica job command to an inference node, and awaiting its answer.

The answer is matched by the ``request_id`` this instance minted, with the correlation
every request/answer command uses (``control_plane.inference_node_requests``). A command
lands only on the instance that holds the node's management stream (GitHub issue #90).
"""

import uuid
from datetime import datetime
from typing import Literal, Protocol

from pydantic import BaseModel, ConfigDict, Field

from control_plane.inference_node_requests import (
    PendingInferenceNodeAnswers,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.protobuf_storage import timestamp_to_datetime
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_ANSWER_KIND = "inference_service_replica_job_result"

#: The node answers from its memory, or, for a cancel, after the job's container
#: stopped: its stop timeout is 10 seconds.
COMMAND_DEADLINE_SECONDS = 30.0

JobState = Literal["running", "succeeded", "failed", "cancelled"]

_STATES: dict[int, JobState] = {
    pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING: "running",
    pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_SUCCEEDED: "succeeded",
    pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED: "failed",
    pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED: "cancelled",
}


class ReplicaJobRefused(Exception):
    """The node refused the command; its code and complete reason."""

    def __init__(self, code: str, detail: str) -> None:
        super().__init__(f"{code}: {detail}")
        self.code = code
        self.detail = detail


class ReplicaJobOutputLine(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    stream: Literal["stdout", "stderr"]
    text: str


class ReplicaJobCancellationView(BaseModel):
    """Why a job was stopped, as its node says it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    code: str = Field(
        description=(
            "cancel-requested (someone asked to cancel it), replica-stopped (its replica was "
            "undeployed), replica-replaced (its replica was replaced by a new one), "
            "stopped-for-maintenance (its inference node entered maintenance). A job "
            "lives in its inference node's process: after a restart or a software update "
            "of the node, the node holds no job and a read answers that none runs."
        )
    )
    message: str = Field(description="The node's sentence: why, and the next step.")


class ReplicaJobView(BaseModel):
    """One job as its node holds it, with the output lines from ``first_output_line``."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_job_id: str
    inference_service_replica_id: str
    state: JobState
    started_at: datetime
    finished_at: datetime | None
    image: str
    exit_code: int | None
    first_output_line: int
    output_lines: list[ReplicaJobOutputLine]
    output_lines_dropped: int
    failure: str | None
    #: Why the job was stopped; set only when it is cancelled.
    cancellation: ReplicaJobCancellationView | None = None


class ReplicaJobRequestSender(Protocol):
    """The part of the management service this broker needs."""

    def send_inference_service_replica_job_request(
        self,
        inference_node_id: uuid.UUID,
        inference_service_replica_job_request: pb.InferenceServiceReplicaJobRequest,
    ) -> bool: ...


def job_from_protobuf(job: pb.InferenceServiceReplicaJob) -> ReplicaJobView:
    """Decode the node's job; an answer missing what the contract always carries raises."""
    state = _STATES.get(job.state)
    started_at = timestamp_to_datetime(job.started_at)
    if state is None or started_at is None or not job.inference_service_replica_job_id:
        raise UnsupportedInferenceNodeAnswer(
            f"the job of replica {job.inference_service_replica_id} carries state {job.state}, "
            f"started_at {job.started_at.seconds}s and job id "
            f"{job.inference_service_replica_job_id!r}; the contract says a job always carries a "
            "known state, its start and its id"
        )
    return ReplicaJobView(
        inference_service_replica_job_id=job.inference_service_replica_job_id,
        inference_service_replica_id=job.inference_service_replica_id,
        state=state,
        started_at=started_at,
        finished_at=timestamp_to_datetime(job.finished_at) if job.HasField("finished_at") else None,
        image=job.image,
        exit_code=job.exit_code if job.HasField("exit_code") else None,
        first_output_line=job.first_output_line,
        output_lines=[
            ReplicaJobOutputLine(stream="stderr" if line.stream == "stderr" else "stdout", text=line.text)
            for line in job.output_lines
        ],
        output_lines_dropped=job.output_lines_dropped,
        failure=job.failure.message if job.HasField("failure") else None,
        cancellation=(
            ReplicaJobCancellationView(code=job.cancellation.code, message=job.cancellation.message)
            if job.HasField("cancellation")
            else None
        ),
    )


class ReplicaJobBroker:
    """Sends replica job commands and awaits their answers."""

    def __init__(self) -> None:
        self._pending = PendingInferenceNodeAnswers("replica job")

    @property
    def pending_count(self) -> int:
        return self._pending.pending_count

    def resolve(self, inference_node_message: pb.InferenceNodeMessage) -> bool:
        """Hand an arriving answer to whoever asked. False when nobody is waiting."""
        if inference_node_message.WhichOneof("payload") != _ANSWER_KIND:
            return False
        return self._pending.resolve(
            inference_node_message.inference_service_replica_job_result.request_id,
            inference_node_message,
        )

    async def command(
        self,
        sender: ReplicaJobRequestSender,
        inference_node_id: uuid.UUID,
        command: pb.InferenceServiceReplicaJobRequest,
        *,
        deadline_seconds: float = COMMAND_DEADLINE_SECONDS,
    ) -> ReplicaJobView | None:
        """Send one command (start, read or cancel); answer the job it names, or None when
        the node holds no job of the replica.

        Raises ``InferenceNodeDidNotAccept``, ``InferenceNodeDidNotAnswer``,
        ``ReplicaJobRefused`` or ``UnsupportedInferenceNodeAnswer``.
        """
        request = pb.InferenceServiceReplicaJobRequest()
        request.CopyFrom(command)
        request.request_id = str(uuid.uuid4())
        what = request.WhichOneof("command")
        message = await self._pending.send_and_await(
            request_id=request.request_id,
            expected_kind=_ANSWER_KIND,
            send=lambda: sender.send_inference_service_replica_job_request(inference_node_id, request),
            not_sent_message=(
                f"the replica job {what} command for inference node {inference_node_id} was not "
                "sent: it holds no management stream on this control-plane backend instance"
            ),
            deadline_seconds=deadline_seconds,
            no_answer_message=(
                f"inference node {inference_node_id} did not answer the replica job {what} command "
                f"within {deadline_seconds:.0f}s: its management stream may have ended"
            ),
        )
        result = message.inference_service_replica_job_result
        if result.HasField("error"):
            raise ReplicaJobRefused(result.error.code, result.error.message)
        if not result.HasField("job"):
            return None
        return job_from_protobuf(result.job)

    async def aclose(self) -> None:
        """Fail every open request, so no waiter outlives this instance."""
        self._pending.close()
