"""Single sign-on: the browser flow through an OpenID Connect identity provider.

The control plane is a confidential OIDC client (docs/architecture/authentication.md).
Sign-in is the Authorization Code flow with PKCE:

1. ``GET /api/auth/oidc/login`` stores ``state``, ``nonce`` and the PKCE verifier in
   the signed session cookie and redirects the browser to the identity provider.
2. The identity provider signs the person in and redirects to
   ``GET /api/auth/oidc/callback``.
3. The callback checks ``state``, exchanges the code for tokens, validates the ID
   token (signature against the provider's keys, issuer, audience, expiry, nonce),
   links or creates the account, and starts the same session password sign-in starts.

Authlib does the protocol: discovery, PKCE, the code exchange, signing-key rotation
and ID token validation. Nothing of it is written by hand here. Authlib's HTTP client
is ``httpx2`` (the same library the MCP endpoint's dependency already brings), so the
transport and the HTTP errors here are ``httpx2``'s.

Every per-sign-in value rides in the signed cookie, and the discovery document and
signing keys are a per-process cache fetched again on demand, so the callback may land
on any control-plane backend instance.

The browser reaches both routes by navigation, not by an API call, so a failure is
answered with a redirect to the login page carrying a stable error code
(``/login?sso_error=<code>``, plus ``error_report_id`` when a report was written). The
page shows the sentence ``/api/auth/status`` gives for that code, never text taken
from the URL.
"""

import asyncio
import logging
import ssl
import uuid
from datetime import UTC, datetime
from typing import Any, Literal
from urllib.parse import urlencode

import httpx2
from authlib.integrations.base_client import OAuthError
from authlib.integrations.base_client.errors import MismatchingStateError
from authlib.integrations.starlette_client import OAuth
from fastapi import APIRouter, Depends, Request
from fastapi.responses import RedirectResponse
from joserfc.errors import JoseError
from pydantic import BaseModel, ConfigDict
from sqlalchemy import delete, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import AuditTrigger, SystemActor, UserActor, record_audit, record_refusal
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.models import UserRoleRow, UserRow
from control_plane.outbound_http import certificate_failure_layout
from control_plane.permissions import Role
from control_plane.redaction import redact_text
from control_plane.request_identity import source_address_of
from control_plane.sessions import start_session
from control_plane.smoke_test_failures import operator_message
from control_plane.trusted_certificate_authorities import (
    loaded_trusted_certificate_authorities,
    ssl_context,
)
from control_plane.single_sign_on_settings import (
    SingleSignOnSettings,
    current_single_sign_on_settings,
    discovery_url_of,
    read_oidc_client_secret,
)

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/auth/oidc", tags=["auth"])

CALLBACK_PATH = "/api/auth/oidc/callback"
_OIDC_CLIENT_NAME = "identity_provider"
#: The scopes every sign-in asks for.
_BASE_SCOPES = ("openid", "profile", "email")
#: The scope some identity providers need before they put the person's groups into the
#: ID token (Okta, for example), and one others refuse when they do not know it
#: (Keycloak, until a client scope of that name exists).
GROUPS_SCOPE = "groups"
#: How far the identity provider's clock may differ from this one, in seconds.
_ID_TOKEN_LEEWAY_SECONDS = 120
_HTTP_TIMEOUT_SECONDS = 10.0
#: Where the browser goes after a successful sign-in.
_SIGNED_IN_PATH = "/home"
_LOGIN_PATH = "/login"
#: The session key the sign-in method is kept under (``local`` or ``oidc``).
SIGN_IN_METHOD_SESSION_KEY = "sign_in_method"
#: The page the browser asked for before it was sent to sign in, kept in the signed
#: session cookie across the round trip to the identity provider.
RETURN_PATH_SESSION_KEY = "oidc_return_path"
#: The ID token of the current single sign-on session, kept so sign-out can end the
#: session at the identity provider too (``id_token_hint``).
ID_TOKEN_SESSION_KEY = "oidc_id_token"
#: The longest return path kept; a longer one is dropped for the home page.
_RETURN_PATH_MAXIMUM_LENGTH = 2048

#: The stable codes a failed single sign-on is reported to the login page with.
SingleSignOnErrorCode = Literal[
    "sso-not-enabled",
    "sso-not-configured",
    "sso-requires-https",
    "sso-provider-unreachable",
    "sso-provider-refused",
    "sso-cancelled",
    "sso-attempt-expired",
    "sso-token-invalid",
    "sso-not-in-allowed-group",
    "sso-username-taken",
    "sso-claim-missing",
    "sso-account-deactivated",
    "sso-internal-error",
]


def single_sign_on_error_messages(
    single_sign_on_settings: SingleSignOnSettings,
) -> dict[str, str]:
    """The sentence the login page shows for each code, in operator terms.

    Built from the settings in effect, so a message can name the identity provider and
    the claim it concerns. The page shows these as they are; it composes nothing.
    """
    provider = single_sign_on_settings.effective_display_name
    issuer = single_sign_on_settings.oidc_issuer_url or "the identity provider"
    return {
        "sso-not-enabled": (
            "Single sign-on is switched off for this control plane. Sign in with your "
            "password, or ask an administrator to switch it on under Configuration → "
            "Access → Sign-in."
        ),
        "sso-not-configured": (
            "Single sign-on is not completely set up: the identity provider's address, "
            "client ID or client secret is missing. An administrator can complete it "
            "under Configuration → Access → Sign-in."
        ),
        "sso-requires-https": (
            "Single sign-on needs the control plane to be reached over HTTPS, and the "
            "identity provider's address to start with https://. Open the control plane "
            "through its HTTPS address, or ask an administrator to put HTTPS in front of it."
        ),
        "sso-provider-unreachable": (
            f"The control plane could not reach {provider} at {issuer}. Try again in a "
            "moment. If it keeps failing, an administrator can check the address under "
            "Configuration → Access → Sign-in and that it is reachable from the control plane."
        ),
        "sso-provider-refused": (
            f"{provider} refused the sign-in request from this control plane. An "
            "administrator should check the client ID, the client secret, and that the "
            "redirect URI shown under Configuration → Access → Sign-in is registered at "
            f"{provider}."
        ),
        "sso-cancelled": f"Sign-in at {provider} was cancelled. Sign in again to continue.",
        "sso-attempt-expired": (
            "The sign-in attempt expired or was started in another browser window. Sign "
            "in again."
        ),
        "sso-token-invalid": (
            f"The sign-in answer from {provider} could not be verified. Sign in again. If "
            f"it keeps failing, an administrator should check that the issuer URL under "
            f"Configuration → Access → Sign-in is exactly the one {provider} states, and "
            "that the clocks of both machines are correct."
        ),
        "sso-not-in-allowed-group": (
            f"Your {provider} account is not in the group allowed to use this control "
            "plane. Ask your administrator to add you to it."
        ),
        "sso-username-taken": (
            "Another account of this control plane already has your username. Ask an "
            "administrator to rename that account, or to change your username at "
            f"{provider}."
        ),
        "sso-claim-missing": (
            f"{provider} did not say who you are: the ID token carries neither the "
            f"'{single_sign_on_settings.effective_username_claim}' claim nor 'email'. An "
            f"administrator should release one of them to this client at {provider}."
        ),
        "sso-account-deactivated": (
            "Your account of this control plane is deactivated. Ask an administrator to "
            "reactivate it under Configuration → Access → Users."
        ),
        "sso-internal-error": (
            "Sign-in failed because of a defect in the control plane, not something you "
            "did. An error report has been generated; contact support with the error "
            "report id."
        ),
    }


class SingleSignOnFailure(Exception):
    """A sign-in that stops: the code the login page shows, and the audit reason."""

    def __init__(
        self,
        code: SingleSignOnErrorCode,
        detail: str,
        *,
        attempted_subject: str | None = None,
        attempted_username: str | None = None,
        audited: bool = True,
    ) -> None:
        super().__init__(detail)
        self.code: SingleSignOnErrorCode = code
        self.detail = detail
        self.attempted_subject = attempted_subject
        self.attempted_username = attempted_username
        self.audited = audited


class IdentityClaims(BaseModel):
    """What a validated ID token says about the person, and nothing more."""

    model_config = ConfigDict(extra="forbid", strict=True)

    issuer: str
    subject: str
    username: str | None
    email: str | None
    groups: list[str]


def request_is_https(request: Request) -> bool:
    """Whether the browser reached the control plane over HTTPS.

    The scheme the edge proxy states (``X-Forwarded-Proto``, trusted through
    ``FORWARDED_ALLOW_IPS``), else the scheme of the request itself.
    """
    forwarded_proto = request.headers.get("x-forwarded-proto")
    scheme = forwarded_proto.split(",")[0].strip().lower() if forwarded_proto else request.url.scheme
    return scheme == "https"


def https_requirement_failure(
    request: Request, single_sign_on_settings: SingleSignOnSettings
) -> str | None:
    """Why single sign-on may not run over this request, or None when it may.

    Plain HTTP would let anyone on the network read the authorization code and the
    session cookie. ``OIDC_ALLOW_INSECURE_HTTP`` lifts the check for development and CI.
    """
    if single_sign_on_settings.allow_insecure_http:
        return None
    reasons = []
    if not request_is_https(request):
        reasons.append("the control plane was reached over plain HTTP")
    if not settings.secure_cookies:
        reasons.append("the session cookie is not marked Secure (SECURE_COOKIES is off)")
    issuer = single_sign_on_settings.oidc_issuer_url
    if issuer is not None and not issuer.startswith("https://"):
        reasons.append("the identity provider's address does not start with https://")
    return "; ".join(reasons) if reasons else None


def redirect_uri_of(request: Request) -> str | None:
    """The callback URL on the address the browser used, or None without a Host header.

    Built from the request's own Host and scheme (the edge proxy passes both through),
    so it is the address this browser can reach; the Configuration page shows the same
    value to register at the identity provider.
    """
    host = request.headers.get("x-forwarded-host") or request.headers.get("host")
    if not host:
        return None
    forwarded_proto = request.headers.get("x-forwarded-proto")
    scheme = forwarded_proto.split(",")[0].strip() if forwarded_proto else request.url.scheme
    return f"{scheme}://{host.split(',')[0].strip()}{CALLBACK_PATH}"


class IdentityProviderClient:
    """The Authlib client for the configured identity provider, rebuilt when it changes.

    Authlib caches the discovery document and signing keys on the client, so one
    client is kept per (issuer, client id, secret) and replaced when any changes. The
    ``transport`` is injectable so tests talk to an in-process identity provider.
    """

    def __init__(self, transport: httpx2.AsyncBaseTransport | None = None) -> None:
        self._transport = transport
        self._key: tuple[str, str, str, str] | None = None
        self._client: Any = None

    def set_transport(self, transport: httpx2.AsyncBaseTransport | None) -> None:
        self._transport = transport
        self._key = None
        self._client = None

    async def client_for(
        self, issuer_url: str, client_id: str, secret_client_secret: str
    ) -> Any:
        # The trust is the set this process loaded at start (issue #350, decision
        # C6): a file the operator copies into the folder is trusted after
        # `sudo onprem-ai-ctl restart`, never at the next sign-in. The loaded set
        # is part of the cache key, so a reload -- a test simulating that restart
        # -- builds a new client; the trust itself is loaded by ``ssl_context`` in
        # ``_new_client``, the one place that builds it.
        trusted = await asyncio.to_thread(loaded_trusted_certificate_authorities)
        key = (issuer_url, client_id, secret_client_secret, trusted.pem)
        if self._client is not None and self._key == key:
            return self._client
        self._client = await self._new_client(issuer_url, client_id, secret_client_secret)
        self._key = key
        return self._client

    async def published_metadata_client(self, issuer_url: str, client_id: str) -> Any:
        """A client that reads only what the identity provider publishes (its discovery
        document and signing keys), for the connection test. It holds no client secret,
        and it does not replace the client sign-in uses."""
        return await self._new_client(issuer_url, client_id, None)

    async def _new_client(
        self,
        issuer_url: str,
        client_id: str,
        secret_client_secret: str | None,
    ) -> Any:
        # The identity provider is a destination outside the machine, so its TLS is
        # verified with the same trust as every such destination
        # (control_plane.outbound_http's external_http_client): the system trust store
        # plus every certificate authority this process loaded at start from the
        # trusted-certificate-authorities folder, as the cache key above is.
        verify = await asyncio.to_thread(ssl_context)
        client_kwargs: dict[str, Any] = {
            "scope": scope_for(None),
            "code_challenge_method": "S256",
            "token_endpoint_auth_method": "client_secret_basic",
            "timeout": _HTTP_TIMEOUT_SECONDS,
            "verify": verify,
        }
        if self._transport is not None:
            client_kwargs["transport"] = self._transport
        oauth = OAuth()
        oauth.register(
            name=_OIDC_CLIENT_NAME,
            client_id=client_id,
            client_secret=secret_client_secret,
            server_metadata_url=discovery_url_of(issuer_url),
            client_kwargs=client_kwargs,
        )
        return oauth.create_client(_OIDC_CLIENT_NAME)


identity_provider_client = IdentityProviderClient()


def identity_provider_offers_groups_scope(metadata: dict[str, Any]) -> bool | None:
    """Whether the discovery document offers the ``groups`` scope: True or False when it
    lists ``scopes_supported``, None when it lists none. OpenID Connect Discovery only
    recommends the list, so a missing one says nothing about the scope."""
    scopes_supported = metadata.get("scopes_supported")
    if not isinstance(scopes_supported, list):
        return None
    return GROUPS_SCOPE in scopes_supported


def scope_for(metadata: dict[str, Any] | None) -> str:
    """The scopes a sign-in asks for. ``groups`` is asked for unless the discovery
    document lists the scopes it supports and ``groups`` is not among them: asking an
    identity provider for a scope it does not know makes Keycloak refuse the sign-in,
    and an identity provider that offers no such scope sends the groups claim through
    its own configuration, if at all."""
    offers_groups = None if metadata is None else identity_provider_offers_groups_scope(metadata)
    scopes: list[str] = list(_BASE_SCOPES)
    if offers_groups is not False:
        scopes.append(GROUPS_SCOPE)
    return " ".join(scopes)


def safe_return_path(value: str | None) -> str | None:
    """A path on this control plane to send the browser back to, or None.

    Only a path that starts with one ``/`` is kept: ``//other.example`` and
    ``https://other.example`` are other sites, and sending a browser there after a
    sign-in would make this control plane an open redirect. A backslash is refused
    because browsers read a slash and a backslash as two slashes. The sign-in
    pages themselves are not kept, so a return never loops into a new sign-in.
    """
    if value is None or not value.startswith("/") or value.startswith("//"):
        return None
    if "\\" in value or any(ord(character) < 0x20 for character in value):
        return None
    if len(value) > _RETURN_PATH_MAXIMUM_LENGTH:
        return None
    path = value.split("?", 1)[0].split("#", 1)[0]
    if path in (_LOGIN_PATH, "/setup", "/signed-out", "/recovery") or path.startswith("/api/"):
        return None
    return value


def _login_redirect(code: SingleSignOnErrorCode, error_report_id: str | None = None) -> RedirectResponse:
    query = {"sso_error": code}
    if error_report_id is not None:
        query["error_report_id"] = error_report_id
    return RedirectResponse(f"{_LOGIN_PATH}?{urlencode(query)}", status_code=302)


def _trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={
            "method": "GET",
            "route": route,
            "request_id": str(uuid.uuid4()),
            "sign_in_method": "oidc",
        },
    )


def _client_ip(request: Request) -> str | None:
    return source_address_of(request)


async def _refuse(request: Request, failure: SingleSignOnFailure, route: str) -> None:
    """The refused attempt on the audit trail: the reason, and the identity the
    identity provider vouched for when a token was validated -- never a placeholder."""
    if not failure.audited:
        return
    from control_plane import database

    parameters: dict[str, Any] = {"detail": redact_text(failure.detail)[:1000]}
    if failure.attempted_subject is not None:
        parameters["attempted_subject"] = failure.attempted_subject
    if failure.attempted_username is not None:
        parameters["attempted_username"] = failure.attempted_username
    await record_refusal(
        database.session_factory,
        action="auth.login-failed",
        trigger=_trigger(route),
        actor=SystemActor(),
        client_ip=_client_ip(request),
        parameters=parameters,
        # The audit vocabulary spells the method, not the page's code: sso-token-invalid
        # is recorded as oidc-token-invalid.
        outcome_reason="oidc-" + failure.code.removeprefix("sso-"),
    )


def _require_ready(request: Request, single_sign_on_settings: SingleSignOnSettings) -> str:
    """The redirect URI, or the failure that stops sign-in before the identity
    provider is contacted."""
    if not single_sign_on_settings.single_sign_on_enabled:
        raise SingleSignOnFailure(
            "sso-not-enabled", "single sign-on is switched off", audited=False
        )
    https_failure = https_requirement_failure(request, single_sign_on_settings)
    if https_failure is not None:
        raise SingleSignOnFailure("sso-requires-https", https_failure, audited=False)
    if not single_sign_on_settings.identity_provider_complete:
        raise SingleSignOnFailure(
            "sso-not-configured", "the identity provider settings are incomplete", audited=False
        )
    redirect_uri = redirect_uri_of(request)
    if redirect_uri is None:
        raise SingleSignOnFailure(
            "sso-not-configured",
            "the request carried no Host header to build the redirect URI from",
            audited=False,
        )
    return redirect_uri


def _provider_failure(exc: Exception) -> SingleSignOnFailure:
    """A failure talking to the identity provider, in its own words where it gave any."""
    if isinstance(exc, httpx2.HTTPStatusError):
        body = redact_text(exc.response.text[:500])
        return SingleSignOnFailure(
            "sso-provider-unreachable",
            f"{exc.request.method} {exc.request.url} answered HTTP {exc.response.status_code}: {body}",
        )
    if isinstance(exc, (httpx2.HTTPError, ssl.SSLError, OSError)):
        reason = f"{type(exc).__name__}: {redact_text(str(exc))}"
        # A certificate this control plane does not trust is the one connection
        # failure an operator fixes on the control plane's machine (issue #350,
        # decision C7): the detail is the operator layout -- the certificate
        # failure's Cause lines and Fix steps under this failure's first line,
        # the original error text kept as the last Cause line -- and every other
        # connection failure keeps the detail it had. The audit refusal and the
        # expected-exception log carry the detail.
        certificate_failure = certificate_failure_layout(exc, "The identity provider")
        if certificate_failure is not None:
            return SingleSignOnFailure(
                "sso-provider-unreachable",
                operator_message(
                    "Cannot reach the identity provider.",
                    [certificate_failure.what, *certificate_failure.cause, reason],
                    certificate_failure.fix,
                ),
            )
        return SingleSignOnFailure("sso-provider-unreachable", reason)
    if isinstance(exc, ValueError):
        # The discovery document or a key set that is not JSON.
        return SingleSignOnFailure(
            "sso-provider-unreachable",
            f"the identity provider's answer is not usable ({type(exc).__name__}): "
            f"{redact_text(str(exc))}",
        )
    raise exc


async def _identity_provider(
    database_session: AsyncSession, single_sign_on_settings: SingleSignOnSettings
) -> Any:
    assert single_sign_on_settings.oidc_issuer_url is not None
    assert single_sign_on_settings.oidc_client_id is not None
    secret_client_secret = await read_oidc_client_secret(database_session)
    if secret_client_secret is None:
        raise SingleSignOnFailure(
            "sso-not-configured", "no client secret is configured", audited=False
        )
    return await identity_provider_client.client_for(
        single_sign_on_settings.oidc_issuer_url,
        single_sign_on_settings.oidc_client_id,
        secret_client_secret,
    )


async def _report_unexpected(
    request: Request, operation: str, exc: BaseException
) -> str:
    return await record_error_report(
        domain="auth",
        operation=operation,
        error=ErrorDetailView(
            code="single-sign-on-failed",
            message=f"{type(exc).__name__}: {redact_text(str(exc))}",
            retryable=False,
            context={},
        ),
        exception=exc,
        involved_object_ids={},
        request_capture=None,
        authenticated_user_id=None,
        client_ip=_client_ip(request),
    )


@router.get("/login")
async def start_single_sign_on(
    request: Request,
    database_session: AsyncSession = Depends(get_session),
    return_to: str | None = None,
) -> RedirectResponse:
    """Send the browser to the identity provider to sign in.

    Reached by navigation from the login page, or directly when single sign-on is the
    only way in. ``return_to`` is the control plane page to come back to after the
    sign-in; only a path on this control plane is kept. Answers with a redirect: to
    the identity provider, or back to the login page with the reason's code.
    """
    route = "/api/auth/oidc/login"
    try:
        single_sign_on_settings = await current_single_sign_on_settings(database_session)
        redirect_uri = _require_ready(request, single_sign_on_settings)
        client = await _identity_provider(database_session, single_sign_on_settings)
        return_path = safe_return_path(return_to)
        if return_path is None:
            request.session.pop(RETURN_PATH_SESSION_KEY, None)
        else:
            request.session[RETURN_PATH_SESSION_KEY] = return_path
        try:
            metadata = await client.load_server_metadata()
            return await client.authorize_redirect(
                request, redirect_uri, scope=scope_for(metadata)
            )
        except (httpx2.HTTPError, ssl.SSLError, OSError, ValueError) as exc:
            raise _provider_failure(exc) from exc
    except SingleSignOnFailure as failure:
        log_expected_exception(
            "Single sign-on could not start (%s): %s", failure.code, failure.detail
        )
        await _refuse(request, failure, route)
        return _login_redirect(failure.code)
    except Exception as exc:  # noqa: BLE001 -- converted to an error report and a redirect naming it
        logger.exception("Single sign-on could not start because of a defect: %s", exc)
        return _login_redirect("sso-internal-error", await _report_unexpected(request, "start single sign-on", exc))


def _claims_of(
    userinfo: dict[str, Any], single_sign_on_settings: SingleSignOnSettings
) -> IdentityClaims:
    groups_value = userinfo.get(single_sign_on_settings.effective_groups_claim)
    if isinstance(groups_value, str):
        groups = [groups_value]
    elif isinstance(groups_value, list):
        groups = [group for group in groups_value if isinstance(group, str)]
    else:
        groups = []
    username = userinfo.get(single_sign_on_settings.effective_username_claim)
    email = userinfo.get("email")
    return IdentityClaims(
        issuer=str(userinfo["iss"]),
        subject=str(userinfo["sub"]),
        username=username.strip() if isinstance(username, str) and username.strip() else None,
        email=email.strip() if isinstance(email, str) and email.strip() else None,
        groups=groups,
    )


async def _validated_claims(
    request: Request, client: Any, single_sign_on_settings: SingleSignOnSettings
) -> tuple[IdentityClaims, str | None]:
    """Exchange the code and validate the ID token, or the failure that says why not."""
    error = request.query_params.get("error")
    if error is not None:
        description = request.query_params.get("error_description") or ""
        if error == "access_denied":
            raise SingleSignOnFailure("sso-cancelled", f"access_denied: {description}", audited=False)
        raise SingleSignOnFailure("sso-provider-refused", f"{error}: {description}")
    assert single_sign_on_settings.oidc_issuer_url is not None
    try:
        token = await client.authorize_access_token(
            request,
            leeway=_ID_TOKEN_LEEWAY_SECONDS,
            claims_options={
                # Authlib checks the nonce and the signature; the issuer and the
                # audience are required here, and the expiry is always checked.
                "iss": {"essential": True, "values": [single_sign_on_settings.oidc_issuer_url]},
                "aud": {"essential": True, "values": [single_sign_on_settings.oidc_client_id]},
                "exp": {"essential": True},
            },
        )
    except MismatchingStateError as exc:
        raise SingleSignOnFailure("sso-attempt-expired", f"state mismatch: {exc}") from exc
    except OAuthError as exc:
        raise SingleSignOnFailure(
            "sso-provider-refused", f"{exc.error}: {redact_text(str(exc.description or ''))}"
        ) from exc
    except JoseError as exc:
        raise SingleSignOnFailure(
            "sso-token-invalid", f"{type(exc).__name__}: {redact_text(str(exc))}"
        ) from exc
    except (httpx2.HTTPError, ssl.SSLError, OSError, ValueError) as exc:
        raise _provider_failure(exc) from exc
    userinfo = token.get("userinfo")
    if not isinstance(userinfo, dict) or "sub" not in userinfo:
        raise SingleSignOnFailure(
            "sso-token-invalid", "the identity provider answered without an ID token"
        )
    raw_id_token = token.get("id_token")
    return _claims_of(userinfo, single_sign_on_settings), (
        raw_id_token if isinstance(raw_id_token, str) else None
    )


def roles_from_groups(
    claims: IdentityClaims, single_sign_on_settings: SingleSignOnSettings
) -> frozenset[Role]:
    """The roles a single sign-on account holds, from its groups.

    The account holds the role of every role group it is a member of. With no role
    group set at all, it is an Operator, what every account without the administrator
    group always was. With any set, an account in none of them is a Viewer: never more
    than reading by default.
    """
    groups_by_role = {
        Role.ADMINISTRATOR: single_sign_on_settings.oidc_administrator_group,
        Role.OPERATOR: single_sign_on_settings.oidc_operator_group,
        Role.VIEWER: single_sign_on_settings.oidc_viewer_group,
    }
    held = frozenset(
        role for role, group in groups_by_role.items() if group is not None and group in claims.groups
    )
    if held:
        return held
    if (
        single_sign_on_settings.oidc_operator_group is None
        and single_sign_on_settings.oidc_viewer_group is None
    ):
        return frozenset({Role.OPERATOR})
    return frozenset({Role.VIEWER})


async def _set_roles(
    database_session: AsyncSession, user_id: uuid.UUID, roles: frozenset[Role]
) -> None:
    """Replace an account's roles with ``roles`` (the identity provider's, at sign-in)."""
    await database_session.execute(delete(UserRoleRow).where(UserRoleRow.user_id == user_id))
    for role in roles:
        database_session.add(UserRoleRow(user_id=user_id, role=role.value))


async def link_account(
    database_session: AsyncSession,
    claims: IdentityClaims,
    single_sign_on_settings: SingleSignOnSettings,
) -> UserRow:
    """The account the identity provider vouched for: linked, created, or refused.

    Linked by (issuer, subject) only, never by username or email. Every sign-in
    updates the email and sets the roles from the groups (``roles_from_groups``); a
    first sign-in creates the account. Commits.
    """
    allowed_group = single_sign_on_settings.oidc_allowed_group
    if allowed_group is not None and allowed_group not in claims.groups:
        raise SingleSignOnFailure(
            "sso-not-in-allowed-group",
            f"the groups claim does not contain the allowed group {allowed_group!r}",
            attempted_subject=claims.subject,
            attempted_username=claims.username or claims.email,
        )
    now = datetime.now(UTC)
    user_row = await database_session.scalar(
        select(UserRow).where(
            UserRow.oidc_issuer == claims.issuer, UserRow.oidc_subject == claims.subject
        )
    )
    if user_row is not None:
        if not user_row.is_active:
            raise SingleSignOnFailure(
                "sso-account-deactivated",
                f"the account {user_row.username} is deactivated",
                attempted_subject=claims.subject,
                attempted_username=user_row.username,
            )
        user_row.email = claims.email
        user_row.last_sign_in_at = now
        await _set_roles(
            database_session, user_row.user_id, roles_from_groups(claims, single_sign_on_settings)
        )
        await database_session.commit()
        return user_row
    username = claims.username or claims.email
    if username is None:
        raise SingleSignOnFailure(
            "sso-claim-missing",
            f"the ID token has neither {single_sign_on_settings.effective_username_claim!r} "
            "nor 'email'",
            attempted_subject=claims.subject,
        )
    username = username[:128]
    taken = await database_session.scalar(select(UserRow).where(UserRow.username == username))
    if taken is not None:
        raise SingleSignOnFailure(
            "sso-username-taken",
            f"the username {username!r} belongs to another account",
            attempted_subject=claims.subject,
            attempted_username=username,
        )
    user_row = UserRow(
        user_id=uuid.uuid4(),
        username=username,
        email=claims.email,
        password_hash=None,
        is_active=True,
        account_kind="person",
        created_at=now,
        oidc_issuer=claims.issuer,
        oidc_subject=claims.subject,
        last_sign_in_at=now,
    )
    database_session.add(user_row)
    try:
        await database_session.flush()
        await _set_roles(
            database_session, user_row.user_id, roles_from_groups(claims, single_sign_on_settings)
        )
        await database_session.commit()
    except IntegrityError as exc:
        # Two first sign-ins of the same person at once, or a username taken between
        # the check and the insert: the other request's account stands.
        await database_session.rollback()
        raise SingleSignOnFailure(
            "sso-username-taken",
            f"the username {username!r} or this identity was linked by another sign-in "
            f"at the same moment ({type(exc).__name__})",
            attempted_subject=claims.subject,
            attempted_username=username,
        ) from exc
    return user_row


@router.get("/callback")
async def finish_single_sign_on(
    request: Request,
    database_session: AsyncSession = Depends(get_session),
) -> RedirectResponse:
    """Where the identity provider sends the browser back: finish the sign-in.

    Answers with a redirect: into the control plane, signed in, or back to the login
    page with the reason's code (and the error report id when one was written).
    """
    route = CALLBACK_PATH
    try:
        single_sign_on_settings = await current_single_sign_on_settings(database_session)
        _require_ready(request, single_sign_on_settings)
        client = await _identity_provider(database_session, single_sign_on_settings)
        claims, id_token = await _validated_claims(request, client, single_sign_on_settings)
        user_row = await link_account(database_session, claims, single_sign_on_settings)
    except SingleSignOnFailure as failure:
        log_expected_exception(
            "Single sign-on was refused (%s): %s", failure.code, failure.detail
        )
        await _refuse(request, failure, route)
        return _login_redirect(failure.code)
    except Exception as exc:  # noqa: BLE001 -- converted to an error report and a redirect naming it
        logger.exception("Single sign-on failed because of a defect: %s", exc)
        return _login_redirect(
            "sso-internal-error", await _report_unexpected(request, "finish single sign-on", exc)
        )
    return_path = safe_return_path(request.session.get(RETURN_PATH_SESSION_KEY))
    start_session(request.session, str(user_row.user_id), user_row.password_changed_at)
    request.session[SIGN_IN_METHOD_SESSION_KEY] = "oidc"
    if id_token is not None:
        request.session[ID_TOKEN_SESSION_KEY] = id_token
    await record_audit(
        database_session,
        action="auth.login",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "GET",
                "route": route,
                "request_id": str(uuid.uuid4()),
                "sign_in_method": "oidc",
                "oidc_issuer": claims.issuer,
            },
        ),
        actor=UserActor(actor_user_id=user_row.user_id, actor_username=user_row.username),
        client_ip=_client_ip(request),
        outcome="succeeded",
    )
    await database_session.commit()
    return RedirectResponse(return_path or _SIGNED_IN_PATH, status_code=302)


async def end_session_url(
    database_session: AsyncSession,
    single_sign_on_settings: SingleSignOnSettings,
    id_token: str | None,
    post_logout_redirect_uri: str | None,
) -> str | None:
    """Where to send the browser to end its session at the identity provider too, or
    None when the identity provider offers no way to (Dex does not).

    OpenID Connect RP-Initiated Logout: the ``end_session_endpoint`` of the discovery
    document, with the ID token as ``id_token_hint`` and where to come back. Without
    it, with single sign-on the only login method, the next page load would sign the
    person straight back
    in, and sign-out would look broken. A failure to read the discovery document is
    logged with its reason and ends the session here only: sign-out must never fail.
    """
    try:
        client = await _identity_provider(database_session, single_sign_on_settings)
        metadata = await client.load_server_metadata()
    except (SingleSignOnFailure, httpx2.HTTPError, ssl.SSLError, OSError, ValueError) as exc:
        log_expected_exception(
            "Sign-out could not read the identity provider's sign-out address (%s): %s; "
            "the control plane session ended, the identity provider's did not",
            type(exc).__name__,
            exc,
        )
        return None
    endpoint = metadata.get("end_session_endpoint")
    if not isinstance(endpoint, str) or not endpoint:
        return None
    parameters: dict[str, str] = {"client_id": single_sign_on_settings.oidc_client_id or ""}
    if id_token is not None:
        parameters["id_token_hint"] = id_token
    if post_logout_redirect_uri is not None:
        parameters["post_logout_redirect_uri"] = post_logout_redirect_uri
    separator = "&" if "?" in endpoint else "?"
    return f"{endpoint}{separator}{urlencode(parameters)}"


def signed_out_uri_of(request: Request) -> str | None:
    """The control plane's signed-out page on the address the browser used: where the
    identity provider sends the browser back after its own sign-out."""
    callback = redirect_uri_of(request)
    if callback is None:
        return None
    return callback.removesuffix(CALLBACK_PATH) + "/signed-out"
