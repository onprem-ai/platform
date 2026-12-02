"""A ``require_user`` override that leaves the marks the real one leaves.

Many tests replace ``require_user`` with a lambda returning a user; the route's
``require_permission`` check then runs against that user's roles. The real
``require_user`` also marks the request as authenticated for the error trace policy
(``control_plane.request_identity``); a lambda does not, so the policy would read the
request as unauthenticated and write no error report for it. ``authenticated_as`` is the
override that does both.
"""

from collections.abc import Awaitable, Callable

from starlette.requests import Request

from control_plane.request_identity import mark_authenticated
from control_plane.schemas import User


def authenticated_as(user: User) -> Callable[[Request], Awaitable[User]]:
    """A dependency answering ``user`` and marking the request as theirs."""

    async def _authenticated(request: Request) -> User:
        mark_authenticated(
            request.scope,
            credential="control_plane_api_key"
            if user.authentication_method == "control_plane_api_key"
            else "session",
            user_id=str(user.user_id),
            username=user.username,
        )
        return user

    return _authenticated
