"""The shapes of restarting an inference node's software from the control plane.

The node is authoritative: it answers, then stops gracefully through the same
restart-by-exit its software update's switch runs, and its service manager starts it
again. These models carry the operator's request to it and its answer back, field for
field with ``RestartLifecycleManagerRequest`` / ``RestartLifecycleManagerResult``.
"""

import uuid

from pydantic import BaseModel, ConfigDict, Field

from control_plane.inference_node_requests import InferenceNodeReportedFailure
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The node answers before it begins stopping: bounded in-memory work on its side.
RESTART_DEADLINE_SECONDS = 15.0

# The node's refusal codes (contract vocabulary, contracts/management.md).
UNSUPERVISED_CODE = "lifecycle-manager-restart-unsupervised"


class RestartInferenceNodeRequest(BaseModel):
    """Restart one inference node's software."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(strict=False, description="The inference node's id, as GET /api/v1/inference-nodes/list answers it (inference_node_id).")


class RestartInferenceNodeView(BaseModel):
    """The node accepted the restart; it is stopping and its service manager starts it
    again. The reconnecting node is the completion signal, on the Servers page."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: uuid.UUID


class InferenceNodeRestartRefused(InferenceNodeReportedFailure):
    """The node refused the restart, and kept running."""


def restart_from_protobuf(
    inference_node_id: uuid.UUID, result: pb.RestartLifecycleManagerResult
) -> RestartInferenceNodeView:
    """Decode the node's answer; a refusal raises."""
    if result.HasField("error"):
        raise InferenceNodeRestartRefused(result.error.code, result.error.message)
    return RestartInferenceNodeView(inference_node_id=inference_node_id)
