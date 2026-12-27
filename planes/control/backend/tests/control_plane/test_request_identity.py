"""The request's authentication marks, as the error trace policy reads them back: typed
on both sides, so a reader never compares a raw string against a value nobody writes.
And where a request came from: its own peer, or the agent's address inside a tool call."""

from starlette.requests import Request

from control_plane.request_identity import (
    AuthenticationMethod,
    AuthenticationOutcome,
    authenticated_identity,
    authentication_method_of,
    authentication_outcome_of,
    came_through_mcp_endpoint,
    mark_authenticated,
    mark_rejected,
    mark_unauthenticated,
    mcp_tool_call,
    origin_from_headers,
    origin_of,
    source_address_of,
)


def test_a_request_nobody_marked_reads_as_unauthenticated() -> None:
    scope: dict = {}

    assert authentication_outcome_of(scope) is AuthenticationOutcome.UNAUTHENTICATED
    assert authentication_method_of(scope) is None
    assert authenticated_identity(scope) is None


def test_an_authenticated_request_reads_back_its_method_and_identity() -> None:
    scope: dict = {}
    mark_authenticated(
        scope,
        authentication_method=AuthenticationMethod.CONTROL_PLANE_API_KEY,
        user_id="7c0a8f54-1111-4222-8333-944455556666",
        username="agent",
        control_plane_api_key_id="key-1",
    )

    assert authentication_outcome_of(scope) is AuthenticationOutcome.AUTHENTICATED
    assert authentication_method_of(scope) is AuthenticationMethod.CONTROL_PLANE_API_KEY
    assert authenticated_identity(scope) == (
        "7c0a8f54-1111-4222-8333-944455556666",
        "agent",
        "key-1",
    )


def test_a_rejected_request_has_no_method() -> None:
    scope: dict = {}
    mark_authenticated(
        scope,
        authentication_method=AuthenticationMethod.SESSION,
        user_id="7c0a8f54-1111-4222-8333-944455556666",
        username="someone",
    )
    mark_rejected(scope)

    assert authentication_outcome_of(scope) is AuthenticationOutcome.REJECTED
    assert authentication_method_of(scope) is None
    assert authenticated_identity(scope) is None


def test_unauthenticated_never_overwrites_an_earlier_mark() -> None:
    scope: dict = {}
    mark_rejected(scope)
    mark_unauthenticated(scope)

    assert authentication_outcome_of(scope) is AuthenticationOutcome.REJECTED


def _request_from(client: tuple[str, int] | None) -> Request:
    return Request(
        {"type": "http", "method": "POST", "path": "/", "headers": [], "client": client}
    )


def test_outside_a_tool_call_the_source_address_is_the_requests_own_peer() -> None:
    assert source_address_of(_request_from(("198.51.100.7", 50000))) == "198.51.100.7"
    assert source_address_of(_request_from(None)) is None


def test_inside_a_tool_call_the_source_address_is_the_agents() -> None:
    in_process = _request_from(("127.0.0.1", 123))

    with mcp_tool_call("203.0.113.9", origin=None, through_mcp_endpoint=True):
        assert source_address_of(in_process) == "203.0.113.9"
    with mcp_tool_call("203.0.113.10", origin=None, through_mcp_endpoint=False):
        assert source_address_of(in_process) == "203.0.113.10"
    # An agent address nobody knows is no address, never the in-process peer.
    with mcp_tool_call(None, origin=None, through_mcp_endpoint=True):
        assert source_address_of(in_process) is None

    assert source_address_of(in_process) == "127.0.0.1"


def test_the_origin_is_the_one_the_agent_dialled_never_this_process() -> None:
    in_process = Request(
        {
            "type": "http",
            "method": "POST",
            "scheme": "http",
            "path": "/",
            "headers": [(b"host", b"___probe___"), (b"x-forwarded-proto", b"https")],
        }
    )
    assert origin_of(in_process) == "https://___probe___"

    with mcp_tool_call(None, origin="https://192.0.2.20:3443", through_mcp_endpoint=True):
        assert origin_of(in_process) == "https://192.0.2.20:3443"
    with mcp_tool_call(None, origin=None, through_mcp_endpoint=False):
        assert origin_of(in_process) is None

    assert origin_from_headers("192.0.2.20:3443", None, "http") == "http://192.0.2.20:3443"
    assert origin_from_headers(None, "https", "http") is None


def test_only_a_tool_call_through_the_mcp_endpoint_came_through_it() -> None:
    assert came_through_mcp_endpoint() is False

    with mcp_tool_call("203.0.113.9", origin=None, through_mcp_endpoint=True):
        assert came_through_mcp_endpoint() is True
    # The built-in DevOps agent sets the same mark and never passes the endpoint.
    with mcp_tool_call("203.0.113.9", origin=None, through_mcp_endpoint=False):
        assert came_through_mcp_endpoint() is False

    assert came_through_mcp_endpoint() is False
