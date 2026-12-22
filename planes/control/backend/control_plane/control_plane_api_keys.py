"""Control plane API keys: how a user operates the platform from a script or an agent.

A control plane API key is presented as ``Authorization: Bearer <key>`` to the
control plane's API and its MCP endpoint; the API gateway accepts API gateway keys
only. A control plane API key acts as the user who created it: every route that
user may call, with that user's permissions, recorded in the audit log under that
user's name. Its SHA-256 digest is the only thing stored
(``control_plane.auth.hash_control_plane_api_key``); the key itself exists in the
body of the creation response, exactly once.

Every command here needs control-plane-api-keys:write, a privileged permission: a
control plane API key reaches it only when its scopes name it
(``control_plane.permissions.PRIVILEGED_PERMISSIONS``), so a key that leaks without it
cannot make another. A key that holds it makes keys with at most its own scopes. Revocation is the only way a control plane
API key stops working -- there is no delete, so the record and the audit trail keep
answering "which client was this, and when did it stop?".

A user may opt in, per key and only at creation (the one moment the key exists to
store), to keeping an encrypted copy in ``encrypted_secret_value``: AES-GCM under the
config encryption secret, with associated data binding the ciphertext to this
purpose. The copy exists so a control plane agent can later act with the key, and so
its owner can read it back (``reveal-key``: the owner only, one key per call,
recorded in the audit log). Revocation clears it. Without the
opt-in the column stays NULL and the digest remains the only thing derived from
the key.
"""

import asyncio
import logging
import re
import secrets
import uuid
from datetime import UTC, datetime, timedelta
from typing import Annotated, Any

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import (
    control_plane_api_key_has_expired,
    hash_control_plane_api_key,
    holds_permission,
    require_permission,
)
from control_plane.permissions import (
    KEY_SCOPE_ALL_OF_ACCOUNT,
    PRIVILEGED_PERMISSION_DESCRIPTIONS,
    PRIVILEGED_PERMISSIONS,
    Permission,
    Role,
    permissions_of_roles,
    unknown_key_scopes,
)
from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.database import get_session
from control_plane.control_plane_addresses import browser_origin_url
from control_plane.mcp_endpoint import MCP_FLAT_PATH, MCP_PATH
from control_plane.models import ControlPlaneApiKeyRow, UserRow
from control_plane.request_identity import AuthenticationMethod, source_address_of
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

router = APIRouter(prefix="/api/v1/control-plane/api-keys", tags=["control plane API keys"])

#: What a control plane API key's name may be: the shape a shell, a URL, and a
#: human can all carry.
CONTROL_PLANE_API_KEY_NAME_PATTERN = re.compile(r"^[a-z0-9][a-z0-9-]{0,63}$")

#: The name rule in the words the refusal and the create dialog show.
CONTROL_PLANE_API_KEY_NAME_RULE = (
    "Lowercase letters, digits and hyphens, starting with a letter or a digit, at most "
    "64 characters."
)

#: The fixed head of every control plane API key: recognisable in a paste, a log,
#: or a secret scanner, and distinct from the API gateway key's ``onprem-gw-``.
CONTROL_PLANE_API_KEY_SCHEME = "onprem-cp-"

#: How long a new control plane API key works when its creator chooses nothing.
DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS = 30
#: The longest lifetime a key may be given; longer means "never expires".
MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS = 3650
#: The lifetimes the create dialog offers, in days; None is "never expires".
CONTROL_PLANE_API_KEY_LIFETIME_DAY_CHOICES: list[int | None] = [7, 30, 90, 365, None]

#: How much random material a control plane API key carries: 30 bytes as url-safe
#: base64 is 40 characters -- far past anything guessable, short enough to paste.
_CONTROL_PLANE_API_KEY_RANDOM_BYTES = 30

#: How much of a control plane API key a list shows: enough to tell two apart,
#: useless to sign in with. Fits the 16-character ``key_prefix`` column.
_CONTROL_PLANE_API_KEY_PREFIX_CHARACTERS = 16


#: The config encryption key (``control_plane.config_encryption``), shared with the
#: license key, the API gateway key copies, and the env file versions, and kept apart
#: from them by this associated data: a ciphertext written for one purpose fails
#: authentication when read as another.
_CONTROL_PLANE_API_KEY_SECRET_ASSOCIATED_DATA = (
    b"onprem-ai:control-plane:control-plane-api-key-secret:v1"
)


def _encrypt_control_plane_api_key(control_plane_api_key: str) -> str:
    """The stored copy: ``v1:`` + base64(nonce + AES-GCM ciphertext of the key)."""
    return encrypt_under_config_encryption_key(
        control_plane_api_key.encode("utf-8"), _CONTROL_PLANE_API_KEY_SECRET_ASSOCIATED_DATA
    )


def _decrypt_control_plane_api_key(encrypted_secret_value: str) -> str:
    """The key back from its stored copy. Raises ``ValueError`` or ``RuntimeError``
    with the complete reason -- never returns a guess -- because a copy that cannot be
    decrypted is a state the caller must be told about, not an empty key."""
    return decrypt_under_config_encryption_key(
        encrypted_secret_value, _CONTROL_PLANE_API_KEY_SECRET_ASSOCIATED_DATA
    ).decode("utf-8")


def _generate_control_plane_api_key() -> tuple[str, str, str]:
    """A new control plane API key, its display prefix, and its digest."""
    control_plane_api_key = (
        f"{CONTROL_PLANE_API_KEY_SCHEME}"
        f"{secrets.token_urlsafe(_CONTROL_PLANE_API_KEY_RANDOM_BYTES)}"
    )
    return (
        control_plane_api_key,
        control_plane_api_key[:_CONTROL_PLANE_API_KEY_PREFIX_CHARACTERS],
        hash_control_plane_api_key(control_plane_api_key),
    )


class ControlPlaneApiKeyRefused(Exception):
    """A control plane API key that cannot be made; the message says why and what to do,
    in operator words. ``name_taken`` tells a name already in use (a conflict with an
    existing key) from a name outside the rule."""

    def __init__(self, message: str, *, name_taken: bool) -> None:
        super().__init__(message)
        self.name_taken = name_taken


def refuse_scopes_outside_the_vocabulary(scopes: list[str]) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` for a key given no scope, or a scope no
    permission names: the one scope rule, for the API route, the machine command and the
    key provided to the deployment. A scope is never ignored."""
    if not scopes:
        raise ControlPlaneApiKeyRefused(
            "A control plane API key needs at least one scope: all-of-account, or the "
            "permissions it may use (GET /api/v1/users/list-roles lists every role's "
            "permissions).",
            name_taken=False,
        )
    unknown = unknown_key_scopes(scopes)
    if unknown:
        raise ControlPlaneApiKeyRefused(
            f"These scopes name no permission: {', '.join(unknown)}. A scope is "
            "all-of-account or a permission name (GET /api/v1/users/list-roles lists "
            "every role's permissions).",
            name_taken=False,
        )
    if KEY_SCOPE_ALL_OF_ACCOUNT in scopes:
        redundant = sorted(
            scope
            for scope in scopes
            if scope != KEY_SCOPE_ALL_OF_ACCOUNT
            and Permission(scope) not in PRIVILEGED_PERMISSIONS
        )
        if redundant:
            raise ControlPlaneApiKeyRefused(
                "all-of-account already allows everything the account's roles allow "
                "except the privileged permissions, so it is combined only with "
                f"privileged permission names; these are already in it: "
                f"{', '.join(redundant)}.",
                name_taken=False,
            )


def refuse_scopes_the_creating_key_does_not_hold(user: User, scopes: list[str]) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when a request made with a control plane API
    key asks for a new key with a scope the requesting key cannot use itself: a key
    never makes a key that can do more than it can. A browser session is bounded by the
    account's roles at every request already, so it passes here.

    ``all-of-account`` asks for every permission of the account but the privileged
    ones, so the requesting key must reach all of those.
    """
    if user.authentication_method is not AuthenticationMethod.CONTROL_PLANE_API_KEY:
        return
    reachable = set(user.permissions)
    asked = set(scopes) - {KEY_SCOPE_ALL_OF_ACCOUNT}
    if KEY_SCOPE_ALL_OF_ACCOUNT in scopes:
        account_permissions = permissions_of_roles(frozenset(Role(role) for role in user.roles))
        asked |= {
            permission.value
            for permission in account_permissions
            if permission not in PRIVILEGED_PERMISSIONS
        }
    beyond = sorted(asked - reachable)
    if beyond:
        raise ControlPlaneApiKeyRefused(
            "A control plane API key cannot make a key that can do more than it can "
            f"itself, and the key this request used cannot use: {', '.join(beyond)}. "
            "Ask for fewer scopes, or create the key in the browser under "
            "Settings → MCP access, where your account's roles are the limit.",
            name_taken=False,
        )


async def refuse_a_lifetime_beyond_the_creating_key(
    database_session: AsyncSession, user: User, lifetime_days: int | None
) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when a request made with a control plane API
    key asks for a new key that would work longer than the requesting key does: a key
    that will expire, or is revoked tomorrow, never leaves a key behind that outlives
    it by its own choice. A browser session passes here."""
    if user.control_plane_api_key_id is None:
        return
    creating_key = await database_session.get(ControlPlaneApiKeyRow, user.control_plane_api_key_id)
    if creating_key is None or creating_key.expires_at is None:
        return
    creating_expires_at = (
        creating_key.expires_at
        if creating_key.expires_at.tzinfo is not None
        else creating_key.expires_at.replace(tzinfo=UTC)
    )
    if lifetime_days is not None and datetime.now(UTC) + timedelta(days=lifetime_days) <= creating_expires_at:
        return
    remaining_days = max((creating_expires_at - datetime.now(UTC)).days, 0)
    raise ControlPlaneApiKeyRefused(
        "A control plane API key cannot make a key that works longer than it does: the "
        f"key this request used expires on {creating_expires_at.isoformat()}. Ask for "
        f"lifetime_days of at most {remaining_days}, or create the key in the browser "
        "under Settings → MCP access.",
        name_taken=False,
    )


def refuse_a_control_plane_api_key_name_outside_the_rule(name: str) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when ``name`` cannot name a control plane API
    key: the one name rule, for the API route, the machine command and the key
    provided to the deployment."""
    if CONTROL_PLANE_API_KEY_NAME_PATTERN.fullmatch(name) is None:
        raise ControlPlaneApiKeyRefused(
            f"{name!r} cannot name a control plane API key. "
            f"{CONTROL_PLANE_API_KEY_NAME_RULE} For example: claude-code.",
            name_taken=False,
        )


async def refuse_a_taken_control_plane_api_key_name(
    database_session: AsyncSession, *, user_id: uuid.UUID, name: str, owner_words: str
) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when the user already has a control plane API
    key with this name, revoked included. ``owner_words`` completes "a key ..." in the
    message: "of yours" for the signed-in user, "of 'NAME'" for a named account."""
    same_name_row = await database_session.scalar(
        select(ControlPlaneApiKeyRow).where(
            ControlPlaneApiKeyRow.user_id == user_id,
            ControlPlaneApiKeyRow.name == name,
        )
    )
    if same_name_row is not None:
        state = "a revoked" if same_name_row.revoked_at is not None else "an active"
        raise ControlPlaneApiKeyRefused(
            f"The name {name!r} already belongs to {state} control plane "
            f"API key {owner_words}, created at {same_name_row.created_at.isoformat()}. "
            "Names are kept forever -- revoked included -- so the list always "
            "tells which key did what; choose another name.",
            name_taken=True,
        )


async def add_control_plane_api_key_row(
    database_session: AsyncSession,
    *,
    user_id: uuid.UUID,
    name: str,
    key_prefix: str | None,
    key_digest: str,
    encrypted_secret_value: str | None,
    lifetime_days: int | None,
    scopes: list[str],
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
    parameters: dict[str, Any],
    additional_targets: list[AuditTarget] | None = None,
) -> ControlPlaneApiKeyRow:
    """Add one control plane API key's row and its ``control-plane-api-key.create``
    audit record to the session, uncommitted: the one place a key's record is written,
    whichever way the key came to exist. The caller has checked the name; the scopes
    are checked here. ``client_ip`` is the address of the request that asked for the
    key (``request_identity.source_address_of``), and None when no request did: the
    control plane itself or a command on the machine made it."""
    refuse_scopes_outside_the_vocabulary(scopes)
    created_at = datetime.now(UTC)
    control_plane_api_key_row = ControlPlaneApiKeyRow(
        control_plane_api_key_id=uuid.uuid4(),
        user_id=user_id,
        name=name,
        key_prefix=key_prefix,
        key_digest=key_digest,
        encrypted_secret_value=encrypted_secret_value,
        scopes=list(scopes),
        created_at=created_at,
        expires_at=(
            created_at + timedelta(days=lifetime_days) if lifetime_days is not None else None
        ),
    )
    database_session.add(control_plane_api_key_row)
    await record_audit(
        database_session,
        action="control-plane-api-key.create",
        trigger=trigger,
        actor=actor,
        targets=[_audit_target(control_plane_api_key_row), *(additional_targets or [])],
        client_ip=client_ip,
        parameters=parameters,
        outcome="succeeded",
    )
    return control_plane_api_key_row


async def create_control_plane_api_key_row(
    database_session: AsyncSession,
    *,
    user_id: uuid.UUID,
    owner_words: str,
    name: str,
    lifetime_days: int | None,
    store_secret_value: bool,
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
    scopes: list[str] | None = None,
    additional_parameters: dict[str, Any] | None = None,
    additional_targets: list[AuditTarget] | None = None,
) -> tuple[ControlPlaneApiKeyRow, str]:
    """Generate a control plane API key for a user and add its record, uncommitted.

    The one implementation behind the create route and the machine command
    (``onprem-ai-ctl api-key create --bypass-sign-in``, which runs
    ``python -m control_plane.recovery api-key create --bypass-sign-in``): the name rule, the key's shape, its
    digest, the opt-in encrypted copy, and the audit record (``client_ip`` is the
    address of the request that asked for the key, None for the machine command).
    Returns the row and the key, which exists nowhere else. Raises ``ControlPlaneApiKeyRefused`` for a name
    outside the rule or already taken."""
    scopes = [KEY_SCOPE_ALL_OF_ACCOUNT] if scopes is None else scopes
    refuse_a_control_plane_api_key_name_outside_the_rule(name)
    refuse_scopes_outside_the_vocabulary(scopes)
    await refuse_a_taken_control_plane_api_key_name(
        database_session, user_id=user_id, name=name, owner_words=owner_words
    )
    control_plane_api_key, key_prefix, key_digest = _generate_control_plane_api_key()
    # The stored copy, when the user asked for one, is computed before the row is
    # written so digest and ciphertext land in the same commit: a copy that disagrees
    # with the digest would be a key the agent cannot sign in with.
    encrypted_secret_value = (
        await asyncio.to_thread(_encrypt_control_plane_api_key, control_plane_api_key)
        if store_secret_value
        else None
    )
    control_plane_api_key_row = await add_control_plane_api_key_row(
        database_session,
        user_id=user_id,
        name=name,
        key_prefix=key_prefix,
        key_digest=key_digest,
        encrypted_secret_value=encrypted_secret_value,
        lifetime_days=lifetime_days,
        scopes=scopes,
        trigger=trigger,
        actor=actor,
        client_ip=client_ip,
        parameters={
            "name": name,
            "store_secret_value": store_secret_value,
            "lifetime_days": lifetime_days,
            "scopes": scopes,
            **(additional_parameters or {}),
        },
        additional_targets=additional_targets,
    )
    return control_plane_api_key_row, control_plane_api_key


class ControlPlaneApiKeyView(BaseModel):
    """One control plane API key as a list shows it: identifying, never usable."""

    model_config = _STRICT

    control_plane_api_key_id: str
    name: str
    # The key's first characters, to tell keys apart; None for a key provided to the
    # deployment as its digest, of which no character is known.
    key_prefix: str | None
    username: str
    # Whether an encrypted copy of the key exists. A boolean and nothing more: it
    # tells the list which keys a control plane agent can act with, and it is usable
    # by nobody.
    secret_stored: bool
    # Why the signed-in user cannot read this key back with reveal-key, in operator
    # words; None exactly when they can. The page disables Show Key with this reason.
    secret_unavailable_reason: str | None
    # Why the signed-in user cannot revoke this key, in operator words; None exactly
    # when they can. The page disables Revoke with this reason.
    revoke_unavailable_reason: str | None
    created_at: datetime
    last_used_at: datetime | None
    revoked_at: datetime | None
    # When the key stops working; None when it never expires.
    expires_at: datetime | None
    # What the key may do within its account's roles: all-of-account, or permission
    # names.
    scopes: list[str]
    # True once ``expires_at`` has passed: the key is refused like a revoked one.
    expired: bool


class CreatedControlPlaneApiKey(ControlPlaneApiKeyView):
    """A control plane API key together with its secret, exactly once: not logged,
    not stored, and not returned by any other response."""

    model_config = _STRICT

    key: str


class PrivilegedScopeChoice(BaseModel):
    """One privileged permission the create dialog offers, and what it lets a key do."""

    model_config = _STRICT

    permission: str
    description: str


class ControlPlaneApiKeyListResponse(BaseModel):
    """Every control plane API key this user may see, and the MCP endpoint URL an
    agent client is configured with -- built from the address this very request
    reached the control plane on, so it is the one the operator's own browser
    already uses. None when the request carried no Host header to build it from."""

    model_config = _STRICT

    control_plane_api_keys: list[ControlPlaneApiKeyView]
    mcp_endpoint_url: str | None
    #: The same endpoint's flat view, one tool per operation, for agent clients that
    #: search their tools themselves; None exactly when ``mcp_endpoint_url`` is.
    mcp_flat_endpoint_url: str | None
    #: What a new key's name may be, in words, for the create dialog.
    name_rule: str
    #: The lifetimes the create dialog offers, in days; None is "never expires".
    lifetime_day_choices: list[int | None]
    #: The lifetime the create dialog preselects, in days.
    default_lifetime_days: int
    #: The permissions of the signed-in account a key may be given one by one, the
    #: privileged ones left out (they are in ``privileged_scope_choices``).
    permission_scope_choices: list[str]
    #: The privileged permissions the signed-in account holds, which a key reaches only
    #: when named: offered beside all-of-account, each with what it opens.
    privileged_scope_choices: list[PrivilegedScopeChoice]


class CreateControlPlaneApiKeyRequest(BaseModel):
    """A name for the control plane API key, which acts as the signed-in user, and
    whether to keep an encrypted copy of it. ``store_secret_value`` is the opt-in,
    off by default: the only moment a copy exists to store is this one, when the key
    is generated here."""

    model_config = _STRICT

    # Checked by the route, which refuses a name outside the rule with the rule in
    # words; a schema pattern would answer with the expression instead.
    name: str = Field(
        max_length=200,
        description=(
            "The key's name, unique among your keys; name it after the program or agent "
            f"that will use it. {CONTROL_PLANE_API_KEY_NAME_RULE}"
        ),
    )
    store_secret_value: bool = Field(
        default=False,
        description=(
            "Keep an AES-GCM-encrypted copy of the key so a control plane agent can "
            "act with it. Off by default; when off, the key exists only in this "
            "request's response."
        ),
    )
    scopes: list[str] = Field(
        default_factory=lambda: [KEY_SCOPE_ALL_OF_ACCOUNT],
        max_length=64,
        description=(
            "What the key may do: all-of-account (everything your roles allow except "
            "the privileged permissions; the default), and/or permission names (each "
            "role's permissions are listed by GET /api/v1/users/list-roles; role names "
            "are not scopes). The privileged permissions -- managing control plane API "
            "keys, revealing env file values, managing accounts, the single sign-on "
            "settings, rotating the root certificate -- are reached only when named "
            "here, never through all-of-account. Checked at every request against your "
            "roles at that moment: a key never does more than they allow. Made with a "
            "control plane API key, a scope that key cannot use itself is refused with "
            "422. An unknown scope is refused with 422. A refused request makes no key."
        ),
    )
    lifetime_days: int | None = Field(
        default=DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
        ge=1,
        le=MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
        description=(
            "How many days the key works, from now; null means it never expires. "
            f"{DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS} when omitted. Made with a "
            "control plane API key that expires, at most until that key expires; "
            "longer (null included) is refused with 422."
        ),
    )


class RevokeControlPlaneApiKeyRequest(BaseModel):
    model_config = _STRICT

    control_plane_api_key_id: str = Field(
        description=(
            "The control plane API key to revoke, as GET "
            "/api/v1/control-plane/api-keys/list answers it (control_plane_api_key_id)."
        )
    )


class RevealControlPlaneApiKeyRequest(BaseModel):
    model_config = _STRICT

    control_plane_api_key_id: str = Field(
        description=(
            "The control plane API key whose stored copy is read back, as GET "
            "/api/v1/control-plane/api-keys/list answers it (control_plane_api_key_id)."
        )
    )


class RevealedControlPlaneApiKey(BaseModel):
    """One control plane API key read back from its stored copy: its name, to confirm
    which key it is, and the key."""

    model_config = _STRICT

    name: str
    key: str


def _api_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _actor(user: User) -> UserActor:
    return UserActor.of(user)


def _audit_target(control_plane_api_key_row: ControlPlaneApiKeyRow) -> AuditTarget:
    return AuditTarget(
        kind="control-plane-api-key",
        id=str(control_plane_api_key_row.control_plane_api_key_id),
    )


def _parse_control_plane_api_key_id(value: str) -> uuid.UUID:
    try:
        return uuid.UUID(value)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{value!r} is not a valid control plane API key id: use the id the "
                "list shows."
            ),
        ) from exc


async def _commit(database_session: AsyncSession, what: str) -> None:
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"Could not {what}: the control plane failed while writing its "
                "records. An error report has been generated; contact support "
                "with the error report id in this response."
            ),
        ) from exc


def _secret_unavailable_reason(
    control_plane_api_key_row: ControlPlaneApiKeyRow, user: User
) -> str | None:
    """Why ``user`` cannot read this key back, in operator words; None when they can.
    The one rule both the list's Show Key and the reveal command follow."""
    return _stored_copy_unavailable_reason(control_plane_api_key_row, user.user_id)


def _stored_copy_unavailable_reason(
    control_plane_api_key_row: ControlPlaneApiKeyRow, user_id: uuid.UUID
) -> str | None:
    """Why the account ``user_id`` cannot use this key's stored copy; None when it can.
    The rule for showing a key and for an agent acting with it."""
    if control_plane_api_key_row.user_id != user_id:
        return (
            "Only the user this control plane API key acts as can show it: reading it "
            "would let anyone else act as that user."
        )
    if control_plane_api_key_row.revoked_at is not None:
        return (
            "This control plane API key is revoked; its stored copy was deleted with "
            "the revocation."
        )
    if control_plane_api_key_has_expired(control_plane_api_key_row):
        return (
            "This control plane API key has expired, so showing it would not help: it no "
            "longer works. Create a new one."
        )
    if control_plane_api_key_row.encrypted_secret_value is None:
        return (
            "This control plane API key was created without 'Store API key value', so "
            "only its digest is kept and the key cannot be shown again. Create a new "
            "key with that option on if you need to read it back."
        )
    return None


def _revoke_unavailable_reason(
    control_plane_api_key_row: ControlPlaneApiKeyRow, user: User
) -> str | None:
    """Why ``user`` cannot revoke this key, in operator words; None when they can. The
    one rule both the list's Revoke and the revoke command follow."""
    if control_plane_api_key_row.revoked_at is not None:
        return "This control plane API key is already revoked."
    if control_plane_api_key_row.user_id != user.user_id and not holds_permission(
        user, Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY
    ):
        return (
            "Only the account this key acts as, or one with the permission "
            f"{Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY.value} (the Administrator role), "
            "can revoke it."
        )
    return None


async def _control_plane_api_key_view(
    database_session: AsyncSession,
    control_plane_api_key_row: ControlPlaneApiKeyRow,
    user: User,
) -> ControlPlaneApiKeyView:
    owner = await database_session.get(UserRow, control_plane_api_key_row.user_id)
    if owner is None:
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"The control plane API key {control_plane_api_key_row.name!r} names an "
                "account that no longer exists. An error report has been generated; "
                "contact support with the error report id in this response."
            ),
        )
    return ControlPlaneApiKeyView(
        control_plane_api_key_id=str(control_plane_api_key_row.control_plane_api_key_id),
        name=control_plane_api_key_row.name,
        key_prefix=control_plane_api_key_row.key_prefix,
        username=owner.username,
        secret_stored=control_plane_api_key_row.encrypted_secret_value is not None,
        secret_unavailable_reason=_secret_unavailable_reason(control_plane_api_key_row, user),
        revoke_unavailable_reason=_revoke_unavailable_reason(control_plane_api_key_row, user),
        created_at=control_plane_api_key_row.created_at,
        last_used_at=control_plane_api_key_row.last_used_at,
        revoked_at=control_plane_api_key_row.revoked_at,
        expires_at=control_plane_api_key_row.expires_at,
        expired=control_plane_api_key_has_expired(control_plane_api_key_row),
        scopes=list(control_plane_api_key_row.scopes),
    )


class ControlPlaneApiKeyNotUsable(Exception):
    """A key an agent was asked to act with cannot be used; the message says why and
    what to do, in operator words."""


async def control_plane_api_key_for_agent(
    database_session: AsyncSession, control_plane_api_key_id: str, user_id: uuid.UUID
) -> str:
    """The key itself, from its stored copy, for an agent the key's own user runs: the
    agent then acts with the key's scopes, and the audit log names the key. Raises
    ``ControlPlaneApiKeyNotUsable`` with the reason for a key that is not the user's,
    revoked, expired, without a stored copy, or whose copy cannot be read."""
    try:
        key_id = uuid.UUID(control_plane_api_key_id)
    except ValueError as error:
        raise ControlPlaneApiKeyNotUsable(
            f"{control_plane_api_key_id!r} is not a control plane API key id. Choose a key "
            "in the list at the top of the DevOps Agent page."
        ) from error
    row = await database_session.get(ControlPlaneApiKeyRow, key_id)
    if row is None or row.user_id != user_id:
        raise ControlPlaneApiKeyNotUsable(
            f"You have no control plane API key {control_plane_api_key_id}: the agent acts "
            "only with your own keys. Choose one of yours, or your session."
        )
    unavailable_reason = _stored_copy_unavailable_reason(row, user_id)
    if unavailable_reason is not None or row.encrypted_secret_value is None:
        raise ControlPlaneApiKeyNotUsable(
            f"The agent cannot act with the control plane API key {row.name!r}. "
            f"{unavailable_reason}"
        )
    try:
        return await asyncio.to_thread(_decrypt_control_plane_api_key, row.encrypted_secret_value)
    except (RuntimeError, ValueError) as error:
        raise ControlPlaneApiKeyNotUsable(
            f"The stored copy of the control plane API key {row.name!r} cannot be read: the "
            "control plane's encryption secret does not unlock it. Choose another key, or "
            "create a new one with 'Store API key value' on."
        ) from error


@router.get("/list", **admin_ui())
async def list_control_plane_api_keys(
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CONTROL_PLANE_API_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
    include_revoked: Annotated[
        bool,
        Query(description="true to list revoked keys too; active keys only otherwise."),
    ] = False,
) -> ControlPlaneApiKeyListResponse:
    """The control plane API keys this account may see: every account's with the
    permission control-plane-api-keys:read, its own otherwise. Active ones only, unless
    ``include_revoked`` asks for the revoked ones too."""
    query = select(ControlPlaneApiKeyRow).order_by(
        ControlPlaneApiKeyRow.created_at, ControlPlaneApiKeyRow.name
    )
    if not holds_permission(user, Permission.CONTROL_PLANE_API_KEYS_READ):
        query = query.where(ControlPlaneApiKeyRow.user_id == user.user_id)
    if not include_revoked:
        query = query.where(ControlPlaneApiKeyRow.revoked_at.is_(None))
    control_plane_api_key_rows = (await database_session.scalars(query)).all()
    return ControlPlaneApiKeyListResponse(
        control_plane_api_keys=[
            await _control_plane_api_key_view(database_session, control_plane_api_key_row, user)
            for control_plane_api_key_row in control_plane_api_key_rows
        ],
        mcp_endpoint_url=browser_origin_url(http_request, MCP_PATH),
        mcp_flat_endpoint_url=browser_origin_url(http_request, MCP_FLAT_PATH),
        name_rule=CONTROL_PLANE_API_KEY_NAME_RULE,
        lifetime_day_choices=CONTROL_PLANE_API_KEY_LIFETIME_DAY_CHOICES,
        default_lifetime_days=DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
        **_scope_choices_of(user),
    )


def _scope_choices_of(user: User) -> dict[str, Any]:
    """What a new key of this account may be given: its roles' permissions, ordinary
    and privileged apart. The account's roles, not the request's key: a key is made
    within the account, and the create route bounds a key-made key by its own scopes."""
    held = permissions_of_roles(frozenset(Role(role) for role in user.roles))
    return {
        "permission_scope_choices": sorted(
            permission.value for permission in held if permission not in PRIVILEGED_PERMISSIONS
        ),
        "privileged_scope_choices": [
            PrivilegedScopeChoice(
                permission=permission.value,
                description=PRIVILEGED_PERMISSION_DESCRIPTIONS[permission],
            )
            for permission in sorted(held & PRIVILEGED_PERMISSIONS, key=lambda each: each.value)
        ],
    }


@router.post(
    "/create",
    status_code=status.HTTP_201_CREATED,
    **admin_ui(audited("control-plane-api-key.create")),
)
async def create_control_plane_api_key(
    request: CreateControlPlaneApiKeyRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CONTROL_PLANE_API_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> CreatedControlPlaneApiKey:
    """Make a control plane API key that acts as the signed-in user. The key in
    this response is the only copy that will ever exist; the control plane keeps
    its digest.

    Made with a control plane API key (whose scopes must name the privileged
    control-plane-api-keys:write), the new key acts as the same account and gets at
    most the scopes and the lifetime of the requesting key: a request for more is
    refused with 422 and no key is made."""
    try:
        refuse_scopes_the_creating_key_does_not_hold(user, request.scopes)
        await refuse_a_lifetime_beyond_the_creating_key(
            database_session, user, request.lifetime_days
        )
        control_plane_api_key_row, control_plane_api_key = await create_control_plane_api_key_row(
            database_session,
            user_id=user.user_id,
            owner_words="of yours",
            name=request.name,
            lifetime_days=request.lifetime_days,
            store_secret_value=request.store_secret_value,
            scopes=request.scopes,
            trigger=_api_trigger("/api/v1/control-plane/api-keys/create"),
            actor=_actor(user),
            client_ip=source_address_of(http_request),
        )
    except ControlPlaneApiKeyRefused as refused:
        raise HTTPException(
            status_code=(
                status.HTTP_409_CONFLICT
                if refused.name_taken
                else status.HTTP_422_UNPROCESSABLE_CONTENT
            ),
            detail=str(refused),
        ) from refused
    await _commit(database_session, "create the control plane API key")
    return CreatedControlPlaneApiKey(
        **(
            await _control_plane_api_key_view(database_session, control_plane_api_key_row, user)
        ).model_dump(),
        key=control_plane_api_key,
    )


@router.post("/revoke", **admin_ui(audited("control-plane-api-key.revoke")))
async def revoke_control_plane_api_key(
    request: RevokeControlPlaneApiKeyRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CONTROL_PLANE_API_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ControlPlaneApiKeyView:
    """Stop a control plane API key from working, on the next request.

    An administrator revokes any control plane API key; anyone else revokes their
    own. Idempotent: revoking a revoked key returns it as it is.
    """
    control_plane_api_key_id = _parse_control_plane_api_key_id(
        request.control_plane_api_key_id
    )
    control_plane_api_key_row = await database_session.get(
        ControlPlaneApiKeyRow, control_plane_api_key_id
    )
    if control_plane_api_key_row is None or (
        control_plane_api_key_row.user_id != user.user_id
        and not holds_permission(user, Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY)
    ):
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                "No control plane API key with id "
                f"{request.control_plane_api_key_id} exists."
            ),
        )
    if control_plane_api_key_row.revoked_at is None:
        control_plane_api_key_row.revoked_at = datetime.now(UTC)
        # The stored copy goes with the key it was a copy of: the key is dead, and
        # less material lingers. The record, the digest, and the audit trail remain.
        control_plane_api_key_row.encrypted_secret_value = None
        await record_audit(
            database_session,
            action="control-plane-api-key.revoke",
            trigger=_api_trigger("/api/v1/control-plane/api-keys/revoke"),
            actor=_actor(user),
            targets=[_audit_target(control_plane_api_key_row)],
            client_ip=source_address_of(http_request),
            outcome="succeeded",
        )
        await _commit(database_session, "revoke the control plane API key")
    return await _control_plane_api_key_view(database_session, control_plane_api_key_row, user)


@router.post("/reveal-key", **admin_ui(audited("control-plane-api-key.reveal-key")))
async def reveal_control_plane_api_key(
    request: RevealControlPlaneApiKeyRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CONTROL_PLANE_API_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RevealedControlPlaneApiKey:
    """Read one control plane API key back from its stored copy, by its owner.

    Only the user the key acts as may read it, one key per call; every read is
    recorded in the audit log. Refused with 404 when the key does
    not exist or belongs to someone else (as the list hides others' keys from an
    account without control-plane-api-keys:read), and with 409 when it is revoked, was created without
    'Store API key value', or its stored copy cannot be decrypted -- each with the
    reason and what to do. The key ids come from GET
    /api/v1/control-plane/api-keys/list.
    """
    control_plane_api_key_id = _parse_control_plane_api_key_id(
        request.control_plane_api_key_id
    )
    control_plane_api_key_row = await database_session.get(
        ControlPlaneApiKeyRow, control_plane_api_key_id
    )
    if control_plane_api_key_row is None or (
        control_plane_api_key_row.user_id != user.user_id
        and not holds_permission(user, Permission.CONTROL_PLANE_API_KEYS_READ)
    ):
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                "No control plane API key with id "
                f"{request.control_plane_api_key_id} exists."
            ),
        )
    unavailable_reason = _secret_unavailable_reason(control_plane_api_key_row, user)
    if unavailable_reason is not None or control_plane_api_key_row.encrypted_secret_value is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The control plane API key {control_plane_api_key_row.name!r} cannot be "
                f"shown. {unavailable_reason}"
            ),
        )
    try:
        control_plane_api_key = await asyncio.to_thread(
            _decrypt_control_plane_api_key, control_plane_api_key_row.encrypted_secret_value
        )
    except (RuntimeError, ValueError) as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The stored copy of the control plane API key "
                f"{control_plane_api_key_row.name!r} cannot be read: the control plane's "
                "encryption secret does not unlock it. The key itself still works -- only "
                "the stored copy is affected. Restore the control plane's encryption "
                "secret, or create a new key with 'Store API key value' on and revoke "
                "this one."
            ),
        ) from exc
    await record_audit(
        database_session,
        action="control-plane-api-key.reveal-key",
        trigger=_api_trigger("/api/v1/control-plane/api-keys/reveal-key"),
        actor=_actor(user),
        targets=[_audit_target(control_plane_api_key_row)],
        client_ip=source_address_of(http_request),
        outcome="succeeded",
    )
    await _commit(database_session, "record that the control plane API key was shown")
    # The name, never the key.
    logger.info(
        "Showed the stored control plane API key %r to its user %r",
        control_plane_api_key_row.name,
        user.username,
    )
    return RevealedControlPlaneApiKey(
        name=control_plane_api_key_row.name, key=control_plane_api_key
    )
