"""The smoke test: one real request through the API gateway, recorded.

Every deployed inference service is checked on a fixed cadence by exactly
one request, built from its main API -- the first in the fixed order
(``api.openai``, ``api.anthropic``, then each ``api.passthrough``). The main
API's own ``smoke_test`` declaration wins when it carries one (the passthrough
profiles all do); without a declaration the default one-token completion
("say hello in one word", ``max_tokens: 5``) runs for the main API, OpenAI or
Anthropic, and an OpenAI API that declares embeddings but no chat completions
gets the default embedding of one short text. The other APIs stay what they
are -- reachable APIs the format
supports -- but they are not separately checked: one model, one check, on the
API a client is told to call first. The request travels the
real client path (control plane to API gateway to inference node) with the
smoke test's service API key, so a pass means the whole chain serves, not
only that a health port answers.

Every check is a sample of the ``onprem_ai_control_plane_smoke_test_*`` series in
VictoriaMetrics, the one home of the checks: pass or fail, latency, status code,
the request target, and, for a failure, its reason (``smoke_test_reasons``).
PostgreSQL keeps only what a metric cannot hold: a failed check's error message,
coalesced per distinct failure in ``smoke_test_failures``
(``smoke_test_failures.py``).

This is deliberately not the liveness mechanism: the smoke test never
restarts anything. A failure is recorded and shown; the liveness couplings
and the health checks own restarts.
"""

import asyncio
import json
import logging
import posixpath
import time
from collections import deque
from datetime import UTC, datetime
from typing import Any

import httpx
import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.ai_deploy_profiles import (
    DEFAULT_MULTIPART_FILE_CONTENT_TYPE,
    AiDeployApiEntry,
    AiDeployPassthroughApi,
    passthrough_gateway_path,
)
from control_plane.config import settings
from control_plane.database import session_factory
from control_plane.document_object_store import DocumentObjectKeyNotFound
from control_plane.error_detail import ErrorDetailView
from control_plane.log_expectations import log_expected_exception
from control_plane.outbound_http import AsyncHttpClient, internal_service_http_client
from control_plane.inference_service_replica_ingest import READY_REPLICA_PHASE
from control_plane.replica_deploy_stages import ROUTE_ROUTABLE
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    ObservedInferenceNodeMaintenanceRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.service_api_keys import ServiceApiKeyManager
from control_plane.smoke_test_failures import (
    SmokeTestFailure,
    enforce_smoke_test_failure_retention,
    record_smoke_test_failure,
)
from control_plane.smoke_test_reasons import (
    REASON_CONNECTION_FAILED,
    REASON_CONNECTION_LOST,
    REASON_DEPLOYING,
    REASON_MAINTENANCE,
    REASON_EMPTY_ANSWER,
    REASON_REQUEST_FILE_UNREADABLE,
    REASON_TIMEOUT,
    REASON_WRONG_DECISION,
    reason_of_answer,
)

OPENAI_CHAT_COMPLETIONS_PATH = "/v1/chat/completions"
OPENAI_EMBEDDINGS_PATH = "/v1/embeddings"
ANTHROPIC_MESSAGES_PATH = "/v1/messages"
DECISIONS_PATH = "/v1/decisions"

#: The decisions check's request target: one fixed yes or no question whose answer is
#: not in doubt, through the Decisions API.
DECISIONS_REQUEST_TARGET = "default:decisions"
#: The probability of "yes" the decisions check needs: a decision model that answers
#: the obvious question with less than this is answering wrongly, not slowly.
DECISIONS_PASS_PROBABILITY = 0.9

logger = logging.getLogger("uvicorn.error")

#: The default request's prompt -- one word, so the completion is one token.
DEFAULT_SMOKE_TEST_PROMPT = "say hello in one word"

#: The default request's token cap: enough for one word, cheap for any model.
DEFAULT_SMOKE_TEST_MAX_TOKENS = 5

#: The default embeddings request's input: one short text, cheap for any model.
DEFAULT_SMOKE_TEST_EMBEDDING_INPUT = "hello"

#: The default embeddings check's request target, beside ``default:openai`` (chat
#: completions) on the same API.
OPENAI_EMBEDDINGS_REQUEST_TARGET = "default:openai-embeddings"

#: The error code of the report written when object storage did not answer the read of
#: a smoke test's multipart files.
SMOKE_TEST_FILE_STORAGE_UNAVAILABLE_CODE = "smoke-test-file-storage-unavailable"

#: One request's timeout: a smoke test that hangs is a failure, not a wait.
SMOKE_TEST_TIMEOUT_SECONDS = 30.0

#: The VictoriaMetrics series this module writes, one sample per check, labelled
#: ``inference_service_id``, ``routing_model_id``, ``request_target``, and, on a
#: failed check, ``reason``. The Status page, the timeline, the replica stage,
#: and the ModelTestRequestsFailing rule read them.
SERIES_OK = "onprem_ai_control_plane_smoke_test_ok"
#: The response time of a check the API gateway answered, in seconds; no sample
#: without an answer.
SERIES_LATENCY = "onprem_ai_control_plane_smoke_test_latency_seconds"
#: The HTTP status the API gateway answered with. A check that got no response
#: (a timeout, a refused connection) has no status code and writes no sample
#: to this series -- absent is the truth, never an invented 0 or 599; ``_ok``
#: still records the failure.
SERIES_STATUS_CODE = "onprem_ai_control_plane_smoke_test_status_code"

#: How many checks' samples a backend instance holds while the metrics store is
#: unreachable: at the default one-minute cadence, about four hours of fifty models.
MAX_PENDING_PAYLOADS = 12_000


class SmokeTestMultipartPart(BaseModel):
    """One part of a built multipart/form-data request: a text field (``value``) or a
    profile file (``file``, sent under ``filename`` with ``content_type``)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str
    value: str | None = None
    # The profile-relative path; its bytes come from the profile as the control plane
    # stores it, handed to ``run_smoke_test`` by path.
    file: str | None = None
    filename: str | None = None
    content_type: str | None = None


class SmokeTestRequest(BaseModel):
    """One built request: the gateway path, the headers, and exactly one of a JSON
    ``body`` or a ``multipart`` form."""

    model_config = ConfigDict(extra="forbid", strict=False)

    request_target: str
    path: str
    headers: dict[str, str]
    body: dict[str, Any] | None
    multipart: list[SmokeTestMultipartPart] | None = None

    def multipart_file_paths(self) -> list[str]:
        """The profile files the multipart form sends, in order; empty for a JSON body."""
        return [part.file for part in self.multipart or [] if part.file is not None]


class SmokeTestFileReadFailure(BaseModel):
    """Why the files a service's multipart smoke test sends could not be read: the
    operator message the failed check carries, which names its error report."""

    model_config = ConfigDict(extra="forbid", strict=True)

    error_message: str
    error_report_id: str


class SmokeTestOutcome(BaseModel):
    """One check's result, as recorded.

    ``reason`` and ``error_message`` are set exactly when the check failed.
    ``latency_ms`` and ``status_code`` are None when no answer came.
    """

    model_config = ConfigDict(extra="forbid")

    checked_at: datetime
    ok: bool
    status_code: int | None
    latency_ms: int | None
    reason: str | None
    error_message: str | None


class _ServiceTarget(BaseModel):
    """One deployed service the smoke test checks."""

    model_config = ConfigDict(extra="forbid", arbitrary_types_allowed=True)

    inference_service_id: str
    routing_model_id: str
    model_catalog_id: str
    deploy_profile_path: str
    # The profile's APIs in the fixed order (``AiDeployApis.entries``): the first is
    # the main API.
    api_entries: list[AiDeployApiEntry] = []
    # The profile's ``model.capabilities.decisions``: the model answers typed decisions,
    # and the smoke test checks them as a second surface.
    decisions: bool = False
    # The bytes of the profile files the main API's multipart smoke test sends, by
    # profile-relative path, read from the profile as the control plane stores it.
    smoke_test_files: dict[str, bytes] = {}
    # Set when those files could not be read: the check fails with this, unsent.
    smoke_test_file_read_failure: SmokeTestFileReadFailure | None = None
    # At least one replica of the service reports READY or a ROUTABLE route (a
    # restarting replica whose old engine still serves). A service with none is
    # deploying: its check is recorded as ``deploying`` and not sent.
    has_ready_replica: bool = True
    # Every replica of the service is on an inference node that reports it is entering
    # or in maintenance. With no replica ready, the check is recorded as
    # ``maintenance`` and not sent: the nodes stopped the model on purpose.
    on_a_node_in_maintenance: bool = False


def build_decisions_smoke_test_request(routing_model_id: str) -> SmokeTestRequest:
    """The decisions check: one predicate whose answer is yes beyond doubt."""
    return SmokeTestRequest(
        request_target=DECISIONS_REQUEST_TARGET,
        path=DECISIONS_PATH,
        headers={},
        body={
            "model": routing_model_id,
            "input": "The customer wrote: Hello, thank you for your help!",
            "questions": [
                {
                    "name": "greeting",
                    "type": "predicate",
                    "instructions": "Does the customer's message contain a greeting?",
                }
            ],
        },
    )


def decisions_answer_problem(body: str) -> str | None:
    """Why a 2xx Decisions API answer to the decisions check fails it, or None."""
    try:
        payload = json.loads(body)
        answer = payload["answers"][0]
        probability = answer["probability"]
    except (ValueError, KeyError, IndexError, TypeError) as error:
        return f"the answer is not a Decisions API predicate answer ({type(error).__name__}: {error})"
    if not isinstance(probability, (int, float)) or not 0.0 <= probability <= 1.0:
        return f"the answer's probability is {probability!r}, not a number from 0 to 1"
    if probability < DECISIONS_PASS_PROBABILITY:
        return (
            f"the model answered an unambiguous yes question with a probability of yes of "
            f"{probability:.3f}, below {DECISIONS_PASS_PROBABILITY}"
        )
    return None


def _openai_default_body(routing_model_id: str) -> dict[str, Any]:
    """The default OpenAI-surface request, from the platform's previous probe."""
    return {
        "model": routing_model_id,
        "messages": [{"role": "user", "content": DEFAULT_SMOKE_TEST_PROMPT}],
        "max_tokens": DEFAULT_SMOKE_TEST_MAX_TOKENS,
        "temperature": 0,
        "stream": False,
    }


def _openai_embeddings_default_body(routing_model_id: str) -> dict[str, Any]:
    """The default OpenAI embeddings request: one short text, one vector back."""
    return {"model": routing_model_id, "input": DEFAULT_SMOKE_TEST_EMBEDDING_INPUT}


def _anthropic_default_body(routing_model_id: str) -> dict[str, Any]:
    """The default Anthropic-surface request: the same prompt, that API's shape."""
    return {
        "model": routing_model_id,
        "max_tokens": DEFAULT_SMOKE_TEST_MAX_TOKENS,
        "messages": [{"role": "user", "content": DEFAULT_SMOKE_TEST_PROMPT}],
    }


def _endpoint_paths(api_entry: AiDeployApiEntry) -> list[str]:
    """The API's declared endpoint paths, method-stripped: '/v1/chat/completions'."""
    paths: list[str] = []
    for endpoint in api_entry.api.endpoints or []:
        parts = endpoint.split(None, 1)
        paths.append(parts[1] if len(parts) == 2 else endpoint)
    return paths


def build_smoke_test_request(
    api_entry: AiDeployApiEntry, routing_model_id: str
) -> SmokeTestRequest | None:
    """Build one API's smoke test request, or None when it cannot be built.

    The profile's own ``smoke_test`` wins. Without one, the default completion
    runs for the OpenAI API's chat completions, the Anthropic API's messages, and
    an OpenAI API that declares embeddings but no chat completions (an embedding
    model) gets the default embedding of one short text. A passthrough API without
    a declared smoke test has no default (its request shape is its own), so it is
    skipped -- named in the log, never silently.
    """
    paths = _endpoint_paths(api_entry)
    api = api_entry.api
    if api.smoke_test is not None:
        declared = api.smoke_test.request
        body = dict(declared.body) if declared.body is not None else None
        multipart = (
            [
                SmokeTestMultipartPart(
                    name=part.name,
                    value=part.value,
                    file=part.file,
                    filename=posixpath.basename(part.file) if part.file is not None else None,
                    content_type=(
                        part.content_type or DEFAULT_MULTIPART_FILE_CONTENT_TYPE
                        if part.file is not None
                        else None
                    ),
                )
                for part in declared.multipart
            ]
            if declared.multipart is not None
            else None
        )
        headers = dict(declared.headers)
        if isinstance(api, AiDeployPassthroughApi):
            endpoint_path = _declared_passthrough_endpoint(paths)
            if endpoint_path is None:
                return None
            # The passthrough ingress: the path_prefix the API gateway routes (its
            # variable filled in), then the endpoint, which is relative to it. No
            # model injection: a passthrough API's request shape is its own.
            target_path = passthrough_gateway_path(
                api.path_prefix, routing_model_id, endpoint_path
            )
        else:
            target_path = _declared_model_routed_path(paths)
            if target_path is None:
                return None
            # The model name is injected into a JSON body, which these APIs route by;
            # a multipart form is sent as the profile declares it.
            if body is not None and "model" not in body:
                body["model"] = routing_model_id
        return SmokeTestRequest(
            request_target=f"declared:{target_path}",
            path=target_path,
            headers=headers,
            body=body,
            multipart=multipart,
        )
    if isinstance(api, AiDeployPassthroughApi):
        return None
    if OPENAI_CHAT_COMPLETIONS_PATH in paths:
        return SmokeTestRequest(
            request_target="default:openai",
            path=OPENAI_CHAT_COMPLETIONS_PATH,
            headers={},
            body=_openai_default_body(routing_model_id),
        )
    if ANTHROPIC_MESSAGES_PATH in paths:
        return SmokeTestRequest(
            request_target="default:anthropic",
            path=ANTHROPIC_MESSAGES_PATH,
            headers={"anthropic-version": "2023-06-01"},
            body=_anthropic_default_body(routing_model_id),
        )
    if api_entry.kind == "openai" and OPENAI_EMBEDDINGS_PATH in paths:
        return SmokeTestRequest(
            request_target=OPENAI_EMBEDDINGS_REQUEST_TARGET,
            path=OPENAI_EMBEDDINGS_PATH,
            headers={},
            body=_openai_embeddings_default_body(routing_model_id),
        )
    return None


def _declared_model_routed_path(paths: list[str]) -> str | None:
    """The gateway path a declared smoke test of the OpenAI or Anthropic API targets:
    that API's canonical path, when the API declares it -- chat completions, then
    messages, then embeddings for an API that declares only those."""
    for path in (OPENAI_CHAT_COMPLETIONS_PATH, ANTHROPIC_MESSAGES_PATH, OPENAI_EMBEDDINGS_PATH):
        if path in paths:
            return path
    return None


def _declared_passthrough_endpoint(paths: list[str]) -> str | None:
    """The endpoint a passthrough API's declared smoke test targets: its single
    declared endpoint, relative to the path_prefix. More than one endpoint is refused,
    because the request cannot say which one it means."""
    if len(paths) == 1:
        return paths[0]
    if len(paths) > 1:
        logger.warning(
            "The deploy profile's passthrough API declares %d endpoints (%s) with a "
            "smoke_test, so the smoke test cannot know which endpoint to target; it is "
            "skipped until the API declares one endpoint",
            len(paths),
            ", ".join(paths),
        )
    return None


def _multipart_files(
    multipart: list[SmokeTestMultipartPart], file_contents: dict[str, bytes]
) -> list[tuple[str, tuple[str | None, bytes | str, str | None]]]:
    """The form's parts in httpx's ``files=`` shape, in the declared order: a file part
    with its filename, bytes and media type, a text field without a filename (httpx
    sends ``data=`` fields before every file, so the text fields ride here to keep the
    profile's order)."""
    parts: list[tuple[str, tuple[str | None, bytes | str, str | None]]] = []
    for part in multipart:
        if part.file is None:
            parts.append((part.name, (None, part.value or "", None)))
            continue
        content = file_contents.get(part.file)
        if content is None:
            raise ValueError(
                f"the smoke test's multipart part {part.name!r} sends the profile file "
                f"{part.file!r}, but its bytes were not handed to the smoke test"
            )
        parts.append((part.name, (part.filename, content, part.content_type)))
    return parts


async def run_smoke_test(
    client: AsyncHttpClient,
    gateway_base_url: str,
    api_key: str,
    request: SmokeTestRequest,
    file_contents: dict[str, bytes] | None = None,
) -> SmokeTestOutcome:
    """Send one smoke test request through the gateway and judge the response.

    A JSON body is sent as JSON; a multipart form as multipart/form-data, its file
    parts' bytes taken from ``file_contents`` (by profile-relative path), and its
    Content-Type with the boundary set by httpx.

    A pass needs an HTTP 2xx, and on the chat completions and messages surfaces
    an answer that carries generated text (``generated_text_of``), on the
    embeddings surface an answer that carries a vector
    (``embeddings_answer_problem``): a model that answers the request with
    nothing serves no one, and a status check alone passes it. The body is not
    otherwise schema-checked here: the /status page's
    job is availability, and the OpenAPI validation the design names belongs to
    the full verification gate that follows. A failure carries its reason
    (``smoke_test_reasons``) and its complete message: the response body as the
    API gateway sent it, or the transport error.
    """
    url = gateway_base_url.rstrip("/") + request.path
    headers = {"Authorization": f"Bearer {api_key}", **request.headers}
    checked_at = datetime.now(UTC)
    started = time.monotonic()
    try:
        if request.multipart is not None:
            response = await client.post(
                url,
                files=_multipart_files(request.multipart, file_contents or {}),
                headers=headers,
            )
        else:
            response = await client.post(url, json=request.body, headers=headers)
    except httpx.HTTPError as exc:
        # No answer: the time until the transport gave up is not a response time,
        # so no latency is recorded rather than an invented one.
        return SmokeTestOutcome(
            checked_at=checked_at,
            ok=False,
            status_code=None,
            latency_ms=None,
            reason=_transport_reason(exc),
            error_message=f"{type(exc).__name__}: {exc}",
        )
    latency_ms = int((time.monotonic() - started) * 1000)
    if 200 <= response.status_code < 300 and request.path in (
        OPENAI_CHAT_COMPLETIONS_PATH,
        ANTHROPIC_MESSAGES_PATH,
    ):
        body = response.text
        if not generated_text_of(request.path, body):
            return SmokeTestOutcome(
                checked_at=checked_at,
                ok=False,
                status_code=response.status_code,
                latency_ms=latency_ms,
                reason=REASON_EMPTY_ANSWER,
                error_message=(
                    f"HTTP {response.status_code}, but the answer carried no generated text "
                    f"(no content and no reasoning): {body}"
                    if body.strip()
                    else f"HTTP {response.status_code} with an empty body"
                ),
            )
    if 200 <= response.status_code < 300 and request.path == OPENAI_EMBEDDINGS_PATH:
        body = response.text
        problem = embeddings_answer_problem(body)
        if problem is not None:
            return SmokeTestOutcome(
                checked_at=checked_at,
                ok=False,
                status_code=response.status_code,
                latency_ms=latency_ms,
                reason=REASON_EMPTY_ANSWER,
                error_message=(
                    f"HTTP {response.status_code}, but {problem}: {body}"
                    if body.strip()
                    else f"HTTP {response.status_code} with an empty body"
                ),
            )
    if 200 <= response.status_code < 300 and request.path == DECISIONS_PATH:
        problem = decisions_answer_problem(response.text)
        if problem is not None:
            return SmokeTestOutcome(
                checked_at=checked_at,
                ok=False,
                status_code=response.status_code,
                latency_ms=latency_ms,
                reason=REASON_WRONG_DECISION,
                error_message=f"HTTP {response.status_code}, but {problem}: {response.text}",
            )
    if 200 <= response.status_code < 300:
        return SmokeTestOutcome(
            checked_at=checked_at,
            ok=True,
            status_code=response.status_code,
            latency_ms=latency_ms,
            reason=None,
            error_message=None,
        )
    body = response.text
    return SmokeTestOutcome(
        checked_at=checked_at,
        ok=False,
        status_code=response.status_code,
        latency_ms=latency_ms,
        reason=reason_of_answer(body),
        error_message=(
            f"HTTP {response.status_code}: {body}"
            if body.strip()
            else f"HTTP {response.status_code} with an empty body"
        ),
    )


def embeddings_answer_problem(body: str) -> str | None:
    """Why a 2xx embeddings answer carries no vector, or None when it carries one.

    The OpenAI shape puts the first input's vector at ``data[0].embedding``: a
    non-empty list of numbers, or a base64 string when the request asked for that
    encoding (a declared smoke test may).
    """
    try:
        embedding = json.loads(body)["data"][0]["embedding"]
    except (ValueError, KeyError, IndexError, TypeError) as error:
        return (
            "the answer carried no embedding at data[0].embedding "
            f"({type(error).__name__}: {error})"
        )
    if isinstance(embedding, str) and embedding.strip():
        return None
    if (
        isinstance(embedding, list)
        and embedding
        and all(
            isinstance(value, (int, float)) and not isinstance(value, bool)
            for value in embedding
        )
    ):
        return None
    return "the answer's embedding at data[0].embedding is not a non-empty vector of numbers"


def generated_text_of(path: str, body: str) -> str:
    """The text a chat completions or messages answer generated, "" when none.

    Reasoning counts as generated text: a reasoning model spends a short token cap
    inside its reasoning, and its answer then has reasoning but no content. That
    model works; one that produced neither is the failure this finds. The OpenAI
    shape carries it in ``choices[].message.content`` and ``reasoning`` (or
    ``reasoning_content``), the Anthropic shape in ``text`` and ``thinking``
    content blocks. A body that is not such JSON carries no generated text.
    """
    try:
        payload = json.loads(body)
    except ValueError:
        return ""
    if not isinstance(payload, dict):
        return ""
    parts: list[str] = []
    if path == ANTHROPIC_MESSAGES_PATH:
        for block in payload.get("content") or []:
            if isinstance(block, dict):
                parts += [
                    value for key in ("text", "thinking")
                    if isinstance(value := block.get(key), str)
                ]
    else:
        for choice in payload.get("choices") or []:
            message = choice.get("message") if isinstance(choice, dict) else None
            if isinstance(message, dict):
                parts += [
                    value for key in ("content", "reasoning", "reasoning_content")
                    if isinstance(value := message.get(key), str)
                ]
    return "".join(parts).strip()


def _transport_reason(exc: httpx.HTTPError) -> str:
    if isinstance(exc, httpx.TimeoutException) and not isinstance(exc, httpx.ConnectTimeout):
        return REASON_TIMEOUT
    if isinstance(exc, (httpx.ConnectError, httpx.ConnectTimeout)):
        return REASON_CONNECTION_FAILED
    return REASON_CONNECTION_LOST


def _escape_label_value(value: str) -> str:
    """Escape a Prometheus label value (backslash, quote, newline)."""
    return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


def victoria_metrics_payload(
    target: _ServiceTarget, request: SmokeTestRequest, outcome: SmokeTestOutcome
) -> str:
    """One check's samples in the text exposition format, stamped with the check's moment.

    Every check writes ``_ok``. ``_latency_seconds`` and ``_status_code`` are
    written only when the API gateway answered: no answer has neither, and an absent
    sample is the truth where an invented 0 would read as a fast success. A failed
    check's samples carry its ``reason``; a passing check's carry none.
    """
    labels = [
        f'inference_service_id="{_escape_label_value(target.inference_service_id)}"',
        f'routing_model_id="{_escape_label_value(target.routing_model_id)}"',
        f'request_target="{_escape_label_value(request.request_target)}"',
    ]
    if outcome.reason is not None:
        labels.append(f'reason="{_escape_label_value(outcome.reason)}"')
    label_text = "{" + ",".join(labels) + "}"
    timestamp_ms = int(outcome.checked_at.timestamp() * 1000)
    lines = [f"{SERIES_OK}{label_text} {1 if outcome.ok else 0} {timestamp_ms}"]
    if outcome.latency_ms is not None:
        # The outcome measures whole milliseconds; the series is in seconds, the
        # base unit every other duration series uses.
        latency_seconds = outcome.latency_ms / 1000
        lines.append(f"{SERIES_LATENCY}{label_text} {latency_seconds} {timestamp_ms}")
    if outcome.status_code is not None:
        lines.append(f"{SERIES_STATUS_CODE}{label_text} {outcome.status_code} {timestamp_ms}")
    return "\n".join(lines) + "\n"


class SmokeTestSeriesWriter:
    """Delivers the checks' samples to VictoriaMetrics, holding back what it could not.

    The series is the one home of the checks, so a sample that could not be written is
    kept and sent again with the next check's, not dropped: every sample carries its
    own timestamp, so a late delivery lands at the moment the check ran. The backlog
    is bounded (``MAX_PENDING_PAYLOADS`` checks, a few hours of every model at the
    default cadence); past it the oldest checks go, and that loss is logged with how
    many were lost, never silent. A backend instance that stops loses its backlog
    with it -- scratch state, the same as any in-flight write.
    """

    def __init__(self, *, import_url: str, client: AsyncHttpClient) -> None:
        self._import_url = import_url
        self._client = client
        self._pending: deque[str] = deque()
        self._dropped = 0

    @property
    def pending_payloads(self) -> int:
        return len(self._pending)

    async def write(self, payload: str) -> None:
        """Queue one check's samples and try to deliver everything queued."""
        if len(self._pending) >= MAX_PENDING_PAYLOADS:
            self._pending.popleft()
            self._dropped += 1
        self._pending.append(payload)
        await self.flush()

    async def flush(self) -> None:
        if not self._pending:
            return
        batch = list(self._pending)
        try:
            response = await self._client.post(
                self._import_url, content="".join(batch).encode()
            )
        except httpx.HTTPError as exc:
            log_expected_exception(
                "The smoke test samples could not reach the metrics store (%s): %s; "
                "%d check(s) are held and sent again with the next check",
                type(exc).__name__,
                exc,
                len(self._pending),
            )
            return
        if response.status_code >= 300:
            logger.error(
                "The metrics store refused the smoke test samples (HTTP %d): %s; "
                "%d check(s) are held and sent again with the next check",
                response.status_code,
                response.text[:500] or "<empty response body>",
                len(self._pending),
            )
            return
        for _ in batch:
            self._pending.popleft()
        if self._dropped:
            logger.error(
                "The metrics store was unreachable for longer than the smoke test "
                "holds samples: the %d oldest check(s) were lost from the "
                "onprem_ai_control_plane_smoke_test_* series",
                self._dropped,
            )
            self._dropped = 0

    async def aclose(self) -> None:
        await self._client.aclose()


async def _record_failure(
    database_session: AsyncSession,
    target: _ServiceTarget,
    request: SmokeTestRequest,
    outcome: SmokeTestOutcome,
) -> None:
    """Keep a failed check's message: coalesced into its row, within the retention."""
    if outcome.ok or outcome.reason is None or outcome.error_message is None:
        return
    await record_smoke_test_failure(
        database_session,
        SmokeTestFailure(
            inference_service_id=target.inference_service_id,
            routing_model_id=target.routing_model_id,
            request_target=request.request_target,
            reason=outcome.reason,
            status_code=outcome.status_code,
            error_message=outcome.error_message,
            occurred_at=outcome.checked_at,
        ),
    )
    await database_session.commit()


class SmokeTestRunner:
    """The periodic smoke test: every deployed model, every interval.

    Started in the backend's lifespan beside the catalog seeding and stopped
    with it. One cycle lists the desired inference services, resolves each
    service's deploy profile (for its APIs and their smoke test
    declarations), builds the request, sends it through the gateway with the
    smoke test's service key, and records the outcome: the samples through the
    series writer, a failure's message in ``smoke_test_failures``. Each cycle
    ends by enforcing the failures' retention. A cycle that fails is logged
    with its complete reason and the next cycle runs anyway.
    """

    def __init__(
        self,
        service_api_keys: ServiceApiKeyManager,
        series_writer: SmokeTestSeriesWriter | None = None,
    ) -> None:
        self._service_api_keys = service_api_keys
        self._series_writer = series_writer
        # The error report of each service's current streak of smoke test file read
        # failures, by inference service id: one report per streak, its repeats named
        # by the same id, and a successful read ends the streak.
        self._file_read_failure_reports: dict[str, str] = {}

    async def run(self) -> None:
        """The periodic loop; one cycle per interval, forever.

        A cycle that raises is logged by the runner's own pieces and never
        stops the loop; the suppress below is the last-resort guard so an
        unexpected shape costs one cycle, not the feature.
        """
        while True:
            try:
                await self._cycle_once()
            except Exception as exc:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                log_expected_exception(
                    "The smoke test cycle failed (%s): %s; the next cycle runs "
                    "on schedule",
                    type(exc).__name__,
                    exc,
                )
            await asyncio.sleep(settings.smoke_test_interval_seconds)

    async def _cycle_once(self) -> None:
        targets = await self._service_targets()
        if self._series_writer is not None:
            # A backlog is delivered even in a cycle with nothing to check.
            await self._series_writer.flush()
        async with session_factory() as database_session:
            await enforce_smoke_test_failure_retention(database_session, datetime.now(UTC))
            await database_session.commit()
        if not targets:
            return
        api_key = self._service_api_keys.key_for("smoke-test")
        # Every check goes to the control plane's own API gateway
        # (settings.api_gateway_http_url): the client never goes through the
        # operator's proxy.
        async with await internal_service_http_client(
            timeout=SMOKE_TEST_TIMEOUT_SECONDS
        ) as client:
            for target in targets:
                for request in self._requests_for(target):
                    if not target.has_ready_replica:
                        outcome = (
                            unsent_smoke_test_outcome_for(REASON_MAINTENANCE)
                            if target.on_a_node_in_maintenance
                            else unsent_smoke_test_outcome_for(REASON_DEPLOYING)
                        )
                    elif (
                        request.multipart is not None
                        and target.smoke_test_file_read_failure is not None
                    ):
                        outcome = unsent_smoke_test_outcome(
                            target.smoke_test_file_read_failure
                        )
                    else:
                        outcome = await run_smoke_test(
                            client,
                            settings.api_gateway_http_url,
                            api_key,
                            request,
                            target.smoke_test_files,
                        )
                    if self._series_writer is not None:
                        await self._series_writer.write(
                            victoria_metrics_payload(target, request, outcome)
                        )
                    async with session_factory() as database_session:
                        await _record_failure(database_session, target, request, outcome)

    async def _service_targets(self) -> list[_ServiceTarget]:
        """Every deployed service with at least one wanted replica, with its deploy
        profile's APIs."""
        from control_plane.catalog import DeployProfileReference, load_snapshot_profile
        from control_plane.document_object_store import (
            build_document_object_store,
        )

        targets: list[_ServiceTarget] = []
        async with session_factory() as database_session:
            rows = (
                (
                    await database_session.execute(
                        sa.select(
                            DesiredInferenceServiceRow.inference_service_id,
                            DesiredInferenceServiceRow.routing_model_id,
                            DesiredInferenceServiceRow.model_catalog_id,
                            DesiredInferenceServiceRow.deploy_profile_path,
                            DesiredInferenceServiceRow.model_catalog_revision_id,
                            DesiredInferenceServiceRow.deployed_profile_snapshot_digest,
                        )
                        # A service being undeployed (every replica removed, waiting
                        # for its stops) is not tested: it is gone on purpose.
                        .where(
                            sa.exists().where(
                                DesiredInferenceServiceReplicaRow.inference_service_id
                                == DesiredInferenceServiceRow.inference_service_id,
                                DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                            )
                        )
                    )
                )
                .unique()
                .all()
            )
            # A service that is gone ends its streak of file read failures.
            current_service_ids = {row.inference_service_id for row in rows}
            ready_service_ids = await _service_ids_with_a_reachable_replica(
                database_session, sorted(current_service_ids)
            )
            maintenance_service_ids = await _service_ids_on_a_node_in_maintenance(
                database_session, sorted(current_service_ids)
            )
            for inference_service_id in list(self._file_read_failure_reports):
                if inference_service_id not in current_service_ids:
                    del self._file_read_failure_reports[inference_service_id]
            if not rows:
                return targets
            object_store = build_document_object_store()
            try:
                for row in rows:
                    if row.routing_model_id is None:
                        continue
                    try:
                        # The profile the service was deployed with, from its snapshot:
                        # the catalog may have changed or gone since.
                        loaded = await load_snapshot_profile(
                            object_store,
                            row.deployed_profile_snapshot_digest,
                            DeployProfileReference(
                                model_catalog_id=row.model_catalog_id,
                                deploy_profile_path=row.deploy_profile_path,
                                model_catalog_revision_id=row.model_catalog_revision_id,
                                deploy_profile_digest=row.deploy_profile_digest,
                                deploy_profile_display_name=None,
                                deploy_profile_display_subtitle=None,
                                deploy_profile_display_logo_url=None,
                            ),
                        )
                    except Exception as exc:  # noqa: BLE001 -- one profile must not stop the cycle
                        logger.warning(
                            "The smoke test could not read the deployed copy of deploy "
                            "profile %s of model catalog %s for service %s (%s): %s; the "
                            "service is skipped this cycle",
                            row.deploy_profile_path,
                            row.model_catalog_id,
                            row.inference_service_id,
                            type(exc).__name__,
                            exc,
                        )
                        continue
                    api_entries = loaded.document.api.entries()
                    smoke_test_files: dict[str, bytes] = {}
                    file_read_failure: SmokeTestFileReadFailure | None = None
                    file_paths = _main_api_smoke_test_file_paths(api_entries)
                    if file_paths:
                        try:
                            smoke_test_files = snapshot_smoke_test_files(loaded.profile_files, file_paths)
                            self._file_read_failure_reports.pop(
                                row.inference_service_id, None
                            )
                        except Exception as exc:  # noqa: BLE001 -- reported whole; the check fails with its reason
                            file_read_failure = await self._report_file_read_failure(
                                row.inference_service_id,
                                row.routing_model_id,
                                row.model_catalog_id,
                                row.deploy_profile_path,
                                exc,
                            )
                    targets.append(
                        _ServiceTarget(
                            inference_service_id=row.inference_service_id,
                            routing_model_id=row.routing_model_id,
                            model_catalog_id=row.model_catalog_id,
                            deploy_profile_path=row.deploy_profile_path,
                            api_entries=api_entries,
                            decisions=bool(loaded.document.model.capabilities.decisions),
                            smoke_test_files=smoke_test_files,
                            smoke_test_file_read_failure=file_read_failure,
                            has_ready_replica=row.inference_service_id in ready_service_ids,
                            on_a_node_in_maintenance=(
                                row.inference_service_id in maintenance_service_ids
                            ),
                        )
                    )
            finally:
                await object_store.aclose()
        return targets

    async def _report_file_read_failure(
        self,
        inference_service_id: str,
        routing_model_id: str,
        model_catalog_id: str,
        deploy_profile_path: str,
        error: Exception,
    ) -> SmokeTestFileReadFailure:
        """Log and report one failed read of a smoke test's multipart files; returns the
        message the failed check carries.

        The classification: object storage that did not answer is expected, because
        the smoke test reads again on its own next cycle and object storage coming
        back resolves it; anything else (a file the import stored and checked is now
        missing or too large, a defect in the read) is unexpected, because nothing
        the operator does fixes it. Both write one error report per streak of
        failures, named by every check of the streak, so support has the details
        either way.
        """
        from control_plane.document_object_store import DocumentObjectStoreError
        from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
        from control_plane.error_reports.seed import record_error_report

        detail = f"{type(error).__name__}: {error}"
        expected = isinstance(error, DocumentObjectStoreError) and not isinstance(
            error, DocumentObjectKeyNotFound
        )
        log_expected_exception(
            "The smoke test could not read the files its request sends for service %s "
            "(deploy profile %s of model catalog %s) (%s): %s; the check fails unsent",
            inference_service_id,
            deploy_profile_path,
            model_catalog_id,
            type(error).__name__,
            error,
        )
        error_report_id = self._file_read_failure_reports.get(inference_service_id)
        if error_report_id is None:
            error_report_id = await record_error_report(
                domain="smoke-tests",
                operation="read the files a smoke test request sends",
                error=ErrorDetailView(
                    code=(
                        SMOKE_TEST_FILE_STORAGE_UNAVAILABLE_CODE
                        if expected
                        else UNEXPECTED_EXCEPTION_CODE
                    ),
                    message=detail,
                    retryable=expected,
                    context={"deploy_profile_path": deploy_profile_path},
                ),
                exception=error,
                involved_object_ids={
                    "inference_service_id": inference_service_id,
                    "model_catalog_id": model_catalog_id,
                },
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
            self._file_read_failure_reports[inference_service_id] = error_report_id
        return SmokeTestFileReadFailure(
            error_message=smoke_test_file_read_failure_message(
                routing_model_id, expected=expected, detail=detail,
                error_report_id=error_report_id,
            ),
            error_report_id=error_report_id,
        )

    def _requests_for(self, target: _ServiceTarget) -> list[SmokeTestRequest]:
        """The request for one service: its main API's, and only that.

        One model, one check, on the main API -- the first in the fixed order.
        The declared ``smoke_test`` wins when the main API carries one;
        otherwise the default completion runs for the main API. The remaining
        APIs are reachable APIs the format supports, not separate checks: a
        model that passes its main API and fails a secondary one is a real
        state, but it is not twice the noise on the status page, and the
        replica stage judges the service as a whole.
        """
        if not target.api_entries:
            logger.info(
                "The service %s (model %s) declares no API, so the smoke "
                "test has nothing to check",
                target.inference_service_id,
                target.routing_model_id,
            )
            return []
        main_entry = target.api_entries[0]
        request = build_smoke_test_request(main_entry, target.routing_model_id)
        if request is None:
            logger.info(
                "The service %s (model %s) has a main API the smoke test "
                "cannot check: no smoke_test declared and no OpenAI chat completions, "
                "OpenAI embeddings or Anthropic messages endpoint on it",
                target.inference_service_id,
                target.routing_model_id,
            )
            return []
        requests = [request]
        # A decision model answers a second API; it gets a second check, so a
        # model whose chat serves and whose decisions fail is visible as that.
        if target.decisions:
            requests.append(build_decisions_smoke_test_request(target.routing_model_id))
        return requests


def snapshot_smoke_test_files(profile_files: dict[str, bytes], paths: list[str]) -> dict[str, bytes]:
    """The files a smoke test's multipart form sends, from the deployed profile's
    snapshot. A missing or oversized file is a defect of the profile that the deploy
    profile checker reports (``marker.smoke-test-files``); the smoke test fails with it."""
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES, DeployProfileError

    contents: dict[str, bytes] = {}
    for path in paths:
        if path not in profile_files:
            raise DeployProfileError(
                f"the smoke test's file {path!r} is not part of the deployed profile; the "
                "profile's check results report it (marker.smoke-test-files), and the "
                "profile's author must ship the file in the profile"
            )
        if len(profile_files[path]) > MAX_CONTAINER_FILE_BYTES:
            raise DeployProfileError(
                f"the smoke test's file {path!r} has {len(profile_files[path])} bytes, more "
                f"than the {MAX_CONTAINER_FILE_BYTES} a smoke test sends; the profile's check "
                "results report it (marker.smoke-test-files), and the profile's author must "
                "use a shorter sample"
            )
        contents[path] = profile_files[path]
    return contents


def _main_api_smoke_test_file_paths(api_entries: list[AiDeployApiEntry]) -> list[str]:
    """The profile files the main API's declared multipart smoke test sends, in order."""
    if not api_entries or api_entries[0].api.smoke_test is None:
        return []
    return [
        part.file
        for part in api_entries[0].api.smoke_test.request.multipart or []
        if part.file is not None
    ]


def smoke_test_file_read_failure_message(
    routing_model_id: str, *, expected: bool, detail: str, error_report_id: str
) -> str:
    """The message a check carries when the files its request sends could not be read.

    Expected (object storage did not answer): what stopped, why, and that the check
    runs again on its own. Unexpected: that it is a defect, and the report to send.
    Both name the error report and keep the complete detail.
    """
    if expected:
        return (
            f"The test request to model {routing_model_id} was not sent: the control "
            "plane could not read the sample file the request uploads from its object "
            f"storage ({detail}). The test runs again on its own every minute; if this "
            "keeps failing, check that the control plane's object storage is running. "
            f"Error report {error_report_id} has the details."
        )
    return (
        f"The test request to model {routing_model_id} was not sent: the sample file "
        f"the request uploads could not be read ({detail}). This is a defect, not a "
        "problem with your deployment; an error report has been generated, so contact "
        f"support with the error report id {error_report_id}."
    )


def unsent_smoke_test_outcome_for(reason: str) -> SmokeTestOutcome:
    """The outcome of a check not sent on purpose: the service has no replica that can
    answer, because it is deploying (``deploying``) or its inference node is in
    maintenance (``maintenance``).

    ``ok`` is false, so the series shows that nothing answered, and the reason says why
    that is expected. No error message: it is no failure, so it writes no
    ``smoke_test_failures`` row.
    """
    return SmokeTestOutcome(
        checked_at=datetime.now(UTC),
        ok=False,
        status_code=None,
        latency_ms=None,
        reason=reason,
        error_message=None,
    )


async def _service_ids_on_a_node_in_maintenance(
    database_session: AsyncSession, inference_service_ids: list[str]
) -> set[str]:
    """The services whose every replica is on an inference node that reports it is
    entering or in maintenance. A service with a replica elsewhere is not held by
    maintenance: if it cannot answer, that replica's failure is the outage."""
    if not inference_service_ids:
        return set()
    rows = (
        await database_session.execute(
            sa.select(
                DesiredInferenceServiceReplicaRow.inference_service_id,
                ObservedInferenceNodeMaintenanceRow.phase,
            )
            .outerjoin(
                ObservedInferenceNodeMaintenanceRow,
                ObservedInferenceNodeMaintenanceRow.inference_node_id
                == DesiredInferenceServiceReplicaRow.inference_node_id,
            )
            .where(
                DesiredInferenceServiceReplicaRow.inference_service_id.in_(inference_service_ids),
                DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
            )
        )
    ).tuples()
    held: dict[str, bool] = {}
    for inference_service_id, phase in rows:
        in_maintenance = phase in ("entering-maintenance", "in-maintenance")
        held[inference_service_id] = held.get(inference_service_id, True) and in_maintenance
    return {inference_service_id for inference_service_id, all_held in held.items() if all_held}


async def _service_ids_with_a_reachable_replica(
    database_session: AsyncSession, inference_service_ids: list[str]
) -> set[str]:
    """The services of which at least one replica can answer: its node reports it
    READY, or the API gateway routes to it (a restarting replica whose old engine still
    serves reports a preparing phase with a ROUTABLE route)."""
    if not inference_service_ids:
        return set()
    rows = (
        await database_session.execute(
            sa.select(
                ObservedInferenceServiceReplicaStatusRow.inference_service_id,
                ObservedInferenceServiceReplicaStatusRow.phase,
                ObservedInferenceServiceReplicaStatusRow.inference_gateway_route_phase,
            )
            .join(
                DesiredInferenceServiceReplicaRow,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id
                == ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id,
            )
            .where(
                ObservedInferenceServiceReplicaStatusRow.inference_service_id.in_(
                    inference_service_ids
                ),
                # A removed replica answers nobody: the API gateway stops routing to
                # it at the removal.
                DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
            )
        )
    ).tuples()
    reachable: set[str] = set()
    for inference_service_id, phase, route_phase in rows:
        if phase == READY_REPLICA_PHASE or route_phase == ROUTE_ROUTABLE:
            reachable.add(inference_service_id)
    return reachable


def unsent_smoke_test_outcome(failure: SmokeTestFileReadFailure) -> SmokeTestOutcome:
    """The failed outcome of a check whose request could not be built: no answer, so
    no status and no latency, and the read failure's message."""
    return SmokeTestOutcome(
        checked_at=datetime.now(UTC),
        ok=False,
        status_code=None,
        latency_ms=None,
        reason=REASON_REQUEST_FILE_UNREADABLE,
        error_message=failure.error_message,
    )


async def build_smoke_test_series_writer() -> SmokeTestSeriesWriter | None:
    """The process's series writer, or None when this deployment names no import endpoint.

    Without one the checks are not recorded at all, and the Status page says the
    metrics store is not configured rather than showing an empty history. The
    import endpoint is VictoriaMetrics', one of the control plane's own services:
    the client never goes through the operator's proxy.
    """
    if settings.victoria_metrics_import_url is None:
        return None
    return SmokeTestSeriesWriter(
        import_url=settings.victoria_metrics_import_url,
        client=await internal_service_http_client(timeout=httpx.Timeout(10.0)),
    )


def start_smoke_test_runner(
    service_api_keys: ServiceApiKeyManager,
    series_writer: SmokeTestSeriesWriter | None,
) -> asyncio.Task[None]:
    """Start the periodic smoke test as a lifespan task."""
    runner = SmokeTestRunner(service_api_keys, series_writer)
    return asyncio.create_task(runner.run(), name="smoke-test-runner")
