"""The one mapping from a failed request/answer command to what the operator is told.

Every route that asks an inference node something (a container inspection, a GPU process
inspection or stop, a read of a machine log) answers its failures through
``answer_refusal_of``: the status says which side failed, the text names the node and
the request in operator words with the next step, and the node's own reason survives.
"""

import pytest
from fastapi import HTTPException

from control_plane.error_reports.domain import REFUSAL_CODE_HEADER
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
    InferenceNodeReportedFailure,
    UnsupportedInferenceNodeAnswer,
    answer_refusal_of,
)

WHAT = "the read of the kernel log"


@pytest.mark.parametrize(
    ("error", "status_code", "says"),
    [
        (
            InferenceNodeDidNotAccept("node holds no management stream on this instance"),
            409,
            "Fix: check under Servers",
        ),
        (
            InferenceNodeDidNotAnswer("no answer within 30s from the management stream"),
            504,
            "did not answer the read of the kernel log in time",
        ),
        (InferenceNodeReportedFailure("host-log-read-failed", "Too many open files"), 502, "Too many open files"),
        (UnsupportedInferenceNodeAnswer("an outcome newer than this control plane"), 502, "newer than"),
    ],
)
def test_each_failure_has_its_status_and_operator_words(
    error: Exception, status_code: int, says: str
) -> None:
    answered = answer_refusal_of(error, node="node-a", what=WHAT)

    assert answered.status_code == status_code
    assert isinstance(answered.detail, str)
    assert answered.detail.startswith("Inference node node-a ")
    assert says in answered.detail
    assert "management stream" not in answered.detail


def test_an_expected_refusal_code_is_a_409_carrying_the_code() -> None:
    error = InferenceNodeReportedFailure("host-log-permission-denied", "add the user to systemd-journal")

    answered = answer_refusal_of(
        error, node="node-a", what=WHAT, expected_codes=frozenset({"host-log-permission-denied"})
    )

    assert answered.status_code == 409
    assert answered.headers == {REFUSAL_CODE_HEADER: "host-log-permission-denied"}
    assert "add the user to systemd-journal" in answered.detail


def test_any_other_exception_is_raised_as_itself() -> None:
    defect = KeyError("a broker defect")

    with pytest.raises(KeyError):
        answer_refusal_of(defect, node="node-a", what=WHAT)

    assert not isinstance(defect, HTTPException)
