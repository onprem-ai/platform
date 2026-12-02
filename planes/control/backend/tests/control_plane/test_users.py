"""Users: the administrator's list of accounts, their roles, and the switch for each.

These tests run the real authentication, with no ``require_user`` override: accounts
sign in through ``/api/auth/login`` and present control plane API keys exactly as a
browser and an agent do, so "deactivated means refused everywhere" is proven on the
path production takes. The one exception stands in for a second administrator acting at
the same moment, which a single browser cannot be.
"""

import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from pathlib import Path

import pytest
from fastapi import Depends, FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from starlette.middleware.sessions import SessionMiddleware

from control_plane.audit_refusals import AUDIT_ACTION_KEY
from control_plane.auth import password_hash, require_user, router as auth_router
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.database import get_session
from control_plane.models import (
    SYSTEM_USER_ID,
    SYSTEM_USERNAME,
    ControlPlaneAuditLogRow,
    UserRow,
)
from control_plane.schemas import User
from control_plane.users import router as users_router
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, account_rows, store_account
from control_plane.permissions import (
    ROLE_DESCRIPTIONS,
    ROLE_DISPLAY_NAMES,
    ROLE_PERMISSIONS,
    Role,
)

ADMIN_USERNAME = "___probe___-admin"
ADMIN_PASSWORD = "___probe___-admin-password"
OPERATOR_USERNAME = "___probe___-operator"
OPERATOR_PASSWORD = "___probe___-operator-password"
SECOND_ADMIN_USERNAME = "___probe___-second-admin"
SECOND_ADMIN_PASSWORD = "___probe___-second-admin-password"
OIDC_ISSUER = "https://___probe___.invalid/realms/probe"


def _application(sessions) -> FastAPI:
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="___probe___-session-secret")
    application.include_router(auth_router)
    application.include_router(control_plane_api_keys_router)
    application.include_router(users_router)

    @application.get("/probe/user")
    async def probe_user(user: User = Depends(require_user)) -> dict:
        return {"username": user.username}

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "users.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    async with sessions() as database_session:
        await store_account(database_session, SYSTEM_USERNAME, Role.VIEWER, user_id=SYSTEM_USER_ID, password_hash=None, account_kind="service-account",)
        await database_session.commit()
    application = _application(sessions)
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        yield browser, sessions, application
    await engine.dispose()


async def _add_user(
    sessions,
    username: str,
    password: str | None,
    *roles: Role,
    oidc_subject: str | None = None,
) -> UserRow:
    """A stored account holding ``roles`` (an Operator when none are named)."""
    user_row, *role_rows = account_rows(
        username,
        *roles,
        password_hash=password_hash.hash(password) if password is not None else None,
        oidc_issuer=OIDC_ISSUER if oidc_subject is not None else None,
        oidc_subject=oidc_subject,
    )
    assert isinstance(user_row, UserRow)
    async with sessions() as database_session:
        database_session.add(user_row)
        await database_session.flush()
        database_session.add_all(role_rows)
        await database_session.commit()
    return user_row


@asynccontextmanager
async def _signed_in(
    application: FastAPI, username: str, password: str
) -> AsyncIterator[AsyncClient]:
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        response = await client.post(
            "/api/auth/login", json={"username": username, "password": password}
        )
        assert response.status_code == status.HTTP_200_OK, response.text
        yield client


def _by_username(listed: dict) -> dict[str, dict]:
    return {user["username"]: user for user in listed["users"]}


async def _list(browser: AsyncClient) -> dict[str, dict]:
    response = await browser.get("/api/v1/users/list")
    assert response.status_code == status.HTTP_200_OK, response.text
    return _by_username(response.json())


async def test_the_list_shows_every_account_with_how_it_signs_in_and_its_roles(harness) -> None:
    browser, sessions, _application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    await _add_user(sessions, "___probe___-sso", None, oidc_subject="___probe___-subject")

    users = await _list(browser)

    assert set(users) == {ADMIN_USERNAME, OPERATOR_USERNAME, "___probe___-sso", SYSTEM_USERNAME}
    assert users[ADMIN_USERNAME]["account_kind"] == "person"
    assert users[ADMIN_USERNAME]["sign_in_kind"] == "local"
    assert users[ADMIN_USERNAME]["roles"] == ["administrator"]
    assert users[ADMIN_USERNAME]["roles_unavailable_reason"] is None
    assert users[OPERATOR_USERNAME]["roles"] == ["operator"]
    assert users["___probe___-sso"]["account_kind"] == "person"
    assert users["___probe___-sso"]["sign_in_kind"] == "oidc"
    assert "single sign-on" in users["___probe___-sso"]["roles_unavailable_reason"]
    # The system account is a service account: listed, with the role that changes
    # nothing, and it never signs in.
    system = users[SYSTEM_USERNAME]
    assert system["user_id"] == str(SYSTEM_USER_ID)
    assert system["account_kind"] == "service-account"
    assert system["sign_in_kind"] == "service-account"
    assert system["roles"] == ["viewer"]
    assert system["last_sign_in_at"] is None
    # Setup signed the administrator in; the others never signed in, and say so with
    # no value rather than an invented one.
    assert users[ADMIN_USERNAME]["last_sign_in_at"] is not None
    assert users[OPERATOR_USERNAME]["last_sign_in_at"] is None


async def test_signing_in_records_the_time(harness) -> None:
    browser, sessions, application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)

    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD):
        pass

    assert (await _list(browser))[OPERATOR_USERNAME]["last_sign_in_at"] is not None


async def test_a_deactivated_account_is_refused_in_the_browser_and_with_its_api_keys(
    harness,
) -> None:
    """The reason the card exists: deactivation stops the control plane API keys too,
    which removing a person at the identity provider cannot do."""
    browser, sessions, application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        created = await operator_browser.post(
            "/api/v1/control-plane/api-keys/create", json={"name": "probe"}
        )
        assert created.status_code == status.HTTP_201_CREATED, created.text
        control_plane_api_key = created.json()["key"]
        bearer = {"Authorization": f"Bearer {control_plane_api_key}"}
        assert (await browser.get("/probe/user", headers=bearer)).status_code == 200
        assert (await _list(browser))[OPERATOR_USERNAME]["active_control_plane_api_key_count"] == 1

        deactivated = await browser.post(
            "/api/v1/users/deactivate", json={"user_id": str(operator.user_id)}
        )
        assert deactivated.status_code == status.HTTP_200_OK, deactivated.text
        assert deactivated.json()["is_active"] is False

        assert (await operator_browser.get("/probe/user")).status_code == 401
        refused = await browser.get("/probe/user", headers=bearer)
        assert refused.status_code == status.HTTP_401_UNAUTHORIZED
        assert "deactivated" in refused.json()["detail"]

    # Nor can it sign in again.
    login = await AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ).post("/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD})
    assert login.status_code == status.HTTP_401_UNAUTHORIZED

    reactivated = await browser.post(
        "/api/v1/users/reactivate", json={"user_id": str(operator.user_id)}
    )
    assert reactivated.status_code == status.HTTP_200_OK, reactivated.text
    assert reactivated.json()["is_active"] is True
    assert (await browser.get("/probe/user", headers=bearer)).status_code == 200


async def test_an_administrator_cannot_deactivate_their_own_account(harness) -> None:
    browser, _sessions, _application = harness
    admin = (await _list(browser))[ADMIN_USERNAME]
    assert admin["deactivate_unavailable_reason"] is not None
    assert "your own account" in admin["deactivate_unavailable_reason"]

    refused = await browser.post("/api/v1/users/deactivate", json={"user_id": admin["user_id"]})

    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "your own account" in refused.json()["detail"]
    assert "another administrator" in refused.json()["detail"]


async def test_one_administrator_may_deactivate_another(harness) -> None:
    browser, sessions, application = harness
    await _add_user(sessions, SECOND_ADMIN_USERNAME, SECOND_ADMIN_PASSWORD, Role.ADMINISTRATOR)
    second_admin_id = (await _list(browser))[SECOND_ADMIN_USERNAME]["user_id"]
    assert (await _list(browser))[SECOND_ADMIN_USERNAME]["deactivate_unavailable_reason"] is None

    deactivated = await browser.post(
        "/api/v1/users/deactivate", json={"user_id": second_admin_id}
    )

    assert deactivated.status_code == status.HTTP_200_OK, deactivated.text
    assert deactivated.json()["is_active"] is False


def test_the_last_active_administrator_rule_names_the_next_step() -> None:
    """The caller is always an active administrator, so through the list this rule
    applies when two administrators deactivate each other at the same moment: the
    second command, counted after the first committed, is refused by it."""
    from control_plane.users import _deactivate_unavailable_reason

    target = UserRow(
        user_id=uuid.uuid4(),
        username=SECOND_ADMIN_USERNAME,
        is_active=True,
    )
    roles = frozenset({Role.ADMINISTRATOR})
    caller = account(ADMIN_USERNAME, Role.ADMINISTRATOR, user_id=uuid.uuid4())

    reason = _deactivate_unavailable_reason(target, roles, caller, active_administrator_count=1)

    assert reason is not None
    assert "only active administrator" in reason
    assert "Give another account the Administrator role first." in reason
    assert (
        _deactivate_unavailable_reason(target, roles, caller, active_administrator_count=2)
        is None
    )
    # An account without the Administrator role is never the last administrator.
    assert (
        _deactivate_unavailable_reason(
            target, frozenset({Role.OPERATOR}), caller, active_administrator_count=1
        )
        is None
    )


async def test_deactivate_and_reactivate_are_idempotent_and_say_why_they_are_unavailable(
    harness,
) -> None:
    browser, sessions, _application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    user_id = {"user_id": str(operator.user_id)}

    active = (await _list(browser))[OPERATOR_USERNAME]
    assert active["deactivate_unavailable_reason"] is None
    assert active["reactivate_unavailable_reason"] == "This account is already active."

    first = await browser.post("/api/v1/users/deactivate", json=user_id)
    second = await browser.post("/api/v1/users/deactivate", json=user_id)
    assert first.status_code == second.status_code == status.HTTP_200_OK
    inactive = second.json()
    assert inactive["deactivate_unavailable_reason"] == "This account is already deactivated."
    assert inactive["reactivate_unavailable_reason"] is None

    async with sessions() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "user.deactivate"
                )
            )
        ).all()
    # One record: the second call changed nothing.
    assert len(records) == 1
    assert records[0].actor_username == ADMIN_USERNAME
    assert records[0].targets == [{"kind": "user", "id": str(operator.user_id)}]


async def test_only_an_administrator_may_list_or_switch(harness) -> None:
    browser, sessions, application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        listed = await operator_browser.get("/api/v1/users/list")
        assert listed.status_code == 403
        assert "users:read" in listed.json()["detail"]
        refused = await operator_browser.post(
            "/api/v1/users/deactivate", json={"user_id": str(operator.user_id)}
        )
        assert refused.status_code == 403
        assert "users:write" in refused.json()["detail"]
        for command in ("add-role", "remove-role"):
            refused = await operator_browser.post(
                f"/api/v1/users/{command}",
                json={"user_id": str(operator.user_id), "role": "administrator"},
            )
            assert refused.status_code == 403, command
            assert "users:write" in refused.json()["detail"]

    # An administrator's key reaches accounts only when users:read is named on it.
    created = await browser.post("/api/v1/control-plane/api-keys/create", json={"name": "probe"})
    bearer = {"Authorization": f"Bearer {created.json()['key']}"}
    by_key = await browser.get("/api/v1/users/list", headers=bearer)
    assert by_key.status_code == status.HTTP_403_FORBIDDEN
    assert "users:read" in by_key.json()["detail"]
    named = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "probe-accounts", "scopes": ["users:read"]},
    )
    assert named.status_code == status.HTTP_201_CREATED, named.text
    by_named_key = await browser.get(
        "/api/v1/users/list", headers={"Authorization": f"Bearer {named.json()['key']}"}
    )
    assert by_named_key.status_code == status.HTTP_200_OK, by_named_key.text


async def test_unknown_ids_are_not_accounts_to_switch(harness) -> None:
    browser, _sessions, _application = harness
    unknown = {"user_id": str(uuid.uuid4())}
    for command, body in (
        ("deactivate", unknown),
        ("reactivate", unknown),
        ("add-role", {**unknown, "role": "viewer"}),
        ("remove-role", {**unknown, "role": "viewer"}),
    ):
        refused = await browser.post(f"/api/v1/users/{command}", json=body)
        assert refused.status_code == status.HTTP_404_NOT_FOUND, command
        assert "Configuration → Access → Users" in refused.json()["detail"]

    malformed = await browser.post("/api/v1/users/reactivate", json={"user_id": "___probe___"})
    assert malformed.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_an_account_without_a_password_cannot_sign_in_with_one(harness) -> None:
    """A single sign-on account and the system user have no password: every password
    is refused, and the refusal is audited like any wrong password."""
    _browser, sessions, application = harness
    await _add_user(sessions, "___probe___-sso", None, oidc_subject="___probe___-subject")
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        for username in ("___probe___-sso", SYSTEM_USERNAME):
            refused = await client.post(
                "/api/auth/login", json={"username": username, "password": "anything at all"}
            )
            assert refused.status_code == status.HTTP_401_UNAUTHORIZED


def test_the_commands_declare_their_audit_actions() -> None:
    declared = {
        route.path: (route.openapi_extra or {}).get(AUDIT_ACTION_KEY)
        for route in users_router.routes
        if hasattr(route, "path")
    }
    assert declared == {
        "/api/v1/users/list": None,
        "/api/v1/users/list-roles": None,
        "/api/v1/users/deactivate": "user.deactivate",
        "/api/v1/users/reactivate": "user.reactivate",
        "/api/v1/users/add-role": "user.add-role",
        "/api/v1/users/remove-role": "user.remove-role",
        "/api/v1/users/set-password": "user.set-password",
        "/api/v1/users/change-own-password": "user.change-own-password",
    }


async def test_an_oidc_identity_is_both_parts_or_neither(harness) -> None:
    _browser, sessions, _application = harness
    from sqlalchemy.exc import IntegrityError

    async with sessions() as database_session:
        with pytest.raises(IntegrityError):
            await store_account(
                database_session,
                "___probe___-half",
                Role.OPERATOR,
                password_hash=None,
                oidc_issuer=OIDC_ISSUER,
                oidc_subject=None,
            )


async def test_one_identity_links_to_one_account(harness) -> None:
    _browser, sessions, _application = harness
    from sqlalchemy.exc import IntegrityError

    await _add_user(sessions, "___probe___-sso-a", None, oidc_subject="___probe___-subject")
    with pytest.raises(IntegrityError):
        await _add_user(sessions, "___probe___-sso-b", None, oidc_subject="___probe___-subject")


# Roles


async def _role_command(
    browser: AsyncClient, command: str, user_id: object, role: Role
) -> tuple[int, dict]:
    response = await browser.post(
        f"/api/v1/users/{command}", json={"user_id": str(user_id), "role": role.value}
    )
    return response.status_code, response.json()


async def _audit_records(sessions, action: str) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == action)
                )
            ).all()
        )


async def test_an_added_role_is_held_and_adding_it_again_changes_nothing(harness) -> None:
    browser, sessions, application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)

    first_status, first = await _role_command(browser, "add-role", operator.user_id, Role.VIEWER)
    again_status, again = await _role_command(browser, "add-role", operator.user_id, Role.VIEWER)

    assert first_status == again_status == status.HTTP_200_OK
    assert first["roles"] == again["roles"] == ["operator", "viewer"]
    assert (await _list(browser))[OPERATOR_USERNAME]["roles"] == ["operator", "viewer"]
    (record,) = await _audit_records(sessions, "user.add-role")
    assert record.actor_username == ADMIN_USERNAME
    assert record.targets == [{"kind": "user", "id": str(operator.user_id)}]
    assert record.parameters == {"username": OPERATOR_USERNAME, "role": "viewer"}

    # The role applies from the account's next request: a Viewer reads the accounts.
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        assert (await operator_browser.get("/api/v1/users/list")).status_code == 200
        me = (await operator_browser.get("/api/auth/me")).json()
        assert me["roles"] == ["operator", "viewer"]
        assert "users:read" in me["permissions"]


async def test_a_removed_role_is_no_longer_held_and_removing_it_again_changes_nothing(
    harness,
) -> None:
    browser, sessions, _application = harness
    operator = await _add_user(
        sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD, Role.OPERATOR, Role.VIEWER
    )

    first_status, first = await _role_command(browser, "remove-role", operator.user_id, Role.VIEWER)
    again_status, again = await _role_command(browser, "remove-role", operator.user_id, Role.VIEWER)

    assert first_status == again_status == status.HTTP_200_OK
    assert first["roles"] == again["roles"] == ["operator"]
    assert len(await _audit_records(sessions, "user.remove-role")) == 1


async def test_an_accounts_only_role_cannot_be_removed(harness) -> None:
    browser, sessions, _application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)

    code, refused = await _role_command(browser, "remove-role", operator.user_id, Role.OPERATOR)

    assert code == status.HTTP_409_CONFLICT
    assert OPERATOR_USERNAME in refused["detail"]
    assert "only role" in refused["detail"]
    assert "Add the role it should hold instead first" in refused["detail"]
    assert (await _list(browser))[OPERATOR_USERNAME]["roles"] == ["operator"]
    assert await _audit_records(sessions, "user.remove-role") == []


async def test_an_administrator_cannot_remove_the_administrator_role_from_themselves(
    harness,
) -> None:
    browser, sessions, _application = harness
    await _add_user(sessions, SECOND_ADMIN_USERNAME, SECOND_ADMIN_PASSWORD, Role.ADMINISTRATOR)
    own_id = (await _list(browser))[ADMIN_USERNAME]["user_id"]
    # A second role, so the refusal is about the Administrator role, not the last role.
    added_status, _ = await _role_command(browser, "add-role", own_id, Role.OPERATOR)
    assert added_status == status.HTTP_200_OK

    code, refused = await _role_command(browser, "remove-role", own_id, Role.ADMINISTRATOR)

    assert code == status.HTTP_409_CONFLICT
    assert "your own account" in refused["detail"]
    assert "Ask another administrator" in refused["detail"]
    assert (await _list(browser))[ADMIN_USERNAME]["roles"] == ["administrator", "operator"]


async def test_the_only_active_administrator_keeps_the_administrator_role(harness) -> None:
    """Through the list the caller is itself an active administrator, so this rule
    applies when two administrators remove each other's role at the same moment: the
    second command, counted after the first committed, is refused. The caller here is
    that second administrator, whose own role is already gone from the records."""
    browser, sessions, application = harness
    last_administrator = (await _list(browser))[ADMIN_USERNAME]
    added_status, _ = await _role_command(
        browser, "add-role", last_administrator["user_id"], Role.OPERATOR
    )
    assert added_status == status.HTTP_200_OK
    caller = account(SECOND_ADMIN_USERNAME, Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: caller
    try:
        code, refused = await _role_command(
            browser, "remove-role", last_administrator["user_id"], Role.ADMINISTRATOR
        )
    finally:
        del application.dependency_overrides[require_user]

    assert code == status.HTTP_409_CONFLICT
    assert "only active administrator" in refused["detail"]
    assert "Give another account the Administrator role first." in refused["detail"]
    assert (await _list(browser))[ADMIN_USERNAME]["roles"] == ["administrator", "operator"]


async def test_a_single_sign_on_accounts_roles_come_from_its_groups(harness) -> None:
    browser, sessions, _application = harness
    sso = await _add_user(sessions, "___probe___-sso", None, oidc_subject="___probe___-subject")

    for command, role in (("add-role", Role.VIEWER), ("remove-role", Role.OPERATOR)):
        code, refused = await _role_command(browser, command, sso.user_id, role)
        assert code == status.HTTP_409_CONFLICT, command
        assert "single sign-on" in refused["detail"]
        assert "identity provider" in refused["detail"]
    assert (await _list(browser))["___probe___-sso"]["roles"] == ["operator"]
    assert await _audit_records(sessions, "user.add-role") == []
    assert await _audit_records(sessions, "user.remove-role") == []


async def test_a_role_outside_the_vocabulary_is_refused(harness) -> None:
    browser, sessions, _application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)

    refused = await browser.post(
        "/api/v1/users/add-role",
        json={"user_id": str(operator.user_id), "role": "___probe___-superuser"},
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_the_role_list_names_every_role_with_what_it_allows(harness) -> None:
    browser, _sessions, _application = harness

    response = await browser.get("/api/v1/users/list-roles")

    assert response.status_code == status.HTTP_200_OK, response.text
    roles = {view["role"]: view for view in response.json()["roles"]}
    assert list(roles) == [
        "administrator",
        "operator",
        "viewer",
        "error-report-submitter",
    ]
    for role in Role:
        view = roles[role.value]
        assert view["display_name"] == ROLE_DISPLAY_NAMES[role]
        assert view["description"] == ROLE_DESCRIPTIONS[role]
        assert view["permissions"] == sorted(p.value for p in ROLE_PERMISSIONS[role])
    assert roles["error-report-submitter"]["permissions"] == ["error-reports:submit"]


# --- Passwords: an administrator sets another account's, a person changes their own ---

NEW_PASSWORD = "___probe___-new-password"


async def _can_sign_in(application: FastAPI, username: str, password: str) -> bool:
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        response = await client.post(
            "/api/auth/login", json={"username": username, "password": password}
        )
        return response.status_code == status.HTTP_200_OK


async def _key(client: AsyncClient, *scopes: str) -> dict[str, str]:
    created = await client.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": f"probe-{uuid.uuid4().hex[:12]}",
            "scopes": list(scopes) or ["all-of-account"],
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    return {"Authorization": f"Bearer {created.json()['key']}"}


async def test_an_administrator_sets_the_first_password_of_an_account_without_one(harness) -> None:
    """The account the recovery commands make has no password: setting one lets the
    person sign in with it, and the audit log names the account, never the password."""
    browser, sessions, application = harness
    recovered = await _add_user(sessions, OPERATOR_USERNAME, None, Role.ADMINISTRATOR)
    listed = (await _list(browser))[OPERATOR_USERNAME]
    assert listed["has_password"] is False
    assert listed["password_changed_at"] is None
    assert listed["set_password_unavailable_reason"] is None

    response = await browser.post(
        "/api/v1/users/set-password",
        json={"user_id": str(recovered.user_id), "new_password": NEW_PASSWORD},
    )

    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json()["has_password"] is True
    assert response.json()["password_changed_at"] is not None
    assert await _can_sign_in(application, OPERATOR_USERNAME, NEW_PASSWORD)
    (record,) = await _audit_records(sessions, "user.set-password")
    assert record.targets == [{"kind": "user", "id": str(recovered.user_id)}]
    assert NEW_PASSWORD not in str(record.parameters)


async def test_setting_a_password_signs_out_the_accounts_sessions_and_keeps_its_keys(
    harness,
) -> None:
    browser, sessions, application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        bearer = await _key(operator_browser)

        response = await browser.post(
            "/api/v1/users/set-password",
            json={"user_id": str(operator.user_id), "new_password": NEW_PASSWORD},
        )
        assert response.status_code == status.HTTP_200_OK, response.text

        assert (await operator_browser.get("/probe/user")).status_code == 401
        assert (await browser.get("/probe/user", headers=bearer)).status_code == 200
    assert not await _can_sign_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    assert await _can_sign_in(application, OPERATOR_USERNAME, NEW_PASSWORD)
    # The administrator's own session is another account's: it stays.
    assert (await browser.get("/probe/user")).status_code == 200


async def test_set_password_is_refused_for_single_sign_on_service_and_own_accounts(
    harness,
) -> None:
    browser, sessions, _application = harness
    await _add_user(sessions, "___probe___-sso", None, oidc_subject="___probe___-subject")
    users = await _list(browser)
    expected = {
        "___probe___-sso": "identity provider",
        SYSTEM_USERNAME: "service account",
        ADMIN_USERNAME: "Change my password",
    }
    for username, words in expected.items():
        reason = users[username]["set_password_unavailable_reason"]
        assert reason is not None and words in reason, (username, reason)

        refused = await browser.post(
            "/api/v1/users/set-password",
            json={"user_id": users[username]["user_id"], "new_password": NEW_PASSWORD},
        )

        assert refused.status_code == status.HTTP_409_CONFLICT, refused.text
        assert words in refused.json()["detail"]
    assert await _audit_records(sessions, "user.set-password") == []


async def test_a_password_shorter_than_the_setup_rule_is_refused(harness) -> None:
    browser, sessions, _application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)

    refused = await browser.post(
        "/api/v1/users/set-password",
        json={"user_id": str(operator.user_id), "new_password": "short"},
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "12" in refused.text


async def test_only_an_administrator_sets_another_accounts_password(harness) -> None:
    browser, sessions, application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    admin_id = (await _list(browser))[ADMIN_USERNAME]["user_id"]
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        refused = await operator_browser.post(
            "/api/v1/users/set-password",
            json={"user_id": admin_id, "new_password": NEW_PASSWORD},
        )
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "users:write" in refused.json()["detail"]
    # A key of the administrator reaches it only when its scopes name users:write.
    default_key = await _key(browser)
    refused = await browser.post(
        "/api/v1/users/set-password",
        headers=default_key,
        json={"user_id": admin_id, "new_password": NEW_PASSWORD},
    )
    assert refused.status_code == status.HTTP_403_FORBIDDEN


async def test_a_key_that_names_users_write_sets_a_password_and_the_audit_names_the_key(
    harness,
) -> None:
    browser, sessions, application = harness
    operator = await _add_user(sessions, OPERATOR_USERNAME, None)
    bearer = await _key(browser, "all-of-account", "users:write")

    response = await browser.post(
        "/api/v1/users/set-password",
        headers=bearer,
        json={"user_id": str(operator.user_id), "new_password": NEW_PASSWORD},
    )

    assert response.status_code == status.HTTP_200_OK, response.text
    (record,) = await _audit_records(sessions, "user.set-password")
    assert record.actor_control_plane_api_key_id is not None
    assert await _can_sign_in(application, OPERATOR_USERNAME, NEW_PASSWORD)


async def test_a_person_changes_their_own_password_and_stays_signed_in(harness) -> None:
    """The other sessions of the account are signed out; the one that made the change
    stays, and the old password no longer works."""
    _browser, sessions, application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with (
        _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as this_browser,
        _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as other_browser,
    ):
        me = (await this_browser.get("/api/auth/me")).json()
        assert me["has_password"] is True
        assert me["change_own_password_unavailable_reason"] is None

        response = await this_browser.post(
            "/api/v1/users/change-own-password",
            json={"current_password": OPERATOR_PASSWORD, "new_password": NEW_PASSWORD},
        )

        assert response.status_code == status.HTTP_200_OK, response.text
        assert response.json()["username"] == OPERATOR_USERNAME
        assert (await this_browser.get("/probe/user")).status_code == 200
        assert (await other_browser.get("/probe/user")).status_code == 401
    assert not await _can_sign_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    assert await _can_sign_in(application, OPERATOR_USERNAME, NEW_PASSWORD)
    (record,) = await _audit_records(sessions, "user.change-own-password")
    assert OPERATOR_PASSWORD not in str(record.parameters)
    assert NEW_PASSWORD not in str(record.parameters)


async def test_changing_your_own_password_needs_the_current_one(harness) -> None:
    _browser, sessions, application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        for current_password in (None, "___probe___-wrong-password"):
            refused = await operator_browser.post(
                "/api/v1/users/change-own-password",
                json={"current_password": current_password, "new_password": NEW_PASSWORD},
            )

            assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
            assert "current password" in refused.json()["detail"]
            # A wrong password is not the session's end: the person stays signed in.
            assert (await operator_browser.get("/probe/user")).status_code == 200
    assert await _can_sign_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    assert await _audit_records(sessions, "user.change-own-password") == []


async def test_an_account_without_a_password_sets_its_first_one_without_a_current_one(
    harness,
) -> None:
    """The account a recovery link signed in: it has no password to give. The recovery
    sign-in is stood in for by the account itself; its link is tested in its own suite."""
    browser, sessions, application = harness
    recovered = await _add_user(sessions, OPERATOR_USERNAME, None, Role.ADMINISTRATOR)
    async with sessions() as database_session:
        from control_plane.auth import user_from_roles  # noqa: PLC0415

        row = await database_session.get(UserRow, recovered.user_id)
        assert row is not None
        stand_in = user_from_roles(row, frozenset({Role.ADMINISTRATOR}))
    assert stand_in.has_password is False
    assert stand_in.change_own_password_unavailable_reason is None
    application.dependency_overrides[require_user] = lambda: stand_in
    try:
        response = await browser.post(
            "/api/v1/users/change-own-password", json={"new_password": NEW_PASSWORD}
        )
    finally:
        del application.dependency_overrides[require_user]

    assert response.status_code == status.HTTP_200_OK, response.text
    assert await _can_sign_in(application, OPERATOR_USERNAME, NEW_PASSWORD)
    (record,) = await _audit_records(sessions, "user.change-own-password")
    assert record.parameters["had_password"] is False


async def test_a_key_changes_its_accounts_password_only_when_its_scopes_name_it(harness) -> None:
    """A leaked default key cannot give its account a password and sign in with it."""
    _browser, sessions, application = harness
    await _add_user(sessions, OPERATOR_USERNAME, OPERATOR_PASSWORD)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        default_key = await _key(operator_browser)
        me = (await operator_browser.get("/api/auth/me", headers=default_key)).json()
        assert "users:change-own-password" in me["change_own_password_unavailable_reason"]
        refused = await operator_browser.post(
            "/api/v1/users/change-own-password",
            headers=default_key,
            json={"current_password": OPERATOR_PASSWORD, "new_password": NEW_PASSWORD},
        )
        assert refused.status_code == status.HTTP_403_FORBIDDEN
        assert "users:change-own-password" in refused.json()["detail"]

        named_key = await _key(operator_browser, "users:change-own-password")
        response = await operator_browser.post(
            "/api/v1/users/change-own-password",
            headers=named_key,
            json={"current_password": OPERATOR_PASSWORD, "new_password": NEW_PASSWORD},
        )
        assert response.status_code == status.HTTP_200_OK, response.text
        # The key is no browser session: every browser session of the account ends.
        assert (await operator_browser.get("/probe/user")).status_code == 401
    (record,) = await _audit_records(sessions, "user.change-own-password")
    assert record.actor_control_plane_api_key_id is not None


async def test_a_single_sign_on_account_changes_its_password_at_the_identity_provider(
    harness,
) -> None:
    browser, sessions, application = harness
    sso = await _add_user(sessions, "___probe___-sso", None, oidc_subject="___probe___-subject")
    async with sessions() as database_session:
        from control_plane.auth import user_from_roles  # noqa: PLC0415

        row = await database_session.get(UserRow, sso.user_id)
        assert row is not None
        stand_in = user_from_roles(row, frozenset({Role.OPERATOR}))
    reason = stand_in.change_own_password_unavailable_reason
    assert reason is not None and "identity provider" in reason
    application.dependency_overrides[require_user] = lambda: stand_in
    try:
        refused = await browser.post(
            "/api/v1/users/change-own-password", json={"new_password": NEW_PASSWORD}
        )
    finally:
        del application.dependency_overrides[require_user]

    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "identity provider" in refused.json()["detail"]
