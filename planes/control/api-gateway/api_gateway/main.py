"""Public HTTP entry point and inference API tunnel gRPC server."""

import asyncio
import json
import logging
import os
import time
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import aclosing, asynccontextmanager
from typing import Any

from fastapi import FastAPI, Request
from fastapi.exception_handlers import http_exception_handler
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import JSONResponse, Response, StreamingResponse
from grpc import aio
from pydantic import ValidationError
from starlette.exceptions import HTTPException as StarletteHTTPException

from api_gateway.api_key_auth import (
    KEY_TABLE_REFRESH_INTERVAL_SECONDS,
    ApiKeyDatabaseUnavailable,
    PostgresApiKeyTable,
    api_gateway_database_url,
    read_api_gateway_database_password,
)
from api_gateway.api_translation.anthropic_types import (
    SUPPORTED_ANTHROPIC_API_VERSION,
    AnthropicMessagesRequest,
)
from api_gateway.api_translation.buffered import (
    MAX_TRANSLATED_RESPONSE_BYTES,
    collect_engine_stream,
    engine_stream_body,
)
from api_gateway.api_translation.openai_types import OpenAiChatResponse
from api_gateway.api_translation.streaming import (
    AnthropicTranslatedStream,
    FirstEventDeadlineExceeded,
    UpstreamEndedBeforeFirstEvent,
    UpstreamFailedBeforeFirstEvent,
)
from api_gateway.api_translation.translate import (
    anthropic_request_to_openai,
    inject_stream_usage,
    openai_response_to_anthropic,
)
from api_gateway.background_tasks import stop_background_task
from api_gateway.endpoint_picker import (
    EndpointPicker,
    EndpointPickerProcess,
    picker_binary,
    picker_work_directory,
)
from api_gateway.error_reports import (
    ErrorReportOutbox,
    configure_error_reports,
    read_control_plane_api_key,
    report_failure,
    reports_reach_the_control_plane,
)
from api_gateway.gateway_metrics import (
    DEFAULT_PUSH_INTERVAL_SECONDS,
    GatewayMetrics,
    RejectionReason,
    RequestAccounting,
    VictoriaMetricsPusher,
    operation_label,
    routed_model_label,
    validate_import_url,
)
from api_gateway.grpc_transport import inference_api_tunnel_server_options
from api_gateway.inference_node_authentication import PostgresInferenceApiTunnelSecurity
from api_gateway.llm_d_router_metrics import LlmDRouterMetricsReader
from api_gateway.long_requests import (
    STREAM_OPEN_COMMENT,
    STREAMING_RESPONSE_HEADERS,
    ClientDisconnected,
    KeptAliveStream,
    cancel_and_wait,
    keepalives_until,
    stream_error_frame,
    unless_client_disconnects,
    wait_briefly,
)
from api_gateway.outside_json import InvalidJson, parse_outside_json
from api_gateway.replica_addresses import ReplicaAddressServer
from api_gateway.replica_retries import ATTEMPTS_RESPONSE_HEADER, GatewaySettings
from api_gateway.request_timing import (
    EARLY_COMMIT_SECONDS,
    STREAM_CHUNK_IDLE_TIMEOUT_SECONDS,
    STREAM_KEEPALIVE_INTERVAL_SECONDS,
    first_token_deadline_seconds,
)
from api_gateway.sparklines import SparklinePublisher
from api_gateway.tunnel import (
    GatewayRoute,
    GatewayUpstream,
    InferenceTunnelRegistry,
    InferenceTunnelService,
    NoSuchGatewayRoute,
    ReplicaRequestFailed,
    RequestSlotsExhausted,
    RoutingRequest,
    SelectedReplica,
    TunnelHttpResponseHead,
)
from api_gateway.usage_scan import (
    JsonBufferingUsageScan,
    ResponseUsageScan,
    StreamingResponseUsageScan,
)
from onprem_ai.platform.v1 import inference_api_tunnel_pb2_grpc as pb_grpc

logger = logging.getLogger("uvicorn.error")
gateway_metrics = GatewayMetrics()
#: The administrator's gateway settings: the membership refresh writes them, the registry
#: reads them for every request.
gateway_settings = GatewaySettings()
registry = InferenceTunnelRegistry(metrics=gateway_metrics, gateway_settings=gateway_settings)
MAX_PUBLIC_REQUEST_BYTES = 16 * 1024 * 1024

# Empty means "do not push": a gateway can be run without a metrics backend, and it must
# still route. A malformed URL is the opposite case -- it fails at startup rather than
# logging a rejection every interval for hours, because the reason is worth an operator's
# attention exactly once.
VICTORIA_METRICS_IMPORT_URL = validate_import_url(raw) if (raw := os.getenv(
    "VICTORIA_METRICS_IMPORT_URL", ""
)) else None
METRICS_PUSH_INTERVAL_SECONDS = float(
    os.getenv("METRICS_PUSH_INTERVAL_SECONDS", DEFAULT_PUSH_INTERVAL_SECONDS)
)
INFERENCE_TUNNEL_HOST = os.getenv("INFERENCE_TUNNEL_HOST", "0.0.0.0")
INFERENCE_TUNNEL_PORT = int(os.getenv("INFERENCE_TUNNEL_PORT", "8452"))

#: Where the API gateway reads API gateway keys from: the same PostgreSQL the control plane
#: writes, as its own read-only role. The inference API tunnel reads the inference node
#: certificates and the desired replicas from there too, so the gateway does not start
#: without it. API_GATEWAY_DATABASE_URL names the host, port and database; the role's password is
#: a secret file (API_GATEWAY_DATABASE_PASSWORD_FILE), never an environment variable.
API_GATEWAY_DATABASE_PASSWORD_FILE = os.getenv(
    "API_GATEWAY_DATABASE_PASSWORD_FILE", "/run/secrets/api_gateway_database_password"
)
API_GATEWAY_DATABASE_URL = os.getenv("API_GATEWAY_DATABASE_URL", "") or None
#: Where the gateway hands its error reports (api_gateway/error_reports.py): the control
#: plane's address on the internal network, and the file holding the gateway's own
#: control plane API key, which may only submit error reports. Either unset, the
#: gateway serves as before and its reports stay in its log, saying so.
API_GATEWAY_CONTROL_PLANE_URL = os.getenv("API_GATEWAY_CONTROL_PLANE_URL", "") or None
API_GATEWAY_CONTROL_PLANE_API_KEY_FILE = (
    os.getenv("API_GATEWAY_CONTROL_PLANE_API_KEY_FILE", "") or None
)
#: None until the lifespan starts it; the handlers treat None as "auth disabled", which
#: only an application run without its lifespan (a test) ever sees.
api_key_auth: PostgresApiKeyTable | None = None



def _parse_allow_browser_requests(raw: str) -> bool:
    """One switch with no guessing: anything that is not true/false fails startup.

    Same rule as every other variable here -- the reason is worth an operator's
    attention exactly once, at startup, not once per request for hours.
    """
    normalized = raw.strip().lower()
    if normalized in {"true", "1"}:
        return True
    if normalized in {"false", "0"}:
        return False
    raise ValueError(
        f"API_GATEWAY_ALLOW_BROWSER_REQUESTS must be 'true' or 'false', not {raw!r}"
    )


#: Whether browsers may call this gateway directly. The playground does, and it is a
#: shipped feature, so the default is yes; an operator running this gateway for
#: server-side clients only sets 'false' and gets today's behavior byte for byte.
ALLOW_BROWSER_REQUESTS = _parse_allow_browser_requests(
    os.getenv("API_GATEWAY_ALLOW_BROWSER_REQUESTS", "true")
)


def _anthropic_request_translation_mode() -> str:
    """When an Anthropic request is translated instead of passed through.

    ``auto`` translates only when the selected route was not advertised to speak the
    Messages API itself; ``always`` and ``never`` exist because route advertisements are
    the node's claim rather than a measurement, and until they are derived from what the
    engine actually serves, an operator or a test needs to force the choice
    rather than trust the claim.
    """
    mode = os.getenv("ANTHROPIC_REQUEST_TRANSLATION", "auto")
    if mode not in {"auto", "always", "never"}:
        raise RuntimeError(
            f"ANTHROPIC_REQUEST_TRANSLATION must be one of auto, always, never, not "
            f"{mode!r}"
        )
    return mode


#: How much of an engine's rejection text reaches the client verbatim. The whole reason
#: travels in the log line; this bounds what a client renders.
_ENGINE_DETAIL_CHARACTERS = 400

#: Where the live traffic window is appended, one 2-second bucket at a time. Empty
#: means no Redis: VictoriaMetrics still holds the durable record, but the live channel
#: has nothing to read -- and the startup line says so, once, where an operator who
#: meant to turn it on will see it.
REDIS_URL = os.getenv("REDIS_URL", "") or None
API_GATEWAY_INSTANCE_ID = os.getenv("API_GATEWAY_INSTANCE_ID", "") or None


def _control_plane_node_id() -> uuid.UUID | None:
    """The control-plane machine this API gateway runs on, which identifies the API
    gateway to inference nodes: CONTROL_PLANE_NODE_ID, the same value the control
    plane's backend and edge certificate writer on this machine read (the installer
    writes it once into machine.env). Unset, the gateway names no machine: inference
    nodes then keep one inference API tunnel to it, as to a single API gateway."""
    raw = os.getenv("CONTROL_PLANE_NODE_ID", "")
    if not raw:
        return None
    try:
        return uuid.UUID(raw)
    except ValueError as exc:
        raise RuntimeError(
            f"CONTROL_PLANE_NODE_ID must be this control-plane machine's id, a UUID; "
            f"got {raw!r} ({exc})"
        ) from exc


CONTROL_PLANE_NODE_ID = _control_plane_node_id()
#: The engine path a translated Messages request is sent to.
TRANSLATED_ENGINE_PATH = "/v1/chat/completions"


class RequestTooLarge(ValueError):
    """The body grew past the gateway's limit while being read.

    Its own type rather than an HTTPException because the handler has to account for the
    rejection with a reason code before it answers; raising HTTPException from a helper
    would skip the counter and leave the refusal invisible in the metrics.
    """


class ModelNameUnavailable(ValueError):
    """The request body does not say which model it wants, in a form the gateway can read.

    Carries the reason an operator or client needs: the gateway distinguishes a body that is
    not JSON, JSON with no `model` field, and a `model` that is not a usable string, because
    those three have three different fixes on the client side.
    """


def _requested_model_name(body: bytes, *, path: str) -> str:
    """Read the model name out of an inference request body, with the parsed body.

    The parsed body comes back because one caller needs it afterwards (asking streaming
    engines for exact usage); every other reader ignores it. Routing still reads only
    the `model` field -- nothing else about the request influences where it goes.

    Every API family the gateway routes by model name puts it in the body, as `model`. Only
    that field determines the route. Streaming settings may change other fields.
    """
    if not body:
        raise ModelNameUnavailable(
            f"{path} carries no request body, so the API gateway cannot tell which model to "
            "route to; send a JSON object with a `model` field"
        )
    try:
        payload = parse_outside_json(body)
    except InvalidJson as error:
        raise ModelNameUnavailable(
            f"{path} must carry a JSON request body so the API gateway can read its `model` "
            f"field: {error}"
        ) from error
    if not isinstance(payload, dict):
        raise ModelNameUnavailable(
            f"{path} request body must be a JSON object with a `model` field, not "
            f"{type(payload).__name__}"
        )
    value = payload.get("model")
    if value is None:
        raise ModelNameUnavailable(
            f"{path} request body has no `model` field, so the API gateway cannot tell which "
            "model to route to; the request path selects the operation, not the model"
        )
    if not isinstance(value, str):
        raise ModelNameUnavailable(
            f"{path} request body `model` must be a string, not {type(value).__name__}"
        )
    if not value.strip():
        raise ModelNameUnavailable(f"{path} request body `model` is empty")
    return value, payload


def _presented_api_key(request: Request) -> str | None:
    """The key a client presented, from either header the API families use.

    OpenAI clients send ``Authorization: Bearer <key>``; Anthropic clients send
    ``x-api-key: <key>``. The bearer form wins when both are present, which no client
    does and no harm comes from.
    """
    authorization = request.headers.get("authorization")
    if authorization is not None:
        scheme, _, credential = authorization.partition(" ")
        if scheme.lower() == "bearer" and credential.strip():
            return credential.strip()
    presented = request.headers.get("x-api-key")
    if presented is not None and presented.strip():
        return presented.strip()
    return None


async def _authentication_refusal(
    request: Request, *, path: str
) -> tuple[JSONResponse | None, str]:
    """Refuse an unauthenticated request, or let it proceed with its principal.

    Returns the refusal (None when the request may proceed) and the API gateway key name that
    authenticated it -- the principal every per-key metric labels this request with,
    empty when the gateway runs with authentication off. Runs before the request body
    is read: an unauthenticated client has no claim on this gateway's buffering.
    """
    if api_key_auth is None:
        return None, ""
    principal = ""
    operation = operation_label(path)
    presented = _presented_api_key(request)
    if presented is None:
        gateway_metrics.rejection(reason=RejectionReason.MISSING_API_KEY, operation=operation)
        return _refusal(
            path,
            401,
            "This API gateway requires an API gateway key. Send it as `Authorization: Bearer <key>` "
            "or `x-api-key: <key>`; keys are created on the APIs page of the control plane.",
            RejectionReason.MISSING_API_KEY,
        ), principal
    try:
        outcome = await api_key_auth.check(presented)
    except ApiKeyDatabaseUnavailable as error:
        gateway_metrics.rejection(reason=RejectionReason.AUTH_UNAVAILABLE, operation=operation)
        logger.error(
            "Refusing a request because the API gateway key database is unreachable: %s", error
        )
        return _refusal(
            path,
            503,
            f"This API gateway could not authenticate the request because its key database "
            f"is unreachable; try again shortly ({error}).",
            RejectionReason.AUTH_UNAVAILABLE,
        ), principal
    if outcome.check.value == "valid":
        return None, outcome.key_name or ""
    # The prefix of what was presented -- never the whole key -- so an operator grepping
    # the log can tell which key a failing client is sending.
    prefix = presented[:12]
    if outcome.check.value == "revoked":
        gateway_metrics.rejection(reason=RejectionReason.REVOKED_API_KEY, operation=operation)
        logger.warning("A revoked API gateway key was presented: prefix=%s", prefix)
        return _refusal(
            path,
            401,
            "This API gateway key was revoked and no longer opens anything. Create a new one on the "
            "APIs page of the control plane.",
            RejectionReason.REVOKED_API_KEY,
        ), principal
    gateway_metrics.rejection(reason=RejectionReason.INVALID_API_KEY, operation=operation)
    logger.warning("An unrecognized API gateway key was presented: prefix=%s", prefix)
    return _refusal(
        path,
        401,
        "This API gateway key is not accepted by this API gateway. Check it for a typo, or create a "
        "new one on the APIs page of the control plane.",
        RejectionReason.INVALID_API_KEY,
    ), principal


def _refusal(
    path: str,
    status_code: int,
    message: str,
    reason: RejectionReason,
    *,
    retry_after: int | None = None,
    error_report_id: str | None = None,
) -> JSONResponse:
    """An error in the shape the client on this path expects, carrying one reason code.

    A client that cannot parse an error treats it as a transport failure and retries or
    gives up, so an Anthropic SDK reading an OpenAI-shaped body would learn nothing from a
    perfectly good explanation. `/v1/messages` is the Messages API; every other routed path
    is OpenAI-shaped. ``code`` is the machine-readable rejection reason rather than the HTTP
    status, because the status only says a request failed while the code says which of the
    gateway's mechanisms said so.

    Both shapes carry ``code``. Anthropic's error types are coarser than the gateway's
    rejection reasons (``overloaded_error`` covers both ``model_not_available`` and
    ``ttft_deadline_exceeded``; ``authentication_error`` covers the three key refusals), so
    the Anthropic body adds ``code`` inside ``error`` next to ``type`` and ``message``. An
    Anthropic client ignores fields it does not know, and a client that wants the exact
    reason reads ``code``.
    """
    if error_report_id is not None:
        # Unexpected: not the client's error. The reason stays whole;
        # the id is promised as a report only when the report can reach the
        # operator's list, and otherwise names the gateway's log, where it is under that id.
        where = (
            "an error report has been generated"
            if reports_reach_the_control_plane()
            else "it is recorded in the API gateway's log"
        )
        message = (
            f"{message}. The API gateway did not expect this failure; it is not an error in "
            f"the request, and a retry may succeed. {where[0].upper()}{where[1:]}: give the "
            f"id {error_report_id} to the operator of this platform."
        )
    error_body: dict[str, Any] = {"message": message, "code": reason.error_code}
    if error_report_id is not None:
        error_body["error_report_id"] = error_report_id
    if path.startswith("/v1/messages"):
        response = JSONResponse(
            status_code=status_code,
            content={
                "type": "error",
                "error": {"type": reason.anthropic_error_type, **error_body},
            },
        )
    else:
        response = JSONResponse(
            status_code=status_code,
            content={"error": {**error_body, "type": reason.error_type}},
        )
    if retry_after is not None:
        # An overload refusal carries a back-off hint so a well-behaved client waits
        # instead of hot-retrying; a retry storm amplifies exactly the pressure that
        # caused the refusal. Fixed and small.
        response.headers["retry-after"] = str(retry_after)
    return response


#: The response header naming the inference service replica that answered, on every
#: response whose head a replica sent (a stream committed before any replica answered,
#: during a long prefill, carries none). Debugging a model with several replicas starts
#: from it; the replica ids are those of GET /api/v1/inference-services/list.
REPLICA_ID_RESPONSE_HEADER = "X-Onprem-Ai-Inference-Service-Replica-Id"


def _streaming_response(
    result: tuple[SelectedReplica, TunnelHttpResponseHead, Any],
    accounting: RequestAccounting,
) -> StreamingResponse:
    selected, response_head, response_body = result
    # The usage scan reads what is forwarded anyway, so token counts are the engine's
    # own numbers on every path that reaches a replica -- passthrough, translated, and
    # service-addressed alike.
    content_type = next(
        (
            value.decode("latin-1")
            for name, value in response_head.headers
            if name.lower() == "content-type"
        ),
        None,
    )
    response = StreamingResponse(
        accounting.wrapped(
            response_body,
            response_head.status_code,
            ResponseUsageScan.for_content_type(content_type),
        ),
        status_code=response_head.status_code,
    )
    # The hop-by-hop set the gateway must always restate itself (framing), plus the
    # CORS policy headers: those describe the ENGINE's own browser policy -- vLLM,
    # for one, enables wildcard CORS by default -- and this boundary is where they
    # stop. The engine-to-gateway hop is server-to-server and carries no browser
    # policy; the gateway is the one CORS voice on the browser-facing response, and
    # a second Access-Control-Allow-Origin arriving from the engine makes the
    # browser reject the whole response as a failed CORS check.
    response.raw_headers = [
        (name.encode("latin-1"), value)
        for name, value in response_head.headers
        if name.lower()
        not in {
            "content-length",
            "connection",
            "transfer-encoding",
            "access-control-allow-origin",
            "access-control-allow-methods",
            "access-control-allow-headers",
            "access-control-allow-credentials",
            "access-control-expose-headers",
            "access-control-max-age",
            REPLICA_ID_RESPONSE_HEADER.lower(),
            ATTEMPTS_RESPONSE_HEADER.lower(),
        }
    ] + [
        (
            REPLICA_ID_RESPONSE_HEADER.encode("latin-1"),
            selected.route.inference_service_replica_id.encode("latin-1"),
        ),
        (ATTEMPTS_RESPONSE_HEADER.encode("latin-1"), _attempts_header(selected).encode("latin-1")),
    ]
    return response


def _attempts_header(selected: SelectedReplica) -> str:
    """Every replica the request was sent to, in order, each with how it ended:
    ``<replica id>=<the node's reason>`` for one that never took it, ``<replica id>=answered``
    for the one that answered. One entry for a request answered at the first attempt."""
    entries = [f"{attempt.inference_service_replica_id}={attempt.outcome}" for attempt in selected.attempts]
    entries.append(f"{selected.route.inference_service_replica_id}=answered")
    return ", ".join(entries)


def _requests_a_stream(body: bytes) -> bool:
    """Whether the client asked for a streamed response (``"stream": true``).

    A body that is not a JSON object asks for nothing: it is forwarded as sent and its
    response passed through as the engine answers it.
    """
    try:
        payload = parse_outside_json(body)
    except InvalidJson:
        return False
    return isinstance(payload, dict) and payload.get("stream") is True


def _is_event_stream(head: TunnelHttpResponseHead) -> bool:
    return any(
        name.lower() == "content-type"
        and value.split(b";", 1)[0].strip().lower() == b"text/event-stream"
        for name, value in head.headers
    )


def _stream_headers(headers: list[tuple[str, bytes]]) -> list[tuple[str, bytes]]:
    # The gateway receives uncompressed SSE and returns JSON to the client.
    return [
        (name, value) for name, value in headers
        if name.lower() not in {"accept", "accept-encoding"}
    ] + [("accept", b"text/event-stream"), ("accept-encoding", b"identity")]


def _stream_start_timeout(path: str, accounting: RequestAccounting) -> Response:
    accounting.rejected(RejectionReason.TTFT_DEADLINE)
    return _refusal(
        path, 503, "The engine did not start its stream before the first-token deadline.",
        RejectionReason.TTFT_DEADLINE, retry_after=2,
    )


async def _assembled_answer(
    request: Request, path: str, head: TunnelHttpResponseHead, body: Any,
    operation: str, accounting: RequestAccounting, deadline: float,
) -> bytes | Response:
    try:
        return await unless_client_disconnects(
            collect_engine_stream(body, operation, accounting, deadline), request.receive
        )
    except ClientDisconnected:
        accounting.rejected(RejectionReason.CLIENT_DISCONNECTED)
        return Response(status_code=499)
    except TimeoutError:
        accounting.rejected(RejectionReason.TTFT_DEADLINE)
        return _refusal(
            path, 503, "The engine stream timed out before a complete response arrived.",
            RejectionReason.TTFT_DEADLINE, retry_after=2,
        )
    except (RuntimeError, ValueError) as error:
        accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
        status = head.status_code if head.status_code >= 400 else 502
        return _refusal(path, status, str(error), RejectionReason.UPSTREAM_FAILURE)


async def _json_body(payload: bytes) -> AsyncIterator[bytes]:
    yield payload


async def _forward_long_request(
    request: Request,
    *,
    path: str,
    body: bytes,
    accounting: RequestAccounting,
    subject: str,
    buffered_operation: str | None = None,
    forward: Callable[[], Awaitable[tuple[SelectedReplica, TunnelHttpResponseHead, Any]]],
) -> Response:
    """Forward one request that may take minutes, keeping it alive and cancellable.

    Every forwarding path goes through here, so one set of rules holds for all of them:

    - A client that leaves before the response starts cancels the request on the
      inference node, whether it waited for a stream or a whole answer.
    - A streamed request whose engine answers within ``EARLY_COMMIT_SECONDS`` is passed
      through with the engine's own status and body -- a fast failure stays a failure a
      client can read. One still waiting then is a long prefill: the response commits
      with ``200`` and an SSE comment, keepalives follow until the first token, and a
      later failure travels inside the stream as an error event.
    - Every stream carries keepalive comments whenever the engine is silent, ends with an
      error event when the engine stalls, and carries the anti-buffering headers.
    - Past the first-token deadline (which grows with the prompt) a streamed request is
      abandoned: refused with 503 if nothing was committed yet, an in-stream error if it
      was.
    """
    stream = buffered_operation is None and _requests_a_stream(body)
    loop = asyncio.get_running_loop()
    first_data_deadline = loop.time() + first_token_deadline_seconds(len(body))
    forwarding = asyncio.ensure_future(forward())
    try:
        if not stream:
            if buffered_operation is None:
                result = await unless_client_disconnects(forwarding, request.receive)
                _record(accounting, result[0])
                return _streaming_response(result, accounting)
            async with asyncio.timeout_at(first_data_deadline):
                result = await unless_client_disconnects(forwarding, request.receive)
            selected, head, upstream = result
            _record(accounting, selected)
            if _is_event_stream(head):
                answer = await _assembled_answer(
                    request, path, head, upstream, buffered_operation, accounting, first_data_deadline
                )
                if isinstance(answer, Response):
                    return answer
                # Preserve engine metadata, except headers describing the original SSE body.
                headers = tuple(
                    (key, value) for key, value in head.headers
                    if key.lower() not in {
                        "content-type", "content-length", "content-encoding", "etag",
                        "content-md5", "digest", "x-accel-buffering",
                    }
                )
                json_head = TunnelHttpResponseHead(
                    status_code=head.status_code,
                    headers=(*headers, ("content-type", b"application/json")),
                )
                result = selected, json_head, _json_body(answer)
            return _streaming_response(result, accounting)
        if await wait_briefly(forwarding, request.receive, EARLY_COMMIT_SECONDS):
            result = forwarding.result()
            _record(accounting, result[0])
            return _kept_alive_stream_response(
                path, result, accounting, first_data_deadline=first_data_deadline
            )
    except TimeoutError as error:
        if buffered_operation is None:
            return _forward_failure(path, accounting, subject, error)
        return _stream_start_timeout(path, accounting)
    except ClientDisconnected:
        accounting.rejected(RejectionReason.CLIENT_DISCONNECTED)
        logger.info("The client of %s left before the response started; the request was cancelled", subject)
        return Response(status_code=499)
    except Exception as error:  # noqa: BLE001 -- classified with its complete reason below
        return _forward_failure(path, accounting, subject, error)

    # A long prefill: commit now, keep the connection warm, and answer inside the stream.
    async def committed() -> AsyncIterator[bytes]:
        yield STREAM_OPEN_COMMENT
        try:
            async with asyncio.timeout_at(first_data_deadline):
                async for keepalive in keepalives_until(forwarding):
                    yield keepalive
                result = forwarding.result()
        except TimeoutError:
            await cancel_and_wait(forwarding)
            _count_in_band(accounting, path, RejectionReason.TTFT_DEADLINE)
            yield stream_error_frame(
                path,
                f"The model produced no response within "
                f"{first_token_deadline_seconds(len(body)):.0f} seconds; the request was "
                "stopped. Retry, or shorten the prompt.",
                RejectionReason.TTFT_DEADLINE.error_code,
            )
            return
        except Exception as error:  # noqa: BLE001 -- carried whole into the stream's error event
            _count_in_band(accounting, path, RejectionReason.UPSTREAM_FAILURE)
            yield stream_error_frame(
                path,
                f"Inference request for {subject} failed ({type(error).__name__}): {error}",
                RejectionReason.UPSTREAM_FAILURE.error_code,
            )
            return
        finally:
            if not forwarding.done():
                await cancel_and_wait(forwarding)
        selected, response_head, response_body = result
        _record(accounting, selected)
        if response_head.status_code >= 400:
            # The engine refused after the response was committed: its status cannot be
            # sent any more, so its own words travel inside the stream.
            detail = await _drain_bounded(response_body)
            accounting.engine_refused_in_stream(response_head.status_code)
            logger.warning(
                "The engine answered a committed stream on %r with HTTP %d",
                path,
                response_head.status_code,
            )
            yield stream_error_frame(
                path,
                f"The inference engine answered HTTP {response_head.status_code}: "
                f"{_engine_error_detail(detail)}",
                RejectionReason.UPSTREAM_FAILURE.error_code,
            )
            return
        kept = KeptAliveStream(
            response_body,
            first_data_deadline=first_data_deadline,
            on_stall=lambda reason, answer_started: _stall_frame(
                accounting, path, reason, answer_started
            ),
        )
        async for frame in kept.frames():
            yield frame

    return _sse_response(committed(), accounting)


def _record(accounting: RequestAccounting, selected: SelectedReplica) -> None:
    route = selected.route
    accounting.record_replica(
        inference_service_id=route.inference_service_id,
        inference_service_replica_id=route.inference_service_replica_id,
        routing_model_id=routed_model_label(route.routing_model_id or None, matched_a_route=True),
        replica_selection=selected.replica_selection,
    )


def _count_in_band(accounting: RequestAccounting, path: str, reason: RejectionReason) -> None:
    """Count a request no replica answered, after its response was committed."""
    accounting.refused_in_stream(reason)
    logger.warning("A committed stream on %r failed in-band (%s)", path, reason.metrics_label)


def _stall_frame(
    accounting: RequestAccounting, path: str, reason: str, answer_started: bool
) -> bytes:
    """The error event of a silent engine: no first token in time is the first-token
    deadline, whether or not the engine sent its response head; silence after that is an
    answer that broke off."""
    if answer_started:
        accounting.answer_broke_off()
        logger.warning("A stream on %r broke off: %s", path, reason)
        code = RejectionReason.UPSTREAM_FAILURE.error_code
    else:
        _count_in_band(accounting, path, RejectionReason.TTFT_DEADLINE)
        code = RejectionReason.TTFT_DEADLINE.error_code
    return stream_error_frame(path, f"The stream was stopped: {reason}.", code)


async def _drain_bounded(response_body: AsyncIterator[bytes]) -> bytes:
    """An engine's error body, bounded; the iterator is always closed."""
    payload = bytearray()
    try:
        async for chunk in response_body:
            payload.extend(chunk)
            if len(payload) > MAX_TRANSLATED_RESPONSE_BYTES:
                break
    finally:
        close = getattr(response_body, "aclose", None)
        if close is not None:
            await close()
    return bytes(payload)


def _inference_request_failure(
    subject: str, error: Exception
) -> tuple[str, dict[str, str], dict[str, str]]:
    """The message, the involved object ids and the context of an inference request's
    error report.

    A request that reached a replica names it: the replica, its inference service and its
    inference node in the involved object ids, so the report is found under each of them
    and its timeline holds the replica's events; the route set revision the replica was
    routable in as context. A request that failed before a replica was chosen names what
    it asked for."""
    if isinstance(error, ReplicaRequestFailed):
        route = error.route
        message = (
            f"Inference request for {subject} failed on replica "
            f"{route.inference_service_replica_id} of inference service "
            f"{route.inference_service_id} on inference node {route.inference_node_id} "
            f"({type(error).__name__}): {error}"
        )
        return message, error.involved_object_ids(), error.routing_context()
    message = f"Inference request for {subject} failed ({type(error).__name__}): {error}"
    return message, {"subject": subject}, {}


#: The back-off hint of a 503 ``model_not_available``: nothing serving the model is
#: routable right now (a replica starting, the node's connection to the API gateway
#: coming back). A client that retries at once turns one such moment into thousands of
#: requests a second; the hint spaces them out while the cause clears.
MODEL_NOT_AVAILABLE_RETRY_AFTER_SECONDS = 5


def _forward_failure(
    path: str, accounting: RequestAccounting, subject: str, error: Exception
) -> Response:
    """The refusal for a forward that failed before any response was committed."""
    if isinstance(error, NoSuchGatewayRoute):
        accounting.rejected(RejectionReason.NO_SUCH_ROUTE)
        logger.info("No route for %s on %r: %s", subject, path, error)
        return _refusal(path, 404, str(error), RejectionReason.NO_SUCH_ROUTE)
    if isinstance(error, LookupError):
        # A deployed model with nothing routable right now (a name nobody deployed was
        # refused with a 404 before forwarding): 503, a retry can succeed.
        accounting.rejected(RejectionReason.MODEL_NOT_AVAILABLE)
        logger.info("No routable replica for %s requested on %r: %s", subject, path, error)
        return _refusal(path, 503, str(error), RejectionReason.MODEL_NOT_AVAILABLE, retry_after=MODEL_NOT_AVAILABLE_RETRY_AFTER_SECONDS)
    if isinstance(error, RequestSlotsExhausted):
        accounting.rejected(RejectionReason.CONCURRENCY_BUDGET)
        logger.warning("Refused a request for %s: %s", subject, error)
        return _refusal(
            path, 503, str(error), RejectionReason.CONCURRENCY_BUDGET, retry_after=2
        )
    accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
    message, involved_object_ids, context = _inference_request_failure(subject, error)
    error_report_id = report_failure(
        domain="inference-request",
        operation=f"POST {path}",
        message=message,
        exception=error,
        involved_object_ids=involved_object_ids,
        context=context,
    )
    return _refusal(
        path, 502, message, RejectionReason.UPSTREAM_FAILURE, error_report_id=error_report_id
    )


def _kept_alive_stream_response(
    path: str,
    result: tuple[SelectedReplica, TunnelHttpResponseHead, Any],
    accounting: RequestAccounting,
    *,
    first_data_deadline: float,
) -> StreamingResponse:
    """The engine answered inside the early-commit window: its own status, headers and
    body, plus keepalives and the anti-buffering headers when the answer is a stream."""
    selected, response_head, response_body = result
    if not _is_event_stream(response_head):
        return _streaming_response(result, accounting)
    kept = KeptAliveStream(
        response_body,
        first_data_deadline=first_data_deadline,
        on_stall=lambda reason, answer_started: _stall_frame(
                accounting, path, reason, answer_started
            ),
    )
    response = _streaming_response((selected, response_head, kept.frames()), accounting)
    response.raw_headers = [
        (name, value)
        for name, value in response.raw_headers
        if name.decode("latin-1").lower() not in {h for h, _v in STREAMING_RESPONSE_HEADERS}
    ] + [(name.encode("latin-1"), value.encode("latin-1")) for name, value in STREAMING_RESPONSE_HEADERS]
    return response


async def _request_body(request: Request) -> bytes:
    body = bytearray()
    async for chunk in request.stream():
        if len(body) + len(chunk) > MAX_PUBLIC_REQUEST_BYTES:
            raise RequestTooLarge(
                f"Inference request body exceeds the "
                f"{MAX_PUBLIC_REQUEST_BYTES}-byte API gateway limit"
            )
        body.extend(chunk)
    return bytes(body)


def _forwarded_headers(request: Request, *, internal_stream: bool = False) -> list[tuple[str, bytes]]:
    headers = [
        (name.decode("latin-1"), value)
        for name, value in request.headers.raw
        if name.lower() not in {b"host", b"content-length", b"connection"}
    ]
    return _stream_headers(headers) if internal_stream else headers





def _warn_on_unsupported_anthropic_version(request: Request) -> None:
    """Note a client asking for an Anthropic API version this gateway does not implement.

    A warning rather than a rejection: the version header is a *request*, and a client
    asking for a newer one still gets the 2023-06-01 behaviour, which is what this
    gateway implements. Silently ignoring it would leave an operator debugging a client
    whose "some features may not work" is invisible from here.
    """
    requested = request.headers.get("anthropic-version")
    if requested is not None and requested != SUPPORTED_ANTHROPIC_API_VERSION:
        logger.warning(
            "Client requested Anthropic API version %s; this API gateway implements %s. Some "
            "features may not work as expected. See: "
            "https://docs.anthropic.com/en/api/versioning",
            requested,
            SUPPORTED_ANTHROPIC_API_VERSION,
        )


def _translated_engine_headers(request: Request) -> list[tuple[str, bytes]]:
    """The headers a translated request forwards, which are not the client's own set.

    The body is rebuilt, so anything describing the client's body must go; and the
    Anthropic-specific headers describe a protocol the engine is about to be spared. The
    authorization the client presented is kept as presented -- the gateway has no engine
    credentials to substitute for it, and inventing a mapping here would be a second
    auth scheme nobody asked for.
    """
    return [
        (name, value)
        for name, value in _forwarded_headers(request)
        if name.lower() not in {"anthropic-version", "x-api-key"}
    ] + [("content-type", b"application/json")]


async def _drain_engine_response(response_body: AsyncIterator[bytes]) -> bytes:
    """Read one engine response to its end, bounded by the translated-response limit."""
    payload = bytearray()
    async for chunk in response_body:
        payload.extend(chunk)
        if len(payload) > MAX_TRANSLATED_RESPONSE_BYTES:
            raise ValueError(
                f"the engine response exceeded the {MAX_TRANSLATED_RESPONSE_BYTES}-byte "
                "translation limit"
            )
    return bytes(payload)


def _engine_error_detail(engine_body: bytes) -> str:
    """The reason an engine gave for rejecting a request, verbatim and bounded.

    Not parsed into structured sub-fields: for the engines' actual error shapes, parsing
    recovers almost nothing over the message itself and adds a second thing that can be
    buggy. The recognized message field is used when present; the raw body otherwise.
    """
    try:
        payload = parse_outside_json(engine_body)
    except InvalidJson:
        payload = None
    if isinstance(payload, dict):
        error = payload.get("error")
        if isinstance(error, dict) and isinstance(error.get("message"), str):
            return error["message"][:_ENGINE_DETAIL_CHARACTERS]
        if isinstance(payload.get("message"), str):
            return payload["message"][:_ENGINE_DETAIL_CHARACTERS]
    text = engine_body.decode("utf-8", errors="replace").strip()
    return text[:_ENGINE_DETAIL_CHARACTERS] or "<empty response body>"


def _sse_response(
    streamed: AsyncIterator[bytes], accounting: RequestAccounting
) -> StreamingResponse:
    """A streaming response with the headers that keep intermediaries from buffering it.

    A translated stream is synthesized here, so its transport headers are this gateway's
    to set: reverse proxies buffer unless told not to, and a buffered SSE stream is a
    stream that delivers nothing until the generation is over.
    """
    response = StreamingResponse(
        accounting.wrapped(streamed, 200, StreamingResponseUsageScan()),
        status_code=200,
        media_type="text/event-stream",
    )
    for name, value in STREAMING_RESPONSE_HEADERS:
        response.headers[name] = value
    return response


async def _anthropic_messages_response(
    request: Request,
    *,
    path: str,
    body: bytes,
    routing_model_id: str,
    accounting: RequestAccounting,
    internal_body: bytes | None = None,
) -> Response:
    """Handle one Messages API request: translate it, or forward it as the client wrote it.

    Returns the response either way -- a Messages request never falls through to the
    OpenAI-shaped forwarding below. The decision is made per request, against the route
    the request actually takes: the protocols a replica was advertised to speak.

    The request is translated before its replica is chosen: the replica is chosen by the
    Chat Completions body the translation produces (the endpoint picker reads that form),
    whichever way the request is then sent. The translation depends only on the request;
    what depends on the route is only whether the translated body or the client's own
    bytes are sent. Engine streaming can change the stream flag in either form. The prompt, and so the prefix the picker indexes, is the same
    in both forms.
    """
    _warn_on_unsupported_anthropic_version(request)
    # No authentication here: the caller already authenticated and built the accounting
    # this handler closes; a second check would be a second database roundtrip for the
    # same answer.
    # A name nothing serves is refused first, with the same 503 an OpenAI-shaped request
    # gets, and for the same reason -- the gateway's first job is routing, and a body
    # for a model it cannot route is not worth validating. A routable name with a body
    # that is not a Messages request gets the 400 below.
    unknown = registry.model_unknown_reason(routing_model_id)
    if unknown is not None:
        accounting.rejected(RejectionReason.NO_SUCH_ROUTE)
        return _refusal(path, 404, unknown, RejectionReason.NO_SUCH_ROUTE)
    unroutable = registry.model_not_routable_reason(routing_model_id)
    if unroutable is not None:
        accounting.rejected(RejectionReason.MODEL_NOT_AVAILABLE)
        logger.info(
            "No routable replica for model %r requested on %r: %s",
            routing_model_id,
            path,
            unroutable,
        )
        return _refusal(path, 503, unroutable, RejectionReason.MODEL_NOT_AVAILABLE, retry_after=MODEL_NOT_AVAILABLE_RETRY_AFTER_SECONDS)
    try:
        anthropic_request = AnthropicMessagesRequest.model_validate_json(body)
    except ValidationError as error:
        accounting.rejected(RejectionReason.INVALID_REQUEST)
        detail = "; ".join(
            f"{'.'.join(str(part) for part in item['loc'])}: {item['msg']}"
            for item in error.errors()[:3]
        )
        return _refusal(
            path,
            400,
            f"The request is not a valid Anthropic Messages API request ({detail}). "
            f"{len(error.errors())} field(s) failed validation",
            RejectionReason.INVALID_REQUEST,
        )
    openai_request = anthropic_request_to_openai(anthropic_request)
    request_payload = openai_request.model_dump(exclude_none=True)
    if internal_body is not None:
        request_payload["stream"] = True
    if anthropic_request.stream or internal_body is not None:
        # Ask the engine to report exact usage in the final chunk, so the Anthropic
        # message_delta carries real token counts instead of zeros.
        inject_stream_usage(request_payload)
    engine_body = json.dumps(request_payload).encode("utf-8")
    engine_headers = _translated_engine_headers(request)
    if internal_body is not None:
        engine_headers = _stream_headers(engine_headers)

    try:
        selected = await registry.select_routable_replica_of_model(
            routing_model_id,
            RoutingRequest(
                method="POST",
                path=TRANSLATED_ENGINE_PATH,
                headers=tuple(engine_headers),
                body=engine_body,
            ),
        )
    except LookupError as error:
        accounting.rejected(RejectionReason.MODEL_NOT_AVAILABLE)
        logger.info(
            "No routable replica for model %r requested on %r: %s",
            routing_model_id,
            path,
            error,
        )
        return _refusal(path, 503, str(error), RejectionReason.MODEL_NOT_AVAILABLE, retry_after=MODEL_NOT_AVAILABLE_RETRY_AFTER_SECONDS)
    except Exception as error:  # noqa: BLE001 -- unexpected: report_failure logs it whole and writes its report
        accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
        message = (
            f"Selecting a replica for model {routing_model_id!r} failed "
            f"({type(error).__name__}): {error}"
        )
        error_report_id = report_failure(
            domain="replica-selection",
            operation=f"POST {path}",
            message=message,
            exception=error,
            involved_object_ids={"routing_model_id": routing_model_id},
        )
        return _refusal(
            path, 502, message, RejectionReason.UPSTREAM_FAILURE, error_report_id=error_report_id
        )

    mode = _anthropic_request_translation_mode()
    anthropic_upstream = selected.route.upstream_of_family("API_PROTOCOL_ANTHROPIC")
    if mode == "auto" and anthropic_upstream is not None:
        # The selected endpoint speaks Messages. Keep the native protocol, including
        # when only the engine was asked to stream.
        async def forward_messages() -> tuple[SelectedReplica, TunnelHttpResponseHead, Any]:
            response_head, response_body = await registry.forward_selected(
                selected,
                method=request.method,
                path=path,
                headers=_forwarded_headers(request, internal_stream=internal_body is not None),
                body=internal_body or body,
                upstream=anthropic_upstream,
            )
            return selected, response_head, response_body

        return await _forward_long_request(
            request,
            path=path,
            body=body,
            accounting=accounting,
            subject=f"model {routing_model_id!r}",
            buffered_operation="messages" if internal_body is not None else None,
            forward=forward_messages,
        )

    return await _translated_anthropic_request(
        request,
        path=path,
        selected=selected,
        anthropic_request=anthropic_request,
        engine_headers=engine_headers,
        engine_body=engine_body,
        internal_stream=internal_body is not None,
        accounting=accounting,
    )


async def _translated_anthropic_request(
    request: Request,
    *,
    path: str,
    selected: SelectedReplica,
    anthropic_request: AnthropicMessagesRequest,
    engine_headers: list[tuple[str, bytes]],
    engine_body: bytes,
    internal_stream: bool,
    accounting: RequestAccounting,
) -> Response:
    """One Messages API request, answered by an engine that speaks Chat Completions.

    The engine's own rejection of the translated request is preserved verbatim -- status
    and body -- while the client-facing status stays 502: the gateway rewrote the request,
    so it cannot vouch that a 400 is the client's fault rather than its translation's, and
    an engine-side 401 forwarded as this gateway's 401 would be read as *this* plane's
    authentication failing.
    """
    deadline = asyncio.get_running_loop().time() + first_token_deadline_seconds(len(engine_body))
    try:
        async with asyncio.timeout_at(deadline if internal_stream else None):
            response_head, response_body = await unless_client_disconnects(
                registry.forward_selected(
                    selected,
                    method="POST",
                    path=TRANSLATED_ENGINE_PATH,
                    headers=engine_headers,
                    body=engine_body,
                    # The translated request is a Chat Completions request: the port that
                    # answers OpenAI.
                    upstream=selected.route.upstream_of_family("API_PROTOCOL_OPENAI"),
                ),
                request.receive,
            )
    except ClientDisconnected:
        accounting.rejected(RejectionReason.CLIENT_DISCONNECTED)
        return Response(status_code=499)
    except TimeoutError as error:
        if internal_stream:
            return _stream_start_timeout(path, accounting)
        return _forward_failure(path, accounting, f"model {anthropic_request.model!r}", error)
    except RequestSlotsExhausted as error:
        accounting.rejected(RejectionReason.CONCURRENCY_BUDGET)
        return _refusal(path, 503, str(error), RejectionReason.CONCURRENCY_BUDGET, retry_after=2)
    except Exception as error:  # noqa: BLE001 -- unexpected: report_failure logs it whole and writes its report
        accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
        message = (
            f"Forwarding the translated request for model {anthropic_request.model!r} "
            f"to replica {selected.route.inference_service_replica_id} of inference service "
            f"{selected.route.inference_service_id} on inference node "
            f"{selected.route.inference_node_id} failed ({type(error).__name__}): {error}"
        )
        involved_object_ids = {
            "routing_model_id": anthropic_request.model,
            "inference_node_id": selected.route.inference_node_id,
            "inference_service_id": selected.route.inference_service_id,
            "inference_service_replica_id": selected.route.inference_service_replica_id,
        }
        error_report_id = report_failure(
            domain="request-translation",
            operation=f"POST {path}",
            message=message,
            exception=error,
            involved_object_ids=involved_object_ids,
            context=(
                error.routing_context() if isinstance(error, ReplicaRequestFailed) else None
            ),
        )
        return _refusal(
            path, 502, message, RejectionReason.UPSTREAM_FAILURE, error_report_id=error_report_id
        )
    _record(accounting, selected)

    if response_head.status_code >= 400:
        try:
            engine_payload = await _drain_engine_response(response_body)
        except ValueError as error:
            accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
            return _refusal(path, 502, str(error), RejectionReason.UPSTREAM_FAILURE)
        accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
        return _refusal(
            path,
            502,
            f"The inference engine rejected the translated request with HTTP "
            f"{response_head.status_code}: {_engine_error_detail(engine_payload)}",
            RejectionReason.UPSTREAM_FAILURE,
        )

    if anthropic_request.stream:
        stream = AnthropicTranslatedStream(
            upstream_body=response_body,
            original_model=anthropic_request.model,
            first_event_deadline_seconds=first_token_deadline_seconds(len(engine_body)),
            chunk_idle_timeout_seconds=STREAM_CHUNK_IDLE_TIMEOUT_SECONDS,
            ping_interval_seconds=STREAM_KEEPALIVE_INTERVAL_SECONDS,
            on_in_band_failure=accounting.answer_broke_off,
        )
        try:
            first_frame = await unless_client_disconnects(stream.first_frame(), request.receive)
        except ClientDisconnected:
            accounting.rejected(RejectionReason.CLIENT_DISCONNECTED)
            return Response(status_code=499)
        except FirstEventDeadlineExceeded as error:
            # The response was never started, so this is still a refusal -- and the
            # upstream was dropped, which stops the engine generating for nobody.
            accounting.rejected(RejectionReason.TTFT_DEADLINE)
            return _refusal(
                path, 503, str(error), RejectionReason.TTFT_DEADLINE, retry_after=2
            )
        except (
            UpstreamFailedBeforeFirstEvent,
            UpstreamEndedBeforeFirstEvent,
        ) as error:
            accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
            return _refusal(path, 502, str(error), RejectionReason.UPSTREAM_FAILURE)

        async def frames() -> AsyncIterator[bytes]:
            yield first_frame
            async with aclosing(stream.frames()) as remaining:
                async for frame in remaining:
                    yield frame

        streamed = _sse_response(frames(), accounting)
        streamed.headers[REPLICA_ID_RESPONSE_HEADER] = selected.route.inference_service_replica_id
        return streamed

    if internal_stream and _is_event_stream(response_head):
        answer = await _assembled_answer(
            request, path, response_head, response_body, "chat_completions", accounting, deadline
        )
        if isinstance(answer, Response):
            return answer
        engine_payload = answer
    else:
        try:
            engine_payload = await _drain_engine_response(response_body)
        except ValueError as error:
            accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
            return _refusal(path, 502, str(error), RejectionReason.UPSTREAM_FAILURE)
    try:
        engine_response = OpenAiChatResponse.model_validate_json(engine_payload)
    except ValidationError as error:
        accounting.rejected(RejectionReason.UPSTREAM_FAILURE)
        return _refusal(
            path,
            502,
            f"The inference engine's answer could not be read as a Chat Completions "
            f"response ({len(error.errors())} field(s) failed validation): "
            f"{_engine_error_detail(engine_payload)}",
            RejectionReason.UPSTREAM_FAILURE,
        )
    response_payload = openai_response_to_anthropic(
        engine_response, anthropic_request.model
    ).model_dump(exclude_none=True)
    response_bytes = json.dumps(response_payload).encode("utf-8")

    # Send even a non-streaming response through accounting to close the in-flight
    # entry and count the request, bytes and tokens.
    # The accounting feeds the scan the bytes it delivers; feeding it here as well would
    # hand it two JSON documents in a row, which read as none.
    return StreamingResponse(
        accounting.wrapped(_json_body(response_bytes), 200, JsonBufferingUsageScan()),
        status_code=200,
        media_type="application/json",
        headers={REPLICA_ID_RESPONSE_HEADER: selected.route.inference_service_replica_id},
    )




async def _serve_inference_api_tunnel(
    application: FastAPI, security: PostgresInferenceApiTunnelSecurity
) -> aio.Server:
    """Bind and start the inference API tunnel: plaintext HTTP/2 gRPC, reached only
    through the control plane's inference node transport endpoint, which ends the
    inference node's encrypted connection, passes the tunnel's messages to this service
    with the certificate it verified, and carries each request back to the node."""
    # The complete transport policy, every value written down: see grpc_transport.py for
    # why no gRPC default is left to decide how this connection behaves.
    server = aio.server(options=inference_api_tunnel_server_options())
    pb_grpc.add_InferenceTunnelServiceServicer_to_server(
        InferenceTunnelService(
            registry, security, api_gateway_control_plane_node_id=CONTROL_PLANE_NODE_ID
        ),
        server,
    )
    address = f"{INFERENCE_TUNNEL_HOST}:{INFERENCE_TUNNEL_PORT}"
    bound_port = server.add_insecure_port(address)
    if bound_port == 0:
        raise RuntimeError(f"API gateway could not bind inference API tunnel at {address}")
    await server.start()
    application.state.inference_tunnel_server = server
    logger.info(
        "Serving the inference API tunnel on %s (plaintext HTTP/2 behind the inference node "
        "transport endpoint, inference node certificate forwarded by the endpoint required)",
        address,
    )
    return server


@asynccontextmanager
async def lifespan(application: FastAPI):
    # The inference node certificates the inference API tunnel authenticates against,
    # refreshed from the control plane's PostgreSQL once a second. A gateway that cannot read them cannot authenticate an inference node,
    # so it does not come up.
    if API_GATEWAY_DATABASE_URL is None:
        raise RuntimeError(
            "API_GATEWAY_DATABASE_URL is not set: the API gateway reads the API "
            "gateway keys and the inference node certificates from the "
            "control plane's PostgreSQL, and serves no inference node without them. Set "
            "it to the control plane's PostgreSQL (postgresql://<host>:<port>/<database>, "
            "no credentials), and provide the password of its database role in "
            "API_GATEWAY_DATABASE_PASSWORD_FILE."
        )
    try:
        database_url = api_gateway_database_url(
            API_GATEWAY_DATABASE_URL,
            await asyncio.to_thread(
                read_api_gateway_database_password, API_GATEWAY_DATABASE_PASSWORD_FILE
            ),
        )
    except ValueError as error:
        raise RuntimeError(f"The API gateway cannot reach its database: {error}") from error
    tunnel_security = PostgresInferenceApiTunnelSecurity(
        database_url=database_url, gateway_settings=gateway_settings
    )
    await tunnel_security.start()
    # Replica selection: every routable replica served at a loopback address, the llm-d
    # router's endpoint picker as a child process reading them, and the route table
    # asking it for each request (endpoint_picker.py). Started before the gateway
    # accepts any connection. A picker that does not start or stops is not a reason to
    # refuse requests: they are routed at random, counted and reported, while it is
    # started again.
    picker_process = EndpointPickerProcess(
        binary=picker_binary(), work_directory=picker_work_directory()
    )
    await picker_process.prepare()
    address_server = ReplicaAddressServer(
        registry=registry,
        book=registry.replica_addresses,
        endpoints_file=picker_process.endpoints_file,
    )
    addresses_ready = asyncio.Event()
    address_task = asyncio.create_task(
        address_server.run(addresses_ready), name="replica-addresses"
    )
    ready_wait = asyncio.ensure_future(addresses_ready.wait())
    await asyncio.wait({ready_wait, address_task}, return_when=asyncio.FIRST_COMPLETED)
    ready_wait.cancel()
    if address_task.done():
        # The first reconciliation failed: the endpoints file could not be written. Its
        # reason is the startup failure.
        address_task.result()
    picker_task = asyncio.create_task(picker_process.run(), name="llm-d-endpoint-picker")
    # Starting the picker can block the gateway's health check once a node is
    # connected. Wait for the first start attempt before opening the listener.
    # If the picker cannot start, report the failure and route at random.
    first_start = asyncio.ensure_future(picker_process.first_start_attempted())
    await asyncio.wait({first_start, picker_task}, return_when=asyncio.FIRST_COMPLETED)
    first_start.cancel()
    if picker_task.done():
        picker_task.result()
    # A tunnel listener that cannot bind fails startup with its reason: a gateway no
    # inference node can reach routes nothing.
    try:
        tunnel_server = await _serve_inference_api_tunnel(application, tunnel_security)
    except BaseException:
        for task in (picker_task, address_task):
            task.cancel()
        await asyncio.gather(picker_task, address_task, return_exceptions=True)
        await tunnel_security.aclose()
        raise

    # Error reports: kept in memory and handed to the control plane by their own task,
    # so the gateway never waits for the control plane to start or to serve.
    error_report_outbox = ErrorReportOutbox(
        control_plane_url=API_GATEWAY_CONTROL_PLANE_URL,
        control_plane_api_key=await asyncio.to_thread(
            read_control_plane_api_key, API_GATEWAY_CONTROL_PLANE_API_KEY_FILE
        ),
    )
    configure_error_reports(error_report_outbox, timeline=registry.route_changes.recent)
    error_report_task = asyncio.create_task(
        error_report_outbox.run(), name="api-gateway-error-reports"
    )
    if error_report_outbox.enabled:
        logger.info("Handing error reports to the control plane at %s", API_GATEWAY_CONTROL_PLANE_URL)
    else:
        logger.warning(
            "Error reports stay in this log: API_GATEWAY_CONTROL_PLANE_URL or "
            "API_GATEWAY_CONTROL_PLANE_API_KEY_FILE is not set or holds no key"
        )

    global api_key_auth
    api_key_auth = PostgresApiKeyTable(database_url=database_url)
    # A gateway that cannot ask its key database cannot authenticate anything, and
    # starting anyway would mean answering 501-shaped guesses on every request.
    await api_key_auth.start()
    logger.info(
        "Authenticating inference requests with the API gateway key table refreshed from %s "
        "every %.1f seconds",
        api_key_auth.host_for_logging,
        KEY_TABLE_REFRESH_INTERVAL_SECONDS,
    )

    if ALLOW_BROWSER_REQUESTS:
        logger.info(
            "Accepting browser requests from any origin; every request still requires "
            "an API gateway key"
        )
    else:
        logger.info(
            "API_GATEWAY_ALLOW_BROWSER_REQUESTS is false: browser (cross-origin) requests "
            "are not accepted; this gateway serves non-browser clients only"
        )

    sparkline_publisher: SparklinePublisher | None = None
    sparkline_task: asyncio.Task[None] | None = None
    if REDIS_URL is not None:
        sparkline_publisher = SparklinePublisher(
            recorder=gateway_metrics.sparklines,
            redis_url=REDIS_URL,
            instance_id=API_GATEWAY_INSTANCE_ID,
        )
        sparkline_task = asyncio.create_task(
            sparkline_publisher.run(), name="api-gateway-sparklines"
        )
        logger.info(
            "Appending the live traffic window to the Redis stream %s every %d seconds as %s",
            sparkline_publisher.window_key,
            gateway_metrics.sparklines.bucket_seconds,
            API_GATEWAY_INSTANCE_ID or "an instance id generated at startup",
        )
    else:
        logger.warning(
            "REDIS_URL is not set: the live traffic window is not published. VictoriaMetrics "
            "still holds the durable record; set REDIS_URL to give the APIs page live charts."
        )

    pusher: VictoriaMetricsPusher | None = None
    push_task: asyncio.Task[None] | None = None
    if VICTORIA_METRICS_IMPORT_URL is not None:
        pusher = VictoriaMetricsPusher(
            metrics=gateway_metrics,
            import_url=VICTORIA_METRICS_IMPORT_URL,
            interval_seconds=METRICS_PUSH_INTERVAL_SECONDS,
        )
        registry.apply_metrics_snapshot()
        push_task = asyncio.create_task(
            pusher.run(ticker=registry.apply_metrics_snapshot),
            name="victoria-metrics-push",
        )
        logger.info(
            "Pushing gateway metrics to %s every %s seconds",
            VICTORIA_METRICS_IMPORT_URL,
            METRICS_PUSH_INTERVAL_SECONDS,
        )

    # What the llm-d router expects and finds in the replicas' prefix caches, from its own
    # metrics on loopback.
    router_metrics_reader = LlmDRouterMetricsReader(metrics=gateway_metrics)
    router_metrics_task = asyncio.create_task(
        router_metrics_reader.run(), name="llm-d-router-metrics"
    )

    picker = EndpointPicker(book=registry.replica_addresses, process=picker_process)
    registry.route_replicas_with(picker)
    logger.info(
        "Choosing each request's replica with the llm-d router's endpoint picker (%s), "
        "replicas at loopback addresses listed in %s",
        picker_binary(),
        picker_process.endpoints_file,
    )
    try:
        yield
    finally:
        registry.route_replicas_with(None)
        await picker.aclose()
        for task in (picker_task, address_task):
            task.cancel()
        for task in (picker_task, address_task):
            await stop_background_task(task)
        await stop_background_task(router_metrics_task)
        await router_metrics_reader.aclose()
        if sparkline_task is not None and sparkline_publisher is not None:
            await stop_background_task(sparkline_task)
            await sparkline_publisher.aclose()
        if api_key_auth is not None:
            await api_key_auth.aclose()
            api_key_auth = None
        if push_task is not None and pusher is not None:
            await stop_background_task(push_task)
            await pusher.aclose()
        registry.shutting_down = True
        # In-flight requests already finished before the lifespan's shutdown ran (the
        # ASGI server drains its connections first, for up to SHUTDOWN_GRACE_SECONDS);
        # the grace here covers the tunnel's own last messages.
        await tunnel_server.stop(grace=5)
        await tunnel_security.aclose()
        await registry.aclose()
        # Last: a failure of the shutdown above is still reported if the control plane
        # answers in time; what is still waiting is named in the log.
        await stop_background_task(error_report_task)
        for waiting_id in error_report_outbox.waiting_ids():
            logger.error(
                "Error report %s did not reach the control plane before the API gateway "
                "stopped; its failure is in this log above",
                waiting_id,
            )
        configure_error_reports(None)
        await error_report_outbox.aclose()


app = FastAPI(title="onprem.ai API gateway", lifespan=lifespan)


if ALLOW_BROWSER_REQUESTS:
    # Wildcard CORS for a cookieless, key-authenticated API: the browser is told it
    # may call, and the key check decides every real request, exactly as it does for
    # curl. allow_credentials is the one line that must never become true -- wildcard
    # origins are only safe on an API that never carries cookies, and this one must
    # stay that way. The middleware is the outermost layer, so a CORS preflight
    # OPTIONS -- which by protocol carries no key -- is answered here, before the
    # key gate, instead of dying as the 401 that once broke the playground.
    app.add_middleware(
        CORSMiddleware,
        allow_origins=["*"],
        allow_methods=["*"],
        allow_headers=["*"],
        # A browser client reads which replica answered, like any other client.
        expose_headers=[REPLICA_ID_RESPONSE_HEADER],
        allow_credentials=False,
        max_age=86400,
    )


#: The first path segments of this gateway's own routes: never a model's name here.
GATEWAY_OWN_PATH_SEGMENTS = frozenset({"v1", "_debug", "healthz"})


def _no_such_path_message(path: str) -> str:
    """The answer to a path this API gateway has no route for, saying it is the
    gateway's answer and not an inference engine's."""
    return (
        f"The API gateway has no route for {path}: no deployed model answers it, and it "
        "is not one of the gateway's own paths (/v1/..., /_debug/services/<inference "
        "service id>/<container>/<port>/..., /_debug/replicas/<replica id>/<container>/"
        "<port>/...). This answer comes from the API gateway, not from an inference engine."
    )


@app.exception_handler(StarletteHTTPException)
async def no_such_route(request: Request, error: StarletteHTTPException) -> Response:
    """A path or method no route of this gateway matches: a 404 (or the router's 405)
    in the client's error shape, naming the gateway. A refusal of the request, not a
    failure: no error report."""
    if error.status_code not in (404, 405):
        return await http_exception_handler(request, error)
    gateway_metrics.rejection(reason=RejectionReason.NO_SUCH_ROUTE, operation="unrouted")
    if error.status_code == 405:
        message = (
            f"The API gateway has no {request.method} route for {request.url.path}. This "
            "answer comes from the API gateway, not from an inference engine."
        )
    else:
        message = _no_such_path_message(request.url.path)
    return _refusal(request.url.path, error.status_code, message, RejectionReason.NO_SUCH_ROUTE)


@app.exception_handler(Exception)
async def unexpected_failure(request: Request, error: Exception) -> JSONResponse:
    """Any exception no route classified: one error report, and an answer naming it.

    The routes answer every failure they expect themselves; reaching here is a defect."""
    error_report_id = report_failure(
        domain="api-gateway-request",
        operation=f"{request.method} {request.url.path}",
        message=f"The API gateway failed handling {request.method} {request.url.path!r} "
        f"({type(error).__name__}): {error}",
        exception=error,
    )
    return _refusal(
        request.url.path,
        500,
        f"The API gateway failed handling the request ({type(error).__name__}): {error}",
        RejectionReason.UPSTREAM_FAILURE,
        error_report_id=error_report_id,
    )


@app.get("/healthz")
async def health() -> dict[str, str]:
    """Liveness of the HTTP API."""
    return {"status": "ok"}


@app.post("/v1/{operation_path:path}")
async def route_request_by_model_name(operation_path: str, request: Request) -> StreamingResponse:
    """Forward one inference API request to a replica serving the model it asks for.

    The model name is in the body, which is why this is a POST handler and why the gateway
    reads a field before forwarding anything: a name in a header or a path segment would be a
    second routing scheme the OpenAI and Anthropic clients do not speak. Several inference
    services may serve one name, and the request goes to any routable replica of any of them.

    The engine sees the model name the client sent. Paths that are
    not under `/v1` (an engine's own unversioned endpoints, for example) are reachable
    through the model's passthrough path prefix, or the debug paths, which forward any path
    unchanged.

    `/v1/messages` is the exception: an Anthropic Messages request aimed at an engine that
    speaks Chat Completions is translated -- request, response, and streaming events -- by
    :func:`_anthropic_messages_response`, which decides against the protocols the selected
    route advertises. A replica that speaks the Messages API itself gets the client's bytes
    unchanged unless engine streaming was requested for a non-streaming client.
    """
    path = f"/v1/{operation_path}" + (f"?{request.url.query}" if request.url.query else "")
    operation = operation_label(path)
    api = "anthropic" if path.split("?", 1)[0].startswith("/v1/messages") else "openai"
    started_at = time.perf_counter()
    authentication, api_gateway_key_name = await _authentication_refusal(request, path=path)
    if authentication is not None:
        return authentication
    try:
        body = await _request_body(request)
    except RequestTooLarge as error:
        gateway_metrics.rejection(
            reason=RejectionReason.REQUEST_TOO_LARGE,
            operation=operation,
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(path, 413, str(error), RejectionReason.REQUEST_TOO_LARGE)

    accounting = RequestAccounting(
        metrics=gateway_metrics,
        operation=operation,
        api=api,
        request_bytes=len(body),
        started_at=started_at,
        api_gateway_key_name=api_gateway_key_name,
    )
    try:
        routing_model_id, payload = _requested_model_name(body, path=path)
    except ModelNameUnavailable as error:
        accounting.rejected(RejectionReason.INVALID_REQUEST)
        return _refusal(path, 400, str(error), RejectionReason.INVALID_REQUEST)
    internal_body = (
        engine_stream_body(payload, operation)
        if gateway_settings.stream_for_non_streaming_clients and request.method == "POST"
        else None
    )
    if payload.get("stream") is True:
        # Ask the engine to report exact usage in the final stream chunk, so the token
        # counts are the engine's own numbers. The client's other stream options are
        # kept; a client that already asked for usage gets what it asked for either way.
        # The one visible difference for a client that did not ask: one extra final
        # chunk carrying the usage -- the price of counting every request exactly.
        stream_options = payload.get("stream_options")
        if not isinstance(stream_options, dict):
            stream_options = {}
            payload["stream_options"] = stream_options
        if stream_options.get("include_usage") is not True:
            stream_options["include_usage"] = True
            body = json.dumps(payload).encode("utf-8")

    unknown = registry.model_unknown_reason(routing_model_id)
    if unknown is not None:
        # Nobody deployed a model with this name: the gateway has no route for it (404),
        # unlike a deployed model with no replica ready right now (503, retry).
        accounting.rejected(RejectionReason.NO_SUCH_ROUTE)
        return _refusal(path, 404, unknown, RejectionReason.NO_SUCH_ROUTE)
    if registry.is_known_model_name(routing_model_id):
        accounting.record_routing_model(routing_model_id)

    if path.split("?", 1)[0] == "/v1/messages":
        # The Messages API is the one protocol the gateway may have to translate, because
        # engines in this fleet speak Chat Completions; every other path is forwarded as
        # the client wrote it, by the passthrough flow below.
        return await _anthropic_messages_response(
            request,
            path=path,
            body=body,
            routing_model_id=routing_model_id,
            accounting=accounting,
            internal_body=internal_body,
        )

    return await _forward_long_request(
        request,
        path=path,
        body=body,
        accounting=accounting,
        subject=f"model {routing_model_id!r}",
        buffered_operation=operation if internal_body is not None else None,
        forward=lambda: registry.request_for_routing_model_id(
            routing_model_id=routing_model_id,
            method=request.method,
            path=path,
            headers=_forwarded_headers(request, internal_stream=internal_body is not None),
            body=internal_body or body,
            api_protocol="API_PROTOCOL_ANTHROPIC" if api == "anthropic" else "API_PROTOCOL_OPENAI",
        ),
    )


@app.get("/v1/models")
async def list_routable_models(request: Request) -> dict[str, Any]:
    """The model names this gateway can currently route, which is not a replica's own list.

    Answering here rather than forwarding to a replica keeps the list honest about the gateway:
    a replica can report models it serves that are not routable through this gateway, and a
    name served by several services would otherwise be reported several times.

    Authenticated, like every inference path: the model names a deployment serves are not
    public information, and this list is exactly that.
    """
    authentication, _principal = await _authentication_refusal(request, path="/v1/models")
    if authentication is not None:
        return authentication
    return {
        "object": "list",
        "data": [
            {
                "id": routing_model_id,
                "object": "model",
                "owned_by": "onprem-ai",
            }
            for routing_model_id in registry.advertised_routing_model_ids()
        ],
    }



#: The first path segment of the debug paths: under it, a request names the inference
#: service or the replica, the container and the port it goes to. A model's passthrough path prefix
#: never starts with it (the deploy profile checker refuses one that does).
DEBUG_PATH_SEGMENT = "_debug"


@app.api_route(
    "/_debug/services/{inference_service_id}/{container}/{port}/{inference_path:path}",
    methods=["GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"],
)
async def route_debug_request_to_service(
    inference_service_id: str,
    container: str,
    port: str,
    inference_path: str,
    request: Request,
) -> StreamingResponse:
    """Forward one request to one container port of one inference service, by its id.

    For debugging, and for a model deployed without a model name: the method, headers,
    body and response pass through, and whatever path follows the port is what the
    container receives. This gateway chooses the replica among the service's routable
    ones, as for every other request; the response names it
    (``X-Onprem-Ai-Inference-Service-Replica-Id``). To reach one replica exactly, use
    ``/_debug/replicas/``. The ids come from GET /api/v1/inference-services/list.
    """
    return await _debug_request(
        request,
        path=f"/_debug/services/{inference_service_id}/{container}/{port}/{inference_path}",
        subject=f"inference service {inference_service_id!r}",
        container=container,
        port=port,
        inference_path=inference_path,
        forward=lambda upstream, path, body: registry.request_for_inference_service(
            inference_service_id=inference_service_id,
            upstream=upstream,
            method=request.method,
            path=path,
            headers=_forwarded_headers(request),
            body=body,
        ),
    )


@app.api_route(
    "/_debug/replicas/{inference_service_replica_id}/{container}/{port}/{inference_path:path}",
    methods=["GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"],
)
async def route_debug_request_to_replica(
    inference_service_replica_id: str,
    container: str,
    port: str,
    inference_path: str,
    request: Request,
) -> StreamingResponse:
    """Forward one request to one container port of one replica, by its id, with no
    choice of replica: what a debugging operator sends to look at exactly one replica.
    Refused with the reason when the replica is not routable through this gateway."""
    return await _debug_request(
        request,
        path=(
            f"/_debug/replicas/{inference_service_replica_id}/{container}/{port}/"
            f"{inference_path}"
        ),
        subject=f"inference service replica {inference_service_replica_id!r}",
        container=container,
        port=port,
        inference_path=inference_path,
        forward=lambda upstream, path, body: registry.request_for_inference_service_replica(
            inference_service_replica_id=inference_service_replica_id,
            upstream=upstream,
            method=request.method,
            path=path,
            headers=_forwarded_headers(request),
            body=body,
        ),
    )


async def _debug_request(
    request: Request,
    *,
    path: str,
    subject: str,
    container: str,
    port: str,
    inference_path: str,
    forward: Callable[
        [GatewayUpstream, str, bytes],
        Awaitable[tuple[SelectedReplica, TunnelHttpResponseHead, AsyncIterator[bytes]]],
    ],
) -> Response:
    """One debug path request: authenticated like every other path (they reach the same
    engines), the container and port checked, the rest forwarded unchanged."""
    authentication, api_gateway_key_name = await _authentication_refusal(request, path=path)
    if authentication is not None:
        return authentication
    # One fixed operation label: the remaining path is client-controlled and unbounded.
    operation = "debug"
    if not (port.isdigit() and port[0] != "0" and 1 <= int(port) <= 65535):
        gateway_metrics.rejection(
            reason=RejectionReason.INVALID_REQUEST,
            operation=operation,
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(
            path,
            400,
            f"{port!r} is not a port number between 1 and 65535; a debug path is "
            "/_debug/services/<inference service id>/<container>/<port>/<path> or "
            "/_debug/replicas/<replica id>/<container>/<port>/<path>",
            RejectionReason.INVALID_REQUEST,
        )
    started_at = time.perf_counter()
    try:
        body = await _request_body(request)
    except RequestTooLarge as error:
        gateway_metrics.rejection(
            reason=RejectionReason.REQUEST_TOO_LARGE,
            operation=operation,
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(path, 413, str(error), RejectionReason.REQUEST_TOO_LARGE)
    accounting = RequestAccounting(
        metrics=gateway_metrics,
        operation=operation,
        api="generic",
        request_bytes=len(body),
        started_at=started_at,
        api_gateway_key_name=api_gateway_key_name,
    )
    engine_path = f"/{inference_path}" + (f"?{request.url.query}" if request.url.query else "")
    upstream = GatewayUpstream(container=container, port=int(port))
    return await _forward_long_request(
        request,
        path=path,
        body=body,
        accounting=accounting,
        subject=subject,
        forward=lambda: forward(upstream, engine_path, body),
    )


@app.api_route(
    "/{routing_model_id}/{passthrough_path:path}",
    methods=["GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"],
)
async def route_by_model_path_prefix(
    routing_model_id: str, passthrough_path: str, request: Request
) -> StreamingResponse:
    """Forward one request to a replica by the model name at the head of the path.

    This is the ingress for APIs a request body cannot describe: multipart uploads,
    binary payloads, custom JSON -- anything that cannot carry a ``model`` field for the
    body-routed paths. The first path segment is the model's routing label and everything
    after it is the engine's own path. Only the opt-in engine streaming setting rewrites
    a generation request here.

    The model name is the path prefix, by the one-name rule: the same label a client
    sends as ``model`` on `/v1/chat/completions` is the prefix here, and a service is
    reachable both ways. There is no separate prefix to configure and no second name to
    drift from the first.

    Every HTTP method is forwarded, because the APIs behind this ingress are the
    engine's own and this gateway does not know their shapes. The prefix is always
    stripped, because the routing label is the prefix and there is nothing else it could
    be.

    A name that collides with this gateway's own first path segments -- ``v1``,
    ``_debug`` and ``healthz`` -- is matched by the earlier routes, so a model deployed
    under one of those names is reachable by the body-routed ``/v1`` paths and by the
    debug paths, but not by this path prefix (the deploy profile checker refuses a
    passthrough path_prefix under them).
    """
    path = f"/{routing_model_id}/{passthrough_path}" + (
        f"?{request.url.query}" if request.url.query else ""
    )
    # A declared passthrough path prefix (the profile's `path_prefix`, the routing model
    # id filled in) decides the model and the engine path, by the longest whole-segment
    # match; without one, the first segment is the model's name and the rest is
    # forwarded unchanged.
    declared = registry.match_gateway_path(f"/{routing_model_id}/{passthrough_path}")
    if declared is not None:
        routing_model_id = declared[0]
    authentication, api_gateway_key_name = await _authentication_refusal(request, path=path)
    if authentication is not None:
        return authentication
    # A fixed operation label, like the service-id ingress: the remaining path is
    # client-controlled and unbounded, so it cannot be an operation label. The per-model
    # attribution belongs to the routing_model_id label the accounting already carries.
    operation = "passthrough_route"
    started_at = time.perf_counter()
    # A name nothing serves is refused before the body is read, as before: the body of a
    # request that cannot be routed is not worth buffering.
    if declared is None and routing_model_id in GATEWAY_OWN_PATH_SEGMENTS:
        # The gateway's own first segment with a method or a shape none of its routes
        # takes (GET /v1/chat/completions): the gateway has no such route.
        gateway_metrics.rejection(
            reason=RejectionReason.NO_SUCH_ROUTE,
            operation="unrouted",
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(
            path,
            404,
            f"The API gateway has no {request.method} route for {request.url.path}. This "
            "answer comes from the API gateway, not from an inference engine.",
            RejectionReason.NO_SUCH_ROUTE,
        )
    if declared is None and registry.model_unknown_reason(routing_model_id) is not None:
        # No declared path matches and no deployed model has this first segment as its
        # name: this gateway has no route for the path at all.
        gateway_metrics.rejection(
            reason=RejectionReason.NO_SUCH_ROUTE,
            operation=operation,
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(
            path, 404, _no_such_path_message(request.url.path), RejectionReason.NO_SUCH_ROUTE
        )
    known_model = registry.is_known_model_name(routing_model_id)
    model_label = routed_model_label(routing_model_id, matched_a_route=known_model)
    unroutable = registry.model_not_routable_reason(routing_model_id)
    if unroutable is not None:
        gateway_metrics.rejection(
            reason=RejectionReason.MODEL_NOT_AVAILABLE,
            operation=operation,
            routing_model_id=model_label,
            api_gateway_key_name=api_gateway_key_name,
        )
        logger.info(
            "No routable replica for path prefix %r requested on %r: %s",
            routing_model_id,
            path,
            unroutable,
        )
        return _refusal(path, 503, unroutable, RejectionReason.MODEL_NOT_AVAILABLE, retry_after=MODEL_NOT_AVAILABLE_RETRY_AFTER_SECONDS)
    try:
        body = await _request_body(request)
    except RequestTooLarge as error:
        gateway_metrics.rejection(
            reason=RejectionReason.REQUEST_TOO_LARGE,
            operation=operation,
            routing_model_id=model_label,
            api_gateway_key_name=api_gateway_key_name,
        )
        return _refusal(path, 413, str(error), RejectionReason.REQUEST_TOO_LARGE)
    # The prefix is stripped and the remainder is the engine's path: "/{prefix}" alone
    # forwards "/", and "/{prefix}/v1/audio" forwards "/v1/audio". A remainder the
    # endpoint picker reads (an OpenAI completions path) is routed by it like the same
    # request on the body-routed paths.
    engine_path = (declared[1].engine_path if declared is not None else f"/{passthrough_path}") + (
        f"?{request.url.query}" if request.url.query else ""
    )
    accounting = RequestAccounting(
        metrics=gateway_metrics,
        operation=operation,
        engine_operation=operation_label(engine_path),
        api="generic",
        request_bytes=len(body),
        started_at=started_at,
        api_gateway_key_name=api_gateway_key_name,
    )
    accounting.record_routing_model(model_label)
    matched_prefix = declared[1].path_prefix if declared is not None else None

    def upstream_of(route: GatewayRoute) -> GatewayUpstream | None:
        # Each replica advertised its own port for the matched path; a request routed by
        # the first segment alone goes to the replica's main API.
        for path_prefix, _upstream_path_prefix, upstream in route.gateway_path_prefixes:
            if path_prefix == matched_prefix:
                return upstream
        # Routed by the first segment alone (no declared path matched): the replica's
        # main API.
        return route.main_upstream() if matched_prefix is None else None

    internal_body = None
    operation_on_engine = operation_label(engine_path)
    if (gateway_settings.stream_for_non_streaming_clients and request.method == "POST"
            and operation_on_engine in ("chat_completions", "completions", "messages")):
        try:
            payload = parse_outside_json(body)
        except InvalidJson:
            payload = None  # Passthrough requests may carry arbitrary bytes.
        if isinstance(payload, dict):
            internal_body = engine_stream_body(payload, operation_on_engine)

    return await _forward_long_request(
        request,
        path=path,
        body=body,
        accounting=accounting,
        subject=f"model {routing_model_id!r}",
        buffered_operation=operation_on_engine if internal_body is not None else None,
        forward=lambda: registry.request_for_routing_model_id(
            routing_model_id=routing_model_id,
            method=request.method,
            path=engine_path,
            headers=_forwarded_headers(request, internal_stream=internal_body is not None),
            body=internal_body or body,
            upstream_of=upstream_of,
        ),
    )
