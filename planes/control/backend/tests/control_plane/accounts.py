"""Accounts for tests: a ``User`` holding roles, and the rows that store one.

A test that stands in for authentication (``dependency_overrides[require_user]``) hands
the route a ``User``; what the account may do is its permissions, so the ``User`` is
built from roles here the way ``require_user`` builds it, never with permissions typed
by hand.
"""

import uuid
from datetime import UTC, datetime

from control_plane.auth import user_from_roles
from control_plane.models import UserRoleRow, UserRow
from control_plane.permissions import Role
from control_plane.request_identity import AuthenticationMethod
from control_plane.schemas import User


def account(
    username: str = "___probe___account",
    *roles: Role,
    user_id: uuid.UUID | None = None,
    email: str | None = None,
    authentication_method: AuthenticationMethod = AuthenticationMethod.SESSION,
) -> User:
    """A signed-in account holding ``roles`` (an Operator when none are named)."""
    row = UserRow(user_id=user_id or uuid.uuid4(), username=username, email=email)
    return user_from_roles(row, frozenset(roles or (Role.OPERATOR,)), authentication_method)


def administrator(username: str = "admin", **kwargs) -> User:
    return account(username, Role.ADMINISTRATOR, **kwargs)


def operator(username: str = "operator", **kwargs) -> User:
    return account(username, Role.OPERATOR, **kwargs)


def account_rows(
    username: str,
    *roles: Role,
    user_id: uuid.UUID | None = None,
    password_hash: str | None = "x",
    is_active: bool = True,
    account_kind: str = "person",
    created_at: datetime | None = None,
    **columns,
) -> list[UserRow | UserRoleRow]:
    """The rows of one account and its roles, account first. The models declare no
    relationship between them, so one flush does not order the account's insert before
    its roles': flush the account first (``store_account`` does)."""
    user_id = user_id or uuid.uuid4()
    user_row = UserRow(
        user_id=user_id,
        username=username,
        password_hash=password_hash,
        is_active=is_active,
        account_kind=account_kind,
        created_at=created_at or datetime.now(UTC),
        **columns,
    )
    return [user_row, *(UserRoleRow(user_id=user_id, role=role.value) for role in roles or (Role.OPERATOR,))]


async def store_account(session, username: str, *roles: Role, **kwargs) -> UserRow:
    """Store one account and its roles: the account first, flushed, then its roles."""
    user_row, *role_rows = account_rows(username, *roles, **kwargs)
    assert isinstance(user_row, UserRow)
    session.add(user_row)
    await session.flush()
    session.add_all(role_rows)
    await session.flush()
    return user_row
