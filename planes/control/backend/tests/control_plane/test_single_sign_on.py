"""Single sign-on through an OpenID Connect identity provider, end to end in process.

The real session middleware, the real auth, single sign-on, settings and users routers,
and Authlib, against ``FakeIdentityProvider``: only the network is replaced. The test
plays the browser: it follows the control plane's redirect to the identity provider,
signs a person in there, and follows the redirect back to the callback.

The certificate failures are the exception: they need the real TLS handshake, so their
identity provider is a TLS server in this process whose certificate comes from an
authority of the operator's that the loaded set does not trust (issue #350, decision
C7, the message half: the message is the operator layout -- the destination, the
SSL reason, the folder and the restart).
"""

import http.server
import socket
import ssl
import threading
import uuid
from collections.abc import AsyncIterator, Iterator
from contextlib import asynccontextmanager, contextmanager
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

import pytest
from fastapi import Depends, FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from starlette.middleware.sessions import SessionMiddleware

from control_plane.auth import require_user, router as auth_router
from control_plane.config import settings
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneSecretRow,
    UserRow,
)
from control_plane.oidc import (
    _provider_failure,
    identity_provider_client,
    router as oidc_router,
)
from control_plane.schemas import User
from control_plane.single_sign_on_settings import (
    OIDC_CLIENT_SECRET_NAME,
    single_sign_on_settings_cache,
)
from control_plane.single_sign_on_settings_api import router as single_sign_on_settings_router
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
)
from control_plane.users import router as users_router
from tests.control_plane.fake_identity_provider import (
    CLIENT_ID,
    CLIENT_SECRET,
    ISSUER,
    FakeIdentityProvider,
    Person,
)
from tests.control_plane.operator_message_support import assert_is_operator_layout
from control_plane.permissions import Role
from tests.control_plane.accounts import store_account
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.tls_http_server import TLSThreadingHTTPServer

ADMIN_USERNAME = "___probe___-admin"
ADMIN_PASSWORD = "___probe___-admin-password"
OPERATOR_USERNAME = "___probe___-operator"
OPERATOR_PASSWORD = "___probe___-operator-password"
ADMIN_GROUP = "___probe___-admins"
ALLOWED_GROUP = "___probe___-platform"
BASE_URL = "https://control-plane.___probe___.invalid"

ALICE = Person(
    "___probe___-subject-alice",
    preferred_username="___probe___-alice",
    email="alice@___probe___.invalid",
    groups=[ALLOWED_GROUP, ADMIN_GROUP],
)
BOB = Person(
    "___probe___-subject-bob",
    preferred_username="___probe___-bob",
    email="bob@___probe___.invalid",
    groups=[ALLOWED_GROUP],
)


def _application(sessions) -> FastAPI:
    application = FastAPI()
    application.add_middleware(
        SessionMiddleware, secret_key="___probe___-session-secret", https_only=True
    )
    for router in (
        auth_router,
        oidc_router,
        single_sign_on_settings_router,
        users_router,
        control_plane_api_keys_router,
    ):
        application.include_router(router)

    @application.get("/probe/user")
    async def probe_user(user: User = Depends(require_user)) -> dict:
        return {"username": user.username, "roles": user.roles}

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    application.dependency_overrides[get_session] = override_get_session
    return application


def _client(application: FastAPI) -> AsyncClient:
    return AsyncClient(
        transport=ASGITransport(app=application), base_url=BASE_URL, follow_redirects=False
    )


@pytest.fixture
async def harness(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "sso.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("___probe___-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    monkeypatch.setattr(settings, "secure_cookies", True)
    identity_provider = FakeIdentityProvider()
    identity_provider_client.set_transport(identity_provider.transport)
    single_sign_on_settings_cache.clear()
    application = _application(sessions)
    async with _client(application) as admin_browser:
        setup = await admin_browser.post(
            "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert setup.status_code == status.HTTP_201_CREATED, setup.text
        yield admin_browser, sessions, application, identity_provider
    identity_provider_client.set_transport(None)
    single_sign_on_settings_cache.clear()
    await engine.dispose()


async def _configure(
    admin_browser: AsyncClient,
    *,
    login_methods: list[str] | None = None,
    allowed_group: str | None = ALLOWED_GROUP,
    **extra,
) -> dict:
    response = await admin_browser.put(
        "/api/config/single-sign-on",
        json={
            "oidc_issuer_url": extra.pop("oidc_issuer_url", ISSUER),
            "oidc_client_id": CLIENT_ID,
            "oidc_client_secret": CLIENT_SECRET,
            "oidc_display_name": "___probe___ Keycloak",
            "oidc_administrator_group": ADMIN_GROUP,
            "oidc_allowed_group": allowed_group,
            "login_methods": login_methods if login_methods is not None else ["local", "oidc"],
            **extra,
        },
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    return response.json()


async def _sign_in(
    application: FastAPI, identity_provider: FakeIdentityProvider, person: Person
) -> tuple[AsyncClient, str]:
    """A browser that went through single sign-on; returns it and where it landed."""
    browser = _client(application)
    started = await browser.get("/api/auth/oidc/login")
    assert started.status_code == 302, started.text
    location = started.headers["location"]
    if location.startswith("/"):
        # Refused before the identity provider: back to the login page.
        return browser, location
    callback_query = identity_provider.authorize(location, person)
    finished = await browser.get(f"/api/auth/oidc/callback?{callback_query}")
    assert finished.status_code == 302, finished.text
    return browser, finished.headers["location"]


def _sso_error(location: str) -> str | None:
    return parse_qs(urlsplit(location).query).get("sso_error", [None])[0]


@asynccontextmanager
async def _signed_in(
    application: FastAPI, identity_provider: FakeIdentityProvider, person: Person
) -> AsyncIterator[AsyncClient]:
    browser, location = await _sign_in(application, identity_provider, person)
    try:
        assert location == "/home", location
        yield browser
    finally:
        await browser.aclose()


async def _audit(sessions, action: str) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow)
                    .where(ControlPlaneAuditLogRow.action == action)
                    .order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        )


@contextmanager
def _identity_provider_with_an_untrusted_certificate(
    scratch: Path, authority: OperatorCertificateAuthority
) -> Iterator[str]:
    """An identity provider address whose certificate chains to ``authority``, on an
    ephemeral port of the loopback interface, over TLS from this process: refused as
    untrusted by every client this process builds while the loaded set does not hold
    the authority. The document it would serve never matters -- no client completes
    the handshake -- so it serves an empty JSON object, which a wrongly trusted
    certificate would surface as a different failure, not the one asserted."""
    _, chain, key = authority.server_certificate(["127.0.0.1"])
    certificate_file = scratch / "identity-provider-certificate.pem"
    key_file = scratch / "identity-provider-key.pem"
    certificate_file.write_text(chain, encoding="ascii")
    key_file.write_text(key, encoding="ascii")

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802 -- the base class's name
            body = b"{}"
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002
            return

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate_file, key_file)
    server = TLSThreadingHTTPServer(("127.0.0.1", 0), Handler, context)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"https://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


@contextmanager
def _refused_identity_provider() -> Iterator[str]:
    """A loopback port this test holds bound and never listens on: every connection
    is refused at once, the connection failure that is not a certificate failure."""
    holder = socket.socket()
    holder.bind(("127.0.0.1", 0))
    port = holder.getsockname()[1]
    try:
        yield f"https://127.0.0.1:{port}"
    finally:
        holder.close()


# The flow


async def test_a_first_sign_in_creates_the_account_and_a_second_updates_it(harness) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)

    async with _signed_in(application, identity_provider, ALICE) as alice:
        me = (await alice.get("/api/auth/me")).json()
        assert me["username"] == ALICE.preferred_username
        assert me["roles"] == ["administrator"]
        assert "settings:write" in me["permissions"]
        assert me["sign_in_method"] == "oidc"

    async with sessions() as database_session:
        row = await database_session.scalar(
            select(UserRow).where(UserRow.oidc_subject == ALICE.subject)
        )
        assert row is not None
        assert row.oidc_issuer == ISSUER
        assert row.password_hash is None
        assert row.email == ALICE.email
        first_user_id = row.user_id

    # Removed from the admin group at the identity provider: the next sign-in says so.
    ALICE_WITHOUT_ADMIN = Person(
        ALICE.subject,
        preferred_username=ALICE.preferred_username,
        email="alice.new@___probe___.invalid",
        groups=[ALLOWED_GROUP],
    )
    async with _signed_in(application, identity_provider, ALICE_WITHOUT_ADMIN) as alice:
        me = (await alice.get("/api/auth/me")).json()
        # No operator or viewer group is set: an account outside the administrator
        # group is an Operator.
        assert me["roles"] == ["operator"]
        assert "settings:write" not in me["permissions"]
        assert me["email"] == "alice.new@___probe___.invalid"
        assert me["user_id"] == str(first_user_id)

    logins = await _audit(sessions, "auth.login")
    oidc_logins = [row for row in logins if row.trigger.get("sign_in_method") == "oidc"]
    assert len(oidc_logins) == 2
    assert oidc_logins[0].trigger["oidc_issuer"] == ISSUER
    assert oidc_logins[0].actor_username == ALICE.preferred_username


async def test_the_settings_show_the_redirect_uri_and_never_the_secret(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    view = await _configure(admin_browser)
    assert view["oidc_issuer_url"] == ISSUER
    assert view["redirect_uri"] == f"{BASE_URL}/api/auth/oidc/callback"
    assert "oidc_client_secret" not in view
    assert view["oidc_client_secret_configured"] is True


async def test_an_issuer_stated_with_a_trailing_slash_is_kept_exactly(harness) -> None:
    """Authentik states its issuer with a trailing slash and signs its tokens with
    it; issuers are compared as exact strings, so removing the slash would refuse
    every sign-in."""
    admin_browser, sessions, application, _identity_provider = harness
    slashed = FakeIdentityProvider(issuer="https://___probe___-authentik.invalid/application/o/probe/")
    identity_provider_client.set_transport(slashed.transport)
    view = await _configure(admin_browser, oidc_issuer_url=slashed.issuer)
    assert view["oidc_issuer_url"] == slashed.issuer

    async with _signed_in(application, slashed, BOB):
        pass
    async with sessions() as database_session:
        bob = await database_session.scalar(select(UserRow).where(UserRow.oidc_subject == BOB.subject))
        assert bob is not None and bob.oidc_issuer == slashed.issuer


async def test_the_client_secret_is_stored_encrypted_and_never_returned(harness) -> None:
    admin_browser, sessions, _application, _identity_provider = harness
    view = await _configure(admin_browser)
    assert CLIENT_SECRET not in str(view)
    async with sessions() as database_session:
        secret_row = await database_session.get(ControlPlaneSecretRow, OIDC_CLIENT_SECRET_NAME)
        assert secret_row is not None
        assert secret_row.encrypted_value.startswith("v1:")
        assert CLIENT_SECRET not in secret_row.encrypted_value
    updates = await _audit(sessions, "settings.single-sign-on.update")
    assert updates
    for record in updates:
        assert CLIENT_SECRET not in str(record.parameters)
        assert (record.parameters or {})["oidc_client_secret_replaced"] is True


# Refusals at the identity provider's answer


async def test_a_person_outside_the_allowed_group_is_refused_and_not_created(harness) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    outsider = Person(
        "___probe___-subject-outsider",
        preferred_username="___probe___-outsider",
        email=None,
        groups=["___probe___-other"],
    )

    browser, location = await _sign_in(application, identity_provider, outsider)
    await browser.aclose()

    assert _sso_error(location) == "sso-not-in-allowed-group"
    async with sessions() as database_session:
        assert (
            await database_session.scalar(
                select(UserRow).where(UserRow.oidc_subject == outsider.subject)
            )
        ) is None
    refused = await _audit(sessions, "auth.login-failed")
    assert refused[-1].outcome_reason == "oidc-not-in-allowed-group"
    assert (refused[-1].parameters or {})["attempted_subject"] == outsider.subject


async def test_a_username_taken_by_a_local_account_is_refused_not_merged(harness) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    impostor = Person(
        "___probe___-subject-impostor",
        preferred_username=ADMIN_USERNAME,
        email=None,
        groups=[ALLOWED_GROUP, ADMIN_GROUP],
    )

    browser, location = await _sign_in(application, identity_provider, impostor)
    await browser.aclose()

    assert _sso_error(location) == "sso-username-taken"
    async with sessions() as database_session:
        admin = await database_session.scalar(
            select(UserRow).where(UserRow.username == ADMIN_USERNAME)
        )
        assert admin is not None and admin.oidc_issuer is None


async def test_the_email_stands_in_for_a_missing_username_and_neither_is_refused(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    email_only = Person(
        "___probe___-subject-email-only",
        preferred_username=None,
        email="email.only@___probe___.invalid",
        groups=[ALLOWED_GROUP],
    )
    async with _signed_in(application, identity_provider, email_only) as browser:
        assert (await browser.get("/api/auth/me")).json()["username"] == email_only.email

    nameless = Person(
        "___probe___-subject-nameless", preferred_username=None, email=None, groups=[ALLOWED_GROUP]
    )
    browser, location = await _sign_in(application, identity_provider, nameless)
    await browser.aclose()
    assert _sso_error(location) == "sso-claim-missing"


@pytest.mark.parametrize(
    ("switch", "value"),
    [
        ("token_issuer", "https://___probe___-other.invalid"),
        ("token_audience", "___probe___-another-client"),
        ("token_lifetime_seconds", -3600),
        ("sign_with_foreign_key", True),
        ("omit_nonce", True),
    ],
)
async def test_an_id_token_that_does_not_validate_is_refused(harness, switch, value) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    setattr(identity_provider, switch, value)

    browser, location = await _sign_in(application, identity_provider, BOB)
    await browser.aclose()

    assert _sso_error(location) == "sso-token-invalid", location
    async with sessions() as database_session:
        assert (
            await database_session.scalar(select(UserRow).where(UserRow.oidc_subject == BOB.subject))
        ) is None
    assert (await _audit(sessions, "auth.login-failed"))[-1].outcome_reason == "oidc-token-invalid"


async def test_a_tampered_state_is_refused_as_an_expired_attempt(harness) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _client(application) as browser:
        started = await browser.get("/api/auth/oidc/login")
        query = identity_provider.authorize(started.headers["location"], BOB)
        tampered = query.replace("state=", "state=___probe___")
        finished = await browser.get(f"/api/auth/oidc/callback?{tampered}")
    assert _sso_error(finished.headers["location"]) == "sso-attempt-expired"
    assert (await _audit(sessions, "auth.login-failed"))[-1].outcome_reason == "oidc-attempt-expired"


async def test_a_callback_without_a_sign_in_in_progress_is_refused(harness) -> None:
    """A callback in another browser: the forged-callback case the state protects."""
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _client(application) as victim, _client(application) as attacker:
        started = await attacker.get("/api/auth/oidc/login")
        query = identity_provider.authorize(started.headers["location"], BOB)
        finished = await victim.get(f"/api/auth/oidc/callback?{query}")
    assert _sso_error(finished.headers["location"]) == "sso-attempt-expired"


async def test_a_cancelled_sign_in_returns_to_the_login_page(harness) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    await _configure(admin_browser)
    before = len(await _audit(sessions, "auth.login-failed"))
    async with _client(application) as browser:
        await browser.get("/api/auth/oidc/login")
        finished = await browser.get(
            "/api/auth/oidc/callback?error=access_denied&error_description=___probe___"
        )
    assert _sso_error(finished.headers["location"]) == "sso-cancelled"
    # The person chose to stop: not a security signal.
    assert len(await _audit(sessions, "auth.login-failed")) == before


async def test_a_refused_client_names_the_redirect_uri_to_check(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    identity_provider.refuse_client = True

    browser, location = await _sign_in(application, identity_provider, BOB)
    await browser.aclose()

    assert _sso_error(location) == "sso-provider-refused"
    status_body = (await admin_browser.get("/api/auth/status")).json()
    message = status_body["single_sign_on"]["error_messages"]["sso-provider-refused"]
    assert "redirect URI" in message
    assert "Configuration → Access → Sign-in" in message


async def test_an_unreachable_identity_provider_is_an_expected_error(harness) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    identity_provider_client.set_transport(identity_provider.transport)  # fresh discovery
    identity_provider.discovery_unreachable = True

    async with _client(application) as browser:
        started = await browser.get("/api/auth/oidc/login")
    assert _sso_error(started.headers["location"]) == "sso-provider-unreachable"
    refused = (await _audit(sessions, "auth.login-failed"))[-1]
    assert "___probe___ connection refused" in (refused.parameters or {})["detail"]


async def test_a_certificate_failure_at_sign_in_names_the_folder_and_the_restart(
    tmp_path, monkeypatch
) -> None:
    """The sign-in half of the single sign-on call site (issue #350, decision C7):
    a discovery refusal whose cause is a certificate this control plane does not
    trust becomes the provider-unreachable failure whose detail is the operator
    layout -- the certificate failure's Cause lines, with the original error
    text, and the Fix steps naming the folder and the restart. The real TLS
    handshake, so the exception chain is the one the libraries build."""
    authority = OperatorCertificateAuthority()
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    load_trusted_certificate_authorities_at_start()
    with _identity_provider_with_an_untrusted_certificate(tmp_path, authority) as issuer:
        identity_provider_client.set_transport(None)
        client = await identity_provider_client.published_metadata_client(
            issuer, CLIENT_ID
        )
        with pytest.raises(Exception) as refusal:
            await client.load_server_metadata()
    failure = _provider_failure(refusal.value)
    assert failure.code == "sso-provider-unreachable"
    assert_is_operator_layout(failure.detail)
    assert failure.detail.split("\n")[0] == "Cannot reach the identity provider."
    assert "CERTIFICATE_VERIFY_FAILED" in failure.detail
    assert (
        "The identity provider presents a certificate this control plane does not trust."
        in failure.detail
    )
    assert "/etc/onprem-ai/trusted-certificate-authorities/" in failure.detail
    assert "sudo onprem-ai-ctl restart" in failure.detail


async def test_a_refused_identity_provider_keeps_the_sign_in_detail() -> None:
    """A connection refused for a reason other than the certificate keeps the
    detail it had: no destination, no folder, no restart in it."""
    with _refused_identity_provider() as issuer:
        identity_provider_client.set_transport(None)
        client = await identity_provider_client.published_metadata_client(
            issuer, CLIENT_ID
        )
        with pytest.raises(Exception) as refusal:
            await client.load_server_metadata()
    failure = _provider_failure(refusal.value)
    assert failure.code == "sso-provider-unreachable"
    assert "ConnectError" in failure.detail
    assert "presents a certificate this control plane does not trust" not in failure.detail
    assert "/etc/onprem-ai/trusted-certificate-authorities/" not in (
        failure.detail
    )


async def test_a_deactivated_account_is_refused_even_when_the_provider_accepts_it(
    harness,
) -> None:
    admin_browser, sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, BOB):
        pass
    async with sessions() as database_session:
        bob = await database_session.scalar(select(UserRow).where(UserRow.oidc_subject == BOB.subject))
        assert bob is not None
    deactivated = await admin_browser.post(
        "/api/v1/users/deactivate", json={"user_id": str(bob.user_id)}
    )
    assert deactivated.status_code == 200, deactivated.text
    assert deactivated.json()["sign_in_kind"] == "oidc"

    browser, location = await _sign_in(application, identity_provider, BOB)
    await browser.aclose()
    assert _sso_error(location) == "sso-account-deactivated"


async def test_a_single_sign_on_account_cannot_use_password_sign_in(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, BOB):
        pass
    async with _client(application) as browser:
        refused = await browser.post(
            "/api/auth/login",
            json={"username": BOB.preferred_username, "password": "anything at all"},
        )
    assert refused.status_code == status.HTTP_401_UNAUTHORIZED


# Login modes and switching off


async def test_single_sign_on_is_refused_while_it_is_not_a_login_method(harness) -> None:
    admin_browser, _sessions, application, _identity_provider = harness
    await _configure(admin_browser, login_methods=["local"])
    async with _client(application) as browser:
        started = await browser.get("/api/auth/oidc/login")
        status_body = (await browser.get("/api/auth/status")).json()["single_sign_on"]
    assert _sso_error(started.headers["location"]) == "sso-not-enabled"
    assert status_body["available"] is False
    assert "Configuration → Access → Sign-in" in status_body["unavailable_reason"]


async def test_the_login_page_learns_how_to_get_back_in_without_signing_in(harness) -> None:
    """The "Forgot your password?" dialog needs the recovery commands before anyone is
    signed in: the public status carries them, and they are commands only, no secret."""
    _admin_browser, _sessions, application, _identity_provider = harness
    async with _client(application) as browser:
        recovery = (await browser.get("/api/auth/status")).json()["account_recovery"]
    prefix = "docker compose exec backend python -m control_plane.recovery"
    assert recovery == {
        "status_command": f"{prefix} show-sign-in",
        "sign_in_link_command": f"{prefix} sign-in-link --username NAME",
        "create_administrator_command": f"{prefix} sign-in-link --create-administrator NAME",
    }


async def test_switching_off_stops_single_sign_on_accounts_and_their_keys_until_switched_on(
    harness,
) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, BOB) as bob:
        created = await bob.post("/api/v1/control-plane/api-keys/create", json={"name": "probe"})
        assert created.status_code == 201, created.text
        bearer = {"Authorization": f"Bearer {created.json()['key']}"}
        assert (await bob.get("/probe/user")).status_code == 200

        view = (await admin_browser.get("/api/config/single-sign-on")).json()
        assert view["single_sign_on_account_count"] == 1
        assert view["single_sign_on_control_plane_api_key_count"] == 1

        unconfirmed = await admin_browser.put(
            "/api/config/single-sign-on", json={"login_methods": ["local"]}
        )
        assert unconfirmed.status_code == status.HTTP_409_CONFLICT
        assert "stops 1 single sign-on account and their 1 control plane API key" in (
            unconfirmed.json()["detail"]
        )
        assert (await bob.get("/probe/user")).status_code == 200

        switched_off = await admin_browser.put(
            "/api/config/single-sign-on",
            json={"login_methods": ["local"], "confirm_single_sign_on_accounts_stop": True},
        )
        assert switched_off.status_code == 200, switched_off.text

        assert (await bob.get("/probe/user")).status_code == 401
        refused = await admin_browser.get("/probe/user", headers=bearer)
        assert refused.status_code == 401
        assert "switched off" in refused.json()["detail"]
        # The administrator's own local session is untouched.
        assert (await admin_browser.get("/probe/user")).status_code == 200

        switched_on = await admin_browser.put(
            "/api/config/single-sign-on", json={"login_methods": ["local", "oidc"]}
        )
        assert switched_on.status_code == 200, switched_on.text
        assert (await admin_browser.get("/probe/user", headers=bearer)).status_code == 200


async def test_replacing_the_identity_provider_stops_the_old_ones_accounts(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, BOB) as bob:
        other = FakeIdentityProvider(issuer="https://___probe___-other-idp.invalid/realms/probe")
        identity_provider_client.set_transport(other.transport)
        replaced = await admin_browser.put(
            "/api/config/single-sign-on", json={"oidc_issuer_url": other.issuer}
        )
        assert replaced.status_code == 200, replaced.text
        refused = await bob.get("/probe/user")
        assert refused.status_code == 401


async def test_both_methods_keep_password_sign_in_for_every_local_account(harness) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    from control_plane.auth import password_hash

    async with sessions() as database_session:
        await store_account(database_session, OPERATOR_USERNAME, Role.OPERATOR, user_id=uuid.uuid4(), password_hash=password_hash.hash(OPERATOR_PASSWORD), created_at=__import__("datetime").datetime.now(__import__("datetime").UTC))
        await database_session.commit()
    await _configure(admin_browser)

    async with _client(application) as browser:
        operator = await browser.post(
            "/api/auth/login", json={"username": OPERATOR_USERNAME, "password": OPERATOR_PASSWORD}
        )
        admin = await browser.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        status_body = (await browser.get("/api/auth/status")).json()["single_sign_on"]
    assert operator.status_code == status.HTTP_200_OK
    assert admin.status_code == status.HTTP_200_OK
    assert status_body["login_methods"] == ["local", "oidc"]
    assert status_body["redirect_to_identity_provider"] is False


async def test_force_local_login_turns_password_sign_in_back_on(harness, monkeypatch) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    await _configure(admin_browser, login_methods=["oidc"])
    monkeypatch.setattr(settings, "auth_force_local_login", True)
    single_sign_on_settings_cache.clear()

    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["configured_login_methods"] == ["oidc"]
    assert view["login_methods"] == ["local", "oidc"]
    assert view["force_local_login"] is True


# Guardrails on the settings


async def test_switching_on_is_refused_when_the_connection_test_fails(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    identity_provider.stated_issuer = "https://___probe___-somewhere-else.invalid"
    refused = await admin_browser.put(
        "/api/config/single-sign-on",
        json={
            "oidc_issuer_url": ISSUER,
            "oidc_client_id": CLIENT_ID,
            "oidc_client_secret": CLIENT_SECRET,
            "login_methods": ["local", "oidc"],
        },
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    detail = refused.json()["detail"]
    assert "connection test failed" in detail
    assert "https://___probe___-somewhere-else.invalid" in detail
    # Nothing was stored.
    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["oidc_issuer_url"] is None
    assert view["login_methods"] == ["local"]


async def test_switching_on_is_refused_without_https(harness, monkeypatch) -> None:
    admin_browser, _sessions, application, _identity_provider = harness
    monkeypatch.setattr(settings, "secure_cookies", False)
    refused = await admin_browser.put(
        "/api/config/single-sign-on",
        json={
            "oidc_issuer_url": ISSUER,
            "oidc_client_id": CLIENT_ID,
            "oidc_client_secret": CLIENT_SECRET,
            "login_methods": ["local", "oidc"],
        },
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "HTTPS" in refused.json()["detail"]

    monkeypatch.setattr(settings, "oidc_allow_insecure_http", True)
    single_sign_on_settings_cache.clear()
    allowed = await admin_browser.put(
        "/api/config/single-sign-on",
        json={
            "oidc_issuer_url": ISSUER,
            "oidc_client_id": CLIENT_ID,
            "oidc_client_secret": CLIENT_SECRET,
            "login_methods": ["local", "oidc"],
        },
    )
    assert allowed.status_code == 200, allowed.text
    assert allowed.json()["allow_insecure_http"] is True


async def test_the_connection_test_reports_each_check(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    await _configure(admin_browser)
    # Without a body, the stored settings are tested.
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection")).json()
    assert result["succeeded"] is True
    assert any("discovery document" in check for check in result["checks"])
    assert any("signing key" in check for check in result["checks"])
    assert any("client secret" in check for check in result["checks"])

    identity_provider.discovery_unreachable = True
    failed = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert failed["succeeded"] is False
    # The next step is the operator layout, and its Fix steps name the folder and
    # the restart (issue #350, decision C6).
    assert_is_operator_layout(failed["next_step"])
    assert "trusted-certificate-authorities/" in failed["next_step"]
    assert "sudo onprem-ai-ctl restart" in failed["next_step"]


async def test_the_connection_test_reports_what_is_loaded_and_a_changed_folder(
    harness, tmp_path, monkeypatch
) -> None:
    """The connection test names the certificate authorities the control plane
    loaded at start, and says when the folder holds different files than that loaded
    set: the next step is the restart that applies the change (issue #350, decision
    C6)."""
    admin_browser, _sessions, _application, _identity_provider = harness
    await _configure(admin_browser)
    authority = OperatorCertificateAuthority()
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    (folder / "operator-root.pem").write_text(authority.root_pem, encoding="ascii")
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    # The start, with the folder as it is copied: the control plane loads it once.
    load_trusted_certificate_authorities_at_start()

    result = (await admin_browser.post("/api/config/single-sign-on/test-connection")).json()
    assert result["succeeded"] is True
    assert any(
        "Your own certificate authorities trusted" in check and "operator-root.pem" in check
        for check in result["checks"]
    )
    assert not any("restart" in check for check in result["checks"])

    # The operator copies a second file in: the folder differs from the loaded set,
    # and the check that says so is the operator layout -- its Fix step the restart
    # that applies the change -- while still reporting the set that is in effect,
    # not the folder as it is now.
    (folder / "proxy-ca.crt").write_text(authority.root_pem, encoding="ascii")
    changed = (await admin_browser.post("/api/config/single-sign-on/test-connection")).json()
    assert changed["succeeded"] is True
    differs = next(
        check
        for check in changed["checks"]
        if "differs from what the control plane loaded" in check
    )
    assert_is_operator_layout(differs)
    assert differs.split("\n")[0] == (
        "The folder /etc/onprem-ai/trusted-certificate-authorities/ differs from what "
        "the control plane loaded at start."
    )
    assert any("sudo onprem-ai-ctl restart" in check for check in changed["checks"])
    assert not any("proxy-ca.crt" in check for check in changed["checks"])


async def test_the_connection_test_names_the_folder_when_the_certificate_is_not_trusted(
    harness, tmp_path, monkeypatch
) -> None:
    """The connection-test half of the single sign-on call site (issue #350,
    decision C7): the identity provider's certificate is not trusted, and the next
    step names the destination, the SSL reason, the folder and the restart. The
    check above the next step keeps the reason, with the original exception
    detail. The real TLS handshake, so the exception chain is the one authlib's
    library builds."""
    admin_browser, _sessions, _application, _identity_provider = harness
    await _configure(admin_browser)
    authority = OperatorCertificateAuthority()
    folder = tmp_path / "trusted-certificate-authorities"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    load_trusted_certificate_authorities_at_start()
    with _identity_provider_with_an_untrusted_certificate(tmp_path, authority) as issuer:
        # The certificate needs the real network, not the harness's in-process fake.
        identity_provider_client.set_transport(None)
        result = (
            await admin_browser.post(
                "/api/config/single-sign-on/test-connection",
                json={"oidc_issuer_url": issuer},
            )
        ).json()
    assert result["succeeded"] is False
    assert any("CERTIFICATE_VERIFY_FAILED" in check for check in result["checks"])
    next_step = result["next_step"]
    # The next step is the operator layout: the destination on its first line, the
    # SSL reason in the Cause keywords, the folder and the restart as Fix steps.
    assert_is_operator_layout(next_step)
    assert next_step.split("\n")[0] == (
        "The identity provider presents a certificate this control plane does not trust."
    )
    assert next_step.split("\n")[1].startswith("Cause:   the certificate did not verify (")
    assert next_step.split("\n")[1] != "Cause:   the certificate did not verify ()"
    assert "/etc/onprem-ai/trusted-certificate-authorities/" in next_step
    assert "sudo onprem-ai-ctl restart" in next_step


async def test_the_connection_test_keeps_its_next_step_for_a_refused_connection(
    harness,
) -> None:
    """A connection refused for a reason other than the certificate keeps the next
    step the test gave it before: no destination, no certificate text in it."""
    admin_browser, _sessions, _application, _identity_provider = harness
    await _configure(admin_browser)
    with _refused_identity_provider() as issuer:
        identity_provider_client.set_transport(None)
        result = (
            await admin_browser.post(
                "/api/config/single-sign-on/test-connection",
                json={"oidc_issuer_url": issuer},
            )
        ).json()
    assert result["succeeded"] is False
    assert any("failed" in check for check in result["checks"])
    # The fallback next step is the operator layout too: no destination, no
    # certificate text in it.
    assert_is_operator_layout(result["next_step"])
    assert "Check that the issuer URL is right and reachable" in result["next_step"]
    assert "presents a certificate this control plane does not trust" not in (
        result["next_step"]
    )


async def test_a_malformed_issuer_is_refused_with_the_reason(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"oidc_issuer_url": "keycloak.___probe___.invalid"}
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "https://" in refused.json()["detail"]


async def test_the_connection_test_takes_no_client_secret(harness) -> None:
    # It reads only what the identity provider publishes, so a secret would only
    # suggest a check that does not happen.
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.post(
        "/api/config/single-sign-on/test-connection",
        json={"oidc_issuer_url": ISSUER, "oidc_client_secret": CLIENT_SECRET},
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_the_settings_need_an_administrator_in_a_browser(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    created = await admin_browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "probe"}
    )
    bearer = {"Authorization": f"Bearer {created.json()['key']}"}
    assert (await admin_browser.get("/api/config/single-sign-on", headers=bearer)).status_code == 403
    async with _signed_in(application, identity_provider, BOB) as bob:
        assert (await bob.get("/api/config/single-sign-on")).status_code == 403


async def test_deployment_managed_settings_win_and_cannot_be_changed_here(
    harness, monkeypatch, tmp_path
) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    secret_file = tmp_path / "oidc_client_secret"
    secret_file.write_text(CLIENT_SECRET, encoding="utf-8")
    monkeypatch.setattr(settings, "oidc_issuer_url", ISSUER)
    monkeypatch.setattr(settings, "oidc_client_id", CLIENT_ID)
    monkeypatch.setattr(settings, "oidc_client_secret_file", str(secret_file))
    monkeypatch.setattr(settings, "oidc_allowed_group", ALLOWED_GROUP)
    monkeypatch.setattr(settings, "login_methods", "local,oidc")
    single_sign_on_settings_cache.clear()

    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["identity_provider_source"] == "deployment"
    assert view["login_methods_source"] == "deployment"
    assert view["oidc_issuer_url"] == ISSUER
    assert all(choice["unavailable_reason"] for choice in view["login_method_choices"])

    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"oidc_client_id": "___probe___-other"}
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "set by the deployment" in refused.json()["detail"]
    refused_mode = await admin_browser.put(
        "/api/config/single-sign-on", json={"login_methods": ["local"]}
    )
    assert "LOGIN_METHODS=local,oidc" in refused_mode.json()["detail"]

    # The connection test tests what the deployment set, and refuses to test others.
    tested = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert tested["succeeded"] is True, tested
    refused_test = await admin_browser.post(
        "/api/config/single-sign-on/test-connection",
        json={"oidc_issuer_url": "https://___probe___-other-idp.invalid/realms/probe"},
    )
    assert refused_test.status_code == status.HTTP_409_CONFLICT
    assert "set by the deployment" in refused_test.json()["detail"]

    # And sign-in uses them.
    async with _signed_in(application, identity_provider, BOB) as bob:
        assert (await bob.get("/api/auth/me")).json()["username"] == BOB.preferred_username


def test_an_incomplete_deployment_block_stops_the_start_with_every_reason(tmp_path) -> None:
    from control_plane.config import Settings
    from control_plane.single_sign_on_settings import (
        SingleSignOnConfigurationError,
        verify_deployment_single_sign_on_settings,
    )

    incomplete = Settings.model_validate(
        {
            "OIDC_ISSUER_URL": "not-a-url",
            "OIDC_CLIENT_SECRET_FILE": str(tmp_path / "missing"),
            "LOGIN_METHODS": "local,sometimes",
        }
    )
    with pytest.raises(SingleSignOnConfigurationError) as raised:
        verify_deployment_single_sign_on_settings(incomplete)
    message = str(raised.value)
    assert "LOGIN_METHODS names sometimes, which is not a login method" in message
    assert "OIDC_ISSUER_URL must be an absolute" in message
    assert "OIDC_CLIENT_ID is not" in message
    assert "OIDC_CLIENT_SECRET_FILE cannot be used" in message

    stray = Settings.model_validate({"OIDC_CLIENT_ID": CLIENT_ID})
    with pytest.raises(SingleSignOnConfigurationError, match="OIDC_ISSUER_URL is not"):
        verify_deployment_single_sign_on_settings(stray)

    # The installer creates secrets/oidc_client_secret empty; naming it before the
    # operator wrote the client secret into it is refused with the next step.
    empty_secret = tmp_path / "oidc_client_secret"
    empty_secret.write_text("", encoding="utf-8")
    unwritten = Settings.model_validate(
        {
            "OIDC_ISSUER_URL": ISSUER,
            "OIDC_CLIENT_ID": CLIENT_ID,
            "OIDC_CLIENT_SECRET_FILE": str(empty_secret),
        }
    )
    with pytest.raises(SingleSignOnConfigurationError) as raised_empty:
        verify_deployment_single_sign_on_settings(unwritten)
    empty_message = str(raised_empty.value)
    assert "OIDC_CLIENT_SECRET_FILE cannot be used" in empty_message
    assert "is empty" in empty_message
    assert "Write the identity provider's client secret into that file" in empty_message
    assert "secrets/oidc_client_secret" in empty_message

    # A compose file passing empty values sets nothing.
    empty = Settings.model_validate({"OIDC_ISSUER_URL": "", "LOGIN_METHODS": " "})
    verify_deployment_single_sign_on_settings(empty)
    assert empty.oidc_issuer_url is None and empty.login_methods is None


async def test_the_login_page_status_names_the_provider_and_every_error_code(harness) -> None:
    admin_browser, _sessions, application, _identity_provider = harness
    await _configure(admin_browser)
    async with _client(application) as browser:
        status_body = (await browser.get("/api/auth/status")).json()["single_sign_on"]
    assert status_body["available"] is True
    assert status_body["display_name"] == "___probe___ Keycloak"
    from typing import get_args

    from control_plane.oidc import SingleSignOnErrorCode

    assert set(status_body["error_messages"]) == set(get_args(SingleSignOnErrorCode))
    for message in status_body["error_messages"].values():
        # Operator words only: no internal component names.
        for internal in ("Authlib", "JWKS", "nonce", "session cookie", "reconciler"):
            assert internal not in message


async def test_a_defect_writes_an_error_report_and_the_login_page_names_it(
    harness, monkeypatch
) -> None:
    """A stored client secret the current encryption key cannot decrypt is no setting
    an operator got wrong: the sign-in writes an error report and names its id."""
    admin_browser, sessions, application, _identity_provider = harness
    await _configure(admin_browser)
    async with sessions() as database_session:
        secret_row = await database_session.get(ControlPlaneSecretRow, OIDC_CLIENT_SECRET_NAME)
        assert secret_row is not None
        secret_row.encrypted_value = "v1:___probe___-not-a-ciphertext"
        await database_session.commit()
    identity_provider_client.set_transport(identity_provider_client._transport)

    reports: list[dict] = []

    async def recording_error_report(**kwargs) -> str:
        reports.append(kwargs)
        return "___probe___-error-report"

    import control_plane.oidc as oidc_module

    monkeypatch.setattr(oidc_module, "record_error_report", recording_error_report)
    async with _client(application) as browser:
        started = await browser.get("/api/auth/oidc/login")
    query = parse_qs(urlsplit(started.headers["location"]).query)
    assert query["sso_error"] == ["sso-internal-error"]
    assert query["error_report_id"] == ["___probe___-error-report"]
    assert len(reports) == 1
    assert reports[0]["domain"] == "auth"
    # The operator sentence says it is a defect and names the next step.
    messages = (await admin_browser.get("/api/auth/status")).json()["single_sign_on"][
        "error_messages"
    ]
    assert "defect" in messages["sso-internal-error"]
    assert "error report" in messages["sso-internal-error"]


# Single sign-on only


async def test_single_sign_on_only_refuses_every_password_and_sends_browsers_to_the_provider(
    harness,
) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    await _configure(admin_browser, login_methods=["oidc"])

    async with _client(application) as browser:
        refused = await browser.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        status_body = (await browser.get("/api/auth/status")).json()
    assert refused.status_code == status.HTTP_403_FORBIDDEN
    assert "single sign-on only" in refused.json()["detail"]
    assert status_body["single_sign_on"]["login_methods"] == ["oidc"]
    assert status_body["single_sign_on"]["redirect_to_identity_provider"] is True
    assert (await _audit(sessions, "auth.login-failed"))[-1].outcome_reason == "login-method-refused"


async def test_single_sign_on_only_needs_an_administrator_group(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.put(
        "/api/config/single-sign-on",
        json={
            "oidc_issuer_url": ISSUER,
            "oidc_client_id": CLIENT_ID,
            "oidc_client_secret": CLIENT_SECRET,
            "login_methods": ["oidc"],
        },
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "administrator group" in refused.json()["detail"]


async def test_the_browser_returns_to_the_page_it_asked_for(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser, login_methods=["oidc"])
    async with _client(application) as browser:
        started = await browser.get(
            "/api/auth/oidc/login", params={"return_to": "/servers?node=___probe___"}
        )
        query = identity_provider.authorize(started.headers["location"], BOB)
        finished = await browser.get(f"/api/auth/oidc/callback?{query}")
    assert finished.headers["location"] == "/servers?node=___probe___"


@pytest.mark.parametrize(
    "return_to",
    [
        "https://___probe___-elsewhere.invalid/home",
        "//___probe___-elsewhere.invalid/home",
        "/\\___probe___-elsewhere.invalid",
        "/login?redirect=/home",
        "/api/auth/oidc/login",
        "servers",
    ],
)
async def test_a_return_to_another_site_or_a_sign_in_page_lands_on_home(
    harness, return_to
) -> None:
    """No open redirect: only a path on this control plane is kept."""
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _client(application) as browser:
        started = await browser.get("/api/auth/oidc/login", params={"return_to": return_to})
        query = identity_provider.authorize(started.headers["location"], BOB)
        finished = await browser.get(f"/api/auth/oidc/callback?{query}")
    assert finished.headers["location"] == "/home"


async def test_single_sign_on_only_has_no_setup(harness_without_users) -> None:
    browser, monkeypatch = harness_without_users
    monkeypatch.setattr(settings, "login_methods", "oidc")
    single_sign_on_settings_cache.clear()
    status_body = (await browser.get("/api/auth/status")).json()
    assert status_body["setup_required"] is False
    refused = await browser.post(
        "/api/auth/setup", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "single sign-on only" in refused.json()["detail"]


@pytest.fixture
async def harness_without_users(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, sessions = await create_sqlite_sessions(tmp_path / "sso-empty.sqlite")
    import control_plane.database as database_module

    monkeypatch.setattr(database_module, "session_factory", sessions)
    single_sign_on_settings_cache.clear()
    async with _client(_application(sessions)) as browser:
        yield browser, monkeypatch
    single_sign_on_settings_cache.clear()
    await engine.dispose()


# Sign-out


async def test_signing_out_ends_the_session_at_the_provider_too(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    identity_provider.end_session_endpoint = f"{ISSUER}/logout"
    identity_provider_client.set_transport(identity_provider.transport)
    await _configure(admin_browser, login_methods=["oidc"])
    async with _signed_in(application, identity_provider, BOB) as bob:
        signed_out = await bob.post("/api/auth/logout")
        assert signed_out.status_code == 200
        location = signed_out.json()["next_location"]
        assert (await bob.get("/probe/user")).status_code == 401
    query = parse_qs(urlsplit(location).query)
    assert location.startswith(f"{ISSUER}/logout?")
    assert query["client_id"] == [CLIENT_ID]
    assert query["post_logout_redirect_uri"] == [f"{BASE_URL}/signed-out"]
    assert query["id_token_hint"][0].count(".") == 2


async def test_signing_out_without_a_provider_sign_out_address_lands_on_signed_out(
    harness,
) -> None:
    """Dex offers no sign-out address: the session ends here, and the page says so."""
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, BOB) as bob:
        signed_out = await bob.post("/api/auth/logout")
    assert signed_out.json()["next_location"] == "/signed-out"
    password_signed_out = await admin_browser.post("/api/auth/logout")
    assert password_signed_out.json()["next_location"] == "/signed-out"


# Recovery from the machine


async def _recovery_link(sessions, *arguments: str) -> str:
    from control_plane.recovery import _argument_parser, run

    printed = await run(_argument_parser().parse_args(["sign-in-link", *arguments]), sessions)
    link = next(line for line in printed.splitlines() if "#token=" in line)
    return link.split("#token=", 1)[1]


async def test_a_recovery_link_signs_in_once_without_the_provider(
    harness, monkeypatch, tmp_path
) -> None:
    admin_browser, sessions, application, identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    await _configure(admin_browser, login_methods=["oidc"])
    identity_provider.discovery_unreachable = True

    token = await _recovery_link(sessions, "--create-administrator", "___probe___-recovery")
    async with _client(application) as browser:
        checked = await browser.post("/api/auth/recovery/check", json={"token": token})
        # Password sign-in is off: a password could not help, so the link signs in.
        assert checked.json() == {"username": "___probe___-recovery", "recovery_action": "sign-in"}
        not_a_password = await browser.post(
            "/api/auth/recovery/set-password",
            json={"token": token, "new_password": "___probe___-recovered-password"},
        )
        assert not_a_password.status_code == status.HTTP_409_CONFLICT
        assert "password sign-in is switched off" in not_a_password.json()["detail"]
        signed_in = await browser.post("/api/auth/recovery/sign-in", json={"token": token})
        assert signed_in.status_code == 200, signed_in.text
        me = (await browser.get("/api/auth/me")).json()
        assert me["username"] == "___probe___-recovery"
        assert "administrator" in me["roles"]
        assert me["sign_in_method"] == "recovery"
        # An administrator again: the settings can be corrected.
        assert (await browser.get("/api/config/single-sign-on")).status_code == 200

    async with _client(application) as again:
        reused = await again.post("/api/auth/recovery/sign-in", json={"token": token})
    assert reused.status_code == status.HTTP_401_UNAUTHORIZED
    assert "already used" in reused.json()["detail"]

    issued = await _audit(sessions, "auth.recovery-link-issued")
    assert issued[-1].parameters is not None
    assert issued[-1].parameters["username"] == "___probe___-recovery"
    assert token not in str(issued[-1].parameters)
    logins = await _audit(sessions, "auth.login")
    assert logins[-1].trigger["sign_in_method"] == "recovery"


async def test_a_recovery_link_for_an_existing_administrator_and_its_refusals(
    harness, monkeypatch, tmp_path
) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    from control_plane.recovery import RecoveryLinkRefused

    token = await _recovery_link(sessions, "--username", ADMIN_USERNAME)
    async with _client(application) as browser:
        tampered = await browser.post(
            "/api/auth/recovery/check", json={"token": token[:-4] + "AAAA"}
        )
        assert tampered.status_code == 401
        assert "not valid" in tampered.json()["detail"]
        assert (
            await browser.post(
                "/api/auth/recovery/set-password",
                json={"token": token, "new_password": "___probe___-recovered-password"},
            )
        ).status_code == 200

    with pytest.raises(RecoveryLinkRefused, match="No account is named.*'show-sign-in'"):
        await _recovery_link(sessions, "--username", "___probe___-nobody")
    with pytest.raises(
        RecoveryLinkRefused, match=f"already exists.*'sign-in-link --username {ADMIN_USERNAME}'"
    ):
        await _recovery_link(sessions, "--create-administrator", ADMIN_USERNAME)


@pytest.mark.parametrize(
    ("addresses", "arguments", "link_base"),
    [
        # Without any address in the config file: the machine's network address.
        ({}, [], "https://192.0.2.70:9443"),
        ({"api_address": "ai.example.test"}, [], "https://ai.example.test:9443"),
        (
            {"api_address": "ai.example.test", "admin_address": "admin.example.test"},
            [],
            "https://admin.example.test:9443",
        ),
        (
            {"admin_address": "admin.example.test"},
            ["--admin-address", "10.0.4.10"],
            "https://10.0.4.10:9443",
        ),
        ({}, ["--admin-address", "fd00::10"], "https://[fd00::10]:9443"),
    ],
)
async def test_a_recovery_link_is_printed_whole(
    harness, monkeypatch, tmp_path, addresses: dict[str, str], arguments: list[str], link_base: str
) -> None:
    """The link names the machine's own address of the web UI, or the one named for this
    link, and always the machine's own port: nobody has to put it together."""
    _admin_browser, sessions, _application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    monkeypatch.setattr(settings, "admin_https_port", 9443)
    for name, value in addresses.items():
        monkeypatch.setattr(settings, name, value)
    async with sessions() as database_session:
        database_session.add(this_machine_row(lan_address_detected="192.0.2.70"))
        await database_session.commit()
    from control_plane.recovery import _argument_parser, run

    printed = await run(
        _argument_parser().parse_args(
            ["sign-in-link", "--username", ADMIN_USERNAME, *arguments]
        ),
        sessions,
    )
    assert f"{link_base}/recovery#token=" in printed


async def test_a_machine_without_an_address_prints_the_path_to_append(
    harness, monkeypatch, tmp_path
) -> None:
    _admin_browser, sessions, _application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    from control_plane.recovery import _argument_parser, run

    printed = await run(
        _argument_parser().parse_args(["sign-in-link", "--username", ADMIN_USERNAME]), sessions
    )
    assert "after this machine's address (https://HOST:3443)" in printed
    assert "/recovery#token=" in printed


@pytest.mark.parametrize("address", ["https://10.0.4.10", "10.0.4.10:3443", "10.0.4.10/x", ""])
async def test_a_recovery_link_refuses_an_admin_address_that_is_more_than_a_host(
    harness, monkeypatch, tmp_path, address
) -> None:
    _admin_browser, sessions, _application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    from control_plane.recovery import RecoveryRefused, _argument_parser, run

    with pytest.raises(RecoveryRefused, match="is not a host name or an IP address"):
        await run(
            _argument_parser().parse_args(
                ["sign-in-link", "--username", ADMIN_USERNAME, "--admin-address", address]
            ),
            sessions,
        )
    assert await _audit(sessions, "auth.recovery-link-issued") == []


async def test_a_recovery_link_expires(harness, monkeypatch, tmp_path) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    import control_plane.recovery as recovery_module

    token = await _recovery_link(sessions, "--username", ADMIN_USERNAME)
    monkeypatch.setattr(recovery_module, "RECOVERY_LINK_SECONDS", -1)
    async with _client(application) as browser:
        expired = await browser.post("/api/auth/recovery/check", json={"token": token})
    assert expired.status_code == 401
    assert "expired" in expired.json()["detail"]


async def test_a_recovery_link_for_a_local_account_sets_a_new_password_and_signs_nobody_in(
    harness, monkeypatch, tmp_path
) -> None:
    """With password sign-in on, the link of a local account authorizes exactly one
    password change: no session starts, the old password stops working, the new one
    signs in, every earlier session is signed out, and the link is spent."""
    admin_browser, sessions, application, _identity_provider = harness
    session_secret = tmp_path / "session-secret"
    session_secret.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret))
    new_password = "___probe___-recovered-password"

    token = await _recovery_link(sessions, "--username", ADMIN_USERNAME)
    async with _client(application) as browser:
        checked = await browser.post("/api/auth/recovery/check", json={"token": token})
        assert checked.json() == {"username": ADMIN_USERNAME, "recovery_action": "set-password"}
        # Reading what the link does spends nothing; signing in with it is refused.
        refused = await browser.post("/api/auth/recovery/sign-in", json={"token": token})
        assert refused.status_code == status.HTTP_409_CONFLICT
        assert "sets a new password" in refused.json()["detail"]
        short = await browser.post(
            "/api/auth/recovery/set-password", json={"token": token, "new_password": "short"}
        )
        assert short.status_code == 422
        set_password = await browser.post(
            "/api/auth/recovery/set-password", json={"token": token, "new_password": new_password}
        )
        assert set_password.status_code == 200, set_password.text
        assert (await browser.get("/api/auth/me")).status_code == status.HTTP_401_UNAUTHORIZED
        reused = await browser.post(
            "/api/auth/recovery/set-password", json={"token": token, "new_password": new_password}
        )
        assert reused.status_code == status.HTTP_401_UNAUTHORIZED
        assert "already used" in reused.json()["detail"]
    assert (await admin_browser.get("/api/auth/me")).status_code == status.HTTP_401_UNAUTHORIZED
    async with _client(application) as browser:
        old = await browser.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": ADMIN_PASSWORD}
        )
        assert old.status_code == status.HTTP_401_UNAUTHORIZED
        new = await browser.post(
            "/api/auth/login", json={"username": ADMIN_USERNAME, "password": new_password}
        )
        assert new.status_code == 200, new.text
    (record,) = await _audit(sessions, "auth.recovery-set-password")
    assert record.parameters == {"username": ADMIN_USERNAME}
    assert new_password not in str(record.parameters)
    assert token not in str(record.parameters)


async def test_show_sign_in_names_the_settings_and_the_administrators(
    harness,
) -> None:
    admin_browser, sessions, _application, _identity_provider = harness
    await _configure(admin_browser, login_methods=["oidc"])
    from control_plane.recovery import _argument_parser, run

    printed = await run(_argument_parser().parse_args(["show-sign-in"]), sessions)
    assert "Login methods: oidc (from the stored settings)" in printed
    assert f"Issuer URL: {ISSUER}" in printed
    assert f"{ADMIN_USERNAME} (local, active)" in printed
    assert CLIENT_SECRET not in printed


def test_single_sign_on_only_from_the_environment_needs_an_administrator_group_and_https(
    tmp_path,
) -> None:
    from control_plane.config import Settings
    from control_plane.single_sign_on_settings import (
        SingleSignOnConfigurationError,
        verify_deployment_single_sign_on_settings,
    )

    secret_file = tmp_path / "secret"
    secret_file.write_text(CLIENT_SECRET, encoding="utf-8")
    incomplete = Settings.model_validate(
        {
            "LOGIN_METHODS": "oidc",
            "OIDC_ISSUER_URL": ISSUER,
            "OIDC_CLIENT_ID": CLIENT_ID,
            "OIDC_CLIENT_SECRET_FILE": str(secret_file),
        }
    )
    with pytest.raises(SingleSignOnConfigurationError) as raised:
        verify_deployment_single_sign_on_settings(incomplete)
    assert "OIDC_ADMINISTRATOR_GROUP is not set" in str(raised.value)
    assert "SECURE_COOKIES is not true" in str(raised.value)



@pytest.mark.parametrize(
    ("login_methods", "reason"),
    [
        ([], "names no login method"),
        (["local", "local"], "twice"),
    ],
)
async def test_the_login_methods_are_one_or_two_distinct_methods(
    harness, login_methods, reason
) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"login_methods": login_methods}
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert reason in refused.json()["detail"]


async def test_an_unknown_login_method_is_refused(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"login_methods": ["___probe___"]}
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_the_card_says_why_a_login_method_cannot_change(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    choices = {
        choice["login_method"]: choice
        for choice in (await admin_browser.get("/api/config/single-sign-on")).json()[
            "login_method_choices"
        ]
    }
    assert choices["local"]["enabled"] is True
    assert choices["local"]["unavailable_reason"] is None
    # oidc is not set up yet.
    assert choices["oidc"]["enabled"] is False
    assert "not completely set up" in choices["oidc"]["unavailable_reason"]


async def test_single_sign_on_alone_needs_an_administrator_group_when_saved(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    await _configure(admin_browser, oidc_administrator_group=None)
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"login_methods": ["oidc"]}
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "administrator group" in refused.json()["detail"]


# Session length


async def test_the_session_length_is_set_on_the_configuration_page(harness) -> None:
    admin_browser, sessions, application, _identity_provider = harness
    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["session_max_age_seconds"] == 24 * 60 * 60
    assert view["session_max_age_source"] == "stored"

    changed = await admin_browser.put(
        "/api/config/single-sign-on", json={"session_max_age_seconds": 3600}
    )
    assert changed.status_code == 200, changed.text
    assert changed.json()["session_max_age_seconds"] == 3600

    reset = await admin_browser.put(
        "/api/config/single-sign-on", json={"session_max_age_seconds": None}
    )
    assert reset.json()["session_max_age_seconds"] == 24 * 60 * 60

    for out_of_range in (60, 31 * 24 * 60 * 60):
        refused = await admin_browser.put(
            "/api/config/single-sign-on", json={"session_max_age_seconds": out_of_range}
        )
        assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
        assert "between 5 minutes and 30 days" in refused.json()["detail"]


async def test_a_session_older_than_the_length_is_signed_out(harness, monkeypatch) -> None:
    """Shortening the length signs out every session older than it, on its next request."""
    admin_browser, _sessions, application, _identity_provider = harness
    import time as time_module

    import control_plane.sessions as sessions_module

    assert (await admin_browser.get("/probe/user")).status_code == 200
    changed = await admin_browser.put(
        "/api/config/single-sign-on", json={"session_max_age_seconds": 300}
    )
    assert changed.status_code == 200, changed.text
    single_sign_on_settings_cache.clear()

    started = int(time_module.time())
    monkeypatch.setattr(sessions_module.time, "time", lambda: started + 301)
    assert (await admin_browser.get("/probe/user")).status_code == 401


async def test_the_deployment_session_length_wins_and_is_read_only(harness, monkeypatch) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    monkeypatch.setattr(settings, "session_max_age", 7200)
    single_sign_on_settings_cache.clear()
    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["session_max_age_seconds"] == 7200
    assert view["session_max_age_source"] == "deployment"
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"session_max_age_seconds": 3600}
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "SESSION_MAX_AGE=7200" in refused.json()["detail"]


def test_an_empty_session_max_age_leaves_the_length_to_the_page() -> None:
    from control_plane.config import Settings

    assert Settings.model_validate({"SESSION_MAX_AGE": ""}).session_max_age is None
    assert Settings.model_validate({"SESSION_MAX_AGE": "7200"}).session_max_age == 7200


ACCOUNT_URL = "https://keycloak.___probe___.example/realms/acme/account"


async def test_a_single_sign_on_account_gets_the_account_management_url(harness) -> None:
    """Set under Configuration, the URL reaches a person signed in with single sign-on,
    whose account lives at the identity provider, and never a password account."""
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser, oidc_account_url=ACCOUNT_URL)
    single_sign_on_settings_cache.clear()

    view = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert view["oidc_account_url"] == ACCOUNT_URL
    async with _signed_in(application, identity_provider, BOB) as bob:
        status_body = (await bob.get("/api/auth/status")).json()
    assert status_body["account_management_url"] == ACCOUNT_URL
    # The administrator signed in with a password: their account is managed here.
    assert (await admin_browser.get("/api/auth/status")).json()["account_management_url"] is None
    async with _client(application) as signed_out:
        assert (await signed_out.get("/api/auth/status")).json()["account_management_url"] is None


async def test_no_account_management_url_by_default(harness) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    await _configure(admin_browser)
    single_sign_on_settings_cache.clear()
    async with _signed_in(application, identity_provider, BOB) as bob:
        assert (await bob.get("/api/auth/status")).json()["account_management_url"] is None


async def test_the_account_management_url_is_checked_and_can_be_removed(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    await _configure(admin_browser)

    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"oidc_account_url": "keycloak/account"}
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "absolute http:// or https:// URL" in refused.json()["detail"]
    assert "manage their account at the identity provider" in refused.json()["detail"]

    saved = await admin_browser.put(
        "/api/config/single-sign-on", json={"oidc_account_url": f"  {ACCOUNT_URL}  "}
    )
    assert saved.status_code == status.HTTP_200_OK, saved.text
    assert saved.json()["oidc_account_url"] == ACCOUNT_URL
    cleared = await admin_browser.put("/api/config/single-sign-on", json={"oidc_account_url": None})
    assert cleared.json()["oidc_account_url"] is None


async def test_the_deployment_account_management_url_wins_and_cannot_be_changed_here(
    harness, monkeypatch, tmp_path
) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    secret_file = tmp_path / "oidc_client_secret"
    secret_file.write_text(CLIENT_SECRET, encoding="utf-8")
    monkeypatch.setattr(settings, "oidc_issuer_url", ISSUER)
    monkeypatch.setattr(settings, "oidc_client_id", CLIENT_ID)
    monkeypatch.setattr(settings, "oidc_client_secret_file", str(secret_file))
    monkeypatch.setattr(settings, "oidc_allowed_group", ALLOWED_GROUP)
    monkeypatch.setattr(settings, "oidc_account_url", ACCOUNT_URL)
    monkeypatch.setattr(settings, "login_methods", "local,oidc")
    single_sign_on_settings_cache.clear()

    assert (await admin_browser.get("/api/config/single-sign-on")).json()["oidc_account_url"] == ACCOUNT_URL
    refused = await admin_browser.put(
        "/api/config/single-sign-on", json={"oidc_account_url": "https://other.___probe___.example/"}
    )
    assert refused.status_code == status.HTTP_409_CONFLICT
    assert "set by the deployment" in refused.json()["detail"]
    async with _signed_in(application, identity_provider, BOB) as bob:
        assert (await bob.get("/api/auth/status")).json()["account_management_url"] == ACCOUNT_URL


def test_a_deployment_account_management_url_that_is_not_a_url_stops_startup(
    monkeypatch, tmp_path
) -> None:
    from control_plane.single_sign_on_settings import (
        SingleSignOnConfigurationError,
        verify_deployment_single_sign_on_settings,
    )

    secret_file = tmp_path / "oidc_client_secret"
    secret_file.write_text(CLIENT_SECRET, encoding="utf-8")
    monkeypatch.setattr(settings, "oidc_issuer_url", ISSUER)
    monkeypatch.setattr(settings, "oidc_client_id", CLIENT_ID)
    monkeypatch.setattr(settings, "oidc_client_secret_file", str(secret_file))
    monkeypatch.setattr(settings, "oidc_account_url", "account-console")
    with pytest.raises(SingleSignOnConfigurationError) as refused:
        verify_deployment_single_sign_on_settings(settings)
    assert "OIDC_ACCOUNT_URL must be an absolute http:// or https:// URL" in str(refused.value)


# The roles a single sign-on account holds, from its groups

OPERATOR_GROUP = "___probe___-operators"
VIEWER_GROUP = "___probe___-viewers"


def _role_groups(
    *,
    administrator_group: str | None = ADMIN_GROUP,
    operator_group: str | None = None,
    viewer_group: str | None = None,
):
    from control_plane.single_sign_on_settings import SingleSignOnSettings

    return SingleSignOnSettings(
        configured_login_methods=["local", "oidc"],
        login_methods=["local", "oidc"],
        login_methods_source="stored",
        identity_provider_source="stored",
        oidc_issuer_url=ISSUER,
        oidc_client_id=CLIENT_ID,
        oidc_client_secret_configured=True,
        oidc_display_name=None,
        oidc_groups_claim=None,
        oidc_username_claim=None,
        oidc_allowed_group=None,
        oidc_administrator_group=administrator_group,
        oidc_operator_group=operator_group,
        oidc_viewer_group=viewer_group,
        oidc_account_url=None,
        force_local_login=False,
        allow_insecure_http=False,
        session_max_age_seconds=3600,
        session_max_age_source="stored",
        stored_session_max_age_seconds=None,
    )


def _claims(*groups: str):
    from control_plane.oidc import IdentityClaims

    return IdentityClaims(
        issuer=ISSUER,
        subject="___probe___-subject-roles",
        username="___probe___-roles",
        email=None,
        groups=list(groups),
    )


@pytest.mark.parametrize(
    ("role_groups", "groups", "roles"),
    [
        pytest.param(
            {"administrator_group": None}, [ALLOWED_GROUP], {Role.OPERATOR},
            id="no-role-group-set-is-an-operator",
        ),
        pytest.param(
            {}, [ALLOWED_GROUP], {Role.OPERATOR},
            id="only-the-administrator-group-set-and-not-in-it-is-an-operator",
        ),
        pytest.param(
            {}, [ALLOWED_GROUP, ADMIN_GROUP], {Role.ADMINISTRATOR},
            id="administrator-group-member-is-an-administrator",
        ),
        pytest.param(
            {"viewer_group": VIEWER_GROUP}, [ALLOWED_GROUP], {Role.VIEWER},
            id="a-viewer-group-set-and-in-no-group-is-a-viewer",
        ),
        pytest.param(
            {"operator_group": OPERATOR_GROUP}, [ALLOWED_GROUP], {Role.VIEWER},
            id="an-operator-group-set-and-in-no-group-is-a-viewer",
        ),
        pytest.param(
            {"operator_group": OPERATOR_GROUP, "viewer_group": VIEWER_GROUP},
            [OPERATOR_GROUP, VIEWER_GROUP],
            {Role.OPERATOR, Role.VIEWER},
            id="member-of-the-operator-and-viewer-groups-holds-both",
        ),
    ],
)
def test_the_roles_are_the_role_groups_the_account_is_in(role_groups, groups, roles) -> None:
    from control_plane.oidc import roles_from_groups

    assert roles_from_groups(_claims(*groups), _role_groups(**role_groups)) == roles


# The groups scope, asked for only when the identity provider offers it


@pytest.mark.parametrize(
    ("scopes_supported", "expected_scope"),
    [
        (None, "openid profile email groups"),
        (["openid", "profile", "email", "groups"], "openid profile email groups"),
        (["openid", "profile", "email"], "openid profile email"),
    ],
    ids=["no-list", "groups-offered", "groups-not-offered"],
)
async def test_sign_in_asks_for_the_groups_scope_unless_the_provider_lists_others(
    harness, scopes_supported, expected_scope
) -> None:
    admin_browser, _sessions, application, identity_provider = harness
    identity_provider.scopes_supported = scopes_supported
    await _configure(admin_browser)
    async with _signed_in(application, identity_provider, ALICE) as alice:
        assert (await alice.get("/probe/user")).json()["roles"] == ["administrator"]
    assert identity_provider.requested_scopes == [expected_scope]


async def test_the_connection_test_warns_when_groups_may_not_arrive(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    identity_provider.scopes_supported = ["openid", "profile", "email"]
    await _configure(admin_browser)
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    # A warning, not a failure: the claim may still come from the provider's own mapping.
    assert result["succeeded"] is True
    warning = next(check for check in result["checks"] if check.startswith("Warning:"))
    assert "the administrator group and the allowed group are set" in warning
    assert "Group Membership mapper" in warning
    assert "signs in as a viewer" in warning


async def test_the_connection_test_gives_no_warning_without_groups_in_use(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    identity_provider.scopes_supported = ["openid", "profile", "email"]
    response = await admin_browser.put(
        "/api/config/single-sign-on",
        json={"oidc_issuer_url": ISSUER, "oidc_client_id": CLIENT_ID, "oidc_client_secret": CLIENT_SECRET},
    )
    assert response.status_code == 200, response.text
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert result["succeeded"] is True
    assert any("does not ask for it" in check for check in result["checks"])
    assert not any(check.startswith("Warning:") for check in result["checks"])


@pytest.mark.parametrize(
    ("scopes_supported", "expected_fragment"),
    [
        (None, "does not list the scopes it supports"),
        (["openid", "groups"], "offers the 'groups' scope; sign-in asks for it"),
    ],
)
async def test_the_connection_test_says_what_sign_in_asks_for(
    harness, scopes_supported, expected_fragment
) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    identity_provider.scopes_supported = scopes_supported
    await _configure(admin_browser)
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert result["succeeded"] is True
    assert any(expected_fragment in check for check in result["checks"])
    assert not any(check.startswith("Warning:") for check in result["checks"])


# Testing settings before they are saved


async def test_the_connection_test_tests_typed_settings_without_saving_them(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    before = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert before["oidc_issuer_url"] is None
    result = (
        await admin_browser.post(
            "/api/config/single-sign-on/test-connection",
            json={"oidc_issuer_url": ISSUER, "oidc_client_id": CLIENT_ID},
        )
    ).json()
    assert result["succeeded"] is True, result
    assert any("cannot check" in check for check in result["checks"])
    after = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert after["oidc_issuer_url"] is None
    assert after["oidc_client_secret_configured"] is False


async def test_the_connection_test_keeps_the_stored_fields_it_is_not_given(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    await _configure(admin_browser)
    other = FakeIdentityProvider(issuer="https://___probe___-other-idp.invalid/realms/probe")
    identity_provider_client.set_transport(other.transport)
    result = (
        await admin_browser.post(
            "/api/config/single-sign-on/test-connection", json={"oidc_issuer_url": other.issuer}
        )
    ).json()
    assert result["succeeded"] is True, result
    assert any(other.issuer in check for check in result["checks"])
    stored = (await admin_browser.get("/api/config/single-sign-on")).json()
    assert stored["oidc_issuer_url"] == ISSUER


async def test_the_connection_test_names_a_typed_issuer_that_differs(harness) -> None:
    admin_browser, _sessions, _application, identity_provider = harness
    await _configure(admin_browser)
    identity_provider.stated_issuer = "https://___probe___-idp.invalid/realms/other"
    result = (await admin_browser.post("/api/config/single-sign-on/test-connection", json={})).json()
    assert result["succeeded"] is False
    assert "https://___probe___-idp.invalid/realms/other" in result["next_step"]


async def test_the_connection_test_refuses_a_malformed_typed_issuer(harness) -> None:
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.post(
        "/api/config/single-sign-on/test-connection",
        json={"oidc_issuer_url": "keycloak.___probe___.invalid"},
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "https://" in refused.json()["detail"]


async def test_the_connection_test_takes_no_client_secret(harness) -> None:
    # It reads only what the identity provider publishes, so a secret would only
    # suggest a check that does not happen.
    admin_browser, _sessions, _application, _identity_provider = harness
    refused = await admin_browser.post(
        "/api/config/single-sign-on/test-connection",
        json={"oidc_issuer_url": ISSUER, "oidc_client_secret": CLIENT_SECRET},
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
