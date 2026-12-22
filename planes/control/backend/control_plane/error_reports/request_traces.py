"""Where a failed request meets the error trace policy.

Every failure path of the control plane's HTTP surface -- a route's own 4xx, the
router's 404 and 405, every 409, a 5xx, the MCP endpoint's own refusals, an
authentication refusal -- calls ``trace_failed_request`` once with the status it
answers and its reason. The policy (``control_plane.error_trace_policy``) decides from
the request's caller, authentication, status and path; this module carries the decision
out: it writes the error report through the caller's own report writer (so a refusal
and a crash keep their own report shapes, and repeats keep coalescing), writes the
audit event, counts the request in the refused-request series, and logs at the
decided level. It returns the report's id when one was written, and the answer
carries it.

Nothing here may change the answer or raise: the operator is already looking at one
failure.
"""

import logging
import uuid
from collections.abc import Awaitable, Callable

from pydantic import BaseModel, ConfigDict
from starlette.requests import Request

from control_plane.audit import AuditTrigger, SystemActor, UserActor, record_audit
from control_plane.audit_refusals import audit_action_of, audit_ids_of, record_refused_command
from control_plane.auth import identify_request
from control_plane.error_reports.seed import configured_database_sessions
from control_plane.error_trace_policy import (
    Caller,
    ErrorTraceDecision,
    caller_of_path,
    decide_error_traces,
)
from control_plane.error_trace_policy_store import error_trace_policy_cache
from control_plane.log_expectations import log_expected_exception
from control_plane.redaction import redact_text
from control_plane.refused_request_series import UNROUTED_ROUTE, refused_request_counter
from control_plane.request_identity import (
    ROUTE_AUDITED_KEY,
    AuthenticationMethod,
    AuthenticationOutcome,
    authenticated_identity,
    authentication_method_of,
    authentication_outcome_of,
    current_mcp_tool_call,
    mark_traced,
    source_address_of,
    was_traced,
)

logger = logging.getLogger("uvicorn.error")

#: The audit action of a refused or failed request that is not an audited command's
#: attempt (control_plane.audit, the closed vocabulary).
REQUEST_REFUSED_AUDIT_ACTION = "request.refused"

#: The route guard's own refusals: not attempts of an audited command, so they are
#: audited as a refused request rather than as the command.
_GUARD_STATUSES = frozenset({401, 403, 404})

#: The longest reason an audit event's parameters carry; the complete one is in the
#: error report when one was written.
_AUDIT_REASON_MAXIMUM_CHARACTERS = 2048

_LOG_LEVELS = {"info": logging.INFO, "warning": logging.WARNING, "error": logging.ERROR}


class RequestIdentity(BaseModel):
    """The two facts the policy reads about who sent a failed request."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    caller: Caller
    authentication: AuthenticationOutcome


def _state(request: Request) -> dict:
    return request.scope.get("state") or {}


def identity_of(request: Request) -> RequestIdentity:
    """The caller and the authentication of a request already identified."""
    authentication = authentication_outcome_of(request.scope)
    method = authentication_method_of(request.scope)
    path = request.url.path
    caller: Caller
    if current_mcp_tool_call() is not None:
        caller = "mcp"
    elif method is AuthenticationMethod.SESSION:
        caller = "ui"
    elif method is AuthenticationMethod.CONTROL_PLANE_API_KEY:
        caller = "mcp" if caller_of_path(path) == "mcp" else "api"
    else:
        caller = caller_of_path(path)
    return RequestIdentity(caller=caller, authentication=authentication)


def route_label_of(request: Request) -> str:
    """The matched route's template, or ``unrouted``: never the raw path."""
    route = request.scope.get("route")
    template = getattr(route, "path_format", None) or getattr(route, "path", None)
    return template if isinstance(template, str) and template else UNROUTED_ROUTE


async def decision_for(request: Request, status_code: int) -> tuple[RequestIdentity, ErrorTraceDecision]:
    """Identify the request when nothing did, and decide its traces."""
    database_sessions = configured_database_sessions()
    await identify_request(request, database_sessions)
    identity = identity_of(request)
    stored_rules = await error_trace_policy_cache.stored_rules(database_sessions)
    return identity, decide_error_traces(
        stored_rules,
        caller=identity.caller,
        authentication=identity.authentication,
        status_code=status_code,
        path=request.url.path,
    )


async def trace_failed_request(
    request: Request,
    *,
    status_code: int,
    reason: str,
    write_error_report: Callable[[], Awaitable[str | None]],
    command_audit_reason: str | None = None,
    route_label: str | None = None,
) -> str | None:
    """Leave the traces the policy decides for one failed request; return the id of the
    error report written, or None when none was.

    ``write_error_report`` writes the report in the failure's own shape and returns its
    id (None when it could not be started); it runs only when the policy says so.
    ``command_audit_reason`` is the technical reason an audited command's own record
    carries (its cause), when it differs from the operator's sentence. ``route_label``
    names the route for the refused-request series where the request matched no
    FastAPI route but is still served by one of ours (the MCP endpoint's paths).
    """
    if was_traced(request.scope):
        return None
    mark_traced(request.scope)
    try:
        identity, decision = await decision_for(request, status_code)
    except Exception as exc:
        log_expected_exception(
            "The error trace policy could not decide the traces of %s %s (%d) (%s): %s; "
            "the failure is answered without them: %s",
            request.method,
            request.url.path,
            status_code,
            type(exc).__name__,
            exc,
            redact_text(reason),
        )
        return None
    error_report_id: str | None = None
    if decision.error_report:
        try:
            error_report_id = await write_error_report()
        except Exception as exc:
            logger.exception(
                "The error report for %s %s (%d) could not be written (%s): %s; the "
                "caller still receives the reason: %s",
                request.method,
                request.url.path,
                status_code,
                type(exc).__name__,
                exc,
                redact_text(reason),
            )
    if decision.audit:
        await _audit(
            request,
            identity=identity,
            status_code=status_code,
            reason=reason,
            command_audit_reason=command_audit_reason,
            error_report_id=error_report_id,
        )
    if decision.metric:
        refused_request_counter.count(
            caller=identity.caller,
            authentication=identity.authentication,
            status_code=status_code,
            route=route_label or route_label_of(request),
        )
    if decision.log_level != "off":
        logger.log(
            _LOG_LEVELS[decision.log_level],
            "Answered %s %s with %d (caller %s, %s, from %s, error trace rule %d%s): %s%s",
            request.method,
            request.url.path,
            status_code,
            identity.caller,
            identity.authentication,
            source_address_of(request) or "an unknown address",
            decision.position,
            " of the shipped defaults" if decision.source == "shipped_default" else "",
            redact_text(reason),
            f" (error report {error_report_id})" if error_report_id is not None else "",
        )
    return error_report_id


async def _audit(
    request: Request,
    *,
    identity: RequestIdentity,
    status_code: int,
    reason: str,
    command_audit_reason: str | None,
    error_report_id: str | None,
) -> None:
    """One audit event for the failed request; never raises.

    An audited command's own attempt (``audited(...)``) is recorded under the command's
    action, as it always was; the route guard's refusals and every other route are
    recorded as ``request.refused``. A route that wrote its own record of the refusal
    (a refused sign-in is ``auth.login-failed``) is not recorded twice.
    """
    state = _state(request)
    if state.get(ROUTE_AUDITED_KEY):
        return
    outcome = "failed" if status_code >= 500 else "refused"
    database_sessions = configured_database_sessions()
    command_action = audit_action_of(request)
    if command_action is not None and status_code not in _GUARD_STATUSES:
        if database_sessions is None:
            logger.error(
                "The %s %s (%s %s) was not recorded in the audit log: no database is "
                "configured for error reports in this process",
                outcome,
                command_action,
                request.method,
                request.url.path,
            )
            return
        await record_refused_command(
            database_sessions,
            request,
            action=command_action,
            refusal=command_audit_reason or reason,
            error_report_id=error_report_id,
            involved_object_ids=audit_ids_of(request, _body_bytes(request)),
            outcome=outcome,
        )
        return
    if database_sessions is None:
        logger.error(
            "The refused request %s %s (%d, caller %s, %s) was not recorded in the audit "
            "log: no database is configured for error reports in this process",
            request.method,
            request.url.path,
            status_code,
            identity.caller,
            identity.authentication,
        )
        return
    bounded_reason = redact_text(reason)[:_AUDIT_REASON_MAXIMUM_CHARACTERS]
    try:
        async with database_sessions() as database_session:
            await record_audit(
                database_session,
                action=REQUEST_REFUSED_AUDIT_ACTION,
                trigger=AuditTrigger(
                    kind=_trigger_kind_of(identity),
                    context={
                        "method": request.method,
                        "route": request.url.path,
                        "request_id": str(uuid.uuid4()),
                    },
                ),
                actor=_actor_of(request, identity),
                client_ip=source_address_of(request),
                # Never a credential: the four facts the policy matched and the reason.
                parameters={
                    "caller": identity.caller,
                    "authentication": identity.authentication,
                    "status_code": status_code,
                    "path": request.url.path,
                    "reason": bounded_reason,
                },
                outcome=outcome,
                outcome_reason=bounded_reason,
                error_report_id=error_report_id,
            )
            await database_session.commit()
    except Exception as exc:
        logger.exception(
            "The refused request %s %s (%d) could not be recorded in the audit log (%s): "
            "%s; the caller still receives the reason%s",
            request.method,
            request.url.path,
            status_code,
            type(exc).__name__,
            exc,
            f", and error report {error_report_id} holds the attempt"
            if error_report_id is not None
            else "",
        )


def _trigger_kind_of(identity: RequestIdentity) -> str:
    """The trigger kind this module names for a refused request's record.

    ``mcp`` for a refusal the MCP endpoint itself answered (its gate's 401 for a key
    that does not verify, its trailing-slash 404): the request came through the
    endpoint, and no tool call runs yet, so nothing else would say so. Inside a tool
    call the kind is named ``api`` here and decided by ``record_audit``, which knows
    whether the call came through the endpoint or from the built-in DevOps agent: the
    policy's ``mcp`` caller covers both, and the DevOps agent's records stay ``api``.
    """
    if identity.caller == "mcp" and current_mcp_tool_call() is None:
        return "mcp"
    return "api"


def _actor_of(request: Request, identity: RequestIdentity) -> UserActor | SystemActor:
    """The authenticated user by their real id and name, with the control plane API key
    the request authenticated with when it used one; nobody (both NULL) for a request
    that did not authenticate -- never a name that looks like a user's."""
    authenticated = authenticated_identity(request.scope)
    if identity.authentication is not AuthenticationOutcome.AUTHENTICATED or authenticated is None:
        return SystemActor()
    user_id, username, control_plane_api_key_id = authenticated
    try:
        return UserActor(
            actor_user_id=uuid.UUID(user_id),
            actor_username=username,
            actor_control_plane_api_key_id=(
                uuid.UUID(control_plane_api_key_id) if control_plane_api_key_id else None
            ),
        )
    except ValueError:
        return SystemActor()


def _body_bytes(request: Request) -> bytes:
    from control_plane.error_reports.http import BODY_STATE_KEY

    return bytes(_state(request).get(BODY_STATE_KEY) or b"")
