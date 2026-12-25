"""Control plane API keys: a user operates the platform from a script or an agent.

These tests run the real authentication -- no ``require_user`` override: a control plane
API key is minted through the commands a signed-in user uses, then presented as
``Authorization: Bearer`` exactly as an agent would, so the digest, the
revocation, the privileged scopes, and the attribution are all proven on
the path production takes.
"""

import uuid
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest
from fastapi import Depends, FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from starlette.middleware.sessions import SessionMiddleware

from control_plane.control_plane_api_keys import (
    router as control_plane_api_keys_router,
)
from control_plane.auth import (
    hash_control_plane_api_key,
    password_hash,
    require_permission,
    require_user,
    router as auth_router,
)
from control_plane.config import settings
from control_plane.config_encryption import decrypt_under_config_encryption_key
from control_plane.database import get_session
from control_plane.metrics_queries import router as metrics_queries_router
from control_plane.prometheus_api import router as prometheus_api_router
from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow, UserRow
from control_plane.schemas import User
from control_plane.permissions import Permission, Role
from control_plane.victoria_metrics import VictoriaMetricsQueries
from tests.control_plane.accounts import account_rows
from tests.control_plane.operator_message_support import assert_is_operator_layout
from tests.control_plane.sqlite_test_engine import connections_in_use, create_sqlite_sessions

ADMIN_USERNAME = "admin"
ADMIN_PASSWORD = "a-long-enough-password"
OPERATOR_USERNAME = "operator"
OPERATOR_PASSWORD = "another-long-enough-password"


def _application(sessions) -> FastAPI:
    """The real auth and control plane API key routers, plus two probe routes standing in for any
    user or administrator command, behind the real session middleware."""
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="___probe___-session-secret")
    application.include_router(auth_router)
    application.include_router(control_plane_api_keys_router)
    # The metrics reads: the control plane's own shape and the Prometheus HTTP API, each
    # behind its own permission, over a metrics store that answers every read.
    application.include_router(metrics_queries_router)
    application.include_router(prometheus_api_router)
    application.state.victoria_metrics_queries = VictoriaMetricsQueries(
        query_url="http://victoria-metrics:8428",
        client=httpx.AsyncClient(
            transport=httpx.MockTransport(
                lambda request: httpx.Response(
                    200, json={"status": "success", "data": {"resultType": "vector", "result": []}}
                )
            )
        ),
    )

    @application.get("/probe/user")
    async def probe_user(user: User = Depends(require_user)) -> dict:
        return {"username": user.username, "authentication_method": user.authentication_method}

    @application.get("/probe/connections")
    async def probe_connections(user: User = Depends(require_user)) -> dict:
        return {
            "username": user.username,
            "connections_in_use": connections_in_use(sessions.kw["bind"]),
        }

    @application.get("/probe/admin")
    async def probe_admin(
        user: User = Depends(require_permission(Permission.SETTINGS_WRITE)),
    ) -> dict:
        return {"username": user.username}

    @application.get("/probe/privileged")
    async def probe_privileged(
        user: User = Depends(require_permission(Permission.USERS_WRITE)),
    ) -> dict:
        return {"username": user.username}

    @application.get("/probe/catalog-write")
    async def probe_catalog_write(
        user: User = Depends(require_permission(Permission.MODEL_CATALOG_WRITE)),
    ) -> dict:
        return {"username": user.username}

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "control-plane-api-keys.sqlite")
    # The login refusal path writes its audit record through the module-level
    # session factory; point it at this test's database.
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    # The encryption secret the opt-in stored copy is keyed by, pointed at a
    # per-test file so the tests never depend on (or touch) a deployment secret.
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    application = _application(sessions)
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as browser:
        setup = await browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as agent:
            yield browser, agent, sessions, application
    await engine.dispose()


async def _create_control_plane_api_key(
    browser: AsyncClient, name: str = "mcp", *, store_secret_value: bool = False, **fields: object
) -> dict:
    response = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": name, "store_secret_value": store_secret_value, **fields},
    )
    assert response.status_code == status.HTTP_201_CREATED, response.text
    return response.json()


async def _add_operator(sessions) -> UserRow:
    """A signed-up operator who is not an administrator."""
    operator, *roles = account_rows(
        OPERATOR_USERNAME,
        Role.OPERATOR,
        password_hash=password_hash.hash(OPERATOR_PASSWORD),
        created_at=datetime.now(UTC),
    )
    async with sessions() as database_session:
        database_session.add(operator)
        await database_session.flush()
        database_session.add_all(roles)
        await database_session.commit()
    assert isinstance(operator, UserRow)
    return operator


@asynccontextmanager
async def _signed_in(
    application: FastAPI, username: str, password: str
) -> AsyncIterator[AsyncClient]:
    """A browser session of its own, signed in as the given user."""
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        response = await client.post(
            "/api/auth/login", json={"username": username, "password": password}
        )
        assert response.status_code == status.HTTP_200_OK, response.text
        yield client


def _bearer(control_plane_api_key: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {control_plane_api_key}"}


async def test_a_control_plane_api_key_signs_in_as_the_user_who_created_it(harness) -> None:
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    response = await agent.get("/probe/user", headers=_bearer(created["key"]))

    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {
        "username": ADMIN_USERNAME,
        "authentication_method": "control_plane_api_key",
    }
    assert created["username"] == ADMIN_USERNAME
    assert created["key"].startswith("onprem-cp-")


async def test_no_database_transaction_is_open_after_the_caller_is_authenticated(harness) -> None:
    """The route shares the session that read the account, and may wait for something
    else for a long time."""
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    with_session = await browser.get("/probe/connections")
    with_key = await agent.get("/probe/connections", headers=_bearer(created["key"]))

    expected = {"username": ADMIN_USERNAME, "connections_in_use": 0}
    assert (with_session.json(), with_key.json()) == (expected, expected)


async def test_a_control_plane_api_key_reads_its_own_account(harness) -> None:
    """`onprem-ai-ctl login` checks a key with /api/auth/me and names the
    account it acts as; a key that does not verify answers the reason."""
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    me = await agent.get("/api/auth/me", headers=_bearer(created["key"]))
    assert me.status_code == status.HTTP_200_OK, me.text
    assert me.json()["username"] == ADMIN_USERNAME
    assert me.json()["authentication_method"] == "control_plane_api_key"
    # The default scope reaches every permission of the account but the privileged
    # ones: changing a model catalog is one, so the key reads catalogs but cannot change
    # them until its scopes name model-catalog:write.
    assert "model-catalog:read" in me.json()["permissions"]
    assert "model-catalog:write" not in me.json()["permissions"]

    unknown = await agent.get("/api/auth/me", headers=_bearer("onprem-cp-___probe___"))
    assert unknown.status_code == status.HTTP_401_UNAUTHORIZED
    assert "Settings" in unknown.json()["detail"]


async def test_only_the_digest_is_stored_and_the_key_is_shown_once(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    async with sessions() as database_session:
        control_plane_api_key_row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert control_plane_api_key_row is not None
    assert control_plane_api_key_row.key_digest == hash_control_plane_api_key(created["key"])
    assert created["key"] not in {control_plane_api_key_row.key_digest, control_plane_api_key_row.key_prefix}
    assert created["key"].startswith(control_plane_api_key_row.key_prefix)

    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    assert listed.status_code == status.HTTP_200_OK
    assert "key" not in listed.json()["control_plane_api_keys"][0]
    assert created["key"] not in listed.text


async def test_a_revoked_control_plane_api_key_stops_working_on_the_next_request(harness) -> None:
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    assert (await agent.get("/probe/user", headers=_bearer(created["key"]))).status_code == 200

    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )
    assert revoked.status_code == status.HTTP_200_OK
    assert revoked.json()["revoked_at"] is not None

    refused = await agent.get("/probe/user", headers=_bearer(created["key"]))
    assert refused.status_code == status.HTTP_401_UNAUTHORIZED
    assert "revoked" in refused.json()["detail"]
    assert refused.headers["www-authenticate"] == "Bearer"


async def test_an_unknown_control_plane_api_key_and_a_malformed_header_are_refused_with_the_reason(
    harness,
) -> None:
    _browser, agent, _sessions, _application = harness
    unknown = await agent.get("/probe/user", headers=_bearer("onprem-cp-___probe___"))
    assert unknown.status_code == status.HTTP_401_UNAUTHORIZED
    assert "Settings" in unknown.json()["detail"]

    malformed = await agent.get("/probe/user", headers={"Authorization": "Basic Zm9vOmJhcg=="})
    assert malformed.status_code == status.HTTP_401_UNAUTHORIZED
    assert "Bearer" in malformed.json()["detail"]


async def test_a_control_plane_api_key_carries_its_users_rights_and_no_more(harness) -> None:
    _browser, agent, sessions, application = harness
    await _add_operator(sessions)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        created = await _create_control_plane_api_key(operator)

    refused = await agent.get("/probe/admin", headers=_bearer(created["key"]))

    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in refused.json()["detail"]
    assert OPERATOR_USERNAME in refused.json()["detail"]


async def test_all_of_account_never_reaches_a_privileged_permission(harness) -> None:
    """A key that leaks with the default scope cannot make more keys, read stored
    secrets or change accounts, even an administrator's: all-of-account leaves the
    privileged permissions out. The same administrator in the browser holds them."""
    browser, agent, _sessions, _application = harness
    admin_control_plane_api_key = await _create_control_plane_api_key(browser)
    headers = _bearer(admin_control_plane_api_key["key"])

    assert (await agent.get("/probe/admin", headers=headers)).status_code == status.HTTP_200_OK
    minted = await agent.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "escalation"}, headers=headers
    )
    assert minted.status_code == status.HTTP_403_FORBIDDEN
    assert "control-plane-api-keys:write" in minted.json()["detail"]
    listed = await agent.get("/api/v1/control-plane/api-keys/list", headers=headers)
    assert listed.status_code == status.HTTP_403_FORBIDDEN
    privileged = await agent.get("/probe/privileged", headers=headers)
    assert privileged.status_code == status.HTTP_403_FORBIDDEN
    assert "users:write" in privileged.json()["detail"]
    assert (await browser.get("/probe/privileged")).status_code == status.HTTP_200_OK


async def test_a_privileged_permission_named_on_the_key_is_reached(harness) -> None:
    """Everything is possible programmatically: an administrator names a privileged
    permission on a key, and the key reaches it next to all-of-account."""
    browser, agent, _sessions, _application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "provisioner", "scopes": ["all-of-account", "users:write"]},
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    headers = _bearer(created.json()["key"])

    assert (await agent.get("/probe/admin", headers=headers)).status_code == status.HTTP_200_OK
    assert (await agent.get("/probe/privileged", headers=headers)).status_code == status.HTTP_200_OK
    # users:write does not bring control-plane-api-keys:write with it.
    minted = await agent.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "another"}, headers=headers
    )
    assert minted.status_code == status.HTTP_403_FORBIDDEN


async def test_changing_a_model_catalog_needs_the_permission_named_on_the_key(harness) -> None:
    """A catalog's compose files decide what runs on the inference nodes, so adding,
    pushing, updating or removing a catalog is privileged: a key with the default scope
    is refused, naming the permission, and a key that names model-catalog:write is let
    through. The same administrator in the browser needs nothing more."""
    browser, agent, _sessions, _application = harness
    default = await _create_control_plane_api_key(browser)
    refused = await agent.get("/probe/catalog-write", headers=_bearer(default["key"]))
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "model-catalog:write" in refused.json()["detail"]
    assert (await browser.get("/probe/catalog-write")).status_code == status.HTTP_200_OK

    named = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "catalog-pusher", "scopes": ["all-of-account", "model-catalog:write"]},
    )
    assert named.status_code == status.HTTP_201_CREATED, named.text
    allowed = await agent.get("/probe/catalog-write", headers=_bearer(named.json()["key"]))
    assert allowed.status_code == status.HTTP_200_OK, allowed.text


async def test_a_key_makes_keys_only_within_its_own_scopes(harness) -> None:
    """A key holding control-plane-api-keys:write makes keys, never one that can do
    more than it can: a scope it cannot use is refused, and nothing is made."""
    browser, agent, sessions, _application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "key-manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    headers = _bearer(created.json()["key"])

    narrower = await agent.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "metrics-reader", "scopes": ["metrics:read"], "lifetime_days": 1},
        headers=headers,
    )
    assert narrower.status_code == status.HTTP_201_CREATED, narrower.text
    assert narrower.json()["scopes"] == ["metrics:read"]

    for scopes in (["users:write"], ["all-of-account"], ["metrics:read", "settings:write"]):
        refused = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={
                "name": f"wider-{len(scopes)}-{scopes[-1].replace(':', '-')}",
                "scopes": scopes,
                "lifetime_days": 1,
            },
            headers=headers,
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
        assert "cannot make a key that can do more than it can" in refused.json()["detail"]
    async with sessions() as database_session:
        names = set(
            (await database_session.scalars(select(ControlPlaneApiKeyRow.name))).all()
        )
    assert names == {"key-manager", "metrics-reader"}


async def test_all_of_account_combines_only_with_privileged_names(harness) -> None:
    browser, _agent, _sessions, _application = harness
    refused = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "redundant", "scopes": ["all-of-account", "metrics:read"]},
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "metrics:read" in refused.json()["detail"]


async def test_a_control_plane_api_key_cannot_be_created_for_another_user(harness) -> None:
    """The request names no owner: a control plane API key always acts as whoever created it."""
    browser, _agent, sessions, _application = harness
    operator = await _add_operator(sessions)

    response = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "for-someone-else", "user_id": str(operator.user_id)},
    )

    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_a_name_is_kept_forever_per_user(harness) -> None:
    browser, _agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser, "mcp")
    await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    again = await browser.post("/api/v1/control-plane/api-keys/create", json={"name": "mcp"})

    assert again.status_code == status.HTTP_409_CONFLICT
    assert "revoked" in again.json()["detail"]
    assert "choose another name" in again.json()["detail"]


async def test_the_audit_log_attributes_control_plane_api_key_management_to_the_user(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    async with sessions() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action.in_(
                        [
                            "control-plane-api-key.create",
                            "control-plane-api-key.revoke",
                        ]
                    )
                )
            )
        ).all()
    assert sorted(record.action for record in records) == [
        "control-plane-api-key.create",
        "control-plane-api-key.revoke",
    ]
    assert {record.actor_username for record in records} == {ADMIN_USERNAME}
    # The key itself never reaches the trail.
    for record in records:
        assert created["key"] not in str(record.parameters)


async def test_the_audit_log_names_the_address_a_key_was_created_and_revoked_from(harness) -> None:
    _browser, _agent, sessions, application = harness
    async with AsyncClient(
        transport=ASGITransport(app=application, client=("203.0.113.9", 40000)),
        base_url="http://test",
    ) as elsewhere:
        signed_in = await elsewhere.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert signed_in.status_code == status.HTTP_200_OK, signed_in.text
        created = await _create_control_plane_api_key(elsewhere, "made-elsewhere")
        revoked = await elsewhere.post(
            "/api/v1/control-plane/api-keys/revoke",
            json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
        )
        assert revoked.status_code == status.HTTP_200_OK, revoked.text

    async with sessions() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action.in_(
                        [
                            "control-plane-api-key.create",
                            "control-plane-api-key.revoke",
                        ]
                    )
                )
            )
        ).all()
    assert {record.action: record.client_ip for record in records} == {
        "control-plane-api-key.create": "203.0.113.9",
        "control-plane-api-key.revoke": "203.0.113.9",
    }


async def test_last_used_is_recorded_when_a_control_plane_api_key_signs_in(harness) -> None:
    browser, agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    assert created["last_used_at"] is None

    await agent.get("/probe/user", headers=_bearer(created["key"]))

    async with sessions() as database_session:
        control_plane_api_key_row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
    assert control_plane_api_key_row is not None
    assert control_plane_api_key_row.last_used_at is not None
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    assert listed.json()["control_plane_api_keys"][0]["last_used_at"] is not None


async def test_a_non_administrator_sees_and_revokes_only_their_own_control_plane_api_keys(harness) -> None:
    browser, _agent, sessions, application = harness
    admin_control_plane_api_key = await _create_control_plane_api_key(browser, "admin-agent")
    await _add_operator(sessions)

    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        own = await _create_control_plane_api_key(operator, "operator-agent")
        assert own["username"] == OPERATOR_USERNAME

        listed = await operator.get("/api/v1/control-plane/api-keys/list")
        assert [control_plane_api_key["name"] for control_plane_api_key in listed.json()["control_plane_api_keys"]] == [
            "operator-agent"
        ]
        someone_elses = await operator.post(
            "/api/v1/control-plane/api-keys/revoke",
            json={"control_plane_api_key_id": admin_control_plane_api_key["control_plane_api_key_id"]},
        )
        assert someone_elses.status_code == status.HTTP_404_NOT_FOUND

    # The administrator sees every control plane API key, and may revoke any of them.
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    assert {control_plane_api_key["name"] for control_plane_api_key in listed.json()["control_plane_api_keys"]} == {
        "admin-agent",
        "operator-agent",
    }
    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": own["control_plane_api_key_id"]},
    )
    assert revoked.status_code == status.HTTP_200_OK


async def test_no_copy_of_the_key_is_stored_without_the_opt_in(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    assert created["secret_stored"] is False
    async with sessions() as database_session:
        control_plane_api_key_row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert control_plane_api_key_row is not None
    assert control_plane_api_key_row.encrypted_secret_value is None


async def test_the_opted_in_copy_is_encrypted_and_decrypts_to_the_key(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser, store_secret_value=True)

    assert created["secret_stored"] is True
    async with sessions() as database_session:
        control_plane_api_key_row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert control_plane_api_key_row is not None
    encrypted_secret_value = control_plane_api_key_row.encrypted_secret_value
    assert encrypted_secret_value is not None
    assert created["key"] not in encrypted_secret_value
    assert (
        decrypt_under_config_encryption_key(
            encrypted_secret_value, b"onprem-ai:control-plane:control-plane-api-key-secret:v1"
        ).decode("utf-8")
        == created["key"]
    )
    # Bound to its purpose: the same ciphertext read as an API gateway key copy fails.
    with pytest.raises(RuntimeError):
        decrypt_under_config_encryption_key(
            encrypted_secret_value, b"onprem-ai:control-plane:api-gateway-key-secret:v1"
        )
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    assert listed.json()["control_plane_api_keys"][0]["secret_stored"] is True
    assert created["key"] not in listed.text


async def test_revocation_clears_the_stored_copy(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser, store_secret_value=True)

    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    assert revoked.json()["secret_stored"] is False
    async with sessions() as database_session:
        control_plane_api_key_row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert control_plane_api_key_row is not None
    assert control_plane_api_key_row.encrypted_secret_value is None


async def test_the_list_leaves_revoked_keys_out_unless_asked(harness) -> None:
    browser, _agent, _sessions, _application = harness
    await _create_control_plane_api_key(browser, "active-agent")
    revoked = await _create_control_plane_api_key(browser, "retired-agent")
    await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": revoked["control_plane_api_key_id"]},
    )

    by_default = await browser.get("/api/v1/control-plane/api-keys/list")
    with_revoked = await browser.get(
        "/api/v1/control-plane/api-keys/list", params={"include_revoked": "true"}
    )

    assert [
        control_plane_api_key["name"]
        for control_plane_api_key in by_default.json()["control_plane_api_keys"]
    ] == ["active-agent"]
    assert [
        control_plane_api_key["name"]
        for control_plane_api_key in with_revoked.json()["control_plane_api_keys"]
    ] == ["active-agent", "retired-agent"]


async def test_the_list_names_both_mcp_views_on_the_address_it_was_reached_on(harness) -> None:
    browser, _agent, _sessions, _application = harness

    listed = await browser.get(
        "/api/v1/control-plane/api-keys/list", headers={"Host": "192.0.2.10:5173"}
    )

    assert listed.json()["mcp_endpoint_url"] == "http://192.0.2.10:5173/mcp"
    assert listed.json()["mcp_flat_endpoint_url"] == "http://192.0.2.10:5173/mcp/flat"


async def test_the_owner_reads_a_stored_key_back_and_the_read_is_audited(harness) -> None:
    browser, agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser, store_secret_value=True)
    assert created["secret_unavailable_reason"] is None

    revealed = await browser.post(
        "/api/v1/control-plane/api-keys/reveal-key",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    assert revealed.status_code == status.HTTP_200_OK, revealed.text
    assert revealed.json() == {"name": "mcp", "key": created["key"]}
    async with sessions() as database_session:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "control-plane-api-key.reveal-key"
                )
            )
        ).all()
    assert [record.actor_username for record in records] == [ADMIN_USERNAME]
    assert created["key"] not in str(records[0].parameters)
    # Reading a key back is credential management: a control plane API key cannot.
    by_key = await agent.post(
        "/api/v1/control-plane/api-keys/reveal-key",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
        headers=_bearer(created["key"]),
    )
    assert by_key.status_code == status.HTTP_403_FORBIDDEN


async def test_a_key_without_a_stored_copy_says_why_it_cannot_be_shown(harness) -> None:
    browser, _agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    assert "without 'Store API key value'" in created["secret_unavailable_reason"]

    refused = await browser.post(
        "/api/v1/control-plane/api-keys/reveal-key",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "Create a new key with that option on" in refused.json()["detail"]


async def test_a_revoked_key_cannot_be_shown(harness) -> None:
    browser, _agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser, store_secret_value=True)
    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )
    assert "revoked" in revoked.json()["secret_unavailable_reason"]

    refused = await browser.post(
        "/api/v1/control-plane/api-keys/reveal-key",
        json={"control_plane_api_key_id": created["control_plane_api_key_id"]},
    )

    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "revoked" in refused.json()["detail"]


async def test_only_the_keys_own_user_can_show_it_not_even_an_administrator(harness) -> None:
    browser, _agent, sessions, application = harness
    await _add_operator(sessions)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        operator_key = await _create_control_plane_api_key(
            operator, "operator-agent", store_secret_value=True
        )
        assert operator_key["secret_unavailable_reason"] is None

    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    as_administrator_sees_it = next(
        each
        for each in listed.json()["control_plane_api_keys"]
        if each["name"] == "operator-agent"
    )
    assert "Only the user this control plane API key acts as" in (
        as_administrator_sees_it["secret_unavailable_reason"]
    )
    refused = await browser.post(
        "/api/v1/control-plane/api-keys/reveal-key",
        json={"control_plane_api_key_id": operator_key["control_plane_api_key_id"]},
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "Only the user this control plane API key acts as" in refused.json()["detail"]


async def test_a_name_outside_the_rule_is_refused_with_the_rule_in_words(harness) -> None:
    browser, _agent, _sessions, _application = harness

    refused = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "Claude Code"}
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = refused.json()["detail"]
    assert "'Claude Code' cannot name a control plane API key" in detail
    assert "Lowercase letters, digits and hyphens" in detail
    listed = await browser.get("/api/v1/control-plane/api-keys/list")
    assert listed.json()["name_rule"].startswith("Lowercase letters, digits and hyphens")


async def test_each_key_says_why_it_cannot_be_revoked(harness) -> None:
    browser, _agent, sessions, application = harness
    admin_key = await _create_control_plane_api_key(browser, "admin-agent")
    assert admin_key["revoke_unavailable_reason"] is None
    await _add_operator(sessions)

    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator:
        own = await _create_control_plane_api_key(operator, "operator-agent")
        assert own["revoke_unavailable_reason"] is None
        revoked = await operator.post(
            "/api/v1/control-plane/api-keys/revoke",
            json={"control_plane_api_key_id": own["control_plane_api_key_id"]},
        )
    assert revoked.json()["revoke_unavailable_reason"] == (
        "This control plane API key is already revoked."
    )


async def test_a_new_key_works_30_days_by_default(harness) -> None:
    browser, _agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser, "default-lifetime")
    created_at = datetime.fromisoformat(created["created_at"])
    expires_at = datetime.fromisoformat(created["expires_at"])
    assert (expires_at - created_at).days == 30
    assert created["expired"] is False
    listed = (await browser.get("/api/v1/control-plane/api-keys/list")).json()
    assert listed["default_lifetime_days"] == 30
    assert listed["lifetime_day_choices"] == [7, 30, 90, 365, None]


async def test_a_key_may_never_expire(harness) -> None:
    browser, agent, _sessions, _application = harness
    response = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "forever", "lifetime_days": None},
    )
    assert response.status_code == status.HTTP_201_CREATED, response.text
    assert response.json()["expires_at"] is None
    assert (await agent.get("/probe/user", headers=_bearer(response.json()["key"]))).status_code == 200


async def test_an_expired_key_is_refused_with_its_date(harness) -> None:
    browser, agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser, "short-lived")
    async with sessions() as database_session:
        row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
        assert row is not None
        row.created_at = datetime.now(UTC) - timedelta(days=31)
        row.expires_at = datetime.now(UTC) - timedelta(days=1)
        await database_session.commit()

    refused = await agent.get("/probe/user", headers=_bearer(created["key"]))

    assert refused.status_code == status.HTTP_401_UNAUTHORIZED
    assert "'short-lived' expired on" in refused.json()["detail"]
    assert "Settings → MCP access" in refused.json()["detail"]
    listed = (await browser.get("/api/v1/control-plane/api-keys/list")).json()
    view = next(
        key for key in listed["control_plane_api_keys"] if key["name"] == "short-lived"
    )
    assert view["expired"] is True


async def test_a_key_lifetime_out_of_range_is_refused(harness) -> None:
    browser, _agent, _sessions, _application = harness
    for lifetime_days in (0, 3651):
        refused = await browser.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": f"bad-{lifetime_days}", "lifetime_days": lifetime_days},
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


# --- Scopes ---------------------------------------------------------------------


async def _create_scoped_key(browser: AsyncClient, name: str, scopes: list[str]):
    return await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": name, "scopes": scopes}
    )


async def test_a_key_without_scopes_named_may_do_everything_its_account_may(harness) -> None:
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    assert created["scopes"] == ["all-of-account"]
    assert (
        await agent.get("/probe/admin", headers=_bearer(created["key"]))
    ).status_code == status.HTTP_200_OK


async def test_a_scoped_key_may_do_only_what_its_scopes_name(harness) -> None:
    browser, agent, _sessions, _application = harness
    response = await _create_scoped_key(browser, "reader", ["metrics:read"])
    assert response.status_code == status.HTTP_201_CREATED, response.text
    created = response.json()
    assert created["scopes"] == ["metrics:read"]

    # The administrator's key, scoped to one read, cannot change settings.
    refused = await agent.get("/probe/admin", headers=_bearer(created["key"]))
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "settings:write" in refused.json()["detail"]
    me = (await agent.get("/api/auth/me", headers=_bearer(created["key"]))).json()
    assert me["permissions"] == ["metrics:read"]
    assert "administrator" in me["roles"]


async def test_a_prometheus_read_key_reads_the_prometheus_api_and_nothing_else(harness) -> None:
    """The key a Grafana data source holds: it reads metrics through the Prometheus HTTP
    API, and no other route, not even the same reads in the control plane's own shape."""
    browser, agent, _sessions, _application = harness
    response = await _create_scoped_key(browser, "grafana", ["prometheus:read"])
    assert response.status_code == status.HTTP_201_CREATED, response.text
    headers = _bearer(response.json()["key"])

    read = await agent.post(
        "/api/v1/prometheus/api/v1/query", data={"query": "up"}, headers=headers
    )
    assert read.status_code == status.HTTP_200_OK, read.text
    assert read.json()["status"] == "success"

    own_shape = await agent.get(
        "/api/v1/time-series/query", params={"query": "up"}, headers=headers
    )
    assert own_shape.status_code == status.HTTP_403_FORBIDDEN, own_shape.text
    assert "metrics:read" in own_shape.json()["detail"]
    assert (
        await agent.get("/probe/admin", headers=headers)
    ).status_code == status.HTTP_403_FORBIDDEN
    me = (await agent.get("/api/auth/me", headers=headers)).json()
    assert me["permissions"] == ["prometheus:read"]


async def test_a_metrics_read_key_does_not_reach_the_prometheus_api(harness) -> None:
    """``metrics:read`` opens the control plane's own metrics reads; the Prometheus HTTP
    API asks for ``prometheus:read`` and nothing else."""
    browser, agent, _sessions, _application = harness
    response = await _create_scoped_key(browser, "metrics-reader", ["metrics:read"])
    assert response.status_code == status.HTTP_201_CREATED, response.text

    refused = await agent.get(
        "/api/v1/prometheus/api/v1/query",
        params={"query": "up"},
        headers=_bearer(response.json()["key"]),
    )

    assert refused.status_code == status.HTTP_403_FORBIDDEN, refused.text
    assert "prometheus:read" in refused.json()["detail"]


async def test_a_scope_never_widens_what_the_account_may_do(harness) -> None:
    _browser, agent, sessions, application = harness
    await _add_operator(sessions)
    async with _signed_in(application, OPERATOR_USERNAME, OPERATOR_PASSWORD) as operator_browser:
        response = await _create_scoped_key(operator_browser, "wide", ["settings:write"])
    assert response.status_code == status.HTTP_201_CREATED, response.text
    key = response.json()["key"]
    # The Operator's key names settings:write, which the Operator does not hold.
    assert (
        await agent.get("/probe/admin", headers=_bearer(key))
    ).status_code == status.HTTP_403_FORBIDDEN
    me = (await agent.get("/api/auth/me", headers=_bearer(key))).json()
    assert me["permissions"] == []


async def test_an_empty_or_unknown_scope_is_refused_and_no_key_is_made(harness) -> None:
    browser, _agent, sessions, _application = harness
    empty = await _create_scoped_key(browser, "empty", [])
    assert empty.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "at least one scope" in empty.json()["detail"]
    unknown = await _create_scoped_key(browser, "typo", ["metrics:raed"])
    assert unknown.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "metrics:raed" in unknown.json()["detail"]
    async with sessions() as database_session:
        names = (await database_session.scalars(select(ControlPlaneApiKeyRow.name))).all()
    assert "empty" not in names and "typo" not in names


async def test_the_audit_log_names_the_key_a_request_was_made_with(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser)
    # Made in a browser: the record names the account and no key.
    (made_in_a_browser,) = await _audit_records(sessions, "control-plane-api-key.create")
    assert made_in_a_browser.actor_control_plane_api_key_id is None

    # An action taken with the key names it: the actor of a request is built from the
    # request's User, which carries the key it authenticated with.
    from control_plane.audit import AuditTrigger, UserActor, record_audit
    from control_plane.auth import user_from_roles

    async with sessions() as database_session:
        key_row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
        assert key_row is not None
        owner = await database_session.get(UserRow, key_row.user_id)
        assert owner is not None
        user = user_from_roles(owner, frozenset({Role.ADMINISTRATOR}), "control_plane_api_key", key_row)
        await record_audit(
            database_session,
            action="user.deactivate",
            trigger=AuditTrigger(kind="api", context={"route": "/___probe___", "method": "POST"}),
            actor=UserActor.of(user),
            parameters={},
            outcome="succeeded",
        )
        await database_session.commit()
    (made_with_the_key,) = await _audit_records(sessions, "user.deactivate")
    assert made_with_the_key.actor_control_plane_api_key_id == key_row.control_plane_api_key_id
    assert made_with_the_key.actor_username == ADMIN_USERNAME


async def _audit_records(sessions, action: str) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == action)
                )
            ).all()
        )


async def test_all_of_account_takes_no_permission_it_already_holds(harness) -> None:
    browser, _agent, _sessions, _application = harness
    mixed = await _create_scoped_key(browser, "mixed", ["all-of-account", "metrics:read"])
    assert mixed.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "combined only with privileged permission names" in mixed.json()["detail"]


async def test_a_key_makes_keys_no_longer_lived_than_itself(harness) -> None:
    browser, agent, _sessions, _application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "short-lived-manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
            "lifetime_days": 7,
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    headers = _bearer(created.json()["key"])

    for lifetime_days in (None, 30):
        refused = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": f"outliving-{lifetime_days}", "scopes": ["metrics:read"],
                  "lifetime_days": lifetime_days},
            headers=headers,
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
        assert "works longer than it does" in refused.json()["detail"]
    within = await agent.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "within", "scopes": ["metrics:read"], "lifetime_days": 1},
        headers=headers,
    )
    assert within.status_code == status.HTTP_201_CREATED, within.text


async def test_a_key_missing_a_scope_is_told_to_change_the_key_not_the_roles(harness) -> None:
    """An administrator's key with all-of-account asks for a privileged permission: the
    refusal names the key's scopes, never a role the account already holds."""
    browser, agent, _sessions, _application = harness
    created = await _create_control_plane_api_key(browser)

    refused = await agent.get("/probe/privileged", headers=_bearer(created["key"]))

    assert refused.status_code == status.HTTP_403_FORBIDDEN
    detail = refused.json()["detail"]
    assert "holds it, but the control plane API key" in detail
    assert "privileged permission: all-of-account does not include it" in detail
    assert "Settings → MCP access" in detail
    assert "gives an account a role" not in detail


async def test_the_list_offers_the_accounts_scopes_with_the_privileged_ones_apart(harness) -> None:
    """The create dialog renders what the control plane answers: the account's ordinary
    permissions to pick one by one, and its privileged ones, each with what it opens,
    to add beside all-of-account."""
    browser, _agent, _sessions, _application = harness

    listed = await browser.get("/api/v1/control-plane/api-keys/list")

    assert listed.status_code == status.HTTP_200_OK, listed.text
    body = listed.json()
    privileged = {choice["permission"]: choice["description"] for choice in body["privileged_scope_choices"]}
    assert "users:write" in privileged
    assert privileged["control-plane-api-keys:write"].startswith("Create, list, show and revoke")
    assert "users:write" not in body["permission_scope_choices"]
    assert "metrics:read" in body["permission_scope_choices"]
    assert set(body["permission_scope_choices"]).isdisjoint(privileged)


# --- The DevOps agent acting with a key ---------------------------------------------


async def test_the_agent_acts_with_its_users_stored_key_and_is_refused_any_other(harness) -> None:
    browser, _agent, sessions, _application = harness
    from control_plane.control_plane_api_keys import (
        ControlPlaneApiKeyNotUsable,
        control_plane_api_key_for_agent,
    )

    stored = await _create_control_plane_api_key(browser, "agent-stored", store_secret_value=True)
    digest_only = await _create_control_plane_api_key(browser, "agent-digest-only")
    operator = await _add_operator(sessions)
    async with sessions() as database_session:
        admin_id = (
            await database_session.scalars(select(UserRow.user_id).where(UserRow.username == ADMIN_USERNAME))
        ).one()

        key = await control_plane_api_key_for_agent(
            database_session, stored["control_plane_api_key_id"], admin_id
        )
        assert key == stored["key"]
        with pytest.raises(ControlPlaneApiKeyNotUsable, match="Store API key value"):
            await control_plane_api_key_for_agent(
                database_session, digest_only["control_plane_api_key_id"], admin_id
            )
        with pytest.raises(ControlPlaneApiKeyNotUsable, match="only with your own keys"):
            await control_plane_api_key_for_agent(
                database_session, stored["control_plane_api_key_id"], operator.user_id
            )
        with pytest.raises(ControlPlaneApiKeyNotUsable, match="is not a control plane API key id"):
            await control_plane_api_key_for_agent(database_session, "___probe___", admin_id)

    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": stored["control_plane_api_key_id"]},
    )
    assert revoked.status_code == status.HTTP_200_OK, revoked.text
    async with sessions() as database_session:
        with pytest.raises(ControlPlaneApiKeyNotUsable, match="revoked"):
            await control_plane_api_key_for_agent(
                database_session, stored["control_plane_api_key_id"], admin_id
            )


# --- The address limit ----------------------------------------------------------------


def _from_address(application: FastAPI, address: str) -> AsyncClient:
    """A client whose requests reach the control plane from ``address``."""
    return AsyncClient(
        transport=ASGITransport(app=application, client=(address, 40000)),
        base_url="http://test",
    )


async def _create_limited_key(
    browser: AsyncClient, name: str, allowed_source_ranges: list[str], **more
) -> dict:
    response = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": name, "allowed_source_ranges": allowed_source_ranges, **more},
    )
    assert response.status_code == status.HTTP_201_CREATED, response.text
    return response.json()


async def test_a_key_with_an_address_limit_works_only_from_inside_it(harness) -> None:
    browser, _agent, sessions, application = harness
    created = await _create_limited_key(browser, "limited", ["203.0.113.0/24"])

    async with _from_address(application, "198.51.100.4") as outside:
        refused = await outside.get("/probe/user", headers=_bearer(created["key"]))

    assert refused.status_code == status.HTTP_401_UNAUTHORIZED
    assert refused.headers["www-authenticate"] == "Bearer"
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    # The key by its name, and the address the request came from, which the caller
    # knows already.
    assert "The control plane API key 'limited' does not work from 198.51.100.4." in detail
    assert "this request came from 198.51.100.4" in detail
    # The next step, and where it lives.
    assert "Create or confirm access again from this address" in detail
    assert "Settings → MCP access" in detail
    # Never the addresses the key works from.
    assert "203.0.113" not in detail
    # A refused request is not a use of the key.
    async with sessions() as database_session:
        row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
        assert row is not None
        assert row.last_used_at is None

    async with _from_address(application, "203.0.113.7") as inside:
        accepted = await inside.get("/probe/user", headers=_bearer(created["key"]))

    assert accepted.status_code == status.HTTP_200_OK, accepted.text
    assert accepted.json()["username"] == ADMIN_USERNAME
    async with sessions() as database_session:
        row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
        assert row is not None
        assert row.last_used_at is not None


async def test_an_ipv4_address_written_as_ipv6_matches_the_keys_ipv4_range(harness) -> None:
    browser, _agent, _sessions, application = harness
    created = await _create_limited_key(browser, "dual-stack", ["203.0.113.7"])

    async with _from_address(application, "::ffff:203.0.113.7") as mapped:
        accepted = await mapped.get("/probe/user", headers=_bearer(created["key"]))
    async with _from_address(application, "::ffff:203.0.113.8") as neighbour:
        refused = await neighbour.get("/probe/user", headers=_bearer(created["key"]))

    assert accepted.status_code == status.HTTP_200_OK, accepted.text
    assert refused.status_code == status.HTTP_401_UNAUTHORIZED


async def test_a_key_with_an_address_limit_is_refused_when_the_address_is_unknown(
    harness,
) -> None:
    """A request whose address the control plane cannot tell is outside every limit;
    a key without a limit does not need the address."""
    from fastapi import HTTPException

    from control_plane.auth import _control_plane_api_key_user

    browser, _agent, sessions, _application = harness
    limited = await _create_limited_key(browser, "limited", ["203.0.113.0/24"])
    unlimited = await _create_control_plane_api_key(browser, "unlimited")

    async with sessions() as database_session:
        with pytest.raises(HTTPException) as refused:
            await _control_plane_api_key_user(limited["key"], database_session, None)
        key_row, user_row = await _control_plane_api_key_user(
            unlimited["key"], database_session, None
        )

    assert refused.value.status_code == status.HTTP_401_UNAUTHORIZED
    detail = refused.value.detail
    assert isinstance(detail, str)
    assert_is_operator_layout(detail)
    assert "The control plane API key 'limited' was refused for this request." in detail
    assert "could not tell which address this request came from" in detail
    assert "Settings → MCP access" in detail
    assert "203.0.113" not in detail
    assert key_row.name == "unlimited"
    assert user_row.username == ADMIN_USERNAME


async def test_the_address_limit_is_stored_as_ranges_and_listed(harness) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_limited_key(
        browser, "limited", ["203.0.113.7", "203.0.113.7/32", "2001:db8::/64"]
    )
    await _create_control_plane_api_key(browser, "unlimited")

    assert created["allowed_source_ranges"] == ["203.0.113.7/32", "2001:db8::/64"]
    async with sessions() as database_session:
        row = await database_session.get(
            ControlPlaneApiKeyRow, uuid.UUID(created["control_plane_api_key_id"])
        )
    assert row is not None
    assert row.allowed_source_ranges == ["203.0.113.7/32", "2001:db8::/64"]
    listed = (await browser.get("/api/v1/control-plane/api-keys/list")).json()
    assert {
        key["name"]: key["allowed_source_ranges"] for key in listed["control_plane_api_keys"]
    } == {"limited": ["203.0.113.7/32", "2001:db8::/64"], "unlimited": None}


async def test_the_list_names_the_address_the_request_came_from(harness) -> None:
    browser, _agent, _sessions, application = harness

    here = await browser.get("/api/v1/control-plane/api-keys/list")
    async with _from_address(application, "203.0.113.9") as elsewhere:
        signed_in = await elsewhere.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert signed_in.status_code == status.HTTP_200_OK, signed_in.text
        there = await elsewhere.get("/api/v1/control-plane/api-keys/list")

    assert here.json()["request_source_address"] == "127.0.0.1"
    assert there.status_code == status.HTTP_200_OK, there.text
    assert there.json()["request_source_address"] == "203.0.113.9"


@pytest.mark.parametrize(
    ("allowed_source_ranges", "expected_words"),
    [
        (["0.0.0.0/0"], "holds every address"),
        (["203.0.113.7", "::/0"], "holds every address"),
        ([], "empty list"),
        (["10.0.0.5/24"], "Give 10.0.0.0/24 for the whole range"),
        (["fe80::1%eth0"], "scope id"),
        (["not-an-address"], "is not an IPv4 or IPv6 address or a CIDR range"),
        ([f"203.0.113.{host}" for host in range(9)], "at most 8"),
    ],
)
async def test_an_address_limit_outside_the_rule_is_refused_and_no_key_is_made(
    harness, allowed_source_ranges: list[str], expected_words: str
) -> None:
    browser, _agent, sessions, _application = harness

    refused = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "refused", "allowed_source_ranges": allowed_source_ranges},
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    assert expected_words in detail
    async with sessions() as database_session:
        names = (await database_session.scalars(select(ControlPlaneApiKeyRow.name))).all()
    assert "refused" not in names


async def test_a_key_with_an_address_limit_makes_keys_only_within_it(harness) -> None:
    browser, _agent, _sessions, application = harness
    created = await _create_limited_key(
        browser,
        "limited-manager",
        ["203.0.113.0/24"],
        scopes=["metrics:read", "control-plane-api-keys:write"],
    )
    headers = _bearer(created["key"])

    async with _from_address(application, "203.0.113.7") as agent:
        unlimited = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": "unlimited", "scopes": ["metrics:read"], "lifetime_days": 7},
            headers=headers,
        )
        wider = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={
                "name": "wider",
                "scopes": ["metrics:read"],
                "lifetime_days": 7,
                "allowed_source_ranges": ["203.0.113.7", "198.51.100.0/24"],
            },
            headers=headers,
        )
        within = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={
                "name": "within",
                "scopes": ["metrics:read"],
                "lifetime_days": 7,
                "allowed_source_ranges": ["203.0.113.0/25"],
            },
            headers=headers,
        )

    assert unlimited.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, unlimited.text
    assert_is_operator_layout(unlimited.json()["detail"])
    assert "works from more addresses than it does" in unlimited.json()["detail"]
    assert "without an address limit" in unlimited.json()["detail"]
    assert wider.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, wider.text
    assert_is_operator_layout(wider.json()["detail"])
    assert "these ranges lie outside its own: 198.51.100.0/24" in wider.json()["detail"]
    assert "Settings → MCP access" in wider.json()["detail"]
    assert within.status_code == status.HTTP_201_CREATED, within.text
    assert within.json()["allowed_source_ranges"] == ["203.0.113.0/25"]


async def test_a_browser_session_and_a_key_without_a_limit_choose_any_address_limit(
    harness,
) -> None:
    browser, agent, _sessions, _application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "manager", "scopes": ["metrics:read", "control-plane-api-keys:write"]},
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text

    limited = await agent.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "limited-by-a-key",
            "scopes": ["metrics:read"],
            "lifetime_days": 7,
            "allowed_source_ranges": ["198.51.100.4"],
        },
        headers=_bearer(created.json()["key"]),
    )

    assert limited.status_code == status.HTTP_201_CREATED, limited.text
    assert limited.json()["allowed_source_ranges"] == ["198.51.100.4/32"]


# --- A lifetime in hours ---------------------------------------------------------------


async def test_a_key_may_work_for_hours(harness) -> None:
    browser, _agent, _sessions, _application = harness

    response = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "eight-hours", "lifetime_hours": 8}
    )

    assert response.status_code == status.HTTP_201_CREATED, response.text
    created_at = datetime.fromisoformat(response.json()["created_at"])
    expires_at = datetime.fromisoformat(response.json()["expires_at"])
    assert expires_at - created_at == timedelta(hours=8)


@pytest.mark.parametrize("lifetime_days", [7, None])
async def test_days_and_hours_together_are_refused_naming_both(harness, lifetime_days) -> None:
    browser, _agent, sessions, _application = harness

    refused = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "both", "lifetime_days": lifetime_days, "lifetime_hours": 8},
    )

    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
    detail = refused.json()["detail"]
    assert_is_operator_layout(detail)
    assert "lifetime_days and lifetime_hours were both given" in detail
    assert "Give lifetime_days or lifetime_hours, never both." in detail
    async with sessions() as database_session:
        names = (await database_session.scalars(select(ControlPlaneApiKeyRow.name))).all()
    assert "both" not in names


async def test_a_lifetime_in_hours_out_of_range_is_refused(harness) -> None:
    browser, _agent, _sessions, _application = harness
    for lifetime_hours in (0, 169):
        refused = await browser.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": f"bad-{lifetime_hours}", "lifetime_hours": lifetime_hours},
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_a_key_that_works_for_hours_makes_keys_no_longer_lived_than_itself(
    harness,
) -> None:
    browser, agent, _sessions, _application = harness
    created = await browser.post(
        "/api/v1/control-plane/api-keys/create",
        json={
            "name": "two-hour-manager",
            "scopes": ["metrics:read", "control-plane-api-keys:write"],
            "lifetime_hours": 2,
        },
    )
    assert created.status_code == status.HTTP_201_CREATED, created.text
    headers = _bearer(created.json()["key"])

    for name, lifetime in (
        ("three-hours", {"lifetime_hours": 3}),
        ("one-day", {"lifetime_days": 1}),
        ("the-default", {}),
    ):
        refused = await agent.post(
            "/api/v1/control-plane/api-keys/create",
            json={"name": name, "scopes": ["metrics:read"], **lifetime},
            headers=headers,
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT, refused.text
        detail = refused.json()["detail"]
        assert_is_operator_layout(detail)
        assert "works longer than it does" in detail
        # Just under two hours are left: one whole hour is the longest it can give,
        # and no whole day.
        assert "Ask for lifetime_hours of at most 1." in detail
        assert "lifetime_days of at most" not in detail
    within = await agent.post(
        "/api/v1/control-plane/api-keys/create",
        json={"name": "one-hour", "scopes": ["metrics:read"], "lifetime_hours": 1},
        headers=headers,
    )
    assert within.status_code == status.HTTP_201_CREATED, within.text


async def test_the_audit_record_of_a_new_key_carries_its_lifetime_and_address_limit(
    harness,
) -> None:
    browser, _agent, sessions, _application = harness
    await _create_limited_key(browser, "limited", ["203.0.113.7"], lifetime_hours=8)
    await _create_control_plane_api_key(browser, "by-default")
    forever = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "forever", "lifetime_days": None}
    )
    assert forever.status_code == status.HTTP_201_CREATED, forever.text

    records = await _audit_records(sessions, "control-plane-api-key.create")

    parameters_by_name = {record.parameters["name"]: record.parameters for record in records}
    # The lifetime under the field it was given in, never a null beside the other.
    assert parameters_by_name["limited"]["lifetime_hours"] == 8
    assert "lifetime_days" not in parameters_by_name["limited"]
    assert parameters_by_name["limited"]["allowed_source_ranges"] == ["203.0.113.7/32"]
    assert parameters_by_name["by-default"]["lifetime_days"] == 30
    assert "lifetime_hours" not in parameters_by_name["by-default"]
    assert parameters_by_name["by-default"]["allowed_source_ranges"] is None
    assert parameters_by_name["forever"]["lifetime_days"] is None
    assert "lifetime_hours" not in parameters_by_name["forever"]


# A key reads and revokes itself (issues #81 and #44)


async def test_a_key_with_one_scope_reads_what_it_may_do_and_revokes_itself(harness) -> None:
    browser, agent, *_ = harness
    created = await _create_control_plane_api_key(
        browser, "narrow", scopes=["documentation:read"], lifetime_days=7
    )
    headers = _bearer(created["key"])

    own = await agent.get("/api/v1/control-plane/api-keys/get-own", headers=headers)
    assert own.status_code == status.HTTP_200_OK, own.text
    answer = own.json()
    assert (answer["name"], answer["username"]) == ("narrow", ADMIN_USERNAME)
    assert answer["scopes"] == answer["permissions"] == ["documentation:read"]
    assert "model-catalog:write" in answer["permissions_missing"]
    # SQLite drops the zone of a time it hands back.
    assert answer["expires_at"].rstrip("Z") == created["expires_at"].rstrip("Z")

    revoked = await agent.post("/api/v1/control-plane/api-keys/revoke-own", headers=headers)
    assert revoked.status_code == status.HTTP_200_OK, revoked.text
    assert revoked.json()["name"] == "narrow"
    after = await agent.get("/api/v1/control-plane/api-keys/get-own", headers=headers)
    assert after.status_code == status.HTTP_401_UNAUTHORIZED


async def test_a_browser_session_has_no_own_key(harness) -> None:
    browser, *_ = harness
    for method, name in (("GET", "get-own"), ("POST", "revoke-own")):
        response = await browser.request(method, f"/api/v1/control-plane/api-keys/{name}")
        assert response.status_code == status.HTTP_404_NOT_FOUND
        assert "browser session" in response.json()["detail"]
