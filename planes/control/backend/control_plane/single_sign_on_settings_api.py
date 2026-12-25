"""The Configuration page's Sign-in card: read, change, and test the settings.

Reading needs single-sign-on-settings:read and changing or testing needs
single-sign-on-settings:write: privileged permissions, because these settings decide
who may sign in and the client secret is a credential. A control plane API key reaches
them only when its scopes name them (``control_plane.permissions.PRIVILEGED_PERMISSIONS``).
Provisioning may also use the deployment's environment variables
(``control_plane.single_sign_on_settings``).

The card renders what the answers say: which values are in effect and where each came
from, the redirect URI to register, what switching the login mode would stop, and why a
field or a login mode is not available. It decides none of it.
"""

import asyncio
import uuid
from typing import Annotated, Any

import httpx2
from fastapi import APIRouter, Body, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneApiKeyRow,
    ControlPlaneSecretRow,
    ControlPlaneSettingsRow,
    UserRow,
)
from control_plane.oidc import (
    GROUPS_SCOPE,
    https_requirement_failure,
    identity_provider_client,
    identity_provider_offers_groups_scope,
    redirect_uri_of,
)
from control_plane.outbound_http import certificate_failure_layout
from control_plane.redaction import redact_text
from control_plane.schemas import User
from control_plane.smoke_test_failures import operator_message
from control_plane.trusted_certificate_authorities import (
    OPERATOR_FOLDER,
    loaded_trusted_certificate_authorities,
    read_trusted_certificate_authorities_now,
    retired_settings_in_use,
)
from control_plane.single_sign_on_settings import (
    DEFAULT_DISPLAY_NAME,
    DEFAULT_SESSION_MAX_AGE_SECONDS,
    MAXIMUM_SESSION_MAX_AGE_SECONDS,
    MINIMUM_SESSION_MAX_AGE_SECONDS,
    DEFAULT_GROUPS_CLAIM,
    DEFAULT_USERNAME_CLAIM,
    LOGIN_METHODS,
    OIDC_CLIENT_SECRET_NAME,
    LoginMethod,
    SettingSource,
    SingleSignOnSettings,
    discovery_url_of,
    encrypt_oidc_client_secret,
    normalize_account_url,
    normalize_issuer_url,
    parse_login_methods,
    read_single_sign_on_settings_uncached,
    single_sign_on_settings_cache,
)

_STRICT = ConfigDict(extra="forbid", strict=True)
_SETTINGS_KEY = 1
_ROUTE_PREFIX = "/api/config/single-sign-on"
_WHERE_TO_FIX = "Configuration → Access → Sign-in"

router = APIRouter(prefix="/api/config/single-sign-on", tags=["config"])


class LoginMethodChoice(BaseModel):
    """One login method the card offers as a checkbox, and why its box cannot be
    changed right now (None when it can)."""

    model_config = _STRICT

    login_method: LoginMethod
    enabled: bool
    unavailable_reason: str | None


class SingleSignOnSettingsView(BaseModel):
    """The single sign-on settings in effect, as the card shows them."""

    model_config = _STRICT

    #: The login methods in effect, ``AUTH_FORCE_LOCAL_LOGIN`` applied.
    login_methods: list[LoginMethod]
    #: The login methods chosen before ``AUTH_FORCE_LOCAL_LOGIN`` is applied.
    configured_login_methods: list[LoginMethod]
    login_methods_source: SettingSource
    #: Where the identity provider settings come from; ``deployment`` makes the fields
    #: read-only.
    identity_provider_source: SettingSource
    #: The environment variable a deployment-managed value comes from, for the card's
    #: read-only explanation; None when the stored values are in effect.
    identity_provider_environment_variable: str | None
    oidc_issuer_url: str | None
    oidc_client_id: str | None
    oidc_client_secret_configured: bool
    oidc_display_name: str | None
    oidc_groups_claim: str | None
    oidc_username_claim: str | None
    oidc_allowed_group: str | None
    oidc_administrator_group: str | None
    oidc_operator_group: str | None
    oidc_viewer_group: str | None
    #: Where a person signed in with single sign-on manages their own account at the
    #: identity provider (the Account item in their user menu); None shows none.
    oidc_account_url: str | None
    default_display_name: str
    default_groups_claim: str
    default_username_claim: str
    #: The callback URL to register at the identity provider, built from the address
    #: this page reached the control plane on; None without a Host header.
    redirect_uri: str | None
    login_method_choices: list[LoginMethodChoice]
    force_local_login: bool
    allow_insecure_http: bool
    #: Why single sign-on cannot run over the address this page used, or None.
    https_unavailable_reason: str | None
    #: What stops working if single sign-on is switched off: the confirmation's facts.
    single_sign_on_account_count: int
    single_sign_on_control_plane_api_key_count: int
    #: How long a browser session lasts after its sign-in, and where that comes from.
    session_max_age_seconds: int
    session_max_age_source: SettingSource
    #: The value stored on the Configuration page; None means the default applies.
    stored_session_max_age_seconds: int | None
    default_session_max_age_seconds: int
    minimum_session_max_age_seconds: int
    maximum_session_max_age_seconds: int


class SingleSignOnSettingsUpdate(BaseModel):
    """The fields to change; a field the body omits keeps its value, ``null`` clears
    it, and ``oidc_client_secret`` is replaced only when it is given (it is never
    returned)."""

    model_config = _STRICT

    login_methods: list[LoginMethod] | None = Field(
        default=None,
        description="The ways a browser may sign in: local, oidc, or both; omit to keep.",
    )
    oidc_issuer_url: str | None = Field(
        default=None,
        max_length=2048,
        description=(
            "The identity provider's issuer URL, as its discovery document names it "
            "(for example https://10.0.4.20:8443/realms/acme). null removes it. Omit to "
            "keep."
        ),
    )
    oidc_client_id: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The client id registered for this control plane at the identity provider. "
            "null removes it. Omit to keep."
        ),
    )
    oidc_client_secret: str | None = Field(
        default=None,
        max_length=4096,
        description="The client secret; stored encrypted and never returned. Omit to keep.",
    )
    oidc_display_name: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "The identity provider's name on the sign-in page's button; null uses "
            "'single sign-on'. Omit to keep."
        ),
    )
    oidc_groups_claim: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "The ID token claim that lists the person's groups; null uses 'groups'. "
            "Omit to keep."
        ),
    )
    oidc_username_claim: str | None = Field(
        default=None,
        max_length=64,
        description=(
            "The ID token claim that becomes the account's username; null uses "
            "'preferred_username'. Omit to keep."
        ),
    )
    oidc_allowed_group: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The group a person must be in to sign in at all; null lets every person "
            "the identity provider signs in through. Omit to keep."
        ),
    )
    oidc_administrator_group: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The group whose members hold the Administrator role, set at every sign-in; "
            "null for none. Omit to keep."
        ),
    )
    oidc_operator_group: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The group whose members hold the Operator role, set at every sign-in; null "
            "for none. Omit to keep."
        ),
    )
    oidc_viewer_group: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The group whose members hold the Viewer role, set at every sign-in; null "
            "for none. Omit to keep."
        ),
    )
    oidc_account_url: str | None = Field(
        default=None,
        max_length=2048,
        description=(
            "Where a person signed in with single sign-on manages their own account at "
            "the identity provider (an absolute http(s) URL, such as Keycloak's account "
            "console); it shows as Account in their user menu. null removes it. Omit to "
            "keep."
        ),
    )
    session_max_age_seconds: int | None = Field(
        default=None,
        description=(
            "How long a browser session lasts after its sign-in, in seconds, from 300 "
            "(5 minutes) to 2592000 (30 days); null resets it to the default of 24 "
            "hours. Omit to keep."
        ),
    )
    #: Removing ``oidc`` stops every single sign-on account; the card sends true
    #: once the operator confirmed the counts it showed.
    confirm_single_sign_on_accounts_stop: bool = Field(
        default=False,
        description=(
            "true to confirm that removing oidc from login_methods stops every single "
            "sign-on account from signing in; without it such a change is refused and "
            "the refusal says how many accounts it would stop."
        ),
    )


class SingleSignOnConnectionTestRequest(BaseModel):
    """Identity provider settings to test instead of the stored ones. Nothing is
    saved: a field the body omits is tested with its stored value, and ``null`` tests
    it as empty. An empty body tests the stored settings. There is no client secret:
    the test reads only what the identity provider publishes, so it cannot check one."""

    model_config = _STRICT

    oidc_issuer_url: str | None = Field(
        default=None,
        max_length=2048,
        description="The issuer URL to test; omit to test the stored one.",
    )
    oidc_client_id: str | None = Field(
        default=None,
        max_length=255,
        description="The client id to test; omit to test the stored one.",
    )
    oidc_groups_claim: str | None = Field(
        default=None, max_length=64, description="Read only for the warning about groups that may not arrive; omit to use the stored one."
    )
    oidc_allowed_group: str | None = Field(
        default=None, max_length=255, description="Read only for the warning about groups that may not arrive; omit to use the stored one."
    )
    oidc_administrator_group: str | None = Field(
        default=None, max_length=255, description="Read only for the warning about groups that may not arrive; omit to use the stored one."
    )
    oidc_operator_group: str | None = Field(
        default=None, max_length=255, description="Read only for the warning about groups that may not arrive; omit to use the stored one."
    )
    oidc_viewer_group: str | None = Field(
        default=None, max_length=255, description="Read only for the warning about groups that may not arrive; omit to use the stored one."
    )


class ConnectionTestResult(BaseModel):
    """What the connection test found, in operator terms."""

    model_config = _STRICT

    succeeded: bool
    #: Every check and its verdict, in order.
    checks: list[str]
    #: What to do next when it failed; None when it succeeded.
    next_step: str | None


_IDENTITY_PROVIDER_FIELDS = (
    "oidc_issuer_url",
    "oidc_client_id",
    "oidc_display_name",
    "oidc_groups_claim",
    "oidc_username_claim",
    "oidc_allowed_group",
    "oidc_administrator_group",
    "oidc_operator_group",
    "oidc_viewer_group",
)


def _trigger(method: str, route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": method, "route": route, "request_id": str(uuid.uuid4())},
    )


async def _single_sign_on_account_counts(database_session: AsyncSession) -> tuple[int, int]:
    accounts = int(
        await database_session.scalar(
            select(func.count())
            .select_from(UserRow)
            .where(UserRow.oidc_issuer.is_not(None), UserRow.is_active.is_(True))
        )
        or 0
    )
    keys = int(
        await database_session.scalar(
            select(func.count())
            .select_from(ControlPlaneApiKeyRow)
            .join(UserRow, UserRow.user_id == ControlPlaneApiKeyRow.user_id)
            .where(
                UserRow.oidc_issuer.is_not(None),
                UserRow.is_active.is_(True),
                ControlPlaneApiKeyRow.revoked_at.is_(None),
            )
        )
        or 0
    )
    return accounts, keys


def _single_sign_on_unavailable_reason(
    request: Request, single_sign_on_settings: SingleSignOnSettings
) -> str | None:
    """Why ``oidc`` cannot be a login method now; None when it can. The connection
    test runs when the command is sent, not here: this answers what is known without
    calling the identity provider."""
    if not single_sign_on_settings.identity_provider_complete:
        return (
            "Single sign-on is not completely set up: enter the issuer URL, the client ID "
            "and the client secret first."
        )
    https_failure = https_requirement_failure(request, single_sign_on_settings)
    if https_failure is not None:
        return (
            "Single sign-on needs the control plane to be reached over HTTPS "
            f"({https_failure}). Put HTTPS in front of the control plane, then switch "
            "single sign-on on."
        )
    return None


_SINGLE_SIGN_ON_ONLY_NEEDS_ADMINISTRATOR_GROUP = (
    "With single sign-on as the only login method, nobody can sign in with a password, "
    "so the administrator group is the only way anyone becomes an administrator. Enter "
    "it first."
)


def _deployment_login_methods_reason() -> str:
    return (
        "The login methods are set by the deployment "
        f"(LOGIN_METHODS={settings.login_methods}). Change them in the deployment "
        "configuration and restart the control plane."
    )


def _login_method_choices(
    request: Request, single_sign_on_settings: SingleSignOnSettings
) -> list[LoginMethodChoice]:
    configured = single_sign_on_settings.configured_login_methods
    choices: list[LoginMethodChoice] = []
    for login_method in LOGIN_METHODS:
        enabled = login_method in configured
        reason: str | None
        # Only facts that do not depend on the other box disable one: the rules about
        # the two together (at least one stays on; single sign-on alone needs an
        # administrator group) are checked when the settings are saved, with the reason.
        if single_sign_on_settings.login_methods_source == "deployment":
            reason = _deployment_login_methods_reason()
        elif login_method == "oidc" and not enabled:
            reason = _single_sign_on_unavailable_reason(request, single_sign_on_settings)
        else:
            reason = None
        choices.append(
            LoginMethodChoice(
                login_method=login_method, enabled=enabled, unavailable_reason=reason
            )
        )
    return choices


async def _view(
    request: Request, database_session: AsyncSession
) -> SingleSignOnSettingsView:
    single_sign_on_settings = await read_single_sign_on_settings_uncached(database_session)
    accounts, keys = await _single_sign_on_account_counts(database_session)
    return SingleSignOnSettingsView(
        login_methods=single_sign_on_settings.login_methods,
        configured_login_methods=single_sign_on_settings.configured_login_methods,
        login_methods_source=single_sign_on_settings.login_methods_source,
        identity_provider_source=single_sign_on_settings.identity_provider_source,
        identity_provider_environment_variable=(
            "OIDC_ISSUER_URL"
            if single_sign_on_settings.identity_provider_source == "deployment"
            else None
        ),
        oidc_issuer_url=single_sign_on_settings.oidc_issuer_url,
        oidc_client_id=single_sign_on_settings.oidc_client_id,
        oidc_client_secret_configured=single_sign_on_settings.oidc_client_secret_configured,
        oidc_display_name=single_sign_on_settings.oidc_display_name,
        oidc_groups_claim=single_sign_on_settings.oidc_groups_claim,
        oidc_username_claim=single_sign_on_settings.oidc_username_claim,
        oidc_allowed_group=single_sign_on_settings.oidc_allowed_group,
        oidc_administrator_group=single_sign_on_settings.oidc_administrator_group,
        oidc_operator_group=single_sign_on_settings.oidc_operator_group,
        oidc_viewer_group=single_sign_on_settings.oidc_viewer_group,
        oidc_account_url=single_sign_on_settings.oidc_account_url,
        default_display_name=DEFAULT_DISPLAY_NAME,
        default_groups_claim=DEFAULT_GROUPS_CLAIM,
        default_username_claim=DEFAULT_USERNAME_CLAIM,
        redirect_uri=redirect_uri_of(request),
        login_method_choices=_login_method_choices(request, single_sign_on_settings),
        force_local_login=single_sign_on_settings.force_local_login,
        allow_insecure_http=single_sign_on_settings.allow_insecure_http,
        https_unavailable_reason=https_requirement_failure(request, single_sign_on_settings),
        single_sign_on_account_count=accounts,
        single_sign_on_control_plane_api_key_count=keys,
        session_max_age_seconds=single_sign_on_settings.session_max_age_seconds,
        session_max_age_source=single_sign_on_settings.session_max_age_source,
        stored_session_max_age_seconds=single_sign_on_settings.stored_session_max_age_seconds,
        default_session_max_age_seconds=DEFAULT_SESSION_MAX_AGE_SECONDS,
        minimum_session_max_age_seconds=MINIMUM_SESSION_MAX_AGE_SECONDS,
        maximum_session_max_age_seconds=MAXIMUM_SESSION_MAX_AGE_SECONDS,
    )


def _refused(detail: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_409_CONFLICT, detail=detail)


def _invalid(detail: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=detail)


def _normalized_text(value: Any) -> str | None:
    if value is None:
        return None
    stripped = str(value).strip()
    return stripped or None


def _refuse_deployment_identity_provider(current: SingleSignOnSettings) -> None:
    if current.identity_provider_source == "deployment":
        raise _refused(
            "The identity provider settings are set by the deployment (OIDC_ISSUER_URL and "
            "the other OIDC_* variables), so they cannot be changed here. Change them in "
            "the deployment configuration and restart the control plane."
        )


def _proposed_identity_provider(
    current: SingleSignOnSettings, named: dict[str, Any], new_secret: str | None
) -> tuple[dict[str, str | None], SingleSignOnSettings]:
    """The named identity provider fields, validated and normalized, and the settings
    they make together with the stored ones. Save writes the values; the connection
    test tests the settings. Raises the refusal that says why a value is wrong."""
    values: dict[str, str | None] = {
        field: _normalized_text(named[field]) for field in _IDENTITY_PROVIDER_FIELDS if field in named
    }
    if "oidc_account_url" in named:
        account_url = _normalized_text(named["oidc_account_url"])
        if account_url is not None:
            try:
                account_url = normalize_account_url(account_url, label="The account management URL")
            except ValueError as exc:
                raise _invalid(
                    f"{exc}. Enter the address where people manage their account at the "
                    "identity provider."
                ) from exc
        values["oidc_account_url"] = account_url
    if values.get("oidc_issuer_url") is not None:
        try:
            values["oidc_issuer_url"] = normalize_issuer_url(
                values["oidc_issuer_url"] or "", label="The issuer URL"
            )
        except ValueError as exc:
            raise _invalid(f"{exc}. Enter it as the identity provider states its issuer.") from exc
    proposed = current.model_copy(
        update={
            **values,
            "oidc_client_secret_configured": (
                current.oidc_client_secret_configured or new_secret is not None
            ),
        }
    )
    return values, proposed


def _joined(items: list[str]) -> str:
    """'a', 'a and b', 'a, b and c'."""
    return items[0] if len(items) == 1 else f"{', '.join(items[:-1])} and {items[-1]}"


def _groups_scope_checks(
    metadata: dict[str, Any], single_sign_on_settings: SingleSignOnSettings
) -> list[str]:
    """What sign-in does about the groups scope with this identity provider, and a
    warning when the groups the settings rely on may never arrive."""
    offers_groups = identity_provider_offers_groups_scope(metadata)
    if offers_groups is None:
        return [
            "The identity provider does not list the scopes it supports, so sign-in asks "
            f"for the '{GROUPS_SCOPE}' scope."
        ]
    if offers_groups:
        return [f"The identity provider offers the '{GROUPS_SCOPE}' scope; sign-in asks for it."]
    checks = [
        f"The identity provider does not offer the '{GROUPS_SCOPE}' scope, so sign-in "
        "does not ask for it."
    ]
    groups_in_use = [
        label
        for label, group in (
            ("the administrator group", single_sign_on_settings.oidc_administrator_group),
            ("the operator group", single_sign_on_settings.oidc_operator_group),
            ("the viewer group", single_sign_on_settings.oidc_viewer_group),
            ("the allowed group", single_sign_on_settings.oidc_allowed_group),
        )
        if group is not None
    ]
    if groups_in_use:
        checks.append(
            f"Warning: {_joined(groups_in_use)} {'is' if len(groups_in_use) == 1 else 'are'} "
            "set, but this test cannot see whether "
            f"the identity provider puts the '{single_sign_on_settings.effective_groups_claim}' "
            "claim into the ID token without that scope. Configure it at the identity "
            "provider (for Keycloak, a Group Membership mapper on the client), or create a "
            f"'{GROUPS_SCOPE}' scope there. Without the claim, every member of a role group "
            "signs in as a viewer, and nobody passes the allowed group."
        )
    return checks


def _trusted_certificate_authority_checks() -> list[str]:
    """The certificate authorities this control plane loaded at start, and whether the
    folder differs from that loaded set now: the restart that applies the change is
    the next step, because a change never applies without one (decision C6).
    Blocking file I/O."""
    loaded = loaded_trusted_certificate_authorities()
    now = read_trusted_certificate_authorities_now()
    lines: list[str] = []
    if loaded.trusted_files:
        lines.append(
            "Your own certificate authorities trusted in addition to the system's: "
            + ", ".join(f"{OPERATOR_FOLDER}{name}" for name in loaded.trusted_files)
            + "."
        )
    if not now.same_folder(loaded):
        lines.append(
            operator_message(
                f"The folder {OPERATOR_FOLDER} differs from what the control plane "
                "loaded at start.",
                ["files were added, removed or replaced since the control plane "
                 "loaded the folder"],
                [
                    "Run sudo onprem-ai-ctl restart, so the control plane trusts "
                    "the files the folder holds now"
                ],
            )
        )
    lines.extend(problem.reason for problem in loaded.problems)
    lines.extend(retired_settings_in_use())
    return lines


async def _connection_test(
    single_sign_on_settings: SingleSignOnSettings,
) -> ConnectionTestResult:
    """Fetch the discovery document and the signing keys, check the issuer the
    identity provider states is the configured one, and say what sign-in asks for.

    It reads only what the identity provider publishes, so it needs no client secret
    and cannot check one; it says so."""
    checks: list[str] = []
    issuer_url = single_sign_on_settings.oidc_issuer_url
    if issuer_url is None or single_sign_on_settings.oidc_client_id is None:
        return ConnectionTestResult(
            succeeded=False,
            checks=["The issuer URL or the client ID is not set."],
            next_step=f"Enter the issuer URL and the client ID under {_WHERE_TO_FIX}.",
        )
    # The operator's own certificate authorities, as this attempt trusts them: named
    # first, so a certificate failure below reads next to what was trusted.
    checks.extend(await asyncio.to_thread(_trusted_certificate_authority_checks))
    client = await identity_provider_client.published_metadata_client(
        issuer_url, single_sign_on_settings.oidc_client_id
    )
    discovery_url = discovery_url_of(issuer_url)
    # Always read afresh: a connection test must see the identity provider as it is now.
    client.server_metadata.clear()
    try:
        metadata = await client.load_server_metadata()
    except httpx2.HTTPStatusError as exc:
        return ConnectionTestResult(
            succeeded=False,
            checks=[
                *checks,
                f"Fetching {discovery_url} answered HTTP {exc.response.status_code}: "
                f"{redact_text(exc.response.text[:300])}"
            ],
            next_step=(
                "Check the issuer URL: it is the address the identity provider names as "
                "its issuer, without /.well-known/openid-configuration."
            ),
        )
    except (httpx2.HTTPError, OSError, ValueError) as exc:
        # A certificate this control plane does not trust is the one connection
        # failure whose next step the operator can act on (issue #350, decision
        # C7): the next step is the layout of that failure, where the fallback
        # below names only where to look. The check above keeps the reason, with
        # the original exception detail.
        certificate_failure = certificate_failure_layout(exc, "The identity provider")
        if certificate_failure is not None:
            next_step = operator_message(
                certificate_failure.what,
                certificate_failure.cause,
                certificate_failure.fix,
            )
        else:
            next_step = operator_message(
                "The control plane could not reach the identity provider.",
                [
                    "the connection failed",
                    "the identity provider's certificate may come from your own "
                    "certificate authority",
                ],
                [
                    "Check that the issuer URL is right and reachable from the "
                    "control plane",
                    f"Copy that authority's PEM file into {OPERATOR_FOLDER} "
                    "on the control plane's machine",
                    "Run sudo onprem-ai-ctl restart, so the control plane trusts "
                    "the file from its next start",
                ],
            )
        return ConnectionTestResult(
            succeeded=False,
            checks=[
                *checks,
                f"Fetching {discovery_url} failed ({type(exc).__name__}): "
                f"{redact_text(str(exc))}"
            ],
            next_step=next_step,
        )
    checks.append(f"Fetched the discovery document from {discovery_url}.")
    stated_issuer = metadata.get("issuer")
    if stated_issuer != issuer_url:
        return ConnectionTestResult(
            succeeded=False,
            checks=[
                *checks,
                f"The identity provider states its issuer as {stated_issuer!r}, not "
                f"{issuer_url!r}.",
            ],
            next_step=(
                f"Enter the issuer URL exactly as the identity provider states it: "
                f"{stated_issuer}."
            ),
        )
    checks.append("The issuer the identity provider states matches the configured one.")
    missing = [
        name
        for name in ("authorization_endpoint", "token_endpoint", "jwks_uri")
        if not metadata.get(name)
    ]
    if missing:
        return ConnectionTestResult(
            succeeded=False,
            checks=[*checks, "The discovery document lacks " + ", ".join(missing) + "."],
            next_step="The identity provider is not a complete OpenID Connect provider.",
        )
    try:
        key_set = await client.fetch_jwk_set(force=True)
    except (httpx2.HTTPError, OSError, ValueError, RuntimeError) as exc:
        # The same certificate layout as the discovery fetch above (issue #350,
        # decision C7): the signing keys come from the identity provider too, and
        # the check above keeps the reason, with the original exception detail.
        certificate_failure = certificate_failure_layout(exc, "The identity provider")
        return ConnectionTestResult(
            succeeded=False,
            checks=[
                *checks,
                f"Fetching the signing keys from {metadata['jwks_uri']} failed "
                f"({type(exc).__name__}): {redact_text(str(exc))}",
            ],
            next_step=(
                operator_message(
                    certificate_failure.what,
                    certificate_failure.cause,
                    certificate_failure.fix,
                )
                if certificate_failure is not None
                else "Check that the signing key address is reachable from the control plane."
            ),
        )
    key_count = len(key_set.get("keys", [])) if isinstance(key_set, dict) else 0
    if key_count == 0:
        return ConnectionTestResult(
            succeeded=False,
            checks=[*checks, "The identity provider publishes no signing keys."],
            next_step="The identity provider must publish at least one signing key.",
        )
    checks.append(f"Fetched {key_count} signing key{'s' if key_count != 1 else ''}.")
    checks.extend(_groups_scope_checks(metadata, single_sign_on_settings))
    checks.append(
        "The client secret is checked at the first real sign-in; this test cannot check it."
    )
    return ConnectionTestResult(succeeded=True, checks=checks, next_step=None)


@router.get("", **admin_ui(shared_with_agents()))
async def get_single_sign_on_settings(
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SINGLE_SIGN_ON_SETTINGS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> SingleSignOnSettingsView:
    """The single sign-on settings in effect, where each comes from, the redirect URI
    to register at the identity provider, and which login modes can be chosen now.
    The client secret is never returned; ``oidc_client_secret_configured`` says
    whether one is set. Administrators in a signed-in browser session only."""
    return await _view(request, database_session)


@router.put("", **admin_ui(audited("settings.single-sign-on.update")))
async def update_single_sign_on_settings(
    body: SingleSignOnSettingsUpdate,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.SINGLE_SIGN_ON_SETTINGS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> SingleSignOnSettingsView:
    """Change the fields the request names and keep the others.

    Adding ``oidc`` to the login methods runs the connection test first and is refused
    with its result when it fails. Single sign-on as the only login method needs an
    administrator group. Removing ``oidc`` needs
    ``confirm_single_sign_on_accounts_stop``, because every single sign-on account and
    its control plane API keys stop working until it is switched on again. Settings the
    deployment manages are refused with where to change them.
    """
    named = body.model_dump(exclude_unset=True)
    confirmed = bool(named.pop("confirm_single_sign_on_accounts_stop", False))
    new_secret = _normalized_text(named.pop("oidc_client_secret", None))
    current = await read_single_sign_on_settings_uncached(database_session)
    changed_fields = [field for field in _IDENTITY_PROVIDER_FIELDS if field in named]
    identity_provider_changes = bool(changed_fields) or new_secret is not None
    # The account address changes nothing about signing in, so it needs no connection
    # test; it comes from the deployment together with the identity provider settings.
    account_url_change = "oidc_account_url" in named
    if identity_provider_changes or account_url_change:
        _refuse_deployment_identity_provider(current)
    if "session_max_age_seconds" in named:
        if current.session_max_age_source == "deployment":
            raise _refused(
                "The session length is set by the deployment "
                f"(SESSION_MAX_AGE={settings.session_max_age}). Change it in the deployment "
                "configuration and restart the control plane."
            )
        session_max_age = named["session_max_age_seconds"]
        if session_max_age is not None and not (
            MINIMUM_SESSION_MAX_AGE_SECONDS <= session_max_age <= MAXIMUM_SESSION_MAX_AGE_SECONDS
        ):
            raise _invalid(
                "The session length must be between 5 minutes and 30 days "
                f"({MINIMUM_SESSION_MAX_AGE_SECONDS} to {MAXIMUM_SESSION_MAX_AGE_SECONDS} "
                f"seconds), not {session_max_age} seconds."
            )
    if "login_methods" in named and current.login_methods_source == "deployment":
        raise _refused(
            f"The login methods were not changed. {_deployment_login_methods_reason()}"
        )
    target_login_methods: list[LoginMethod] = current.configured_login_methods
    if "login_methods" in named:
        try:
            target_login_methods = parse_login_methods(
                list(named["login_methods"] or []), label="The login methods"
            )
        except ValueError as exc:
            raise _invalid(f"{exc}.") from exc

    # Validate and normalize before anything is written.
    values, proposed = _proposed_identity_provider(current, named, new_secret)
    # Nothing below until the write needs the database, and the connection test calls
    # the identity provider: no transaction stays open across it.
    await database_session.rollback()

    single_sign_on_before = "oidc" in current.configured_login_methods
    single_sign_on_after = "oidc" in target_login_methods
    if single_sign_on_after and ("login_methods" in named or identity_provider_changes):
        unavailable_reason = _single_sign_on_unavailable_reason(request, proposed)
        if unavailable_reason is None and target_login_methods == ["oidc"] and (
            proposed.oidc_administrator_group is None
        ):
            unavailable_reason = _SINGLE_SIGN_ON_ONLY_NEEDS_ADMINISTRATOR_GROUP
        if unavailable_reason is not None:
            raise _refused(f"The single sign-on settings were not saved. {unavailable_reason}")
        # Switched on, or its identity provider changed while on: the settings must
        # work before they apply, or every single sign-on account is locked out.
        if not single_sign_on_before or identity_provider_changes:
            result = await _connection_test(proposed)
            if not result.succeeded:
                raise _refused(
                    "The single sign-on settings were not saved, because the connection "
                    f"test failed: {' '.join(result.checks)} {result.next_step or ''}".strip()
                )
    if single_sign_on_before and not single_sign_on_after and not confirmed:
        accounts, keys = await _single_sign_on_account_counts(database_session)
        await database_session.rollback()
        raise _refused(
            f"Switching single sign-on off stops {accounts} single sign-on "
            f"account{'s' if accounts != 1 else ''} and their {keys} control plane API "
            f"key{'s' if keys != 1 else ''} until it is switched on again. Confirm to "
            "switch it off."
        )

    encrypted_secret = (
        await encrypt_oidc_client_secret(new_secret) if new_secret is not None else None
    )
    row = await database_session.get(ControlPlaneSettingsRow, _SETTINGS_KEY)
    if row is None:
        row = ControlPlaneSettingsRow(
            singleton_key=_SETTINGS_KEY,
            timezone="UTC",
            api_gateway_public_base_url=None,
            api_gateway_lan_base_url=None,
            api_gateway_lan_base_url_mode="automatic",
        )
        database_session.add(row)
    for field, value in values.items():
        setattr(row, field, value)
    row.login_methods = list(target_login_methods)
    if "session_max_age_seconds" in named:
        row.session_max_age_seconds = named["session_max_age_seconds"]
    if encrypted_secret is not None:
        secret_row = await database_session.get(
            ControlPlaneSecretRow, OIDC_CLIENT_SECRET_NAME
        )
        if secret_row is None:
            database_session.add(
                ControlPlaneSecretRow(
                    secret_name=OIDC_CLIENT_SECRET_NAME, encrypted_value=encrypted_secret
                )
            )
        else:
            secret_row.encrypted_value = encrypted_secret
    audited_parameters: dict[str, Any] = dict(named)
    audited_parameters["oidc_client_secret_replaced"] = new_secret is not None
    await record_audit(
        database_session,
        action="settings.single-sign-on.update",
        trigger=_trigger("PUT", _ROUTE_PREFIX),
        actor=UserActor.of(user),
        parameters=audited_parameters,
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Could not store the single sign-on settings: the control plane failed "
                "while writing its records. An error report has been generated; contact "
                "support with the error report id in this response."
            ),
        ) from exc
    single_sign_on_settings_cache.clear()
    return await _view(request, database_session)


@router.post("/test-connection", **admin_ui())
async def test_single_sign_on_connection(
    _request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.SINGLE_SIGN_ON_SETTINGS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
    body: Annotated[
        SingleSignOnConnectionTestRequest | None,
        Body(
            description=(
                "Identity provider settings to test instead of the stored ones, saved "
                "nowhere; omit the body, or send {}, to test the stored settings."
            )
        ),
    ] = None,
) -> ConnectionTestResult:
    """Check identity provider settings without signing anyone in and without saving
    anything: fetch the discovery document and the signing keys, compare the issuer
    the identity provider states with the tested one, and say whether sign-in asks for
    the groups scope. The body's fields are tested instead of the stored ones; without
    a body, or with ``{}``, the stored settings are tested. Settings the deployment manages cannot be
    replaced by the body."""
    named = body.model_dump(exclude_unset=True) if body is not None else {}
    current = await read_single_sign_on_settings_uncached(database_session)
    if named:
        _refuse_deployment_identity_provider(current)
    _values, tested = _proposed_identity_provider(current, named, None)
    # No transaction stays open while the identity provider is called.
    await database_session.rollback()
    return await _connection_test(tested)
