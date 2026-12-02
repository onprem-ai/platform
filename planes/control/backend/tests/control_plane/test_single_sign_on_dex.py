"""Single sign-on against a real identity provider: Dex, over real HTTP.

Everything the in-process tests replace is real here: discovery, the signing keys,
the token endpoint, and the person signing in at the identity provider's own login
form. Run it with Dex started from the development stack's configuration:

    docker compose -f planes/control/compose.yaml up -d dex
    ONPREMAI_RUN_DEX_TESTS=1 uv run pytest tests/control_plane/test_single_sign_on_dex.py

(the development stack runs it as the ``dex`` service; ``dex.localhost`` resolves to
this machine).

Without ``ONPREMAI_RUN_DEX_TESTS=1`` the module is skipped: it needs a container the
rest of the suite does not.
"""

import os
import re
from pathlib import Path
from urllib.parse import urljoin

import httpx
import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from starlette.middleware.sessions import SessionMiddleware

from control_plane.auth import router as auth_router
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import UserRow
from control_plane.oidc import identity_provider_client, router as oidc_router
from control_plane.single_sign_on_settings import single_sign_on_settings_cache
from control_plane.single_sign_on_settings_api import router as single_sign_on_settings_router
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

RUN_AGAINST_DEX = os.environ.get("ONPREMAI_RUN_DEX_TESTS") == "1"
pytestmark = pytest.mark.skipif(
    not RUN_AGAINST_DEX,
    reason="ONPREMAI_RUN_DEX_TESTS=1 runs these against Dex on localhost:5556 (see the module docstring).",
)

DEX_ISSUER = os.environ.get("ONPREMAI_DEX_ISSUER", "http://dex.localhost:5556/dex")
DEX_CLIENT_ID = "___probe___-control-plane"
DEX_CLIENT_SECRET = "___probe___-dex-client-secret"
DEX_PASSWORD = "___probe___-dex-password"
# One of the redirect URIs planes/control/dev/dex/config.yaml registers.
CONTROL_PLANE_BASE_URL = "http://localhost:8437"
ADMIN_USERNAME = "___probe___-local-admin"
ADMIN_PASSWORD = "___probe___-local-admin-password"


def _application(sessions) -> FastAPI:
    application = FastAPI()
    application.add_middleware(SessionMiddleware, secret_key="___probe___-session-secret")
    for router in (auth_router, oidc_router, single_sign_on_settings_router):
        application.include_router(router)

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "sso-dex.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    # Dex runs over plain HTTP in development: the one place this switch belongs.
    monkeypatch.setattr(settings, "oidc_allow_insecure_http", True)
    identity_provider_client.set_transport(None)
    single_sign_on_settings_cache.clear()
    application = _application(sessions)
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=CONTROL_PLANE_BASE_URL
    ) as admin_browser:
        setup = await admin_browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        configured = await admin_browser.put(
            "/api/config/single-sign-on",
            json={
                "oidc_issuer_url": DEX_ISSUER,
                "oidc_client_id": DEX_CLIENT_ID,
                "oidc_client_secret": DEX_CLIENT_SECRET,
                "oidc_display_name": "Dex",
                "oidc_administrator_group": "platform-admins",
                "oidc_allowed_group": "platform",
                "login_methods": ["local", "oidc"],
            },
        )
        assert configured.status_code == status.HTTP_200_OK, configured.text
        yield admin_browser, sessions, application
    single_sign_on_settings_cache.clear()
    await engine.dispose()


async def _sign_in_at_dex(
    application: FastAPI, login: str, return_to: str | None = None
) -> tuple[AsyncClient, str]:
    """A browser signing in: the control plane sends it to Dex, the person fills in
    Dex's own login form, and Dex sends it back. Returns the browser and where the
    control plane finally sent it."""
    browser = AsyncClient(
        transport=ASGITransport(app=application), base_url=CONTROL_PLANE_BASE_URL
    )
    started = await browser.get(
        "/api/auth/oidc/login", params={"return_to": return_to} if return_to else None
    )
    assert started.status_code == 302, started.text
    location = started.headers["location"]
    assert location.startswith(DEX_ISSUER), location
    async with httpx.AsyncClient() as person_at_dex:
        response = await person_at_dex.get(location)
        # Dex redirects to its connector, then to the login form.
        while response.status_code in (302, 303):
            location = urljoin(str(response.url), response.headers["location"])
            response = await person_at_dex.get(location)
        form = re.search(r'<form method="post" action="([^"]+)"', response.text)
        assert form is not None, response.text[:500]
        action = urljoin(str(response.url), form.group(1).replace("&amp;", "&"))
        response = await person_at_dex.post(
            action, data={"login": login, "password": DEX_PASSWORD}
        )
        while response.status_code in (302, 303):
            location = urljoin(str(response.url), response.headers["location"])
            if location.startswith(CONTROL_PLANE_BASE_URL):
                break
            response = await person_at_dex.get(location)
    assert location.startswith(f"{CONTROL_PLANE_BASE_URL}/api/auth/oidc/callback"), location
    finished = await browser.get(location.removeprefix(CONTROL_PLANE_BASE_URL))
    assert finished.status_code == 302, finished.text
    return browser, finished.headers["location"]


async def test_the_connection_test_passes_against_dex(harness) -> None:
    admin_browser, _sessions, _application = harness
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert result["succeeded"] is True, result


async def test_an_administrator_signs_in_through_dex(harness) -> None:
    _admin_browser, sessions, application = harness
    browser, landed = await _sign_in_at_dex(application, "alice@___probe___.invalid")
    try:
        assert landed == "/home"
        me = (await browser.get("/api/auth/me")).json()
        assert me["username"] == "___probe___-alice"
        assert me["roles"] == ["administrator"]
        assert me["sign_in_method"] == "oidc"
    finally:
        await browser.aclose()
    async with sessions() as database_session:
        alice = await database_session.scalar(
            select(UserRow).where(UserRow.username == "___probe___-alice")
        )
        assert alice is not None
        assert alice.oidc_issuer == DEX_ISSUER
        assert alice.oidc_subject


async def test_a_member_signs_in_without_administrator_rights(harness) -> None:
    _admin_browser, _sessions, application = harness
    browser, landed = await _sign_in_at_dex(application, "bob@___probe___.invalid")
    try:
        assert landed == "/home"
        assert (await browser.get("/api/auth/me")).json()["roles"] == ["operator"]
    finally:
        await browser.aclose()


async def test_a_person_outside_the_allowed_group_is_refused(harness) -> None:
    _admin_browser, _sessions, application = harness
    browser, landed = await _sign_in_at_dex(application, "eve@___probe___.invalid")
    await browser.aclose()
    assert "sso_error=sso-not-in-allowed-group" in landed


async def test_single_sign_on_only_returns_to_the_page_asked_for(harness) -> None:
    admin_browser, _sessions, application = harness
    switched = await admin_browser.put(
        "/api/config/single-sign-on", json={"login_methods": ["oidc"]}
    )
    assert switched.status_code == status.HTTP_200_OK, switched.text
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url=CONTROL_PLANE_BASE_URL
    ) as anonymous:
        status_body = (await anonymous.get("/api/auth/status")).json()
    assert status_body["setup_required"] is False
    assert status_body["single_sign_on"]["redirect_to_identity_provider"] is True

    browser, landed = await _sign_in_at_dex(
        application, "alice@___probe___.invalid", return_to="/servers"
    )
    try:
        assert landed == "/servers"
        assert "administrator" in (await browser.get("/api/auth/me")).json()["roles"]
        # Dex names no sign-out address: the session ends here only.
        signed_out = await browser.post("/api/auth/logout")
        assert signed_out.json()["next_location"] == "/signed-out"
    finally:
        await browser.aclose()
