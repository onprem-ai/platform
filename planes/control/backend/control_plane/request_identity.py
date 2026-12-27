"""Who sent a request and whether it authenticated, as the error trace policy reads it.

The authentication code marks the request's scope state the moment it decides
(``control_plane.auth``): authenticated with a browser session or a control plane API
key, rejected (a credential that does not verify), unauthenticated (none). The error
trace policy (``control_plane.error_reports.request_traces``) reads the marks when the
request fails, and identifies a request itself only when it failed before any
authentication ran (a path no route serves, the MCP endpoint's trailing-slash 404).

A route call the MCP endpoint makes for a tool call runs in process, inside the tool
call's own task; ``mcp_tool_call`` marks that task, so the route's failure is traced as
the ``mcp`` caller's, with the source address of the agent's request. The built-in
DevOps agent sets the same mark for its tool calls and never passes the MCP endpoint;
``came_through_mcp_endpoint`` tells the two apart.

``source_address_of`` is the one way to read where a request came from: an audit
record's ``client_ip``, an error report, a log line. Inside a tool call the route's own
``request.client`` is the in-process caller, never the agent, so nothing reads it
directly.

A module of its own that imports nothing from the control plane, because ``auth``
imports it and the policy's code imports ``auth``.
"""

from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from enum import StrEnum
from typing import Any

from starlette.requests import Request
from starlette.types import Scope

#: The scope state keys. One request, one set of marks.
AUTHENTICATION_KEY = "error_trace_authentication"
AUTHENTICATION_METHOD_KEY = "error_trace_authentication_method"
USER_ID_KEY = "error_trace_user_id"
USERNAME_KEY = "error_trace_username"
#: The control plane API key a request authenticated with, when one did: an audit record
#: of the request (a refusal included) names it.
CONTROL_PLANE_API_KEY_ID_KEY = "error_trace_control_plane_api_key_id"
#: Set when the route itself wrote the audit record of the refusal (a refused sign-in is
#: ``auth.login-failed``), so the policy does not write a second one.
ROUTE_AUDITED_KEY = "error_trace_route_audited"
#: Set once the failure went through the policy, so the answer is never traced twice.
TRACED_KEY = "error_trace_traced"


class AuthenticationMethod(StrEnum):
    """How a request proved who it is: a signed-in browser session, or a control plane
    API key presented as ``Authorization: Bearer``. Both reach every route; a key
    reaches a privileged permission (``control_plane.permissions.PRIVILEGED_PERMISSIONS``)
    only when its scopes name it."""

    SESSION = "session"
    CONTROL_PLANE_API_KEY = "control_plane_api_key"


class AuthenticationOutcome(StrEnum):
    """Whether a request authenticated: ``unauthenticated`` carried no credential,
    ``rejected`` carried one that does not verify (unknown, expired, revoked, presented
    from an address outside its limit)."""

    AUTHENTICATED = "authenticated"
    UNAUTHENTICATED = "unauthenticated"
    REJECTED = "rejected"


class McpToolCall:
    """The agent request a tool call's route call is made for: where the agent's request
    came from, the origin it reached this control plane at, and whether it came through
    the MCP endpoint (``/mcp``, ``/mcp/flat``) or from the built-in DevOps agent, which
    calls the tools in process."""

    def __init__(
        self, source_address: str | None, *, origin: str | None, through_mcp_endpoint: bool
    ) -> None:
        self.source_address = source_address
        self.origin = origin
        self.through_mcp_endpoint = through_mcp_endpoint


_mcp_tool_call: ContextVar[McpToolCall | None] = ContextVar("mcp_tool_call", default=None)


@contextmanager
def mcp_tool_call(
    source_address: str | None, *, origin: str | None, through_mcp_endpoint: bool
) -> Iterator[None]:
    """Mark the route calls made inside this block as an MCP tool call's.

    ``through_mcp_endpoint`` is True for a tool call an agent made through the MCP
    endpoint, False for one the built-in DevOps agent made in process."""
    token = _mcp_tool_call.set(
        McpToolCall(source_address, origin=origin, through_mcp_endpoint=through_mcp_endpoint)
    )
    try:
        yield
    finally:
        _mcp_tool_call.reset(token)


def current_mcp_tool_call() -> McpToolCall | None:
    """The MCP tool call this task is running a route call for, or None."""
    return _mcp_tool_call.get()


def came_through_mcp_endpoint() -> bool:
    """Whether this task runs a route call for a tool call an agent made through the MCP
    endpoint. False outside a tool call, and False for the built-in DevOps agent's tool
    calls, which never pass the endpoint."""
    tool_call = _mcp_tool_call.get()
    return tool_call is not None and tool_call.through_mcp_endpoint


def source_address_of(request: Request) -> str | None:
    """Where the request came from: for an MCP tool call, the address of the agent's own
    request (the route call runs in process, so its own peer is this process); otherwise
    the peer of the request's connection. None when it is not known."""
    tool_call = _mcp_tool_call.get()
    if tool_call is not None:
        return tool_call.source_address
    return request.client.host if request.client else None


def origin_from_headers(host: str | None, forwarded_proto: str | None, scheme: str) -> str | None:
    """``https://host:port`` as the caller dialled it, or None without a Host header: no
    guess at an address. The scheme is the one the edge proxy states
    (``X-Forwarded-Proto``), else the connection's own."""
    return f"{forwarded_proto or scheme}://{host}" if host else None


def origin_of(request: Request) -> str | None:
    """The origin the caller reached this control plane at: for an MCP tool call, the one
    of the agent's own request (the route call runs in process, so its own Host header
    names this process); otherwise the request's. None when it is not known."""
    tool_call = _mcp_tool_call.get()
    if tool_call is not None:
        return tool_call.origin
    return origin_from_headers(
        request.headers.get("host"), request.headers.get("x-forwarded-proto"), request.url.scheme
    )


def _state_of(scope: Scope) -> dict[str, Any]:
    return scope.setdefault("state", {})


def mark_authenticated(
    scope: Scope,
    *,
    authentication_method: AuthenticationMethod,
    user_id: str,
    username: str,
    control_plane_api_key_id: str | None = None,
) -> None:
    """The request authenticated with a browser session or a control plane API key."""
    state = _state_of(scope)
    state[AUTHENTICATION_KEY] = AuthenticationOutcome.AUTHENTICATED
    state[AUTHENTICATION_METHOD_KEY] = authentication_method
    state[USER_ID_KEY] = user_id
    state[USERNAME_KEY] = username
    state[CONTROL_PLANE_API_KEY_ID_KEY] = control_plane_api_key_id


def authentication_outcome_of(scope: Scope) -> AuthenticationOutcome:
    """Whether the request authenticated; a request no authentication code has marked
    yet carried no credential as far as it is known."""
    outcome = (scope.get("state") or {}).get(AUTHENTICATION_KEY)
    if isinstance(outcome, AuthenticationOutcome):
        return outcome
    return AuthenticationOutcome.UNAUTHENTICATED


def authentication_method_of(scope: Scope) -> AuthenticationMethod | None:
    """How the request authenticated; None when it did not."""
    if authentication_outcome_of(scope) is not AuthenticationOutcome.AUTHENTICATED:
        return None
    method = (scope.get("state") or {}).get(AUTHENTICATION_METHOD_KEY)
    return method if isinstance(method, AuthenticationMethod) else None


def authenticated_identity(scope: Scope) -> tuple[str, str, str | None] | None:
    """The account id, username and control plane API key id (None for a browser
    session) a request authenticated as; None when it did not authenticate."""
    if authentication_outcome_of(scope) is not AuthenticationOutcome.AUTHENTICATED:
        return None
    state = _state_of(scope)
    return state[USER_ID_KEY], state[USERNAME_KEY], state.get(CONTROL_PLANE_API_KEY_ID_KEY)


def mark_rejected(scope: Scope) -> None:
    """The request carried a credential that does not verify: a control plane API key
    that is unknown, revoked, expired or presented from an address outside its limit, a
    session that ended, a refused sign-in."""
    _state_of(scope)[AUTHENTICATION_KEY] = AuthenticationOutcome.REJECTED


def mark_unauthenticated(scope: Scope) -> None:
    """The request carried no credential."""
    _state_of(scope).setdefault(AUTHENTICATION_KEY, AuthenticationOutcome.UNAUTHENTICATED)


def mark_route_audited(scope: Scope) -> None:
    """The route wrote the refusal's audit record itself."""
    _state_of(scope)[ROUTE_AUDITED_KEY] = True


def mark_traced(scope: Scope) -> None:
    _state_of(scope)[TRACED_KEY] = True


def was_traced(scope: Scope) -> bool:
    return bool((scope.get("state") or {}).get(TRACED_KEY))
