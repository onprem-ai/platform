"""The single sign-on settings in effect: stored, or managed by the deployment.

Two sources, never mixed within one block (docs/architecture/authentication.md):

- **The identity provider block** (issuer, client id, client secret, display name,
  groups claim, username claim, allowed group, admin group) comes from the
  ``OIDC_*`` environment variables when ``OIDC_ISSUER_URL`` is set, and from the
  settings row (plus the encrypted ``oidc_client_secret`` of ``control_plane_secrets``)
  otherwise.
- **The login methods** come from ``LOGIN_METHODS`` when it is set, and from the
  settings row otherwise.

``AUTH_FORCE_LOCAL_LOGIN`` is applied on top: it adds ``local`` to the login methods,
so every local account can sign in with its password again, and leaves single sign-on
as it is. ``OIDC_ALLOW_INSECURE_HTTP`` is environment-only. The identity provider's
private certificate authority is a file in the trusted-certificate-authorities folder
(``control_plane.trusted_certificate_authorities``), not a setting.

Every control-plane backend instance reads the effective settings through a
per-process cache that expires after five seconds, so a change made on one instance
reaches every other within five seconds with nothing new on the notification bus.
A command that changes them clears this process's cache at once.
"""

import asyncio
import logging
import time
from pathlib import Path
from typing import Literal
from urllib.parse import urlsplit

from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.trusted_certificate_authorities import retired_settings_in_use
from control_plane.config import Settings, read_required_secret, settings
from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.models import ControlPlaneSecretRow, ControlPlaneSettingsRow

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

#: One way a browser may sign in. ``local``: a password stored in the control plane.
#: ``oidc``: single sign-on through the identity provider. The login methods are a
#: list of these, at least one. With ``oidc`` alone, nobody sees the control plane's
#: own sign-in form, browsers go straight to the identity provider, and the way back
#: in is the recovery command on the machine (``control_plane.recovery``).
LoginMethod = Literal["local", "oidc"]
LOGIN_METHODS: tuple[LoginMethod, ...] = ("local", "oidc")


def parse_login_methods(values: list[str], *, label: str) -> list[LoginMethod]:
    """The login methods in their one order (``local`` first), or ``ValueError``
    naming what is wrong: empty, an unknown method, or one named twice."""
    cleaned = [value.strip() for value in values if value.strip()]
    if not cleaned:
        raise ValueError(f"{label} names no login method; name local, oidc, or both")
    unknown = sorted({value for value in cleaned if value not in LOGIN_METHODS})
    if unknown:
        raise ValueError(
            f"{label} names {', '.join(unknown)}, which is not a login method; the login "
            "methods are local and oidc"
        )
    if len(set(cleaned)) != len(cleaned):
        raise ValueError(f"{label} names a login method twice")
    return [method for method in LOGIN_METHODS if method in cleaned]

#: Where a value in effect came from.
SettingSource = Literal["stored", "deployment"]

DEFAULT_GROUPS_CLAIM = "groups"
DEFAULT_USERNAME_CLAIM = "preferred_username"
DEFAULT_DISPLAY_NAME = "single sign-on"

#: The ``control_plane_secrets`` name of the stored client secret.
OIDC_CLIENT_SECRET_NAME = "oidc_client_secret"
#: Keeps this ciphertext apart from every other one under the config encryption key.
_OIDC_CLIENT_SECRET_ASSOCIATED_DATA = b"onprem-ai:control-plane:oidc-client-secret:v1"

_SETTINGS_KEY = 1
_CACHE_SECONDS = 5.0

#: How long a browser session lasts after its sign-in when nothing else is set.
DEFAULT_SESSION_MAX_AGE_SECONDS = 24 * 60 * 60
#: The shortest and longest session length allowed; also the database's check.
MINIMUM_SESSION_MAX_AGE_SECONDS = 5 * 60
MAXIMUM_SESSION_MAX_AGE_SECONDS = 30 * 24 * 60 * 60


class SingleSignOnSettings(BaseModel):
    """The sign-in settings in effect on this control-plane backend instance: the login
    methods, the identity provider, and the browser session's length."""

    model_config = _STRICT

    #: The login methods the operator or the deployment chose, before the recovery
    #: override is applied.
    configured_login_methods: list[LoginMethod]
    #: The login methods in effect: ``configured_login_methods``, with ``local`` added
    #: when ``AUTH_FORCE_LOCAL_LOGIN`` is set.
    login_methods: list[LoginMethod]
    login_methods_source: SettingSource
    identity_provider_source: SettingSource
    oidc_issuer_url: str | None
    oidc_client_id: str | None
    #: True when a client secret is available; the secret itself is read only by the
    #: sign-in flow, through ``read_oidc_client_secret``.
    oidc_client_secret_configured: bool
    oidc_display_name: str | None
    oidc_groups_claim: str | None
    oidc_username_claim: str | None
    oidc_allowed_group: str | None
    oidc_administrator_group: str | None
    oidc_operator_group: str | None
    oidc_viewer_group: str | None
    #: Where a person signed in with single sign-on manages their own account at the
    #: identity provider; None shows no Account item.
    oidc_account_url: str | None
    force_local_login: bool
    allow_insecure_http: bool
    #: How long a browser session lasts after its sign-in, in seconds.
    session_max_age_seconds: int
    session_max_age_source: SettingSource
    #: The value stored on the Configuration page; None means the default applies.
    stored_session_max_age_seconds: int | None

    @property
    def identity_provider_complete(self) -> bool:
        return (
            self.oidc_issuer_url is not None
            and self.oidc_client_id is not None
            and self.oidc_client_secret_configured
        )

    @property
    def single_sign_on_enabled(self) -> bool:
        """Whether single sign-on accounts may act at all: ``oidc`` is a login method."""
        return "oidc" in self.login_methods

    @property
    def password_sign_in_enabled(self) -> bool:
        return "local" in self.login_methods

    @property
    def effective_display_name(self) -> str:
        return self.oidc_display_name or DEFAULT_DISPLAY_NAME

    @property
    def effective_groups_claim(self) -> str:
        return self.oidc_groups_claim or DEFAULT_GROUPS_CLAIM

    @property
    def effective_username_claim(self) -> str:
        return self.oidc_username_claim or DEFAULT_USERNAME_CLAIM


class SingleSignOnConfigurationError(RuntimeError):
    """The deployment's single sign-on variables cannot be used; the message says why."""


def normalize_issuer_url(value: str, *, label: str) -> str:
    """The issuer URL exactly as the identity provider states it: absolute HTTP(S),
    no credentials, query or fragment, and surrounding whitespace removed -- nothing
    else. Issuers are compared as exact strings (OpenID Connect Discovery, section
    4.3), and some identity providers state theirs with a trailing slash (Authentik)
    and some without (Keycloak), so a slash is never added or removed here."""
    stripped = value.strip()
    try:
        parsed = urlsplit(stripped)
        port = parsed.port
    except ValueError as exc:
        raise ValueError(f"{label} is malformed: {exc}") from exc
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        raise ValueError(f"{label} must be an absolute http:// or https:// URL, got {stripped!r}")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError(f"{label} must not contain credentials")
    if port is not None and not 1 <= port <= 65535:
        raise ValueError(f"{label} has an invalid port")
    if parsed.query or parsed.fragment:
        raise ValueError(f"{label} must not contain a query or a fragment")
    return stripped


def normalize_account_url(value: str, *, label: str) -> str:
    """An account management address: absolute HTTP(S), no credentials, surrounding
    whitespace removed. A query or fragment is allowed (some identity providers address
    their account console with one)."""
    stripped = value.strip()
    try:
        parsed = urlsplit(stripped)
        port = parsed.port
    except ValueError as exc:
        raise ValueError(f"{label} is malformed: {exc}") from exc
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        raise ValueError(f"{label} must be an absolute http:// or https:// URL, got {stripped!r}")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError(f"{label} must not contain credentials")
    if port is not None and not 1 <= port <= 65535:
        raise ValueError(f"{label} has an invalid port")
    return stripped


def discovery_url_of(issuer_url: str) -> str:
    """The discovery document's address: the issuer with any trailing slash removed,
    then ``/.well-known/openid-configuration`` (OpenID Connect Discovery, section 4)."""
    return f"{issuer_url.rstrip('/')}/.well-known/openid-configuration"


def _deployment_manages_identity_provider(control_plane_settings: Settings) -> bool:
    return control_plane_settings.oidc_issuer_url is not None


def verify_deployment_single_sign_on_settings(control_plane_settings: Settings) -> None:
    """Raise with every reason the deployment's single sign-on variables cannot be used.

    Called once at startup, like the required secrets: a deployment that sets
    ``OIDC_ISSUER_URL`` without a client id, names a secret file that cannot be read,
    or sets ``LOGIN_METHODS`` wrong does not start, and says why. Reading the files
    is the only way to know they are usable; no value reaches the message.
    """
    failures: list[str] = []
    login_methods: list[LoginMethod] | None = None
    if control_plane_settings.login_methods is not None:
        try:
            login_methods = parse_login_methods(
                control_plane_settings.login_methods.split(","), label="LOGIN_METHODS"
            )
        except ValueError as exc:
            failures.append(f"{exc}.")
    if (
        login_methods == ["oidc"]
        and _deployment_manages_identity_provider(control_plane_settings)
        and control_plane_settings.oidc_administrator_group is None
    ):
        failures.append(
            "LOGIN_METHODS is oidc but OIDC_ADMINISTRATOR_GROUP is not set: with no password "
            "sign-in, the administrator group is the only way anyone becomes an "
            "administrator. Set it to the identity provider group whose members manage "
            "the control plane."
        )
    if (
        login_methods is not None
        and "oidc" in login_methods
        and not control_plane_settings.secure_cookies
        and not control_plane_settings.oidc_allow_insecure_http
    ):
        failures.append(
            "LOGIN_METHODS includes oidc but SECURE_COOKIES is not true: single sign-on "
            "needs the control plane to be reached over HTTPS. Put HTTPS in front of the "
            "control plane and set SECURE_COOKIES=true."
        )
    if _deployment_manages_identity_provider(control_plane_settings):
        assert control_plane_settings.oidc_issuer_url is not None
        try:
            normalize_issuer_url(control_plane_settings.oidc_issuer_url, label="OIDC_ISSUER_URL")
        except ValueError as exc:
            failures.append(f"{exc}.")
        if control_plane_settings.oidc_account_url is not None:
            try:
                normalize_account_url(
                    control_plane_settings.oidc_account_url, label="OIDC_ACCOUNT_URL"
                )
            except ValueError as exc:
                failures.append(f"{exc}.")
        if control_plane_settings.oidc_client_id is None:
            failures.append("OIDC_ISSUER_URL is set but OIDC_CLIENT_ID is not.")
        if control_plane_settings.oidc_client_secret_file is None:
            failures.append("OIDC_ISSUER_URL is set but OIDC_CLIENT_SECRET_FILE is not.")
        else:
            try:
                read_required_secret(control_plane_settings.oidc_client_secret_file)
            except RuntimeError as exc:
                failures.append(
                    f"OIDC_CLIENT_SECRET_FILE cannot be used: {exc}. Write the identity "
                    "provider's client secret into that file (on a machine installed with "
                    "the installer: secrets/oidc_client_secret in the control plane's "
                    "folder, owner 1000, mode 0400), then start the control plane again."
                )
    else:
        stray = [
            name
            for name, value in (
                ("OIDC_CLIENT_ID", control_plane_settings.oidc_client_id),
                ("OIDC_CLIENT_SECRET_FILE", control_plane_settings.oidc_client_secret_file),
                ("OIDC_DISPLAY_NAME", control_plane_settings.oidc_display_name),
                ("OIDC_GROUPS_CLAIM", control_plane_settings.oidc_groups_claim),
                ("OIDC_USERNAME_CLAIM", control_plane_settings.oidc_username_claim),
                ("OIDC_ALLOWED_GROUP", control_plane_settings.oidc_allowed_group),
                ("OIDC_ADMINISTRATOR_GROUP", control_plane_settings.oidc_administrator_group),
                ("OIDC_OPERATOR_GROUP", control_plane_settings.oidc_operator_group),
                ("OIDC_VIEWER_GROUP", control_plane_settings.oidc_viewer_group),
                ("OIDC_ACCOUNT_URL", control_plane_settings.oidc_account_url),
            )
            if value is not None
        ]
        if stray:
            failures.append(
                ", ".join(stray)
                + (" is" if len(stray) == 1 else " are")
                + " set but OIDC_ISSUER_URL is not. The identity provider settings come from "
                "the environment only when OIDC_ISSUER_URL is set; set it too, or remove "
                "these and configure single sign-on under Configuration → Access → Sign-in."
            )
    if failures:
        raise SingleSignOnConfigurationError(
            "This control-plane backend instance cannot start, because its single sign-on "
            "settings from the environment cannot be used: " + " ".join(failures)
        )
    for retired in retired_settings_in_use(control_plane_settings):
        logger.warning(retired)
    if control_plane_settings.oidc_allow_insecure_http:
        logger.warning(
            "OIDC_ALLOW_INSECURE_HTTP is set: single sign-on runs over plain HTTP, where "
            "anyone on the network can read sign-in codes and session cookies. It is for "
            "development and testing only; remove it from any other deployment."
        )


def _stored_login_methods(row: ControlPlaneSettingsRow | None) -> list[LoginMethod]:
    if row is None:
        return ["local"]
    try:
        return parse_login_methods(list(row.login_methods), label="The stored login methods")
    except ValueError as exc:
        # The column has a check constraint; a value outside it is a broken invariant.
        raise RuntimeError(f"{exc} ({list(row.login_methods)!r})") from exc


def _encrypt_oidc_client_secret(secret_oidc_client_secret: str) -> str:
    return encrypt_under_config_encryption_key(
        secret_oidc_client_secret.encode("utf-8"), _OIDC_CLIENT_SECRET_ASSOCIATED_DATA
    )


def _decrypt_oidc_client_secret(encrypted_value: str) -> str:
    return decrypt_under_config_encryption_key(
        encrypted_value, _OIDC_CLIENT_SECRET_ASSOCIATED_DATA
    ).decode("utf-8")


async def encrypt_oidc_client_secret(secret_oidc_client_secret: str) -> str:
    """The stored value of a client secret (the key file is read on every call)."""
    return await asyncio.to_thread(_encrypt_oidc_client_secret, secret_oidc_client_secret)


async def read_oidc_client_secret(database_session: AsyncSession) -> str | None:
    """The client secret in effect, or None when none is configured.

    From ``OIDC_CLIENT_SECRET_FILE`` when the deployment manages the identity provider,
    else decrypted from ``control_plane_secrets``. A stored value that cannot be
    decrypted raises with the reason: it is a defect or a changed encryption key, never
    "no secret".
    """
    if _deployment_manages_identity_provider(settings):
        secret_file = settings.oidc_client_secret_file
        if secret_file is None:
            return None
        return await asyncio.to_thread(read_required_secret, secret_file)
    row = await database_session.get(ControlPlaneSecretRow, OIDC_CLIENT_SECRET_NAME)
    if row is None or not row.encrypted_value:
        return None
    return await asyncio.to_thread(_decrypt_oidc_client_secret, row.encrypted_value)


async def _read_single_sign_on_settings(database_session: AsyncSession) -> SingleSignOnSettings:
    row = await database_session.get(ControlPlaneSettingsRow, _SETTINGS_KEY)
    if settings.login_methods is not None:
        # Verified at startup (verify_deployment_single_sign_on_settings).
        configured_login_methods = parse_login_methods(
            settings.login_methods.split(","), label="LOGIN_METHODS"
        )
        login_methods_source: SettingSource = "deployment"
    else:
        configured_login_methods = _stored_login_methods(row)
        login_methods_source = "stored"
    login_methods = (
        parse_login_methods(["local", *configured_login_methods], label="LOGIN_METHODS")
        if settings.auth_force_local_login and "local" not in configured_login_methods
        else configured_login_methods
    )
    stored_session_max_age = row.session_max_age_seconds if row is not None else None
    if settings.session_max_age is not None:
        session_max_age_seconds = settings.session_max_age
        session_max_age_source: SettingSource = "deployment"
    else:
        session_max_age_seconds = (
            stored_session_max_age
            if stored_session_max_age is not None
            else DEFAULT_SESSION_MAX_AGE_SECONDS
        )
        session_max_age_source = "stored"
    common = {
        "session_max_age_seconds": session_max_age_seconds,
        "session_max_age_source": session_max_age_source,
        "stored_session_max_age_seconds": stored_session_max_age,
        "configured_login_methods": configured_login_methods,
        "login_methods": login_methods,
        "login_methods_source": login_methods_source,
        "force_local_login": settings.auth_force_local_login,
        "allow_insecure_http": settings.oidc_allow_insecure_http,
    }
    if _deployment_manages_identity_provider(settings):
        assert settings.oidc_issuer_url is not None
        return SingleSignOnSettings(
            **common,
            identity_provider_source="deployment",
            oidc_issuer_url=normalize_issuer_url(
                settings.oidc_issuer_url, label="OIDC_ISSUER_URL"
            ),
            oidc_client_id=settings.oidc_client_id,
            oidc_client_secret_configured=settings.oidc_client_secret_file is not None,
            oidc_display_name=settings.oidc_display_name,
            oidc_groups_claim=settings.oidc_groups_claim,
            oidc_username_claim=settings.oidc_username_claim,
            oidc_allowed_group=settings.oidc_allowed_group,
            oidc_administrator_group=settings.oidc_administrator_group,
            oidc_operator_group=settings.oidc_operator_group,
            oidc_viewer_group=settings.oidc_viewer_group,
            oidc_account_url=(
                normalize_account_url(settings.oidc_account_url, label="OIDC_ACCOUNT_URL")
                if settings.oidc_account_url is not None
                else None
            ),
        )
    secret_row = await database_session.get(ControlPlaneSecretRow, OIDC_CLIENT_SECRET_NAME)
    return SingleSignOnSettings(
        **common,
        identity_provider_source="stored",
        oidc_issuer_url=row.oidc_issuer_url if row is not None else None,
        oidc_client_id=row.oidc_client_id if row is not None else None,
        oidc_client_secret_configured=secret_row is not None and bool(secret_row.encrypted_value),
        oidc_display_name=row.oidc_display_name if row is not None else None,
        oidc_groups_claim=row.oidc_groups_claim if row is not None else None,
        oidc_username_claim=row.oidc_username_claim if row is not None else None,
        oidc_allowed_group=row.oidc_allowed_group if row is not None else None,
        oidc_administrator_group=row.oidc_administrator_group if row is not None else None,
        oidc_operator_group=row.oidc_operator_group if row is not None else None,
        oidc_viewer_group=row.oidc_viewer_group if row is not None else None,
        oidc_account_url=row.oidc_account_url if row is not None else None,
    )


class SingleSignOnSettingsCache:
    """The effective settings of this process, read again at most every five seconds.

    Not a copy of any fact: an expiring view of the settings row and the environment,
    so the check a single sign-on account's every request makes (``require_user``)
    rarely costs a database read, and a change on another control-plane backend
    instance is seen within five seconds. It reads through the caller's own database
    session, so it follows whichever database that request uses.
    """

    def __init__(self) -> None:
        self._value: SingleSignOnSettings | None = None
        self._read_at = 0.0

    def clear(self) -> None:
        self._value = None

    async def get(self, database_session: AsyncSession) -> SingleSignOnSettings:
        value = self._value
        if value is not None and time.monotonic() - self._read_at < _CACHE_SECONDS:
            return value
        # Two concurrent misses both read: the read is one primary-key lookup, and a
        # lock here would serialize requests on a value that is identical either way.
        value = await _read_single_sign_on_settings(database_session)
        self._value = value
        self._read_at = time.monotonic()
        return value


single_sign_on_settings_cache = SingleSignOnSettingsCache()


async def current_single_sign_on_settings(
    database_session: AsyncSession,
) -> SingleSignOnSettings:
    """The single sign-on settings in effect, through this process's cache."""
    return await single_sign_on_settings_cache.get(database_session)


async def read_single_sign_on_settings_uncached(
    database_session: AsyncSession,
) -> SingleSignOnSettings:
    """The settings as they are right now, for a command about to change them."""
    single_sign_on_settings_cache.clear()
    return await _read_single_sign_on_settings(database_session)
