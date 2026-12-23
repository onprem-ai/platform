"""The shapes of reading one log an inference node's machine keeps, a replica's output included.

The node is authoritative: it reads the system journal, keeps the newest lines of the
window within its bounds and redacts them. These models carry its answer, field for
field with ``HostLogReadResult``; the request's vocabulary is the API's
(``logs.HostLogName``), translated here once.
"""

from datetime import datetime
from typing import Literal

from pydantic import BaseModel, ConfigDict

from control_plane.inference_node_requests import (
    InferenceNodeReportedFailure,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.protobuf_storage import timestamp_to_datetime
from control_plane.redaction import redact_text
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The node gives the journal 30 seconds; the answer then crosses the management stream.
HOST_LOG_READ_DEADLINE_SECONDS = 45.0
#: The node's own bounds on one answer (HostLogReadRequest.max_lines and max_bytes).
HOST_LOG_READ_MAXIMUM_LINES = 10000
HOST_LOG_READ_MAXIMUM_BYTES = 2 * 1024 * 1024

#: The logs of a machine, as the API names them.
HostLogName = Literal["inference-node-service", "kernel", "oom-daemon"]

HOST_LOG_OF_NAME: dict[HostLogName, int] = {
    "inference-node-service": pb.HOST_LOG_INFERENCE_NODE_SERVICE,
    "kernel": pb.HOST_LOG_KERNEL,
    "oom-daemon": pb.HOST_LOG_OOM_DAEMON,
}

# The node's refusal codes (contract vocabulary, contracts/management.md).
PERMISSION_DENIED_CODE = "host-log-permission-denied"
OOM_DAEMON_NOT_INSTALLED_CODE = "host-log-oom-daemon-not-installed"
NOT_A_SERVICE_CODE = "host-log-not-a-service"
UNSUPPORTED_OPERATING_SYSTEM_CODE = "host-log-unsupported-operating-system"
READ_FAILED_CODE = "host-log-read-failed"
REQUEST_INVALID_CODE = "host-log-request-invalid"
REPLICA_OUTPUT_UNAVAILABLE_CODE = "host-log-replica-output-unavailable"

#: The refusals an operator resolves on the machine or by reading another log; the
#: others (a reader that failed, a request the node could not take) are not theirs.
EXPECTED_REFUSAL_CODES = frozenset(
    {
        PERMISSION_DENIED_CODE,
        OOM_DAEMON_NOT_INSTALLED_CODE,
        NOT_A_SERVICE_CODE,
        UNSUPPORTED_OPERATING_SYSTEM_CODE,
        REPLICA_OUTPUT_UNAVAILABLE_CODE,
    }
)


class HostLogView(BaseModel):
    """What the node read, when it read it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    observed_at: datetime
    lines: list[str]
    cropped: bool
    units: list[str]


class ReplicaOutputReadUnsupported(RuntimeError):
    """The node's release is older than the read of a replica's output."""


class HostLogReadRefused(InferenceNodeReportedFailure):
    """The node could not read the log, with its code and complete reason."""


def host_log_from_protobuf(result: pb.HostLogReadResult) -> HostLogView:
    """Decode the node's answer; a refusal raises. Every line is redacted again here:
    the node redacted it, and a control plane that shows it never trusts that alone."""
    if result.HasField("error"):
        raise HostLogReadRefused(result.error.code, redact_text(result.error.message))
    observed_at = timestamp_to_datetime(result.observed_at)
    if observed_at is None:
        raise UnsupportedInferenceNodeAnswer(
            f"host log answer {result.request_id} carries no usable observed_at "
            f"({result.observed_at.seconds}s), which the contract says it always carries"
        )
    return HostLogView(
        observed_at=observed_at,
        lines=[redact_text(line) for line in result.lines],
        cropped=result.cropped,
        units=list(result.units),
    )
