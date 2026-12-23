"""The limit on different control plane API keys that do not work, per source address.

Guessing is refused before the key is checked, on the API and the MCP endpoint alike; a
key that worked, and a client that repeats one wrong key, are never held up by it.
"""

from __future__ import annotations

import uuid
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient
from starlette.requests import Request

from control_plane import auth, database
from control_plane.auth import hash_control_plane_api_key
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.failed_key_limit import (
    FAILED_KEY_LIMIT,
    FAILED_KEY_WINDOW_SECONDS,
    MAXIMUM_ADDRESSES,
    FailedKeyLimit,
    failed_key_limit,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADDRESS = "192.0.2.7"


class _Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


def _exhausted(address: str = ADDRESS) -> tuple[FailedKeyLimit, _Clock]:
    clock = _Clock()
    limit = FailedKeyLimit(clock)
    for number in range(FAILED_KEY_LIMIT):
        assert limit.seconds_until_checked(address, f"wrong-{number}") is None
    return limit, clock


def test_a_new_key_is_refused_after_the_limit_until_the_oldest_failure_is_old() -> None:
    limit, clock = _exhausted()
    clock.now += 60
    assert limit.seconds_until_checked(ADDRESS, "one-more") == FAILED_KEY_WINDOW_SECONDS - 60
    assert limit.seconds_until_checked("192.0.2.8", "one-more") is None
    clock.now += FAILED_KEY_WINDOW_SECONDS - 60
    assert limit.seconds_until_checked(ADDRESS, "one-more") is None


def test_one_wrong_key_repeated_counts_once_and_keeps_its_own_answer() -> None:
    limit = FailedKeyLimit(_Clock())
    for _ in range(FAILED_KEY_LIMIT * 3):
        assert limit.seconds_until_checked(ADDRESS, "revoked") is None
    assert limit.seconds_until_checked(ADDRESS, "another") is None
    limit, _clock = _exhausted()
    assert limit.seconds_until_checked(ADDRESS, "wrong-0") is None


def test_a_key_that_worked_is_checked_while_its_address_is_held_up() -> None:
    clock = _Clock()
    limit = FailedKeyLimit(clock)
    assert limit.seconds_until_checked(ADDRESS, "works") is None
    limit.verified(ADDRESS, "works")
    for number in range(FAILED_KEY_LIMIT):
        assert limit.seconds_until_checked(ADDRESS, f"wrong-{number}") is None
    assert limit.seconds_until_checked(ADDRESS, "works") is None
    assert limit.seconds_until_checked(ADDRESS, "new") is not None


def test_a_check_that_broke_off_does_not_count() -> None:
    limit = FailedKeyLimit(_Clock())
    for number in range(FAILED_KEY_LIMIT * 2):
        assert limit.seconds_until_checked(ADDRESS, f"unknown-{number}") is None
        limit.not_checked(ADDRESS, f"unknown-{number}")


def test_an_ipv6_network_is_one_address_and_a_mapped_ipv4_address_is_itself() -> None:
    limit, _clock = _exhausted("2001:db8:1:2::1")
    assert limit.seconds_until_checked("2001:db8:1:2:ffff::9", "new") is not None
    assert limit.seconds_until_checked("2001:db8:1:3::1", "new") is None
    limit, _clock = _exhausted("192.0.2.7")
    assert limit.seconds_until_checked("::ffff:192.0.2.7", "new") is not None


def test_many_addresses_do_not_grow_the_memory_without_bound() -> None:
    limit = FailedKeyLimit(_Clock())
    for number in range(MAXIMUM_ADDRESSES + 5):
        limit.seconds_until_checked(f"address-{number}", "wrong")
    assert len(limit._failed) == MAXIMUM_ADDRESSES


@pytest.fixture
async def application(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main

    engine, sessions = await create_sqlite_sessions(tmp_path / "limit.sqlite")
    monkeypatch.setattr(database, "session_factory", sessions)

    async def override_get_session():
        async with sessions() as session:
            yield session

    main.fastapi_app.dependency_overrides[get_session] = override_get_session
    yield main
    main.fastapi_app.dependency_overrides.clear()
    await engine.dispose()


async def test_the_api_and_the_mcp_endpoint_share_one_limit(application) -> None:
    async with application.run_mcp_session_manager(), AsyncClient(
        transport=ASGITransport(app=application.fastapi_app, client=(ADDRESS, 4711)),
        base_url="http://test",
    ) as client:

        async def ask(path: str, key: str):
            return await client.post(
                path, json={}, headers={"Authorization": f"Bearer ___probe___-{key}"}
            )

        for number in range(FAILED_KEY_LIMIT):
            answer = await ask("/api/v1/logs/list", f"wrong-{number}")
            assert answer.status_code == 401, answer.text
        for path in ("/api/v1/logs/list", "/mcp"):
            answer = await ask(path, f"new-{uuid.uuid4()}")
            assert answer.status_code == 429, (path, answer.text)
            assert 0 < int(answer.headers["retry-after"]) <= FAILED_KEY_WINDOW_SECONDS
            assert "www-authenticate" not in answer.headers
            detail = answer.json()["detail"]
            assert "was not checked" in detail and ADDRESS in detail and "Try again with the same key in" in detail
        repeated = await ask("/api/v1/logs/list", "wrong-0")
        assert repeated.status_code == 401
        assert "unknown or has been revoked" in repeated.json()["detail"]


async def test_a_failure_of_the_check_itself_leaves_nothing_counted(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def broken(*_arguments):
        raise ConnectionError("___probe___ the database did not answer")

    monkeypatch.setattr(auth, "_control_plane_api_key_user", broken)
    request = Request({"type": "http", "headers": [], "client": (ADDRESS, 1)})
    for number in range(FAILED_KEY_LIMIT + 1):
        with pytest.raises(ConnectionError):
            await auth._verified_control_plane_api_key_user(request, f"key-{number}", None)  # type: ignore[arg-type]
    digest = hash_control_plane_api_key("after")
    assert failed_key_limit.seconds_until_checked(ADDRESS, digest) is None
