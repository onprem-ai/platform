"""The four limits the test request failures are kept within, edited on the
Configuration page: GET /api/config/test-request-failures and its PUT."""

import json
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.schemas import User
from control_plane.settings_api import config_router
from control_plane.smoke_test_failures import (
    DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
    DEFAULT_MAX_COUNT,
    DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
    DEFAULT_RETENTION_DAYS,
    read_smoke_test_failure_retention,
)

from control_plane.permissions import Role
from tests.control_plane.accounts import account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PATH = "/api/config/test-request-failures"

DEFAULTS = {
    "default_retention_days": DEFAULT_RETENTION_DAYS,
    "default_error_message_max_characters": DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
    "default_max_count": DEFAULT_MAX_COUNT,
    "default_max_count_per_routing_model": DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
}

UNSET = {
    "smoke_test_failure_retention_days": None,
    "smoke_test_failure_error_message_max_characters": None,
    "smoke_test_failure_max_count": None,
    "smoke_test_failure_max_count_per_routing_model": None,
}

# Internal names that must never reach an operator-visible sentence.
INTERNAL_WORDS = ("smoke", "smoke_test_failures", "control_plane_settings", "routing_model")


def _user(role: Role) -> User:
    return account(f"___probe___{role.value}", role, user_id=uuid.uuid4())


@pytest.fixture
async def settings_api(tmp_path: Path):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "settings.sqlite"
    )

    application = FastAPI()
    application.include_router(config_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    state = SimpleNamespace(user=_user(Role.ADMINISTRATOR))
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: state.user

    async with AsyncClient(
        transport=ASGITransport(app=application),
        base_url="http://test",
    ) as client:
        yield SimpleNamespace(client=client, sessions=session_factory, state=state)

    await database_engine.dispose()


def _detail_text(response) -> str:
    """The sentences the operator reads: a validation error's ``msg`` items (their
    ``loc`` is the API field name, contract vocabulary), or the refusal's string."""
    detail = response.json()["detail"]
    # ensure_ascii=False: the text an operator reads, with its arrows unescaped.
    if isinstance(detail, list):
        return json.dumps([item["msg"] for item in detail], ensure_ascii=False)
    return json.dumps(detail, ensure_ascii=False)


def _assert_operator_sentence(response, *fragments: str) -> None:
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    text = _detail_text(response)
    for fragment in fragments:
        assert fragment in text, text
    # The next step, and where it lives.
    assert "Configuration → Diagnostics → Test request failures" in text, text
    for word in INTERNAL_WORDS:
        assert word not in text.lower(), text


@pytest.mark.asyncio
async def test_nothing_stored_answers_the_defaults(settings_api) -> None:
    response = await settings_api.client.get(PATH)

    assert response.status_code == 200
    assert response.json() == {**UNSET, **DEFAULTS}


@pytest.mark.asyncio
async def test_the_settings_round_trip_and_reach_the_retention_reader(settings_api) -> None:
    chosen = {
        "smoke_test_failure_retention_days": 7,
        "smoke_test_failure_error_message_max_characters": 2000,
        "smoke_test_failure_max_count": 500,
        "smoke_test_failure_max_count_per_routing_model": 50,
    }
    stored = await settings_api.client.put(PATH, json=chosen)

    assert stored.status_code == 200
    assert stored.json() == {**chosen, **DEFAULTS}
    assert (await settings_api.client.get(PATH)).json() == stored.json()
    async with settings_api.sessions() as session:
        retention = await read_smoke_test_failure_retention(session)
    assert retention.model_dump() == {
        "retention_days": 7,
        "error_message_max_characters": 2000,
        "max_count": 500,
        "max_count_per_routing_model": 50,
    }


@pytest.mark.asyncio
async def test_a_partial_put_keeps_the_fields_it_does_not_name(settings_api) -> None:
    await settings_api.client.put(
        PATH,
        json={
            "smoke_test_failure_retention_days": 7,
            "smoke_test_failure_error_message_max_characters": 2000,
            "smoke_test_failure_max_count": 500,
            "smoke_test_failure_max_count_per_routing_model": 50,
        },
    )

    # Absent: keep what is stored.
    changed = await settings_api.client.put(
        PATH, json={"smoke_test_failure_retention_days": 14}
    )
    assert changed.status_code == 200
    assert changed.json() == {
        "smoke_test_failure_retention_days": 14,
        "smoke_test_failure_error_message_max_characters": 2000,
        "smoke_test_failure_max_count": 500,
        "smoke_test_failure_max_count_per_routing_model": 50,
        **DEFAULTS,
    }

    # Explicitly null: back to the default.
    reset = await settings_api.client.put(
        PATH, json={"smoke_test_failure_error_message_max_characters": None}
    )
    assert reset.status_code == 200
    assert reset.json()["smoke_test_failure_error_message_max_characters"] is None
    assert reset.json()["smoke_test_failure_retention_days"] == 14
    async with settings_api.sessions() as session:
        retention = await read_smoke_test_failure_retention(session)
    assert retention.error_message_max_characters == DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS


@pytest.mark.asyncio
async def test_a_save_writes_one_audit_record_naming_what_changed(settings_api) -> None:
    await settings_api.client.put(PATH, json={"smoke_test_failure_max_count": 2000})

    async with settings_api.sessions() as session:
        records = (
            await session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "settings.test-request-failures.update"
                )
            )
        ).all()
    assert len(records) == 1
    assert records[0].parameters == {"smoke_test_failure_max_count": 2000}


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "field_name",
    [
        "smoke_test_failure_retention_days",
        "smoke_test_failure_max_count",
        "smoke_test_failure_max_count_per_routing_model",
    ],
)
@pytest.mark.parametrize("value", [0, -1])
async def test_a_count_that_is_not_positive_is_refused_with_the_next_step(
    settings_api, field_name: str, value: int
) -> None:
    response = await settings_api.client.put(PATH, json={field_name: value})

    _assert_operator_sentence(response, f"not {value}", "leave the field empty")
    assert (await settings_api.client.get(PATH)).json() == {**UNSET, **DEFAULTS}


@pytest.mark.asyncio
async def test_a_value_the_database_cannot_hold_is_refused_with_a_sentence(
    settings_api,
) -> None:
    response = await settings_api.client.put(
        PATH, json={"smoke_test_failure_retention_days": 2**31}
    )

    _assert_operator_sentence(response, "from 1 to 2147483647")


@pytest.mark.asyncio
@pytest.mark.parametrize("value", [499, 100_001, 0])
async def test_a_message_length_outside_its_range_is_refused_with_the_range(
    settings_api, value: int
) -> None:
    response = await settings_api.client.put(
        PATH, json={"smoke_test_failure_error_message_max_characters": value}
    )

    _assert_operator_sentence(response, "from 500 to 100000", f"not {value}")


@pytest.mark.asyncio
@pytest.mark.parametrize("value", [500, 100_000])
async def test_the_message_length_bounds_themselves_are_accepted(
    settings_api, value: int
) -> None:
    response = await settings_api.client.put(
        PATH, json={"smoke_test_failure_error_message_max_characters": value}
    )

    assert response.status_code == 200
    assert response.json()["smoke_test_failure_error_message_max_characters"] == value


@pytest.mark.asyncio
async def test_a_string_or_a_fraction_is_refused(settings_api) -> None:
    for value in ("30", 7.5, True):
        response = await settings_api.client.put(
            PATH, json={"smoke_test_failure_retention_days": value}
        )
        assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, value


@pytest.mark.asyncio
async def test_a_per_model_count_above_the_total_is_refused(settings_api) -> None:
    both = await settings_api.client.put(
        PATH,
        json={
            "smoke_test_failure_max_count": 50,
            "smoke_test_failure_max_count_per_routing_model": 60,
        },
    )
    _assert_operator_sentence(both, "(60)", "(50)", "lower the per-model number")

    equal = await settings_api.client.put(
        PATH,
        json={
            "smoke_test_failure_max_count": 60,
            "smoke_test_failure_max_count_per_routing_model": 60,
        },
    )
    assert equal.status_code == 200


@pytest.mark.asyncio
async def test_the_per_model_count_is_checked_against_the_default_total(settings_api) -> None:
    """Only one of the two named: the other is the default."""
    above = await settings_api.client.put(
        PATH,
        json={"smoke_test_failure_max_count_per_routing_model": DEFAULT_MAX_COUNT + 1},
    )
    _assert_operator_sentence(above, f"({DEFAULT_MAX_COUNT + 1})", f"({DEFAULT_MAX_COUNT})")

    below = await settings_api.client.put(
        PATH, json={"smoke_test_failure_max_count": DEFAULT_MAX_COUNT_PER_ROUTING_MODEL - 1}
    )
    _assert_operator_sentence(
        below,
        f"({DEFAULT_MAX_COUNT_PER_ROUTING_MODEL})",
        f"({DEFAULT_MAX_COUNT_PER_ROUTING_MODEL - 1})",
    )
    assert (await settings_api.client.get(PATH)).json() == {**UNSET, **DEFAULTS}


@pytest.mark.asyncio
async def test_the_per_model_count_is_checked_against_the_stored_total(settings_api) -> None:
    stored = await settings_api.client.put(
        PATH,
        json={
            "smoke_test_failure_max_count": 40,
            "smoke_test_failure_max_count_per_routing_model": 20,
        },
    )
    assert stored.status_code == 200

    above = await settings_api.client.put(
        PATH, json={"smoke_test_failure_max_count_per_routing_model": 41}
    )
    _assert_operator_sentence(above, "(41)", "(40)")

    # Resetting the per-model count to its default of 100 would exceed the stored 40.
    reset = await settings_api.client.put(
        PATH, json={"smoke_test_failure_max_count_per_routing_model": None}
    )
    _assert_operator_sentence(reset, f"({DEFAULT_MAX_COUNT_PER_ROUTING_MODEL})", "(40)")


@pytest.mark.asyncio
async def test_an_unknown_field_is_refused(settings_api) -> None:
    response = await settings_api.client.put(PATH, json={"retention_days": 7})

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


@pytest.mark.asyncio
async def test_saving_requires_an_administrator_and_reading_does_not(settings_api) -> None:
    settings_api.state.user = _user(Role.OPERATOR)

    read = await settings_api.client.get(PATH)
    assert read.status_code == 200

    refused = await settings_api.client.put(
        PATH, json={"smoke_test_failure_retention_days": 7}
    )
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in refused.json()["detail"]

    settings_api.state.user = _user(Role.ADMINISTRATOR)
    assert (await settings_api.client.get(PATH)).json() == {**UNSET, **DEFAULTS}
