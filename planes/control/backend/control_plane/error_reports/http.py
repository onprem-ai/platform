"""Where a control-plane failure meets the operator (docs/architecture/error-reports.md, "Operator surfaces").

Three pieces: a pure-ASGI middleware that buffers the request body so a handler that
already consumed it can still be captured, the exception handlers that turn every
failure into its answer, and the API access ring entry every request leaves behind.

Which traces a failure leaves -- an error report, an audit event, a log line, a count in
the refused-request series -- is the error trace policy's decision
(``docs/architecture/error-trace-policy.md``, ``control_plane.error_reports.
request_traces``), taken from the request's caller, authentication, status and path.
Every failure goes through it: a route's own refusal (400, 401, 403, 404, 409 including
an ``ExpectedWaitRefusal``, 422), a request body that does not validate (FastAPI's
422), the router's 404 and 405, and every 5xx. This module only gives each failure its
own report shape and its own answer:

- a refusal below 500 keeps its body exactly as the route wrote it, and gains
  ``error_report_id`` when a report was written;
- a call under ``/api/`` that reached no route at all (the router's bare 404 or 405)
  answers with the ``ErrorReportResponse`` body naming the command the control plane
  does not have;
- a 5xx answers with the ``ErrorReportResponse`` body.

A report written for any of them carries its id in the body; a failure the policy wrote
no report for carries none, never an invented one.
"""

import json
import logging
import re
import time
from datetime import UTC, datetime

from starlette.datastructures import QueryParams
from fastapi import FastAPI, status
from fastapi.exception_handlers import (
    http_exception_handler,
    request_validation_exception_handler,
)
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from starlette.exceptions import HTTPException as StarletteHTTPException
from starlette.requests import Request
from starlette.responses import Response
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from control_plane.build_version import UNREPORTED_BUILD_VERSION, installed_build_version
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    OPERATOR_COMMAND_REFUSED_CODE,
    REQUEST_REFUSED_CODE_PREFIX,
    UNEXPECTED_EXCEPTION_CODE,
    ErrorReportResponse,
    RequestCapture,
    new_error_report_id,
    redacted_error_message,
)
from control_plane.error_reports.request_traces import trace_failed_request
from control_plane.error_reports.rings import ApiAccessRing
from control_plane.error_reports.seed import (
    configured_api_access_ring,
    record_error_report,
    render_stack_frames,
)
from control_plane.redaction import REDACTED, redact_headers, redact_mapping, redact_text
from control_plane.request_identity import current_mcp_tool_call, source_address_of
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

REQUEST_BODY_MAXIMUM_BYTES = 1 << 20
BODY_STATE_KEY = "error_report_request_body"
BODY_TRUNCATED_STATE_KEY = "error_report_request_body_truncated"
STARTED_AT_STATE_KEY = "error_report_started_at"
# The involved-object key a refusal adds: the ids its sentence names, which are the
# replicas and inference services the operator has to deal with before the command they
# tried will go through.
REFUSAL_OBJECT_IDS_KEY = "object_ids_named_in_the_refusal"
# Enough to name every replica of a large inference service and stop well short of a
# sentence that is nothing but ids.
REFUSAL_OBJECT_IDS_MAXIMUM = 20
_UUID_IN_TEXT = re.compile(
    r"\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b"
)
# Body fields that name a platform object, so a report says what it was about.
INVOLVED_BODY_KEYS = (
    "inference_node_id",
    "deploy_profile_path",
    "inference_service_id",
    "inference_service_replica_id",
    "model_weight_directory",
    "env_file_id",
    "env_file_version_id",
)
# The env file commands' bodies carry an env file's text, a secret no free-text rule can
# recognise: ``KEY=value`` is what every line of it looks like. The field is replaced
# before the body is captured, and a body that does not parse is not captured at all.
_ENV_FILE_COMMANDS_PATH_PREFIX = "/api/v1/env-files/"
_ENV_FILE_TEXT_BODY_KEY = "env_file_text"
# The alert notification secrets are dotenv text too, and the configuration's own fields
# may hold a secret an operator wrote into it by hand: both are replaced the same way.
_SECRET_TEXT_BODY_KEYS_BY_PATH_PREFIX = {
    _ENV_FILE_COMMANDS_PATH_PREFIX: (_ENV_FILE_TEXT_BODY_KEY,),
    # The key of an endpoint outside this deployment, sent to have it tested: often
    # shorter than the free-text rule's 32 characters.
    "/api/v1/inference-services/capability-tests/": ("endpoint_api_key",),
    "/api/v1/alert-notifications/": (
        "alertmanager_dotenv",
        "alertmanager_config",
        "alertmanager_templates",
    ),
    # Allowing an agent access: the person's password, which is short, and the link's
    # ticket and digest, which are in the link's fragment so that no server logs them.
    "/api/v1/control-plane/api-keys/create": (
        "password",
        "agent_access_ticket",
        "agent_key_half_digest",
    ),
}


class RequestBodyCaptureMiddleware:
    """Buffers up to 1 MiB of each request body and records the API access ring entry.

    Pure ASGI rather than ``BaseHTTPMiddleware`` so the body is buffered without a second
    task and a second queue in front of every request.
    """

    def __init__(self, app: ASGIApp, api_access_ring: ApiAccessRing) -> None:
        self._app = app
        self._api_access_ring = api_access_ring

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self._app(scope, receive, send)
            return
        state = scope.setdefault("state", {})
        # One buffer per request, extended in place and never rebuilt: a 3 MiB upload
        # arrives in dozens of chunks, and copying the whole buffer on each one is
        # quadratic work for a request that will most likely succeed. ``capture_of``
        # materialises the bytes once, only for a request that actually failed.
        buffered = bytearray()
        started_at = time.monotonic()
        state[BODY_STATE_KEY] = buffered
        state[BODY_TRUNCATED_STATE_KEY] = False
        state[STARTED_AT_STATE_KEY] = started_at

        async def buffering_receive() -> Message:
            message = await receive()
            if message["type"] == "http.request":
                chunk = message.get("body", b"")
                room = REQUEST_BODY_MAXIMUM_BYTES - len(buffered)
                if len(chunk) > room:
                    state[BODY_TRUNCATED_STATE_KEY] = True
                if room > 0:
                    buffered.extend(chunk[:room])
            return message

        async def recording_send(message: Message) -> None:
            # A failed call never reaches here with its real status: the exception passes
            # this middleware on its way out and the handler records that entry itself.
            if message["type"] == "http.response.start" and message["status"] < 500:
                _record_access(
                    self._api_access_ring,
                    scope,
                    status_code=message["status"],
                    started_at=started_at,
                )
            await send(message)

        await self._app(scope, buffering_receive, recording_send)


def _record_access(
    fallback_ring: ApiAccessRing | None,
    scope: Scope,
    *,
    status_code: int,
    started_at: float | None,
) -> None:
    """One line of the timeline. Never raises: a missed line must not become a failure."""
    ring = configured_api_access_ring() or fallback_ring
    if ring is None:
        return
    try:
        session = scope.get("session") or {}
        ring.record(
            occurred_at=datetime.now(UTC),
            method=scope.get("method", ""),
            route_template=_route_template(scope),
            status_code=status_code,
            duration_milliseconds=(
                (time.monotonic() - started_at) * 1000 if started_at is not None else 0.0
            ),
            user_id=session.get("user_id"),
        )
    except Exception as exc:
        log_expected_exception(
            "Could not record an API access entry for %s %s (%s): %s; the request is "
            "unaffected and only the error report timeline loses this line",
            scope.get("method", ""),
            scope.get("path", ""),
            type(exc).__name__,
            exc,
        )


def _route_template(scope: Scope) -> str:
    """The route's template, so ``/api/v1/x/{id}`` groups instead of one row per id.

    ``path_format`` is the template with the converters removed -- ``{revision}``, not
    ``{revision:int}`` -- which is the form an operator reads and the form two failures on
    one endpoint must share. A request that matched no route has no template; its concrete
    path is the honest answer there.
    """
    route = scope.get("route")
    return getattr(route, "path_format", None) or scope.get("path", "")


def domain_of(scope: Scope) -> str:
    """The error report domain from an API route template: the segment after ``/api/v1/``,
    or after ``/api/`` for the routes outside ``/api/v1`` (``/api/auth``, ``/api/config``,
    ``/api/certificates``, ``/api/gateway``, ``/api/docs``)."""
    path = _route_template(scope)
    for prefix in ("/api/v1/", "/api/"):
        if path.startswith(prefix):
            remainder = path.removeprefix(prefix)
            return remainder.split("/", 1)[0] or "control-plane"
    return "control-plane"


def operation_of(scope: Scope) -> str:
    """The failed call as one string: the method and the route template, never the path.

    The template is what makes two failures on the same endpoint one report; the concrete
    path with its ids lives in ``involved_object_ids`` and the captured request.
    """
    return f"{scope.get('method', '')} {_route_template(scope)}".strip()


def _body_as_captured(path: str, body_text: str) -> str | None:
    """The request body as a report keeps it: redacted, and never an env file's text or
    an alert notification secret."""
    if not body_text:
        return None
    for path_prefix, secret_text_keys in _SECRET_TEXT_BODY_KEYS_BY_PATH_PREFIX.items():
        if not path.startswith(path_prefix):
            continue
        try:
            parsed_body = json.loads(body_text)
        except ValueError:
            return REDACTED
        if not isinstance(parsed_body, dict):
            return REDACTED
        for key in secret_text_keys:
            if key in parsed_body:
                parsed_body[key] = REDACTED
        body_text = json.dumps(parsed_body)
    return redact_text(body_text) or None


def capture_of(request: Request) -> RequestCapture | None:
    """The buffered request, redacted (error-reports.md, "The package")."""
    try:
        state = request.scope.get("state") or {}
        # The one place the buffer becomes bytes: only a request that failed pays for it.
        body_bytes = bytes(state.get(BODY_STATE_KEY) or b"")
        return RequestCapture(
            method=request.method,
            path_template=_route_template(request.scope),
            path=request.url.path,
            query={
                # Every value of a repeated parameter, comma-joined in order:
                # dict() over the query kept only the last one, and a request
                # like ?id=a&id=b lost the first id from its own capture.
                key: ",".join(str(value) for value in values)
                for key, values in redact_mapping(
                    _query_parameters_with_every_value(request.query_params)
                ).items()
            },
            headers=redact_headers(dict(request.headers)),
            body=_body_as_captured(
                request.url.path, body_bytes.decode("utf-8", errors="replace")
            ),
            body_truncated=bool(state.get(BODY_TRUNCATED_STATE_KEY)),
        )
    except Exception as exc:
        log_expected_exception(
            "Could not capture the request of a failed call (%s): %s; the error report is "
            "written without it",
            type(exc).__name__,
            exc,
        )
        return None


def involved_object_ids_of(request: Request) -> dict[str, str]:
    """What the failed call was about: its path parameters and the known body keys."""
    try:
        involved = {
            name: str(value)
            for name, value in (request.scope.get("path_params") or {}).items()
        }
        state = request.scope.get("state") or {}
        body_bytes = state.get(BODY_STATE_KEY) or b""
        if not body_bytes:
            return involved
        try:
            body = json.loads(body_bytes.decode("utf-8", errors="replace"))
        except ValueError:
            # A body that is not JSON -- or one this middleware truncated -- names no
            # objects. That is not a failure and needs no operator attention.
            return involved
        if isinstance(body, dict):
            for key in INVOLVED_BODY_KEYS:
                value = body.get(key)
                if isinstance(value, str) and value:
                    involved.setdefault(key, value)
        return involved
    except Exception as exc:
        log_expected_exception(
            "Could not read the involved object ids of a failed call (%s): %s; the error "
            "report is written without them",
            type(exc).__name__,
            exc,
        )
        return {}


def _error_of(exc: BaseException, *, code: str = UNEXPECTED_EXCEPTION_CODE) -> ErrorDetailView:
    """The complete reason, redacted and capped -- never only the exception class name.

    Rendering an exception runs the exception's own code: a ``__str__`` that touches a
    half-initialised object, or an ``HTTPException.detail`` that is a lazily translated
    string, can raise. That must cost the operator the message and nothing more, so the
    class name is prepared first and both the rendering and the view are inside the guard.
    ``BaseException`` because a ``__str__`` may raise anything at all.
    """
    class_name = type(exc).__name__
    try:
        raw = str(exc.detail) if isinstance(exc, StarletteHTTPException) else str(exc)
        message = redacted_error_message(raw) or class_name
        return ErrorDetailView(code=code, message=message, retryable=False, context={})
    except BaseException as rendering_exc:
        log_expected_exception(
            "The message of a %s could not be rendered (%s): %s; the operator receives the "
            "exception class name in its place",
            class_name,
            type(rendering_exc).__name__,
            rendering_exc,
        )
        return ErrorDetailView(code=code, message=class_name, retryable=False, context={})


def _class_name_of(exc: BaseException) -> str:
    """``module.QualName``, or the bare class name if even that cannot be read."""
    try:
        return f"{type(exc).__module__}.{type(exc).__qualname__}"
    except BaseException as reading_exc:
        log_expected_exception(
            "The class of a failure could not be named (%s): %s",
            type(reading_exc).__name__,
            reading_exc,
        )
        return type(exc).__name__


def _response_body(
    *,
    error_report_id: str | None,
    occurred_at: datetime,
    domain: str,
    operation: str,
    error: ErrorDetailView,
    exception_class_name: str,
    stack_trace: str | None,
    authenticated: bool,
) -> dict:
    """The 500 body (error-reports.md, "Operator surfaces"), built from the model both paths share.

    Both the answer and the answer-after-the-handler-also-failed come through here, so the
    shape an API consumer sees cannot drift between them. ``detail`` repeats the message
    because the existing frontend reads ``detail``.

    An anonymous caller gets the id, the code and the message. The domain, the operation,
    the exception class and the error context each say something about the inside of this
    control plane, and the caller has not signed in; the id they do get is what lets them
    hand the failure to someone who can look it up.
    """
    body = ErrorReportResponse(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        domain=domain if authenticated else None,
        operation=operation if authenticated else None,
        error=error
        if authenticated
        else ErrorDetailView(
            code=error.code,
            message=error.message,
            retryable=error.retryable,
            context={},
        ),
        exception_class_name=exception_class_name if authenticated else None,
        stack_trace=stack_trace,
        detail=error.message,
    ).model_dump(mode="json")
    if error_report_id is None:
        # No report was written (the error trace policy's decision): the answer names
        # none, rather than a null an API consumer might take for one.
        del body["error_report_id"]
    return body


def _status_code_of(exc: BaseException) -> int:
    """The status the operator receives: a deliberately raised 5xx keeps itself.

    A route that raised HTTPException(502) chose that status for a reason -- a
    upstream service that could not be reached -- and rewriting it to 500 here
    told the operator "defect" where the route had said "dependency down". The
    report is written either way; the status is the route's own when it took
    the trouble to name one.
    """
    if isinstance(exc, StarletteHTTPException) and exc.status_code >= 500:
        return exc.status_code
    return 500


def _query_parameters_with_every_value(
    query_params: QueryParams,
) -> dict[str, list[str]]:
    """The query parameters with every value of a repeated key, in order."""
    values: dict[str, list[str]] = {}
    for key, value in query_params.multi_items():
        values.setdefault(key, []).append(str(value))
    return values


async def _report_failure(
    request: Request, exc: BaseException | None, *, error: ErrorDetailView
) -> str:
    """Write the error report of a defect and return its id (a coalesced repeat's id).

    The id is minted before the write, so a writer that itself fails still leaves the
    operator an id the log line below names beside the complete reason -- the way
    ``record_error_report`` answers when it cannot write.
    """
    error_report_id = new_error_report_id()
    session = request.scope.get("session") or {}
    try:
        return await record_error_report(
            domain=domain_of(request.scope),
            operation=operation_of(request.scope),
            error=error,
            exception=exc,
            involved_object_ids=involved_object_ids_of(request),
            request_capture=capture_of(request),
            authenticated_user_id=session.get("user_id"),
            client_ip=source_address_of(request),
        )
    except Exception as handler_exc:
        logger.exception(
            "The error report for %s could not be recorded (%s): %s; the operator still "
            "receives error report id %s and the complete reason: %s",
            operation_of(request.scope),
            type(handler_exc).__name__,
            handler_exc,
            error_report_id,
            error.message,
        )
        return error_report_id


async def _respond(
    request: Request, exc: BaseException, fallback_ring: ApiAccessRing | None
) -> JSONResponse:
    """The 5xx the operator receives, and the traces the policy decides for it.

    Nothing here may raise: the operator is already looking at one failure, and a second
    one raised from the handler would leave them with a dropped connection instead. Every
    value the body needs is derived through its own guard before the work begins, so the
    ``except`` below can still answer with a complete body.

    The body is the ``ErrorReportResponse`` shape whether or not a report was written;
    without one (a rule an administrator stored), ``error_report_id`` is null rather
    than an id nothing can open.
    """
    occurred_at = datetime.now(UTC)
    error = _error_of(exc)
    exception_class_name = _class_name_of(exc)
    domain = domain_of(request.scope)
    operation = operation_of(request.scope)
    session = request.scope.get("session") or {}
    state = request.scope.get("state") or {}
    # The session's ``user_id`` is trusted as it stands: it is signed, and the response
    # path deliberately does not spend a database round trip re-checking it while the
    # operator is waiting.
    authenticated = bool(session.get("user_id"))
    status_code = _status_code_of(exc)
    error_report_id: str | None = None
    try:
        _record_access(
            fallback_ring,
            request.scope,
            status_code=status_code,
            started_at=state.get(STARTED_AT_STATE_KEY),
        )

        async def _write() -> str:
            return await _report_failure(request, exc, error=error)

        error_report_id = await trace_failed_request(
            request,
            status_code=status_code,
            reason=error.message,
            write_error_report=_write,
            command_audit_reason=_audit_reason_of(exc),
        )
        # Frames for someone who is signed in, and nobody else (error-reports.md, "Redaction and access"). What
        # is handed over is bounded by what the frames are -- file, line and function, no
        # locals -- and it goes through the redactor first.
        stack_trace = render_stack_frames(exc) if authenticated else None
        content = _response_body(
            error_report_id=error_report_id,
            occurred_at=occurred_at,
            domain=domain,
            operation=operation,
            error=error,
            exception_class_name=exception_class_name,
            stack_trace=stack_trace,
            authenticated=authenticated,
        )
    except Exception as handler_exc:
        logger.exception(
            "The error report handler itself failed while answering %s (%s): %s; the "
            "operator still receives %s and the original failure above",
            operation,
            type(handler_exc).__name__,
            handler_exc,
            f"error report {error_report_id}" if error_report_id else "the reason",
        )
        content = _response_body(
            error_report_id=error_report_id,
            occurred_at=occurred_at,
            domain=domain,
            operation=operation,
            error=error,
            exception_class_name=exception_class_name,
            stack_trace=None,
            authenticated=authenticated,
        )
    return JSONResponse(status_code=status_code, content=content)


def _object_ids_named_in(message: str) -> str:
    """The UUIDs a refusal sentence names, sorted, comma-joined and bounded.

    A refusal names the objects the operator has to deal with -- the replicas still
    holding a model weight, the inference services that own them -- and none of them is a
    path parameter or a body field, so the sentence is the only place they appear. They
    belong in the coalescing key: "this model weight is held by these two replicas" and
    "held by those three" are two different situations and must not become one report.
    """
    named = sorted({match.group(0) for match in _UUID_IN_TEXT.finditer(message)})
    return ", ".join(named[:REFUSAL_OBJECT_IDS_MAXIMUM])


def _audit_reason_of(exc: BaseException) -> str:
    """The audit record's reason: what the command ran into, technically.

    A route that translated a domain failure into the operator's sentence raises it
    ``from`` the original, and the original's class and message are what an auditor
    reads beside the linked report (a node's refusal code, a timeout). Without one, the
    operator's sentence is the reason. An exception whose message cannot be rendered is
    named by its class.
    """
    try:
        cause = exc.__cause__
        if cause is not None:
            return f"{type(cause).__name__}: {cause}"
        detail = getattr(exc, "detail", None)
        return str(detail) if detail is not None else f"{type(exc).__name__}: {exc}"
    except BaseException as rendering_exc:
        log_expected_exception(
            "The reason of a %s could not be rendered for the audit log (%s): %s; the "
            "record names the exception class",
            type(exc).__name__,
            type(rendering_exc).__name__,
            rendering_exc,
        )
        return type(exc).__name__


def _refusal_error_code(status_code: int) -> str:
    """The report's error code for an answered failure: a 409 is the platform's state
    refusing an operator's command; any other refusal keeps its status in the code, so
    the error report list can tell a 404 from a 422 (``request-refused-404``); a 5xx the
    control plane answered by itself is a defect (``unexpected-exception``)."""
    if status_code >= 500:
        return UNEXPECTED_EXCEPTION_CODE
    if status_code == status.HTTP_409_CONFLICT:
        return OPERATOR_COMMAND_REFUSED_CODE
    return f"{REQUEST_REFUSED_CODE_PREFIX}{status_code}"


async def _report_refusal(request: Request, error: ErrorDetailView) -> str | None:
    """Capture a refused request, and return the error report id.

    The refusal's own sentence reaches the caller unchanged; the id rides beside it in
    the body, so every surface that shows the refusal can open its report (the UI rule
    in DEVELOPMENT.md). None when the report could not be started.

    The same capture path the 500 handler uses, so the package still holds the request
    the page sent, the log and the metrics around it: a refusal is most interesting when
    the operator insists the state it names is not the state they are looking at.

    Nothing here may change the answer. ``record_error_report`` already guards itself,
    and this second guard is what makes that a property of this call site rather than of
    the function it happens to call.
    """
    try:
        session = request.scope.get("session") or {}
        involved_object_ids = involved_object_ids_of(request)
        named = _object_ids_named_in(error.message)
        if named:
            involved_object_ids.setdefault(REFUSAL_OBJECT_IDS_KEY, named)
        return await record_error_report(
            domain=domain_of(request.scope),
            operation=operation_of(request.scope),
            error=error,
            # No exception: a refusal is a sentence this control plane composed on
            # purpose, and the frames of the ``raise`` that carried it say nothing an
            # operator can act on. The get command says so where the frames would be.
            exception=None,
            involved_object_ids=involved_object_ids,
            request_capture=capture_of(request),
            authenticated_user_id=session.get("user_id"),
            client_ip=source_address_of(request),
        )
    except Exception as capture_exc:
        logger.exception(
            "The refusal of %s could not be recorded as an error report (%s): %s; the "
            "operator still receives the refusal: %s",
            operation_of(request.scope),
            type(capture_exc).__name__,
            capture_exc,
            error.message,
        )
        return None


def _validation_message(exc: RequestValidationError) -> str:
    """A request that does not validate, as one sentence for the report and the log."""
    problems = []
    for error in exc.errors():
        location = ".".join(str(part) for part in error.get("loc", ()))
        problems.append(f"{location}: {error.get('msg', '')}".strip(": "))
    return "The request does not fit the command: " + "; ".join(problems)


async def _with_error_report_id(response: Response, error_report_id: str | None) -> Response:
    """The refusal's own answer, with ``error_report_id`` added when a report exists.

    The body is exactly what the route (or FastAPI) wrote, so every existing consumer
    reads the same answer; ``error_report_id`` is added only when a report exists (no
    invented value when it does not).
    """
    if error_report_id is None or not isinstance(response, JSONResponse):
        return response
    body = json.loads(bytes(response.body))
    if not isinstance(body, dict):
        return response
    body["error_report_id"] = error_report_id
    headers = {
        key: value
        for key, value in response.headers.items()
        if key.lower() not in ("content-length", "content-type")
    }
    return JSONResponse(status_code=response.status_code, content=body, headers=headers)


async def trace_refusal(
    request: Request,
    *,
    status_code: int,
    message: str,
    route_label: str | None = None,
    command_audit_reason: str | None = None,
) -> str | None:
    """Trace a failure answered with its own sentence through the error trace policy;
    return the id of the error report written, or None when the policy wrote none.

    Every refusal a route raised goes through here, and so do the failures the control
    plane answers outside a route (the MCP endpoint's 401, its trailing-slash 404, an
    MCP answer the protocol layer refused).
    """
    error = ErrorDetailView(
        code=_refusal_error_code(status_code),
        message=redacted_error_message(message) or str(status_code),
        retryable=False,
        context={},
    )

    async def _write() -> str | None:
        return await _report_refusal(request, error)

    return await trace_failed_request(
        request,
        status_code=status_code,
        reason=message,
        write_error_report=_write,
        route_label=route_label,
        command_audit_reason=command_audit_reason,
    )


async def trace_answered_failure(request: Request, *, status_code: int, message: str) -> str | None:
    """Trace a failure a route answers with a response of its own instead of raising,
    because its caller needs a body shape of its own (a Prometheus client reads
    ``{"status": "error", ...}``); return the error report id, or None.

    The error trace policy as for every refusal (``trace_refusal``), and for a 5xx also
    the API access line, which the middleware writes only below 500 because the 5xx
    handler writes its own.
    """
    if status_code >= 500:
        state = request.scope.get("state") or {}
        _record_access(
            None,
            request.scope,
            status_code=status_code,
            started_at=state.get(STARTED_AT_STATE_KEY),
        )
    return await trace_refusal(request, status_code=status_code, message=message)


async def _respond_to_refusal(
    request: Request,
    *,
    status_code: int,
    message: str,
    answer: Response,
    command_audit_reason: str | None = None,
) -> Response:
    """Trace a refusal below 500 through the policy, and answer it with its own body."""
    error_report_id = await trace_refusal(
        request,
        status_code=status_code,
        message=message,
        command_audit_reason=command_audit_reason,
    )
    return await _with_error_report_id(answer, error_report_id)


def _is_unrouted_api_call(request: Request, exc: StarletteHTTPException) -> bool:
    """A call to an API command this control plane does not have, or not with this method.

    Starlette answers a path that matches no route with its bare 404 "Not Found", and a
    path that matches only with another method with 405 -- and in both cases the request
    never reached any code of ours. That is not a refusal the operator caused: the page
    asked for a command the control-plane backend instance that answered does not serve
    (a page newer than the control plane, a renamed route), and nothing the operator types
    fixes it. A route that raised its own 404 ("No inference node with id ...") matched,
    carries ``scope["route"]``, and stays an ordinary refusal.
    """
    if not request.url.path.startswith("/api/"):
        return False
    if exc.status_code == status.HTTP_405_METHOD_NOT_ALLOWED:
        # No route of ours raises 405; only the router does.
        return True
    return exc.status_code == status.HTTP_404_NOT_FOUND and request.scope.get("route") is None


#: The stable code of a script's, an agent's or an MCP tool's call to a command this
#: control plane does not have (or not with that method): the caller's to correct.
UNKNOWN_COMMAND_CODE = "unknown-command"
#: Where every command of this control plane is listed, for a caller who asked for one
#: it does not have.
OPENAPI_DOCUMENT_PATH = "/api/v1/openapi.json"
#: How many near commands an unrouted call is told about.
MAXIMUM_SUGGESTED_COMMANDS = 3


def _api_route_methods(request: Request) -> dict[str, list[str]]:
    """Every API command's path with the methods it answers: from the application's own
    OpenAPI document, the same list a caller is pointed to."""
    app = request.scope.get("app")
    openapi = getattr(app, "openapi", None)
    if not callable(openapi):
        return {}
    try:
        document = openapi()
    except Exception as exc:  # noqa: BLE001 -- the hint is a courtesy; its failure is logged whole and the answer goes out without it
        log_expected_exception(
            "Could not read the OpenAPI document to suggest commands (%s): %s",
            type(exc).__name__,
            exc,
        )
        return {}
    paths = document.get("paths") if isinstance(document, dict) else None
    if not isinstance(paths, dict):
        return {}
    return {
        path: sorted(method.upper() for method in operations if method != "head")
        for path, operations in paths.items()
        if isinstance(path, str) and path.startswith("/api/") and isinstance(operations, dict)
    }


def _nearest_commands(path: str, routes: dict[str, list[str]]) -> list[str]:
    """The commands whose paths read closest to the one asked for: those sharing the
    most leading segments, then the fewest differing characters."""
    import difflib

    asked = [segment for segment in path.split("/") if segment]

    def shared_prefix(candidate: str) -> int:
        segments = [segment for segment in candidate.split("/") if segment]
        count = 0
        for left, right in zip(asked, segments, strict=False):
            if left != right:
                break
            count += 1
        return count

    ranked = sorted(
        routes,
        key=lambda candidate: (
            -shared_prefix(candidate),
            -difflib.SequenceMatcher(None, path, candidate).ratio(),
        ),
    )
    close = [
        candidate
        for candidate in ranked
        if difflib.SequenceMatcher(None, path, candidate).ratio() >= 0.6
        or shared_prefix(candidate) >= len(asked) - 1
    ]
    return [
        f"{'/'.join(routes[candidate]) or 'GET'} {candidate}"
        for candidate in close[:MAXIMUM_SUGGESTED_COMMANDS]
    ]


def _unrouted_call_headers(
    request: Request, exc: StarletteHTTPException
) -> dict[str, str] | None:
    """The router's own headers, and for a 405 the ``Allow`` header (RFC 9110, 15.5.6)
    naming the methods the path answers, so an HTTP client can correct itself."""
    headers = dict(getattr(exc, "headers", None) or {})
    if exc.status_code == status.HTTP_405_METHOD_NOT_ALLOWED:
        accepted = _api_route_methods(request).get(request.url.path)
        if accepted:
            headers["Allow"] = ", ".join(accepted)
    return headers or None


def _unrouted_call_by_a_program(request: Request) -> bool:
    """A call by a script, an agent or an MCP tool rather than this app's own pages: its
    wrong path or method is the caller's to correct, so it is told how.

    An unrouted call reached no route, so no authentication dependency ran: a page is
    recognized by its signed-in browser session (the session cookie), anything else --
    a bearer key, an MCP tool call, no credential -- is a program."""
    if current_mcp_tool_call() is not None:
        return True
    session = request.scope.get("session") or {}
    return not session.get("user_id")


def _unrouted_call_error(request: Request, exc: StarletteHTTPException) -> ErrorDetailView:
    """The sentence for an unrouted call, and the facts support needs.

    A call from this app's pages that reaches no command means the page is newer than the
    control plane that answered, a defect. A call from a script, an agent or an MCP tool
    most often has a wrong method or path: it is told what this control plane accepts
    instead (the methods of the path, or the nearest commands) and where every command is
    listed, so the caller corrects it in one step."""
    command = f"{request.method} {request.url.path}"
    routes = _api_route_methods(request)
    if exc.status_code == status.HTTP_405_METHOD_NOT_ALLOWED:
        what = f"The control plane does not accept {command}: that command exists, but not with this method."
        accepted = routes.get(request.url.path, [])
        correction = (
            f" It accepts {', '.join(accepted)} {request.url.path}." if accepted else ""
        )
    else:
        what = f"The control plane has no {command} command."
        nearest = _nearest_commands(request.url.path, routes)
        correction = f" The nearest commands: {'; '.join(nearest)}." if nearest else ""
    if _unrouted_call_by_a_program(request):
        message = (
            f"{what}{correction} Every command this control plane serves, with its "
            f"method and arguments, is listed at GET {OPENAPI_DOCUMENT_PATH}."
        )
    else:
        message = (
            f"{what} This page asked for something the control plane that answered does not "
            "provide, most often because the control plane runs an older version than this "
            "page. This is a defect, not something you did. An error report has been "
            "generated; contact support with the error report id."
        )
    context = {
        "method": request.method,
        "path": request.url.path,
        "status_code": str(exc.status_code),
        "router_detail": str(exc.detail),
    }
    control_plane_version = installed_build_version()
    if control_plane_version != UNREPORTED_BUILD_VERSION:
        context["control_plane_version"] = control_plane_version
    return ErrorDetailView(
        code=(
            UNKNOWN_COMMAND_CODE
            if _unrouted_call_by_a_program(request)
            else UNEXPECTED_EXCEPTION_CODE
        ),
        message=redacted_error_message(message),
        retryable=False,
        context=redact_mapping(context),
    )


def _unrouted_call_error_without_report(
    request: Request, exc: StarletteHTTPException
) -> ErrorDetailView:
    """The same sentence for a call the policy wrote no report for: it names no id."""
    error = _unrouted_call_error(request, exc)
    message = error.message.replace(
        " An error report has been generated; contact support with the error report id.",
        "",
    )
    return ErrorDetailView(
        code=error.code, message=message, retryable=error.retryable, context=error.context
    )


async def _drain_unread_body(request: Request) -> None:
    """Read a body no route consumed, so the capture middleware buffers it for the report.

    A call that matched no route never had its body read, and the body -- which command
    the page sent, about which inference node -- is the report's best evidence. Reading
    it here passes it through the middleware's buffer like any other read.
    """
    try:
        await request.body()
    except Exception as exc:
        log_expected_exception(
            "Could not read the body of the unrouted call %s %s (%s): %s; the error report "
            "is written without it",
            request.method,
            request.url.path,
            type(exc).__name__,
            exc,
        )


async def _respond_to_unrouted_call(request: Request, exc: StarletteHTTPException) -> JSONResponse:
    """The unrouted call's own status, with the traces the policy decides for it.

    The status stays 404 or 405 -- it is the truth about what happened -- and the body is
    the same ``ErrorReportResponse`` a 500 carries, so the frontend's error report toast
    shows the sentence and links the report. No frames: the router raised this, and its
    frames say nothing; the report's request capture (method, path, body) is the evidence.
    The API access line is written by the middleware, as for every answer below 500.
    """
    occurred_at = datetime.now(UTC)
    await _drain_unread_body(request)
    error = _unrouted_call_error(request, exc)
    domain = domain_of(request.scope)
    operation = operation_of(request.scope)
    session = request.scope.get("session") or {}
    authenticated = bool(session.get("user_id"))

    async def _write() -> str:
        return await _report_failure(request, None, error=error)

    error_report_id = await trace_failed_request(
        request,
        status_code=exc.status_code,
        reason=error.message,
        write_error_report=_write,
    )
    if error_report_id is None:
        error = _unrouted_call_error_without_report(request, exc)
    return JSONResponse(
        status_code=exc.status_code,
        headers=_unrouted_call_headers(request, exc),
        content=_response_body(
            error_report_id=error_report_id,
            occurred_at=occurred_at,
            domain=domain,
            operation=operation,
            error=error,
            exception_class_name=_class_name_of(exc),
            stack_trace=None,
            authenticated=authenticated,
        ),
    )


def register_exception_handlers(fastapi_app: FastAPI, api_access_ring: ApiAccessRing) -> None:
    """Send every failure through the error trace policy, and give it its answer.

    Takes the same ring the middleware was given, so the failed call and the successful
    ones are one ordered list in the timeline.
    """

    async def _unexpected_exception_handler(request: Request, exc: Exception) -> JSONResponse:
        return await _respond(request, exc, api_access_ring)

    async def _validation_exception_handler(
        request: Request, exc: RequestValidationError
    ) -> Response:
        # FastAPI's own 422, unchanged: it names every field at fault.
        answer = await request_validation_exception_handler(request, exc)
        return await _respond_to_refusal(
            request,
            status_code=answer.status_code,
            message=_validation_message(exc),
            answer=answer,
        )

    async def _http_exception_handler(
        request: Request, exc: StarletteHTTPException
    ) -> Response:
        if _is_unrouted_api_call(request, exc):
            # No route of ours was reached: a defect, never the operator's refusal.
            return await _respond_to_unrouted_call(request, exc)
        if exc.status_code < 500:
            # A refusal (an ``ExpectedWaitRefusal`` included): its sentence already says
            # what to do, and the policy decides its traces.
            return await _respond_to_refusal(
                request,
                status_code=exc.status_code,
                message=str(exc.detail),
                answer=await http_exception_handler(request, exc),
                command_audit_reason=_audit_reason_of(exc),
            )
        return await _respond(request, exc, api_access_ring)

    fastapi_app.add_exception_handler(Exception, _unexpected_exception_handler)  # pyright: ignore[reportArgumentType]
    fastapi_app.add_exception_handler(RequestValidationError, _validation_exception_handler)  # pyright: ignore[reportArgumentType]
    fastapi_app.add_exception_handler(StarletteHTTPException, _http_exception_handler)  # pyright: ignore[reportArgumentType]
