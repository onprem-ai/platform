"""The setup gate counts humans: the seeded system user must not lock out setup.

The system user is installed by migration 0029 before any operator exists on
a fresh install. If the gate counted it, a brand-new deployment would answer
"Setup is complete" forever and the first operator could never create their
account -- exactly the bug the question "will it be installed on new
installs?" surfaced.
"""

from datetime import UTC, datetime
from pathlib import Path

import pytest

from control_plane.auth import _has_users
from control_plane.models import SYSTEM_USER_ID, SYSTEM_USERNAME, UserRoleRow, UserRow
from control_plane.permissions import Role
from tests.control_plane.accounts import account_rows
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


async def _seed(*accounts: list[UserRow | UserRoleRow], sessions) -> None:
    async with sessions() as session:
        for user_row, *role_rows in accounts:
            session.add(user_row)
            await session.flush()
            session.add_all(role_rows)
        await session.commit()


def _system_user() -> list[UserRow | UserRoleRow]:
    return account_rows(
        SYSTEM_USERNAME,
        Role.VIEWER,
        user_id=SYSTEM_USER_ID,
        password_hash=None,
        account_kind="service-account",
        created_at=datetime.now(UTC),
    )


def _operator() -> list[UserRow | UserRoleRow]:
    return account_rows(
        "admin", Role.ADMINISTRATOR, password_hash="irrelevant", created_at=datetime.now(UTC)
    )


async def test_an_empty_database_still_requires_setup(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "a.sqlite")
    try:
        async with sessions() as session:
            assert await _has_users(session) is False
    finally:
        await engine.dispose()


async def test_the_system_user_alone_does_not_count_as_a_user(tmp_path: Path) -> None:
    """The regression: a fresh install has only the system user, and setup must stay open."""
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "b.sqlite")
    try:
        await _seed(_system_user(), sessions=sessions)
        async with sessions() as session:
            assert await _has_users(session) is False, (
                "the seeded system user must not satisfy the setup gate, or a "
                "fresh install can never create its first operator account"
            )
    finally:
        await engine.dispose()


async def test_a_human_user_satisfies_the_gate(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "c.sqlite")
    try:
        await _seed(_system_user(), _operator(), sessions=sessions)
        async with sessions() as session:
            assert await _has_users(session) is True
    finally:
        await engine.dispose()


async def test_the_seeded_system_user_has_no_password(tmp_path: Path) -> None:
    """Why the system user cannot log in: it is seeded with no password (NULL), and
    password sign-in refuses an account without one before asking the hasher."""
    from control_plane.service_api_keys import _ensure_system_user

    engine, sessions = await create_sqlite_sessions(Path(tmp_path) / "d.sqlite")
    try:
        async with sessions() as session:
            await _ensure_system_user(session)
        async with sessions() as session:
            system_user = await session.get(UserRow, SYSTEM_USER_ID)
            assert system_user is not None
            assert system_user.password_hash is None
    finally:
        await engine.dispose()
