"""The request's authentication marks, as the error trace policy reads them back: typed
on both sides, so a reader never compares a raw string against a value nobody writes."""

from control_plane.request_identity import (
    AuthenticationMethod,
    AuthenticationOutcome,
    authenticated_identity,
    authentication_method_of,
    authentication_outcome_of,
    mark_authenticated,
    mark_rejected,
    mark_unauthenticated,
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
