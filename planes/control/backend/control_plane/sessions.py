"""The browser session's length, read while the control plane runs.

Starlette's ``SessionMiddleware`` signs the session cookie and checks its age against a
length fixed when the application is built. The length here is a setting on the
Configuration page (``SESSION_MAX_AGE`` in the deployment overrides it), so it cannot be
fixed at build time. Starlette's middleware keeps signing the cookie, with the longest
allowed length as its own outer limit, and every reader of a session checks its age
against the length in effect: ``session_has_expired`` is that one check.

A session lasts its length from its sign-in, not from its last request: the time it
started is in the session (``session_started_at``), written by ``start_session`` and
never changed afterwards. A change of the length applies on the next request to every
session: shortening it signs out every session older than the new length.

A session also ends when its account's password changes
(``session_predates_password_change``).
"""

import time
from datetime import UTC, datetime
from typing import Any

#: The session key that holds when the session started (Unix seconds).
SESSION_STARTED_AT_KEY = "session_started_at"
#: The session key that holds the account's ``password_changed_at`` when the session
#: started (``password_change_marker``); absent while the password never changed.
PASSWORD_CHANGED_AT_KEY = "password_changed_at"


def password_change_marker(password_changed_at: datetime) -> str:
    """One spelling of ``users.password_changed_at`` for the session to carry. A driver
    that drops the zone (SQLite) returns the UTC wall time naive; the zone is restored,
    not guessed, so the same instant is always the same text."""
    if password_changed_at.tzinfo is None:
        password_changed_at = password_changed_at.replace(tzinfo=UTC)
    return password_changed_at.astimezone(UTC).isoformat()


def start_session(
    session: dict[str, Any], user_id: str, password_changed_at: datetime | None
) -> None:
    """Start a new browser session for ``user_id``: everything before it is cleared.

    ``password_changed_at`` is the account's (``users.password_changed_at``): the session
    lasts until the password changes again.
    """
    session.clear()
    session["user_id"] = user_id
    session[SESSION_STARTED_AT_KEY] = int(time.time())
    if password_changed_at is not None:
        session[PASSWORD_CHANGED_AT_KEY] = password_change_marker(password_changed_at)


def session_has_expired(session: dict[str, Any], max_age_seconds: int) -> bool:
    """Whether a session is older than the session length in effect.

    A session without its start time cannot be measured, so it counts as expired.
    """
    started_at = session.get(SESSION_STARTED_AT_KEY)
    if not isinstance(started_at, int):
        return True
    return int(time.time()) - started_at > max_age_seconds


def session_predates_password_change(
    session: dict[str, Any], password_changed_at: datetime | None
) -> bool:
    """Whether a session started before its account's password was last changed: a
    password change signs out every other session of the account.

    The session carries the account's ``password_changed_at`` from its start
    (``start_session``); a change writes a new value, so every session that carries
    another one is older than the change. A marker, not a time comparison: a sign-in
    in the same second as the change is told apart exactly.
    """
    if password_changed_at is None:
        return False
    return session.get(PASSWORD_CHANGED_AT_KEY) != password_change_marker(password_changed_at)
