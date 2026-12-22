"""Agent access by confirmation: the ticket, the two-part key, the confirmation of
identity and the instructions (docs/architecture/authentication.md).

The real authentication runs, as in the control plane API key tests: a signed-in
browser session copies the instructions, the test plays the agent (it makes a first
half and its digest), the session confirms, and the joined key is presented as
``Authorization: Bearer``.
"""

import base64
import hashlib
import hmac
import json
import re
import secrets
import time
import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import Depends, FastAPI, HTTPException, status
from httpx import ASGITransport, AsyncClient, Response
from sqlalchemy import delete, func, select
from starlette.middleware.sessions import SessionMiddleware

import control_plane.control_plane_api_keys as control_plane_api_keys_module
from control_plane.agent_access import (
    AGENT_ACCESS_TICKET_SECONDS,
    AgentAccessTicketRefused,
    agent_access_instructions,
    check_agent_access_ticket,
    issue_agent_access_ticket,
    key_second_half,
)
from control_plane.audit import _redact_parameters
from control_plane.auth import (
    hash_control_plane_api_key,
    password_hash,
    require_user,
    router as auth_router,
    two_part_control_plane_api_key_digest,
)
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.http import _body_as_captured
from control_plane.models import (
    CertificateAuthorityRow,
    ControlPlaneApiKeyRow,
    ControlPlaneAuditLogRow,
)
from control_plane.permissions import PRIVILEGED_PERMISSIONS, Permission, Role, permissions_of_roles
from control_plane.schemas import User
from control_plane.sessions import SESSION_STARTED_AT_KEY
from tests.control_plane.accounts import account, store_account
from tests.control_plane.operator_message_support import assert_is_operator_layout
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

ADMIN_USERNAME = "admin"
ADMIN_PASSWORD = "a-long-enough-password"
OPERATOR_USERNAME = "operator"
OPERATOR_PASSWORD = "another-long-enough-password"

SIGNING_SECRET = "___probe___-session-secret"
#: The address the test clients' requests come from (httpx's ASGI transport).
OWN_ADDRESS = "127.0.0.1"

CREATE = "/api/v1/control-plane/api-keys/create"
LIST = "/api/v1/control-plane/api-keys/list"
INSTRUCTIONS = "/api/v1/control-plane/api-keys/agent-access-instructions/get"

#: Leaves a field out of a request body the helpers would otherwise fill.
_OMIT = object()


@pytest.fixture
def signing_secret(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> str:
    """The control plane's signing secret, as a file of this test's own."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text(SIGNING_SECRET, encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    return SIGNING_SECRET


def _application(sessions) -> FastAPI:
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key=SIGNING_SECRET)
    application.include_router(auth_router)
    application.include_router(control_plane_api_keys_module.router)

    @application.get("/probe/user")
    async def probe_user(user: User = Depends(require_user)) -> dict:
        return {"username": user.username, "authentication_method": user.authentication_method}

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch, signing_secret: str):
    """A signed-in administrator's browser, an agent's client without a session, the
    database sessions and the application."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "agent-access.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    application = _application(sessions)
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        await _add_active_root(sessions)
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as agent:
            yield browser, agent, sessions, application
    await engine.dispose()


#: A root certificate's text as the instructions carry it; not a certificate, so it can
#: never be taken for a real one.
ROOT_CERTIFICATE_PEM = (
    "-----BEGIN CERTIFICATE-----\nX19fcHJvYmVfX18gcm9vdCBjZXJ0aWZpY2F0ZQ==\n-----END CERTIFICATE-----\n"
)


async def _add_active_root(sessions) -> None:
    """The active root certificate, which the instructions carry."""
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            CertificateAuthorityRow(
                certificate_authority_id=uuid.uuid4(),
                common_name="___probe___ root",
                certificate_pem=ROOT_CERTIFICATE_PEM,
                sha256_fingerprint="0" * 64,
                encrypted_private_key="___probe___",
                state="active",
                not_valid_before=now,
                not_valid_after=now + timedelta(days=1),
                created_at=now,
            )
        )
        await database_session.commit()


@asynccontextmanager
async def _signed_in(
    application: FastAPI, username: str, password: str, *, address: str = OWN_ADDRESS
) -> AsyncIterator[AsyncClient]:
    """A browser session of its own, whose requests come from ``address``."""
    async with AsyncClient(
        transport=ASGITransport(app=application, client=(address, 40000)),
        base_url="http://test",
    ) as client:
        response = await client.post(
            "/api/auth/login", json={"username": username, "password": password}
        )
        assert response.status_code == status.HTTP_200_OK, response.text
        yield client


async def _add_operator(sessions) -> None:
    async with sessions() as database_session:
        await store_account(
            database_session,
            OPERATOR_USERNAME,
            Role.OPERATOR,
            password_hash=password_hash.hash(OPERATOR_PASSWORD),
            created_at=datetime.now(UTC),
        )
        await database_session.commit()


def _bearer(control_plane_api_key: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {control_plane_api_key}"}


def _new_first_half() -> tuple[str, str]:
    """A first half as the instructions make it, and its digest as the agent computes it."""
    first_half = f"onprem-cp-{secrets.token_urlsafe(30)}"
    return first_half, hashlib.sha256(first_half.encode("utf-8")).hexdigest()


async def _ticket(client: AsyncClient, **request_arguments) -> str:
    """The ticket in freshly copied instructions, as the agent's link carries it."""
    response = await client.get(INSTRUCTIONS, **request_arguments)
    assert response.status_code == status.HTTP_200_OK, response.text
    found = re.search(r"&ticket=([A-Za-z0-9_.\-]+)&name=", response.json()["instructions_markdown"])
    assert found is not None, "the instructions hold the ticket in the link they print"
    return found.group(1)


def _two_part_body(agent_key_half_digest: object, agent_access_ticket: object, **changes) -> dict:
    """What the confirm page sends for a key that works 8 hours from the browser's own
    address; ``changes`` replace fields, and ``_OMIT`` leaves one out."""
    body = {
        "name": "agent-probe",
        "agent_key_half_digest": agent_key_half_digest,
        "agent_access_ticket": agent_access_ticket,
        "lifetime_hours": 8,
        "allowed_source_ranges": [OWN_ADDRESS],
        **changes,
    }
    return {field: value for field, value in body.items() if value is not _OMIT}


async def _allow(client: AsyncClient, agent_key_half_digest: str, **changes) -> Response:
    """Copy the instructions and confirm the agent's link, in ``client``'s session."""
    ticket = changes.pop("agent_access_ticket", None) or await _ticket(client)
    return await client.post(CREATE, json=_two_part_body(agent_key_half_digest, ticket, **changes))


async def _key_names(sessions) -> list[str]:
    async with sessions() as database_session:
        return list((await database_session.scalars(select(ControlPlaneApiKeyRow.name))).all())


# --- The two halves --------------------------------------------------------------------


def test_the_digest_of_a_two_part_key_has_one_spelling(signing_secret: str) -> None:
    """Pinned with one example, computed here with nothing but hashlib and hmac: the
    second half comes from the signing secret under its own purpose label, and the
    stored digest is the SHA-256 of the first half's digest, a dot and the second half."""
    first_half = "onprem-cp-___probe___first-half"
    first_half_digest = hashlib.sha256(first_half.encode("utf-8")).hexdigest()
    purpose_key = hmac.new(
        signing_secret.encode("utf-8"),
        b"onprem-ai:control-plane:agent-key-second-half:v1",
        hashlib.sha256,
    ).digest()
    second_half = base64.b32encode(
        hmac.new(purpose_key, first_half_digest.encode("utf-8"), hashlib.sha256).digest()
    ).decode("ascii")[:10]
    stored_digest = hashlib.sha256(f"{first_half_digest}.{second_half}".encode("utf-8")).hexdigest()

    assert first_half_digest == "1ddbf0f30d48479a9a263d2ace77ecd490294c03ffc96eddf698541f58d18fef"
    assert second_half == "XIKPRFKF3V"
    assert stored_digest == "aeffdc094bc9533200f51ebe00bb02c807636bdccfab5d4f82d717269e646249"
    assert key_second_half(first_half_digest) == second_half
    assert two_part_control_plane_api_key_digest(first_half_digest, second_half) == stored_digest
    # The verifier splits a presented key of this shape at its dot and arrives at the same digest.
    assert hash_control_plane_api_key(f"{first_half}.{second_half}") == stored_digest
    # A key without a dot is digested as ever: the SHA-256 of the key.
    assert hash_control_plane_api_key(first_half) == first_half_digest
    # So is a key of any other shape that holds a dot: a key a provisioning system made
    # itself keeps the digest it always had.
    for whole_key in ("___probe___.provisioned.key", f"{first_half}.short"):
        assert (
            hash_control_plane_api_key(whole_key)
            == hashlib.sha256(whole_key.encode("utf-8")).hexdigest()
        )
    # The text the stored digest is made of is no key: it has the two-part shape, so it
    # is digested the two-part way and misses. Only the first half itself opens the key.
    assert hash_control_plane_api_key(f"{first_half_digest}.{second_half}") != stored_digest


def test_the_second_half_is_ten_base32_characters_and_depends_on_the_signing_secret(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, signing_secret: str
) -> None:
    _first_half, first_half_digest = _new_first_half()
    second_half = key_second_half(first_half_digest)

    assert re.fullmatch(r"[A-Z2-7]{10}", second_half)
    assert key_second_half(first_half_digest) == second_half
    assert key_second_half(_new_first_half()[1]) != second_half
    other_secret_path = tmp_path / "another-session-key"
    other_secret_path.write_text("___probe___-another-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(other_secret_path))
    assert key_second_half(first_half_digest) != second_half


async def test_a_two_part_key_answers_only_its_second_half_and_stores_only_the_digest_of_both(
    harness,
) -> None:
    browser, agent, sessions, _application = harness
    first_half, first_half_digest = _new_first_half()

    created = await _allow(browser, first_half_digest)

    assert created.status_code == status.HTTP_201_CREATED, created.text
    answer = created.json()
    assert answer["key"] is None
    second_half = answer["key_second_half"]
    assert re.fullmatch(r"[A-Z2-7]{10}", second_half)
    assert answer["key_prefix"] is None
    assert answer["secret_stored"] is False
    assert answer["name"] == "agent-probe"
    assert answer["allowed_source_ranges"] == [f"{OWN_ADDRESS}/32"]
    assert datetime.fromisoformat(answer["expires_at"]) - datetime.fromisoformat(
        answer["created_at"]
    ) == timedelta(hours=8)
    async with sessions() as database_session:
        row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert row is not None
    assert row.key_digest == hash_control_plane_api_key(f"{first_half}.{second_half}")
    assert row.key_prefix is None
    assert row.encrypted_secret_value is None
    # No half and no digest of one half is stored.
    assert row.key_digest not in {first_half_digest, hash_control_plane_api_key(second_half)}

    accepted = await agent.get("/probe/user", headers=_bearer(f"{first_half}.{second_half}"))
    assert accepted.status_code == status.HTTP_200_OK, accepted.text
    assert accepted.json() == {
        "username": ADMIN_USERNAME,
        "authentication_method": "control_plane_api_key",
    }


async def test_neither_half_alone_nor_a_wrong_second_half_is_a_key(harness) -> None:
    browser, agent, _sessions, _application = harness
    first_half, first_half_digest = _new_first_half()
    created = await _allow(browser, first_half_digest)
    assert created.status_code == status.HTTP_201_CREATED, created.text
    second_half = created.json()["key_second_half"]
    wrong_second_half = ("A" if second_half[0] != "A" else "B") + second_half[1:]

    for presented in (
        first_half,
        second_half,
        f"{first_half}.",
        f"{first_half}.{wrong_second_half}",
        f"{first_half}.{second_half.lower()}",
        f"{first_half_digest}.{second_half}",
    ):
        refused = await agent.get("/probe/user", headers=_bearer(presented))
        assert refused.status_code == status.HTTP_401_UNAUTHORIZED, presented
        assert "unknown or has been revoked" in refused.json()["detail"]


async def test_a_link_works_once_for_every_user_alike(harness) -> None:
    browser, _agent, sessions, application = harness
    await _add_operator(sessions)
    _first_half, first_half_digest = _new_first_half()
    first = await _allow(browser, first_half_digest, name="agent-first")
    assert first.status_code == status.HTTP_201_CREATED, first.text

    second_click = await _allow(browser, first_half_digest, name="agent-first")
    under_another_name = await _allow(browser, first_half_digest, name="agent-second")
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        by_another_user = await _allow(operator, first_half_digest, name="agent-third")

    details = set()
    for refused in (second_click, under_another_name, by_another_user):
        assert refused.status_code == status.HTTP_409_CONFLICT, refused.text
        detail = refused.json()["detail"]
        assert_is_operator_layout(detail)
        assert detail.startswith("This link has been used already.")
        assert "Copy the instructions again under Settings → MCP access" in detail
        assert "makes a new first half" in detail
        # Never the existing key, its owner or the digest.
        assert "agent-first" not in detail
        assert ADMIN_USERNAME not in detail
        assert first_half_digest not in detail
        details.add(detail)
    assert len(details) == 1, "the refusal is the same text for every user"
    assert await _key_names(sessions) == ["agent-first"]


async def test_two_requests_with_one_link_at_once_leave_one_key_and_a_refusal(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Both requests pass the check that no key has the digest; the second then fails on
    the unique digest, and is refused as a used link, never answered with a 500."""
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()
    first = await _allow(browser, first_half_digest, name="agent-first")
    assert first.status_code == status.HTTP_201_CREATED, first.text

    really_has_the_digest = control_plane_api_keys_module.a_control_plane_api_key_has_the_digest
    checks = 0

    async def not_seen_by_the_first_check(database_session, key_digest: str) -> bool:
        nonlocal checks
        checks += 1
        if checks == 1:
            return False
        return await really_has_the_digest(database_session, key_digest)

    monkeypatch.setattr(
        control_plane_api_keys_module,
        "a_control_plane_api_key_has_the_digest",
        not_seen_by_the_first_check,
    )
    raced = await _allow(browser, first_half_digest, name="agent-raced")

    assert raced.status_code == status.HTTP_409_CONFLICT, raced.text
    assert raced.json()["detail"].startswith("This link has been used already.")
    assert checks == 2, "the unique violation was read as a used link by checking again"
    assert await _key_names(sessions) == ["agent-first"]


@pytest.mark.parametrize(
    "agent_key_half_digest",
    [
        "1DDBF0F30D48479A9A263D2ACE77ECD490294C03FFC96EDDF698541F58D18FEF",  # uppercase
        "1ddbf0f30d48479a9a263d2ace77ecd490294c03ffc96eddf698541f58d18fe",  # 63 characters
        "1ddbf0f30d48479a9a263d2ace77ecd490294c03ffc96eddf698541f58d18fef0",  # 65
        "onprem-cp-___probe___first-half",  # the first half itself
        "",
    ],
)
async def test_a_digest_outside_its_shape_is_refused_in_words(
    harness, agent_key_half_digest: str
) -> None:
    browser, _agent, sessions, _application = harness

    refused = await _allow(browser, agent_key_half_digest)

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
    detail = refused.json()["detail"]
    assert isinstance(detail, str), "a refusal in words, not a schema pattern error"
    assert_is_operator_layout(detail)
    assert "exactly 64 lowercase hexadecimal characters" in detail
    if agent_key_half_digest:
        assert agent_key_half_digest not in detail
    assert await _key_names(sessions) == []


# --- A two-part key always ends ---------------------------------------------------------


@pytest.mark.parametrize(
    ("lifetime", "address_limit", "expected_words"),
    [
        ({"lifetime_hours": _OMIT}, [OWN_ADDRESS], "no lifetime was given"),
        ({"lifetime_hours": _OMIT, "lifetime_days": None}, [OWN_ADDRESS], "never expires"),
        ({"lifetime_hours": _OMIT, "lifetime_days": 8}, [OWN_ADDRESS], "at most 168 hours"),
        ({"lifetime_hours": 25}, _OMIT, "without an address limit works for at most 24 hours"),
        ({"lifetime_hours": 25}, None, "without an address limit works for at most 24 hours"),
        (
            {"lifetime_hours": _OMIT, "lifetime_days": 2},
            _OMIT,
            "without an address limit works for at most 24 hours",
        ),
    ],
)
async def test_a_two_part_key_that_would_not_end_in_time_is_refused(
    harness, lifetime: dict, address_limit, expected_words: str
) -> None:
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()

    # The password is given, so the refusal is the lifetime's and not the confirmation's.
    refused = await _allow(
        browser,
        first_half_digest,
        allowed_source_ranges=address_limit,
        password=ADMIN_PASSWORD,
        **lifetime,
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    assert detail.startswith("The control plane API key was not created.")
    assert expected_words in detail
    assert "lifetime_hours" in detail, "the next step names the field to give"
    assert await _key_names(sessions) == []


@pytest.mark.parametrize(
    ("lifetime", "address_limit", "expected_lifetime"),
    [
        ({"lifetime_hours": 1}, [OWN_ADDRESS], timedelta(hours=1)),
        ({"lifetime_hours": 168}, [OWN_ADDRESS], timedelta(hours=168)),
        ({"lifetime_hours": _OMIT, "lifetime_days": 7}, [OWN_ADDRESS], timedelta(days=7)),
        ({"lifetime_hours": 24}, _OMIT, timedelta(hours=24)),
        ({"lifetime_hours": _OMIT, "lifetime_days": 1}, None, timedelta(days=1)),
    ],
)
async def test_a_two_part_key_works_up_to_seven_days_and_one_day_without_an_address_limit(
    harness, lifetime: dict, address_limit, expected_lifetime: timedelta
) -> None:
    browser, _agent, _sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()

    created = await _allow(
        browser,
        first_half_digest,
        allowed_source_ranges=address_limit,
        password=ADMIN_PASSWORD,
        **lifetime,
    )

    assert created.status_code == status.HTTP_201_CREATED, created.text
    answer = created.json()
    assert datetime.fromisoformat(answer["expires_at"]) - datetime.fromisoformat(
        answer["created_at"]
    ) == expected_lifetime


async def test_a_stored_copy_of_a_two_part_key_is_refused(harness) -> None:
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()

    refused = await _allow(browser, first_half_digest, store_secret_value=True)

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    assert "never has the whole of a two-part key" in detail
    assert "Leave store_secret_value out" in detail
    assert await _key_names(sessions) == []


# --- The audit record -------------------------------------------------------------------


async def test_the_audit_record_says_two_part_key_and_holds_no_secret(harness) -> None:
    browser, _agent, sessions, _application = harness
    first_half, first_half_digest = _new_first_half()
    ticket = await _ticket(browser)
    created = await _allow(browser, first_half_digest, agent_access_ticket=ticket, password=ADMIN_PASSWORD)
    assert created.status_code == status.HTTP_201_CREATED, created.text
    second_half = created.json()["key_second_half"]
    whole = await browser.post(CREATE, json={"name": "made-whole"})
    assert whole.status_code == status.HTTP_201_CREATED, whole.text

    async with sessions() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "control-plane-api-key.create"
                )
            )
        ).all()
    by_name = {record.parameters["name"]: record for record in records}
    two_part = by_name["agent-probe"]
    assert two_part.parameters == {
        "name": "agent-probe",
        "store_secret_value": False,
        "two_part_key": True,
        "lifetime_hours": 8,
        "allowed_source_ranges": [f"{OWN_ADDRESS}/32"],
        "scopes": ["all-of-account"],
    }
    assert two_part.client_ip == OWN_ADDRESS
    assert two_part.actor_username == ADMIN_USERNAME
    assert by_name["made-whole"].parameters["two_part_key"] is False
    written = json.dumps(
        [two_part.parameters, two_part.trigger, two_part.targets, two_part.outcome_reason]
    )
    for secret in (first_half, first_half_digest, second_half, ticket, ADMIN_PASSWORD):
        assert secret not in written


def test_the_audit_log_never_writes_a_half_a_digest_of_one_or_a_ticket() -> None:
    assert _redact_parameters(
        {
            "name": "agent-probe",
            "key_second_half": "XIKPRFKF3V",
            "agent_key_half_digest": "1ddb",
            "agent_access_ticket": "___probe___",
            "password": "___probe___",
            "nested": {"key_second_half": "XIKPRFKF3V", "two_part_key": True},
        }
    ) == {"name": "agent-probe", "nested": {"two_part_key": True}}


def test_an_error_report_never_captures_the_password_the_ticket_or_the_digest() -> None:
    body = json.dumps(
        {
            "name": "agent-probe",
            "agent_key_half_digest": "1ddbf0f30d48479a9a263d2ace77ecd490294c03ffc96eddf698541f58d18fef",
            "agent_access_ticket": "___probe___-ticket",
            "password": "short",
            "lifetime_hours": 8,
        }
    )

    captured = _body_as_captured(CREATE, body)

    assert captured is not None
    assert "agent-probe" in captured
    for secret in ("1ddbf0f3", "___probe___-ticket", "short"):
        assert secret not in captured


# --- The ticket -------------------------------------------------------------------------


def test_a_ticket_works_for_fifteen_minutes_and_not_one_second_longer(
    signing_secret: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    user_id = uuid.uuid4()
    copied_at = 1_800_000_000
    monkeypatch.setattr(time, "time", lambda: copied_at)
    ticket, expires_at = issue_agent_access_ticket(user_id)

    assert AGENT_ACCESS_TICKET_SECONDS == 15 * 60
    assert expires_at == datetime.fromtimestamp(copied_at + 15 * 60, UTC)
    check_agent_access_ticket(ticket, user_id)
    monkeypatch.setattr(time, "time", lambda: copied_at + 15 * 60)
    check_agent_access_ticket(ticket, user_id)
    # Not single use: the same ticket was accepted twice.
    monkeypatch.setattr(time, "time", lambda: copied_at + 15 * 60 + 1)
    with pytest.raises(AgentAccessTicketRefused) as refused:
        check_agent_access_ticket(ticket, user_id)
    assert "expired" in refused.value.cause
    assert "15 minutes" in refused.value.cause
    assert any("Settings → MCP access" in step for step in refused.value.fix)


def test_a_ticket_is_no_recovery_link_and_a_recovery_link_is_no_ticket(
    signing_secret: str,
) -> None:
    """Both are signed with the same secret, each under its own purpose label."""
    from itsdangerous import BadSignature, URLSafeTimedSerializer

    from control_plane.recovery import _RECOVERY_LINK_SALT

    user_id = uuid.uuid4()
    ticket, _expires_at = issue_agent_access_ticket(user_id)
    recovery_serializer = URLSafeTimedSerializer(signing_secret, salt=_RECOVERY_LINK_SALT)

    with pytest.raises(BadSignature):
        recovery_serializer.loads(ticket)
    with pytest.raises(AgentAccessTicketRefused) as refused:
        check_agent_access_ticket(recovery_serializer.dumps({"user_id": str(user_id)}), user_id)
    assert "not valid" in refused.value.cause


async def test_a_ticket_older_than_fifteen_minutes_is_refused_by_the_create_route(
    harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()
    ticket = await _ticket(browser)
    copied_at = time.time()

    # The clock moves on; nothing sleeps. This is the test's last request: its answer
    # re-signs the session cookie at the moved time.
    monkeypatch.setattr(time, "time", lambda: copied_at + 15 * 60 + 2)
    refused = await _allow(browser, first_half_digest, agent_access_ticket=ticket)

    assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    assert detail.startswith("The control plane API key was not created.")
    assert "expired" in detail
    assert "Copy the instructions again under Settings → MCP access" in detail
    assert await _key_names(sessions) == []


async def test_another_users_ticket_and_a_ticket_that_is_none_are_refused(harness) -> None:
    browser, _agent, sessions, application = harness
    await _add_operator(sessions)
    _first_half, first_half_digest = _new_first_half()
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        operators_ticket = await _ticket(operator)

    another_users = await _allow(browser, first_half_digest, agent_access_ticket=operators_ticket)
    garbage = await _allow(browser, first_half_digest, agent_access_ticket="___probe___.not.a-ticket")
    own_ticket = await _ticket(browser)
    # One character of what the ticket says, so its signature no longer fits.
    changed = await _allow(
        browser,
        first_half_digest,
        agent_access_ticket=("A" if own_ticket[0] != "A" else "B") + own_ticket[1:],
    )

    assert another_users.status_code == status.HTTP_403_FORBIDDEN, another_users.text
    assert_is_operator_layout(another_users.json()["detail"])
    assert "copied by another account" in another_users.json()["detail"]
    assert OPERATOR_USERNAME not in another_users.json()["detail"]
    for refused in (garbage, changed):
        assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
        assert_is_operator_layout(refused.json()["detail"])
        assert "ticket is not valid" in refused.json()["detail"]
        assert "Copy the instructions again under Settings → MCP access" in refused.json()["detail"]
    assert await _key_names(sessions) == []


async def test_a_digest_without_a_ticket_and_a_ticket_without_a_digest_are_refused(
    harness,
) -> None:
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()
    ticket = await _ticket(browser)

    without_a_ticket = await browser.post(
        CREATE, json=_two_part_body(first_half_digest, _OMIT)
    )
    without_a_digest = await browser.post(
        CREATE, json=_two_part_body(_OMIT, ticket)
    )

    assert without_a_ticket.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert_is_operator_layout(without_a_ticket.json()["detail"])
    assert "agent_key_half_digest was given without agent_access_ticket" in (
        without_a_ticket.json()["detail"]
    )
    assert without_a_digest.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert_is_operator_layout(without_a_digest.json()["detail"])
    assert "agent_access_ticket was given without agent_key_half_digest" in (
        without_a_digest.json()["detail"]
    )
    assert await _key_names(sessions) == []


async def test_one_ticket_serves_every_link_made_within_its_fifteen_minutes(harness) -> None:
    browser, _agent, sessions, _application = harness
    ticket = await _ticket(browser)

    for name in ("agent-one", "agent-two"):
        created = await _allow(
            browser, _new_first_half()[1], agent_access_ticket=ticket, name=name
        )
        assert created.status_code == status.HTTP_201_CREATED, created.text

    assert sorted(await _key_names(sessions)) == ["agent-one", "agent-two"]


# --- The confirmation of identity -------------------------------------------------------


async def test_access_from_the_browsers_own_address_alone_asks_for_no_password(harness) -> None:
    browser, _agent, _sessions, application = harness

    here = await _allow(browser, _new_first_half()[1], allowed_source_ranges=[OWN_ADDRESS])
    async with _signed_in(
        application, ADMIN_USERNAME, ADMIN_PASSWORD, address="203.0.113.9"
    ) as elsewhere:
        there = await _allow(
            elsewhere,
            _new_first_half()[1],
            name="agent-elsewhere",
            allowed_source_ranges=["203.0.113.9/32"],
        )

    assert here.status_code == status.HTTP_201_CREATED, here.text
    assert there.status_code == status.HTTP_201_CREATED, there.text
    assert there.json()["allowed_source_ranges"] == ["203.0.113.9/32"]


@pytest.mark.parametrize(
    ("address_limit", "expected_words"),
    [
        (None, "Allowing an AI agent access from any network address"),
        (_OMIT, "Allowing an AI agent access from any network address"),
        (["203.0.113.7"], "Allowing an AI agent access from an address other than your own"),
        (
            [OWN_ADDRESS, "203.0.113.7"],
            "Allowing an AI agent access from an address other than your own",
        ),
        (["127.0.0.0/8"], "Allowing an AI agent access from an address other than your own"),
    ],
)
async def test_access_from_anywhere_else_asks_for_the_password(
    harness, address_limit, expected_words: str
) -> None:
    browser, _agent, sessions, _application = harness
    _first_half, first_half_digest = _new_first_half()

    without = await _allow(browser, first_half_digest, allowed_source_ranges=address_limit)
    wrong = await _allow(
        browser,
        first_half_digest,
        allowed_source_ranges=address_limit,
        password="___probe___-not-the-password",
    )

    assert without.status_code == status.HTTP_403_FORBIDDEN, without.text
    assert expected_words in without.json()["detail"]
    assert "needs your password to confirm it" in without.json()["detail"]
    assert wrong.status_code == status.HTTP_403_FORBIDDEN, wrong.text
    assert "The password is not correct, so nothing was changed" in wrong.json()["detail"]
    assert await _key_names(sessions) == []
    # The session is not ended by the refusal, and the right password confirms.
    confirmed = await _allow(
        browser, first_half_digest, allowed_source_ranges=address_limit, password=ADMIN_PASSWORD
    )
    assert confirmed.status_code == status.HTTP_201_CREATED, confirmed.text
    assert await _key_names(sessions) == ["agent-probe"]


async def test_the_address_of_another_browser_is_not_the_callers_own(harness) -> None:
    """The address is the one this request comes from, never one a link could name."""
    _browser, _agent, sessions, application = harness
    async with _signed_in(
        application, ADMIN_USERNAME, ADMIN_PASSWORD, address="203.0.113.9"
    ) as elsewhere:
        refused = await _allow(elsewhere, _new_first_half()[1], allowed_source_ranges=[OWN_ADDRESS])

    assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
    assert "needs your password to confirm it" in refused.json()["detail"]
    assert await _key_names(sessions) == []


async def test_a_single_sign_on_account_confirms_with_a_recent_sign_in(harness) -> None:
    """An account without a password cannot type one: a sign-in within the last 10
    minutes is its confirmation, as for the certificate actions."""
    _browser, _agent, sessions, _application = harness
    user_id = uuid.uuid4()
    async with sessions() as database_session:
        await store_account(
            database_session,
            "___probe___-sso",
            Role.OPERATOR,
            user_id=user_id,
            password_hash=None,
            created_at=datetime.now(UTC),
        )
        await database_session.commit()
    user = account("___probe___-sso", Role.OPERATOR, user_id=user_id)

    class _Request:
        """A browser session's request whose address the control plane cannot tell."""

        client = None

        def __init__(self, started_at: int) -> None:
            self.session = {SESSION_STARTED_AT_KEY: started_at}

    confirm = control_plane_api_keys_module._confirm_identity_for_access_from_another_address
    async with sessions() as database_session:
        await confirm(_Request(int(time.time()) - 60), database_session, user, None, None)
        with pytest.raises(HTTPException) as refused:
            await confirm(_Request(int(time.time()) - 3600), database_session, user, None, None)
    assert refused.value.status_code == status.HTTP_403_FORBIDDEN
    assert "Allowing an AI agent access from any network address" in refused.value.detail
    assert "Sign out, sign in again" in refused.value.detail


async def test_a_caller_with_a_key_is_not_asked_and_stays_within_its_own_limits(harness) -> None:
    """Everything is possible programmatically: a key that holds the privileged
    permission makes a two-part key, with no password, under the rules that bind every
    key a key makes."""
    browser, agent, _sessions, application = harness
    manager = await browser.post(
        CREATE,
        json={
            "name": "manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
            "allowed_source_ranges": ["203.0.113.0/24"],
        },
    )
    assert manager.status_code == status.HTTP_201_CREATED, manager.text
    headers = _bearer(manager.json()["key"])

    async with AsyncClient(
        transport=ASGITransport(app=application, client=("203.0.113.7", 40000)),
        base_url="http://test",
    ) as script:
        ticket = await _ticket(script, headers=headers)
        first_half, first_half_digest = _new_first_half()
        within = await script.post(
            CREATE,
            json=_two_part_body(
                first_half_digest,
                ticket,
                scopes=["metrics:read"],
                allowed_source_ranges=["203.0.113.0/25"],
            ),
            headers=headers,
        )
        assert within.status_code == status.HTTP_201_CREATED, within.text
        wider = await script.post(
            CREATE,
            json=_two_part_body(
                _new_first_half()[1],
                ticket,
                name="agent-wider",
                scopes=["metrics:read"],
                allowed_source_ranges=_OMIT,
            ),
            headers=headers,
        )
        more_scopes = await script.post(
            CREATE,
            json=_two_part_body(
                _new_first_half()[1],
                ticket,
                name="agent-more",
                allowed_source_ranges=["203.0.113.0/25"],
            ),
            headers=headers,
        )
        accepted = await script.get(
            "/probe/user", headers=_bearer(f"{first_half}.{within.json()['key_second_half']}")
        )

    assert within.json()["key"] is None
    assert accepted.status_code == status.HTTP_200_OK, accepted.text
    assert wider.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, wider.text
    assert "works from more addresses than it does" in wider.json()["detail"]
    assert more_scopes.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, more_scopes.text
    assert "can do more than it can" in more_scopes.json()["detail"]
    # From outside the two-part key's own limit it is refused like any key.
    outside = await agent.get(
        "/probe/user", headers=_bearer(f"{first_half}.{within.json()['key_second_half']}")
    )
    assert outside.status_code == status.HTTP_401_UNAUTHORIZED
    assert "does not work from 127.0.0.1" in outside.json()["detail"]


# --- The instructions -------------------------------------------------------------------


async def test_the_instructions_name_this_control_plane_and_hold_a_ticket_and_no_key(
    harness,
) -> None:
    browser, _agent, sessions, _application = harness
    existing = await browser.post(CREATE, json={"name": "existing"})
    assert existing.status_code == status.HTTP_201_CREATED, existing.text

    async def records() -> tuple[int, int]:
        async with sessions() as database_session:
            return (
                await database_session.scalar(select(func.count()).select_from(ControlPlaneApiKeyRow)),
                await database_session.scalar(select(func.count()).select_from(ControlPlaneAuditLogRow)),
            )

    before = await records()
    asked_at = datetime.now(UTC)
    response = await browser.get(
        INSTRUCTIONS, headers={"host": "10.0.4.10:3443", "x-forwarded-proto": "https"}
    )

    assert response.status_code == status.HTTP_200_OK, response.text
    assert await records() == before, "copying the instructions writes nothing"
    answer = response.json()
    assert set(answer) == {"instructions_markdown", "agent_access_ticket_expires_at"}
    text = answer["instructions_markdown"]
    assert text.startswith("# Connect to the onprem.ai control plane at https://10.0.4.10:3443\n")
    assert "- Control plane: https://10.0.4.10:3443\n" in text
    assert "- MCP endpoint: https://10.0.4.10:3443/mcp\n" in text
    assert f"- Copied by the account: {ADMIN_USERNAME}\n" in text
    assert "These instructions hold no key." in text
    assert "https://10.0.4.10:3443/mcp-access/confirm#agent-key-half-digest=$DIGEST&ticket=" in text
    assert "&name=$NAME" in text
    # The commands an agent runs: the first half, its digest, the test of the key.
    first_half_command = (
        "printf 'onprem-cp-%s' "
        "\"$(openssl rand -base64 30 | tr '+/' '-_' | tr -d '=\\n')\" > \"$HALF_FILE\""
    )
    assert first_half_command in text
    assert "openssl dgst -sha256 -r | cut -c1-64" in text
    assert "umask 077" in text
    assert "Git Bash" in text
    assert "-H 'Accept: application/json, text/event-stream'" in text
    assert '"method":"initialize"' in text
    # The root certificate comes with the text, in a file named after this control
    # plane, and the person is never asked for one.
    assert ROOT_CERTIFICATE_PEM.strip() + "\nROOT_CA\n" in text
    assert 'CA="$HOME/.config/onprem-ai/10.0.4.10-3443.root-ca.crt"' in text
    assert 'set --; [ -f "$CA" ] && set -- --cacert "$CA"' in text
    assert "Never ask the person for a certificate file." in text
    assert "Download Root CA" not in text
    # Nothing outside the agent's own folder is changed.
    assert "Never change anything on this machine outside the folder `~/.config/onprem-ai/`" in text
    assert "NODE_EXTRA_CA_CERTS" not in text
    assert "Never ask the person for a password." in text
    # Every placeholder was filled, and the text is plain: no emoji, no symbol.
    assert "@@" not in text
    assert text.isascii()
    # No secret: not a key, not the signing secret, not the password.
    for secret in (existing.json()["key"], SIGNING_SECRET, ADMIN_PASSWORD):
        assert secret not in text
    expires_at = datetime.fromisoformat(answer["agent_access_ticket_expires_at"])
    assert timedelta(minutes=14, seconds=50) <= expires_at - asked_at <= timedelta(minutes=15, seconds=5)
    assert f"valid until {expires_at.strftime('%Y-%m-%d %H:%M:%S')} UTC" in text


async def test_the_ticket_in_the_instructions_is_accepted_by_the_create_route(harness) -> None:
    browser, agent, _sessions, _application = harness
    first_half, first_half_digest = _new_first_half()
    ticket = await _ticket(browser)

    created = await browser.post(CREATE, json=_two_part_body(first_half_digest, ticket))

    assert created.status_code == status.HTTP_201_CREATED, created.text
    key = f"{first_half}.{created.json()['key_second_half']}"
    assert (await agent.get("/probe/user", headers=_bearer(key))).status_code == status.HTTP_200_OK


async def test_the_instructions_need_the_privileged_permission(harness) -> None:
    """The route prepares the handing out of a credential, so it asks for
    control-plane-api-keys:write: nobody without a session or a key reads it, and a key
    reaches it only when its scopes name the permission."""
    browser, agent, sessions, application = harness
    await _add_operator(sessions)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        in_the_browser = await operator.get(INSTRUCTIONS)
        default_scope = await operator.post(CREATE, json={"name": "default-scope"})
        named_scope = await operator.post(
            CREATE,
            json={"name": "named-scope", "scopes": ["metrics:read", "control-plane-api-keys:write"]},
        )
    assert default_scope.status_code == status.HTTP_201_CREATED, default_scope.text
    assert named_scope.status_code == status.HTTP_201_CREATED, named_scope.text

    anonymous = await agent.get(INSTRUCTIONS)
    without_the_permission = await agent.get(
        INSTRUCTIONS, headers=_bearer(default_scope.json()["key"])
    )
    with_the_permission = await agent.get(INSTRUCTIONS, headers=_bearer(named_scope.json()["key"]))

    assert in_the_browser.status_code == status.HTTP_200_OK, in_the_browser.text
    assert f"- Copied by the account: {OPERATOR_USERNAME}\n" in (
        in_the_browser.json()["instructions_markdown"]
    )
    assert anonymous.status_code == status.HTTP_401_UNAUTHORIZED
    assert without_the_permission.status_code == status.HTTP_403_FORBIDDEN
    assert "control-plane-api-keys:write" in without_the_permission.json()["detail"]
    assert "privileged permission" in without_the_permission.json()["detail"]
    assert with_the_permission.status_code == status.HTTP_200_OK, with_the_permission.text


async def test_the_instructions_are_not_made_without_a_root_certificate(harness) -> None:
    browser, _agent, sessions, _application = harness
    async with sessions() as database_session:
        await database_session.execute(delete(CertificateAuthorityRow))
        await database_session.commit()

    response = await browser.get(INSTRUCTIONS, headers={"host": "10.0.4.10:3443"})

    assert response.status_code == status.HTTP_503_SERVICE_UNAVAILABLE
    detail = response.json()["detail"]
    assert "no root certificate yet" in detail
    assert "Restart the control plane" in detail


def test_the_instructions_text_fills_every_value_it_is_given() -> None:
    text = agent_access_instructions(
        origin="https://[2001:db8::10]:3443",
        mcp_endpoint_url="https://[2001:db8::10]:3443/mcp",
        username="___probe___account",
        ticket="___probe___.ticket",
        ticket_expires_at=datetime(2026, 12, 22, 17, 30, 0, tzinfo=UTC),
        root_certificate_pem=ROOT_CERTIFICATE_PEM,
    )

    assert "curl -sS \"$@\" -o /dev/null -w 'HTTP %{http_code}\\n' https://[2001:db8::10]:3443/api/version" in text
    assert 'CA="$HOME/.config/onprem-ai/2001-db8--10-3443.root-ca.crt"' in text
    assert "-X POST https://[2001:db8::10]:3443/mcp \\\n" in text
    assert '"url": "https://[2001:db8::10]:3443/mcp"' in text
    assert "&ticket=___probe___.ticket&name=$NAME" in text
    assert "valid until 2026-12-22 17:30:00 UTC, 15 minutes after" in text
    assert "___probe___account" in text
    # Never a way around the certificate check.
    assert "curl -k" not in text.replace("(`curl -k`, `--insecure`)", "")
    assert "@@" not in text


# --- The list's facts for the confirm page ----------------------------------------------


async def test_the_list_answers_the_confirm_pages_lifetimes_and_the_read_only_choice(
    harness,
) -> None:
    browser, _agent, sessions, application = harness
    await _add_operator(sessions)

    listed = (await browser.get(LIST)).json()
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        operators = (await operator.get(LIST)).json()

    assert listed["agent_access_lifetime_hour_choices"] == [1, 8, 24, 72, 168]
    assert listed["agent_access_default_lifetime_hours"] == 8
    assert listed["agent_access_lifetime_hours_without_address_limit"] == 24
    for answer, role in ((listed, Role.ADMINISTRATOR), (operators, Role.OPERATOR)):
        read_only = answer["read_only_scope_choices"]
        assert read_only == sorted(
            permission.value
            for permission in permissions_of_roles(frozenset({role}))
            if permission.value.endswith(":read") and permission not in PRIVILEGED_PERMISSIONS
        )
        assert read_only, "every role that makes keys reads something"
        assert set(read_only) <= set(answer["permission_scope_choices"])
        assert all(permission.endswith(":read") for permission in read_only)
    # The privileged read permissions are ticked one by one, never by "Read only".
    for privileged in (
        Permission.CONTROL_PLANE_API_KEYS_READ,
        Permission.USERS_READ,
        Permission.SINGLE_SIGN_ON_SETTINGS_READ,
    ):
        assert privileged.value not in listed["read_only_scope_choices"]
    assert "metrics:read" in listed["read_only_scope_choices"]
    assert "settings:write" not in listed["read_only_scope_choices"]
