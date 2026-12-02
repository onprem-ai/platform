"""Why a smoke test check failed, in one word from a closed vocabulary.

The word is the ``reason`` label on the failed check's samples of the
``onprem_ai_control_plane_smoke_test_*`` series and the ``reason`` column of its
``smoke_test_failures`` row. It answers "why", so graphs and alerts can tell a
model that is slow from one nothing can reach, while the complete message stays
in the row.

Where the API gateway refused the request, the reason is the API gateway's own:
its error body carries its rejection ``code`` in both the OpenAI and the
Anthropic shape, and the word used here is the ``reason`` label the API gateway
writes to ``onprem_ai_api_gateway_rejections_total`` for that code, so one failure is
spelled one way in the metrics store. Where no answer came from the API
gateway's refusal logic, the reason is the smoke test's own word.
"""

import json

#: The API gateway's rejection codes (its error body's ``code``), mapped to the
#: ``reason`` label it counts them under. Mirrors ``RejectionReason`` in
#: ``planes/control/api-gateway/api_gateway/gateway_metrics.py`` (a test pins the two
#: together). ``client_disconnected`` is absent on purpose: it is the API gateway's
#: view of the smoke test giving up, which the smoke test itself records as
#: ``timeout``. A code outside this map is not the API gateway's, so the answer
#: classifies as ``engine_error``.
API_GATEWAY_REASON_BY_CODE: dict[str, str] = {
    "no_such_route": "no_such_route",
    "model_not_available": "model_not_available",
    "invalid_request_error": "invalid_request",
    "api_error": "upstream_failure",
    "request_too_large": "request_too_large",
    "concurrency_budget_exceeded": "concurrency_budget",
    "ttft_deadline_exceeded": "ttft_deadline",
    "missing_api_key": "missing_api_key",
    "invalid_api_key": "invalid_api_key",
    "revoked_api_key": "revoked_api_key",
    "auth_unavailable": "auth_unavailable",
}

#: No answer within the smoke test's request timeout.
REASON_TIMEOUT = "timeout"
#: The API gateway could not be reached at all.
REASON_CONNECTION_FAILED = "connection_failed"
#: The connection was made, but the answer broke off or was not HTTP.
REASON_CONNECTION_LOST = "connection_lost"
#: A non-2xx answer without an API gateway rejection code: the engine's own refusal,
#: passed through with its status and body.
REASON_ENGINE_ERROR = "engine_error"
#: A 2xx answer on the chat completions or messages surface that carried no
#: generated text (neither an answer nor reasoning), or on the embeddings surface
#: no vector. The model answered the HTTP request without producing anything,
#: which a status check alone passes.
REASON_EMPTY_ANSWER = "empty_answer"
#: A 2xx answer to the decisions check that is not a usable answer to its one
#: unambiguous yes question: not a Decisions API answer, or "yes" below the pass bar.
REASON_WRONG_DECISION = "wrong_decision"
#: The check was not sent: the profile file its multipart form sends could not be read
#: from the profile as the control plane stores it. The message says why and names
#: the error report.
REASON_REQUEST_FILE_UNREADABLE = "request_file_unreadable"

#: The check was not sent: the service has no replica ready yet (its weights are
#: downloading, or its engine is starting). Recorded with ``ok`` 0 so the series shows
#: the deploy, but it is no failure: no ``smoke_test_failures`` row, the Status page
#: draws a deploying segment, and the ModelTestRequestsFailing rule leaves it out.
REASON_DEPLOYING = "deploying"

#: The check was not sent: the service has no replica that can answer, and a replica
#: of it is on an inference node that is entering or in maintenance (the node stopped
#: it on purpose, and starts it again when maintenance ends). Like ``deploying``, it
#: is no failure: no ``smoke_test_failures`` row, the Status page draws a planned
#: maintenance segment, and the ModelTestRequestsFailing rule leaves it out.
REASON_MAINTENANCE = "maintenance"

#: The reasons of a check that was not sent on purpose: counted neither for nor
#: against the uptime, and never an outage.
UNSENT_ON_PURPOSE_REASONS = frozenset({REASON_DEPLOYING, REASON_MAINTENANCE})

SMOKE_TEST_OWN_REASONS = (
    REASON_TIMEOUT,
    REASON_CONNECTION_FAILED,
    REASON_CONNECTION_LOST,
    REASON_ENGINE_ERROR,
    REASON_EMPTY_ANSWER,
    REASON_WRONG_DECISION,
    REASON_REQUEST_FILE_UNREADABLE,
    REASON_DEPLOYING,
    REASON_MAINTENANCE,
)


def api_gateway_rejection_code(body: str) -> str | None:
    """The API gateway's rejection code in an error body, or None when it carries none.

    Both of the API gateway's error shapes put it at ``error.code``. An engine's own
    error body may carry an ``error.code`` too, which is why only a code in the API
    gateway's vocabulary counts as one.
    """
    try:
        payload = json.loads(body)
    except ValueError:
        return None
    if not isinstance(payload, dict):
        return None
    error = payload.get("error")
    if not isinstance(error, dict):
        return None
    code = error.get("code")
    if isinstance(code, str) and code in API_GATEWAY_REASON_BY_CODE:
        return code
    return None


def reason_of_answer(body: str) -> str:
    """The reason for a non-2xx answer: the API gateway's, or ``engine_error``."""
    code = api_gateway_rejection_code(body)
    if code is None:
        return REASON_ENGINE_ERROR
    return API_GATEWAY_REASON_BY_CODE[code]
