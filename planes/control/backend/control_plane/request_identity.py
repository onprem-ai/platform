"""Who sent a request and whether it authenticated, as the error trace policy reads it.

The authentication code marks the request's scope state the moment it decides
(``control_plane.auth``): authenticated with a browser session or a control plane API
key, rejected (a credential that does not verify), unauthenticated (none). The error
trace policy (``control_plane.error_reports.request_traces``) reads the marks when the
request fails, and identifies a request itself only when it failed before any
authentication ran (a path no route serves, the MCP endpoint's own refusals).

A route call the MCP endpoint makes for a tool call runs in process, inside the tool
call's own task; ``mcp_tool_call`` marks that task, so the route's failure is traced as
the ``mcp`` caller's, with the source address of the agent's request.

A module of its own that imports nothing from the control plane, because ``auth``
imports it and the policy's code imports ``auth``.
"""

from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from typing import Any, Literal

from starlette.types import Scope

#: The scope state keys. One request, one set of marks.
AUTHENTICATION_KEY = "error_trace_authentication"
CREDENTIAL_KEY = "error_trace_credential"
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

Credential = Literal["session", "control_plane_api_key"]


class McpToolCall:
    """The agent request a tool call's route call is made for."""

    def __init__(self, source_address: str | None) -> None:
        self.source_address = source_address


_mcp_tool_call: ContextVar[McpToolCall | None] = ContextVar("mcp_tool_call", default=None)


@contextmanager
def mcp_tool_call(source_address: str | None) -> Iterator[None]:
    """Mark the route calls made inside this block as an MCP tool call's."""
    token = _mcp_tool_call.set(McpToolCall(source_address))
    try:
        yield
    finally:
        _mcp_tool_call.reset(token)


def current_mcp_tool_call() -> McpToolCall | None:
    """The MCP tool call this task is running a route call for, or None."""
    return _mcp_tool_call.get()


def _state_of(scope: Scope) -> dict[str, Any]:
    return scope.setdefault("state", {})


def mark_authenticated(
    scope: Scope,
    *,
    credential: Credential,
    user_id: str,
    username: str,
    control_plane_api_key_id: str | None = None,
) -> None:
    """The request authenticated with a browser session or a control plane API key."""
    state = _state_of(scope)
    state[AUTHENTICATION_KEY] = "authenticated"
    state[CREDENTIAL_KEY] = credential
    state[USER_ID_KEY] = user_id
    state[USERNAME_KEY] = username
    state[CONTROL_PLANE_API_KEY_ID_KEY] = control_plane_api_key_id


def authenticated_identity(scope: Scope) -> tuple[str, str, str | None] | None:
    """The account id, username and control plane API key id (None for a browser
    session) a request authenticated as; None when it did not authenticate."""
    state = _state_of(scope)
    if state.get(AUTHENTICATION_KEY) != "authenticated":
        return None
    return state[USER_ID_KEY], state[USERNAME_KEY], state.get(CONTROL_PLANE_API_KEY_ID_KEY)


def mark_rejected(scope: Scope) -> None:
    """The request carried a credential that does not verify: a control plane API key
    that is unknown, revoked or expired, a session that ended, a refused sign-in."""
    _state_of(scope)[AUTHENTICATION_KEY] = "rejected"


def mark_unauthenticated(scope: Scope) -> None:
    """The request carried no credential."""
    _state_of(scope).setdefault(AUTHENTICATION_KEY, "unauthenticated")


def mark_route_audited(scope: Scope) -> None:
    """The route wrote the refusal's audit record itself."""
    _state_of(scope)[ROUTE_AUDITED_KEY] = True


def mark_traced(scope: Scope) -> None:
    _state_of(scope)[TRACED_KEY] = True


def was_traced(scope: Scope) -> bool:
    return bool((scope.get("state") or {}).get(TRACED_KEY))
