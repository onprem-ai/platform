"""Control plane API keys: how a user operates the platform from a script or an agent.

A control plane API key is presented as ``Authorization: Bearer <key>`` to the
control plane's API and its MCP endpoint; the API gateway accepts API gateway keys
only. A control plane API key acts as the user who created it: every route that
user may call, with that user's permissions, recorded in the audit log under that
user's name. Its SHA-256 digest is the only thing stored
(``control_plane.auth.hash_control_plane_api_key``); the key itself exists in the
body of the creation response, exactly once.

A key reads and revokes itself without any permission (``get-own``, ``revoke-own``):
its holder has to know what it may do, and giving up access needs no privilege. Every
other command here needs control-plane-api-keys:write, a privileged permission: a
control plane API key reaches it only when its scopes name it
(``control_plane.permissions.PRIVILEGED_PERMISSIONS``), so a key that leaks without it
cannot make another. A key that holds it makes keys with at most its own scopes, its
own expiry and its own address limit. Revocation is the only way a control plane
API key stops working before its expiry -- there is no delete, so the record and the
audit trail keep answering "which client was this, and when did it stop?".

A key may be limited to the network addresses it works from
(``allowed_source_ranges``, ``control_plane.source_ranges``): the key verifier refuses
it from any other address. Its lifetime is given in days or in hours.

A two-part key is one the control plane never sees whole (``control_plane.agent_access``):
the caller makes the first half and sends only its SHA-256 digest
(``agent_key_half_digest``) with a ticket from the agent access instructions; the
control plane answers the second half, once. Stored is the digest of both
(``control_plane.auth.two_part_control_plane_api_key_digest``) and nothing else: no
half, no marker, no display prefix. A two-part key always ends, after at most
``MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS``, and after at most
``TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT`` when it works from any address.
The same digest makes a key one time, so a link works once.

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
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.agent_access import (
    AGENT_KEY_HALF_DIGEST_PATTERN,
    COPY_THE_INSTRUCTIONS_AGAIN,
    AgentAccessTicketRefused,
    agent_access_instructions,
    check_agent_access_ticket,
    issue_agent_access_ticket,
    key_second_half,
)
from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import (
    confirm_own_identity,
    control_plane_api_key_has_expired,
    hash_control_plane_api_key,
    holds_permission,
    require_permission,
    require_user,
    two_part_control_plane_api_key_digest,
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
from control_plane.certificate_authority import active_root
from control_plane.database import get_session
from control_plane.control_plane_addresses import browser_origin_url
from control_plane.mcp_endpoint import MCP_FLAT_PATH, MCP_PATH
from control_plane.models import ControlPlaneApiKeyRow, UserRow
from control_plane.request_identity import AuthenticationMethod, source_address_of
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui
from control_plane.smoke_test_failures import operator_message
from control_plane.source_ranges import (
    MAXIMUM_SOURCE_RANGES,
    SourceRangesRefused,
    normalized_source_ranges,
    source_range_of_address,
    source_ranges_are_within,
)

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
#: The longest lifetime a key may be given in hours: seven days. A longer one is given
#: in days.
MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS = 168

#: The longest a two-part key works when it has no address limit, in hours: a key that
#: works from any address is given for a day at most.
TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT = 24
#: The lifetimes the agent access confirm page offers, in hours: 1 hour, 8 hours, 1 day,
#: 3 days, 7 days.
AGENT_ACCESS_LIFETIME_HOUR_CHOICES: list[int] = [1, 8, 24, 72, 168]
#: The lifetime the agent access confirm page preselects, in hours.
AGENT_ACCESS_DEFAULT_LIFETIME_HOURS = 8

#: The first line of every refusal to create a key that is laid out as an operator
#: message.
_NOT_CREATED = "The control plane API key was not created."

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


class AgentAccessTicketNotAccepted(ControlPlaneApiKeyRefused):
    """The ticket of a two-part key's request is expired, not this control plane's, or
    another account's; the message says which and the next step."""

    def __init__(self, message: str) -> None:
        super().__init__(message, name_taken=False)


class AgentAccessLinkUsed(ControlPlaneApiKeyRefused):
    """A two-part key was asked for with a first half that made a key before: a link
    works one time. The message is the same for every account and names no key."""

    def __init__(self) -> None:
        super().__init__(
            operator_message(
                "This link has been used already.",
                [
                    "a control plane API key was made with it before, and a link "
                    "works one time"
                ],
                [COPY_THE_INSTRUCTIONS_AGAIN],
            ),
            name_taken=False,
        )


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


class ControlPlaneApiKeyLifetime(BaseModel):
    """How long a new control plane API key works, in the unit it was asked for: days,
    hours, or neither, which is a key that never expires. Never both: one lifetime has
    one spelling."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    lifetime_days: int | None = None
    lifetime_hours: int | None = None

    @model_validator(mode="after")
    def given_in_one_unit(self) -> "ControlPlaneApiKeyLifetime":
        if self.lifetime_days is not None and self.lifetime_hours is not None:
            raise ValueError("a lifetime is given in days or in hours, never both")
        return self

    def duration(self) -> timedelta | None:
        """The lifetime as a duration; None for a key that never expires."""
        if self.lifetime_hours is not None:
            return timedelta(hours=self.lifetime_hours)
        if self.lifetime_days is not None:
            return timedelta(days=self.lifetime_days)
        return None

    def audit_parameters(self) -> dict[str, int | None]:
        """The lifetime as the audit record of the key's creation carries it: under the
        field it was given in, so ``lifetime_hours`` for hours, and ``lifetime_days``
        otherwise, where null says the key never expires. One of the two, never both: a
        null beside the other would read as "never expires"."""
        if self.lifetime_hours is not None:
            return {"lifetime_hours": self.lifetime_hours}
        return {"lifetime_days": self.lifetime_days}


def _longest_lifetime_words(remaining: timedelta) -> str | None:
    """The longest lifetime a key that expires in ``remaining`` can give a key it makes,
    as the request fields name it; None when less than an hour is left, which is shorter
    than any lifetime the create command takes."""
    whole_hours = int(remaining.total_seconds() // 3600)
    if whole_hours < 1:
        return None
    hours_words = (
        f"lifetime_hours of at most {whole_hours}"
        if whole_hours <= MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS
        else None
    )
    days_words = f"lifetime_days of at most {remaining.days}" if remaining.days >= 1 else None
    return " or ".join(words for words in (days_words, hours_words) if words is not None)


async def refuse_a_lifetime_beyond_the_creating_key(
    database_session: AsyncSession, user: User, lifetime: ControlPlaneApiKeyLifetime
) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when a request made with a control plane API
    key asks for a new key that would work longer than the requesting key does: a key
    that will expire, or is revoked tomorrow, never leaves a key behind that outlives
    it by its own choice. The lifetime is compared as a duration, whichever unit it was
    given in. A browser session passes here."""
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
    duration = lifetime.duration()
    now = datetime.now(UTC)
    if duration is not None and now + duration <= creating_expires_at:
        return
    in_the_browser = (
        "create the key in the browser under Settings → MCP access, where the "
        "requesting key's expiry is no limit."
    )
    longest = _longest_lifetime_words(creating_expires_at - now)
    raise ControlPlaneApiKeyRefused(
        operator_message(
            _NOT_CREATED,
            [
                "a control plane API key cannot make a key that works longer than it "
                "does, and the key this request used expires on "
                f"{creating_expires_at.isoformat()}"
            ],
            (
                [f"Ask for {longest}.", f"Or {in_the_browser}"]
                if longest is not None
                else [
                    "The key this request used expires within the hour, so it can make "
                    f"no key: {in_the_browser}"
                ]
            ),
        ),
        name_taken=False,
    )


async def refuse_source_ranges_beyond_the_creating_key(
    database_session: AsyncSession, user: User, allowed_source_ranges: list[str] | None
) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when a request made with a control plane API
    key that has an address limit asks for a new key that would work from more
    addresses than the requesting key does: one without a limit, or with a range
    outside the requesting key's own. ``allowed_source_ranges`` are the new key's
    stored ranges (``source_ranges.normalized_source_ranges``). A browser session
    passes here, and so does a key without a limit."""
    if user.control_plane_api_key_id is None:
        return
    creating_key = await database_session.get(ControlPlaneApiKeyRow, user.control_plane_api_key_id)
    if creating_key is None or creating_key.allowed_source_ranges is None:
        return
    own_ranges = list(creating_key.allowed_source_ranges)
    if allowed_source_ranges is None:
        asked = "this request asked for a key without an address limit"
    else:
        outside = [
            asked_range
            for asked_range in allowed_source_ranges
            if not source_ranges_are_within([asked_range], own_ranges)
        ]
        if not outside:
            return
        asked = f"these ranges lie outside its own: {', '.join(outside)}"
    raise ControlPlaneApiKeyRefused(
        operator_message(
            _NOT_CREATED,
            [
                "a control plane API key with an address limit cannot make a key that "
                f"works from more addresses than it does, and {asked}"
            ],
            [
                "Give allowed_source_ranges that lie inside the requesting key's own: "
                f"{', '.join(own_ranges)}.",
                "Or create the key in the browser under Settings → MCP access, where "
                "the requesting key's address limit is no limit.",
            ],
        ),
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
    lifetime: timedelta | None,
    scopes: list[str],
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
    parameters: dict[str, Any],
    additional_targets: list[AuditTarget] | None = None,
    allowed_source_ranges: list[str] | None = None,
) -> ControlPlaneApiKeyRow:
    """Add one control plane API key's row and its ``control-plane-api-key.create``
    audit record to the session, uncommitted: the one place a key's record is written,
    whichever way the key came to exist. The caller has checked the name; the scopes
    are checked here. ``lifetime`` is how long the key works from now, None for a key
    that never expires. ``allowed_source_ranges`` are the stored ranges the key works
    from (``source_ranges.normalized_source_ranges``), None for a key that works from
    any address: only a request names them, so a key the control plane or a command on
    the machine makes has none. ``client_ip`` is the address of the request that asked
    for the key (``request_identity.source_address_of``), and None when no request did:
    the control plane itself or a command on the machine made it."""
    if allowed_source_ranges is not None and not allowed_source_ranges:
        raise ValueError(
            "a key's address limit is never an empty list: no limit is None "
            "(control_plane.source_ranges.normalized_source_ranges refuses an empty one)"
        )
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
        allowed_source_ranges=(
            list(allowed_source_ranges) if allowed_source_ranges is not None else None
        ),
        created_at=created_at,
        expires_at=created_at + lifetime if lifetime is not None else None,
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
    lifetime: ControlPlaneApiKeyLifetime,
    store_secret_value: bool,
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
    scopes: list[str] | None = None,
    allowed_source_ranges: list[str] | None = None,
    additional_parameters: dict[str, Any] | None = None,
    additional_targets: list[AuditTarget] | None = None,
) -> tuple[ControlPlaneApiKeyRow, str]:
    """Generate a control plane API key for a user and add its record, uncommitted.

    The one implementation behind the create route and the machine command
    (``onprem-ai-ctl api-key create --bypass-sign-in``, which runs
    ``python -m control_plane.recovery api-key create --bypass-sign-in``): the name rule, the key's shape, its
    digest, the opt-in encrypted copy, and the audit record (``client_ip`` is the
    address of the request that asked for the key, None for the machine command). The
    record's parameters carry the lifetime under the field it was given in
    (``lifetime_days`` or ``lifetime_hours``), ``allowed_source_ranges``, the stored
    ranges the key works from (None: any address; the machine command gives none), and
    ``two_part_key: false`` (a two-part key is made by
    ``create_two_part_control_plane_api_key_row``).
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
        lifetime=lifetime.duration(),
        scopes=scopes,
        trigger=trigger,
        actor=actor,
        client_ip=client_ip,
        parameters={
            "name": name,
            "store_secret_value": store_secret_value,
            "two_part_key": False,
            **lifetime.audit_parameters(),
            "allowed_source_ranges": allowed_source_ranges,
            "scopes": scopes,
            **(additional_parameters or {}),
        },
        additional_targets=additional_targets,
        allowed_source_ranges=allowed_source_ranges,
    )
    return control_plane_api_key_row, control_plane_api_key


def refuse_an_agent_key_half_digest_outside_the_rule(agent_key_half_digest: str) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when ``agent_key_half_digest`` is not the
    shape of a first half's digest: exactly 64 lowercase hexadecimal characters. The
    refusal never repeats the value."""
    if AGENT_KEY_HALF_DIGEST_PATTERN.fullmatch(agent_key_half_digest) is None:
        raise ControlPlaneApiKeyRefused(
            operator_message(
                _NOT_CREATED,
                [
                    "agent_key_half_digest is not the SHA-256 digest of a first half: "
                    "it has to be exactly 64 lowercase hexadecimal characters"
                ],
                [
                    "Open the whole link your AI agent sent, without changing it.",
                    f"Or: {COPY_THE_INSTRUCTIONS_AGAIN}",
                ],
            ),
            name_taken=False,
        )


def refuse_a_two_part_key_lifetime_outside_the_rule(
    lifetime: ControlPlaneApiKeyLifetime, allowed_source_ranges: list[str] | None
) -> None:
    """Raise ``ControlPlaneApiKeyRefused`` when a two-part key would not end in time: a
    two-part key always ends, after at most
    ``MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS``, whichever unit the lifetime was
    given in, and after at most ``TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT``
    when it has no address limit (``allowed_source_ranges`` is None)."""
    longest_hours = MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS
    without_limit_hours = TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT
    duration = lifetime.duration()
    if duration is None:
        cause = (
            "lifetime_days: null asks for a key that never expires, and a two-part key "
            "always ends"
        )
    elif duration > timedelta(hours=longest_hours):
        cause = (
            f"a two-part key works for at most {longest_hours} hours (7 days), and "
            f"this request asked for {duration.days} days"
        )
    elif allowed_source_ranges is None and duration > timedelta(hours=without_limit_hours):
        raise ControlPlaneApiKeyRefused(
            operator_message(
                _NOT_CREATED,
                [
                    "a two-part key without an address limit works for at most "
                    f"{without_limit_hours} hours, and this request asked for longer"
                ],
                [
                    f"Give lifetime_hours of at most {without_limit_hours}.",
                    "Or give allowed_source_ranges, the addresses the key works from: "
                    f"with them it may work for up to {longest_hours} hours.",
                ],
            ),
            name_taken=False,
        )
    else:
        return
    raise ControlPlaneApiKeyRefused(
        operator_message(
            _NOT_CREATED,
            [cause],
            [
                f"Give lifetime_hours, 1 to {longest_hours}, or lifetime_days, 1 to "
                f"{longest_hours // 24}."
            ],
        ),
        name_taken=False,
    )


async def a_control_plane_api_key_has_the_digest(
    database_session: AsyncSession, key_digest: str
) -> bool:
    """Whether a key's row, revoked or expired included, holds this digest. Rows are
    never deleted, so the first half of a two-part key makes a key one time."""
    return (
        await database_session.scalar(
            select(ControlPlaneApiKeyRow.control_plane_api_key_id).where(
                ControlPlaneApiKeyRow.key_digest == key_digest
            )
        )
        is not None
    )


async def create_two_part_control_plane_api_key_row(
    database_session: AsyncSession,
    *,
    user_id: uuid.UUID,
    owner_words: str,
    name: str,
    agent_key_half_digest: str,
    lifetime: ControlPlaneApiKeyLifetime,
    scopes: list[str],
    allowed_source_ranges: list[str] | None,
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
) -> tuple[ControlPlaneApiKeyRow, str]:
    """Add the record of a two-part key, uncommitted, and return the row with the key's
    second half, which exists nowhere else.

    The caller made the first half and gives only its digest
    (``agent_key_half_digest``); the second half is computed from it
    (``agent_access.key_second_half``), and the row stores the digest of both
    (``auth.two_part_control_plane_api_key_digest``) with no display prefix and no
    stored copy, as for a key provided to the deployment. The audit record says
    ``two_part_key: true`` and never holds the digest of the first half or the second
    half. Raises ``AgentAccessLinkUsed`` when a key was made with this first half
    before, and ``ControlPlaneApiKeyRefused`` for a digest, a name or a lifetime outside
    the rule, or a name already taken. The caller has checked the ticket."""
    refuse_a_control_plane_api_key_name_outside_the_rule(name)
    refuse_scopes_outside_the_vocabulary(scopes)
    refuse_an_agent_key_half_digest_outside_the_rule(agent_key_half_digest)
    refuse_a_two_part_key_lifetime_outside_the_rule(lifetime, allowed_source_ranges)
    second_half = key_second_half(agent_key_half_digest)
    key_digest = two_part_control_plane_api_key_digest(agent_key_half_digest, second_half)
    # Before the name: a second click on the same link names the same key, and it is
    # told that the link was used, not that the name is taken.
    if await a_control_plane_api_key_has_the_digest(database_session, key_digest):
        raise AgentAccessLinkUsed()
    await refuse_a_taken_control_plane_api_key_name(
        database_session, user_id=user_id, name=name, owner_words=owner_words
    )
    control_plane_api_key_row = await add_control_plane_api_key_row(
        database_session,
        user_id=user_id,
        name=name,
        # The control plane never saw the key, so no character of it is known.
        key_prefix=None,
        key_digest=key_digest,
        encrypted_secret_value=None,
        lifetime=lifetime.duration(),
        scopes=scopes,
        trigger=trigger,
        actor=actor,
        client_ip=client_ip,
        parameters={
            "name": name,
            "store_secret_value": False,
            "two_part_key": True,
            **lifetime.audit_parameters(),
            "allowed_source_ranges": allowed_source_ranges,
            "scopes": scopes,
        },
        allowed_source_ranges=allowed_source_ranges,
    )
    return control_plane_api_key_row, second_half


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
    # The network ranges the key works from, as CIDR ranges; a request with the key
    # from any other address is refused. None when the key works from any address.
    allowed_source_ranges: list[str] | None
    # True once ``expires_at`` has passed: the key is refused like a revoked one.
    expired: bool


class OwnControlPlaneApiKey(BaseModel):
    """The control plane API key a request is made with, as it sees itself."""

    model_config = _STRICT

    control_plane_api_key_id: str
    name: str
    username: str = Field(description="The account the key acts as.")
    roles: list[str] = Field(description="The account's roles.")
    scopes: list[str] = Field(
        description=(
            "What the key was made for: all-of-account (everything the account may do but "
            "the privileged permissions), or permission names."
        )
    )
    permissions: list[str] = Field(description="Every permission this key may use now.")
    permissions_missing: list[str] = Field(
        description="What the account may do and this key may not: its scopes leave it out."
    )
    expires_at: datetime | None = Field(
        description="When the key stops working; null when it never expires."
    )
    allowed_source_ranges: list[str] | None = Field(
        description="The network ranges the key works from; null when it works from any address."
    )


class RevokedOwnControlPlaneApiKey(BaseModel):
    """The key that made the request, now revoked."""

    model_config = _STRICT

    control_plane_api_key_id: str
    name: str
    revoked_at: datetime


class CreatedControlPlaneApiKey(ControlPlaneApiKeyView):
    """A control plane API key together with its secret, exactly once: not logged,
    not stored, and not returned by any other response. The secret is the whole key
    (``key``), or, for a two-part key, its second half (``key_second_half``): exactly
    one of the two is set."""

    model_config = _STRICT

    key: str | None = Field(
        description=(
            "The key, shown this one time. null for a two-part key: the control plane "
            "never has the whole key, see key_second_half."
        )
    )
    key_second_half: str | None = Field(
        description=(
            "The second half of a two-part key, shown this one time; the holder of the "
            "first half appends it after a dot: <first half>.<second half> is the key. "
            "null for a key the control plane generated whole."
        )
    )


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
    #: The network address this very request came from, as the control plane sees it:
    #: the caller's own address (behind a proxy or a NAT, the address of that hop), for
    #: a form to prefill ``allowed_source_ranges`` with. For an MCP tool call it is the
    #: agent's address. None when the control plane cannot tell.
    request_source_address: str | None
    #: The permissions of the signed-in account a key may be given one by one, the
    #: privileged ones left out (they are in ``privileged_scope_choices``).
    permission_scope_choices: list[str]
    #: The privileged permissions the signed-in account holds, which a key reaches only
    #: when named: offered beside all-of-account, each with what it opens.
    privileged_scope_choices: list[PrivilegedScopeChoice]
    #: The permissions the "Read only" choice ticks: every permission of the signed-in
    #: account that only reads (its name ends in ``:read``) and is not privileged. A
    #: subset of ``permission_scope_choices``.
    read_only_scope_choices: list[str]
    #: The lifetimes the agent access confirm page offers for a two-part key, in hours.
    agent_access_lifetime_hour_choices: list[int]
    #: The lifetime the agent access confirm page preselects, in hours.
    agent_access_default_lifetime_hours: int
    #: The longest a two-part key works when it has no address limit
    #: (``allowed_source_ranges`` null), in hours; a longer one is refused.
    agent_access_lifetime_hours_without_address_limit: int


class AgentAccessInstructions(BaseModel):
    """The instructions a person gives their AI agent to connect it to the MCP endpoint
    without copying a key, and when the ticket in them stops working."""

    model_config = _STRICT

    instructions_markdown: str = Field(
        description=(
            "The instructions as Markdown text, written for an AI agent: the control "
            "plane's address, the MCP endpoint, its root certificate, and the "
            "commands that make the first half of a two-part key and the link the "
            "person confirms. Holds a ticket for the calling account and no key."
        )
    )
    agent_access_ticket_expires_at: datetime = Field(
        description=(
            "When the ticket in the instructions stops working: 15 minutes after this "
            "answer. A link made from the instructions is refused after it. The ticket "
            "is a signed value and is stored nowhere: every call answers a new one, and "
            "an earlier one works until its own end."
        )
    )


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
            f"{DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS} when omitted and no "
            "lifetime_hours is given. Give lifetime_days or lifetime_hours, never both "
            "(null counts as given). Made with a control plane API key that expires, at "
            "most until that key expires; longer (null included) is refused with 422."
        ),
    )
    lifetime_hours: int | None = Field(
        default=None,
        ge=1,
        le=MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS,
        description=(
            "How many hours the key works, from now, 1 to "
            f"{MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS}. Give lifetime_days or "
            "lifetime_hours, never both: both is refused with 422. Omit to give the "
            "lifetime in days. Made with a control plane API key that expires, at most "
            "until that key expires; longer is refused with 422."
        ),
    )
    allowed_source_ranges: list[str] | None = Field(
        default=None,
        description=(
            "The network addresses the key works from: each entry one IPv4 or IPv6 "
            f"address or a CIDR range, at most {MAXIMUM_SOURCE_RANGES}. A request with "
            "the key from any other address is refused. An address is stored as its "
            "range (/32, /128). null: the key works from any address. A range that "
            "holds every address (0.0.0.0/0, ::/0), an empty list and a range with "
            "host bits set (10.0.0.5/24) are refused with 422 and the entry to give "
            "instead. Made with a control plane API key that has an address limit "
            "itself, the ranges must be given and lie within that key's own. Your own "
            "address as the control plane sees it is request_source_address of GET "
            "/api/v1/control-plane/api-keys/list."
        ),
    )
    # Checked by the route, as ``name`` is and for the same reason: its refusal says
    # what a digest is and the next step, where a schema pattern would answer with the
    # expression and repeat the value.
    agent_key_half_digest: str | None = Field(
        default=None,
        max_length=200,
        description=(
            "Make a two-part key whose first half the caller generated itself: the "
            "lowercase hex SHA-256 (64 characters) of that half's UTF-8 bytes. The "
            "control plane never learns that half; it answers the second half "
            "(key_second_half), and only both halves together, joined as "
            '"<first half>.<second half>", are the key. Needs agent_access_ticket. A '
            "lifetime must be given; one that ends later than "
            f"{MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS} hours, or later than "
            f"{TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT} hours when "
            "allowed_source_ranges is null, is refused with 422, and so is "
            "lifetime_days: null and store_secret_value: true. A digest that made a "
            "key before is refused with 409: a first half is used one time. Omitted: "
            "the control plane generates the whole key."
        ),
    )
    agent_access_ticket: str | None = Field(
        default=None,
        max_length=1024,
        description=(
            "The ticket from the agent access instructions the same user fetched in "
            "the last 15 minutes (GET /api/v1/control-plane/api-keys/"
            "agent-access-instructions/get). Refused with 403 when it is another "
            "user's or older. One ticket serves every request made within its 15 "
            "minutes. Given only together with agent_key_half_digest."
        ),
    )
    password: str | None = Field(
        default=None,
        max_length=1024,
        description=(
            "Your own password, to confirm that it is you. Asked only of a browser "
            "session that makes a two-part key (agent_key_half_digest) whose "
            "allowed_source_ranges is anything other than exactly the address the "
            "request comes from (request_source_address of GET "
            "/api/v1/control-plane/api-keys/list), null included; refused with 403 "
            "when it is missing or wrong. An account without a password (single "
            "sign-on) confirms with a sign-in within the last 10 minutes instead. A "
            "request made with a control plane API key is not asked: it is bound by "
            "that key's own address limit."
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


def _records_not_written(what: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail=(
            f"Could not {what}: the control plane failed while writing its "
            "records. An error report has been generated; contact support "
            "with the error report id in this response."
        ),
    )


async def _commit(database_session: AsyncSession, what: str) -> None:
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise _records_not_written(what) from exc


async def _commit_a_two_part_key(database_session: AsyncSession, key_digest: str) -> None:
    """Commit a new two-part key's row. Two requests with the same link can both pass
    the check that no key has the digest; the second then fails on the unique
    ``key_digest``, and is refused as the link it is: used already."""
    what = "create the control plane API key"
    try:
        await database_session.commit()
    except IntegrityError as exc:
        await database_session.rollback()
        if await a_control_plane_api_key_has_the_digest(database_session, key_digest):
            raise _refusal_response(AgentAccessLinkUsed()) from exc
        raise _records_not_written(what) from exc
    except Exception as exc:
        await database_session.rollback()
        raise _records_not_written(what) from exc


def _refusal_response(refused: ControlPlaneApiKeyRefused) -> HTTPException:
    """The answer to a key that was not made: 409 for a name already taken and for a
    link already used (both conflict with an existing key), 403 for a ticket that is
    not accepted, 422 otherwise."""
    if refused.name_taken or isinstance(refused, AgentAccessLinkUsed):
        status_code = status.HTTP_409_CONFLICT
    elif isinstance(refused, AgentAccessTicketNotAccepted):
        status_code = status.HTTP_403_FORBIDDEN
    else:
        status_code = status.HTTP_422_UNPROCESSABLE_CONTENT
    return HTTPException(status_code=status_code, detail=str(refused))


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
        allowed_source_ranges=(
            list(control_plane_api_key_row.allowed_source_ranges)
            if control_plane_api_key_row.allowed_source_ranges is not None
            else None
        ),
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


@router.get("/list", **admin_ui(shared_with_agents()))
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
    permission control-plane-api-keys:read, its own otherwise. A control plane API key
    needs the scope control-plane-api-keys:write to list them; a key reads itself with
    ``get-own``, which needs no scope. Active ones only, unless
    ``include_revoked`` asks for the revoked ones too. Each key says which network
    ranges it works from (``allowed_source_ranges``), and the answer names the address
    this request came from (``request_source_address``), to limit a new key to."""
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
        request_source_address=source_address_of(http_request),
        agent_access_lifetime_hour_choices=AGENT_ACCESS_LIFETIME_HOUR_CHOICES,
        agent_access_default_lifetime_hours=AGENT_ACCESS_DEFAULT_LIFETIME_HOURS,
        agent_access_lifetime_hours_without_address_limit=(
            TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT
        ),
        **_scope_choices_of(user),
    )


def _scope_choices_of(user: User) -> dict[str, Any]:
    """What a new key of this account may be given: its roles' permissions, ordinary
    and privileged apart, and the ordinary ones that only read (the "Read only"
    choice; a privileged read permission is ticked one by one, like every privileged
    permission). The account's roles, not the request's key: a key is made within the
    account, and the create route bounds a key-made key by its own scopes."""
    held = permissions_of_roles(frozenset(Role(role) for role in user.roles))
    return {
        "permission_scope_choices": sorted(
            permission.value for permission in held if permission not in PRIVILEGED_PERMISSIONS
        ),
        "read_only_scope_choices": sorted(
            permission.value
            for permission in held
            if permission not in PRIVILEGED_PERMISSIONS and permission.value.endswith(":read")
        ),
        "privileged_scope_choices": [
            PrivilegedScopeChoice(
                permission=permission.value,
                description=PRIVILEGED_PERMISSION_DESCRIPTIONS[permission],
            )
            for permission in sorted(held & PRIVILEGED_PERMISSIONS, key=lambda each: each.value)
        ],
    }


def _lifetime_asked_for(request: CreateControlPlaneApiKeyRequest) -> ControlPlaneApiKeyLifetime:
    """The lifetime a create request asks for: ``lifetime_hours`` when given,
    ``lifetime_days`` otherwise (its default when the request names neither). Raises
    ``ControlPlaneApiKeyRefused`` when the request names both; ``lifetime_days: null``
    is named too, because it asks for a key that never expires."""
    if request.lifetime_hours is None:
        return ControlPlaneApiKeyLifetime(lifetime_days=request.lifetime_days)
    if "lifetime_days" in request.model_fields_set:
        raise ControlPlaneApiKeyRefused(
            operator_message(
                _NOT_CREATED,
                [
                    "lifetime_days and lifetime_hours were both given; lifetime_days: "
                    "null counts too, because it asks for a key that never expires"
                ],
                ["Give lifetime_days or lifetime_hours, never both."],
            ),
            name_taken=False,
        )
    return ControlPlaneApiKeyLifetime(lifetime_hours=request.lifetime_hours)


def _two_part_key_request(request: CreateControlPlaneApiKeyRequest) -> tuple[str, str] | None:
    """The digest of the first half and the ticket of a request for a two-part key;
    None for a request for a key the control plane generates whole. Raises
    ``ControlPlaneApiKeyRefused`` for a ticket without a digest, a digest outside its
    shape or without a ticket, ``store_secret_value`` (the control plane never has the
    whole key to store), and a request that names no lifetime (a two-part key always
    ends, so the 30-day default is never assumed for it)."""
    agent_key_half_digest = request.agent_key_half_digest
    agent_access_ticket = request.agent_access_ticket
    if agent_key_half_digest is None:
        if agent_access_ticket is None:
            return None
        cause = (
            "agent_access_ticket was given without agent_key_half_digest: a ticket "
            "belongs to a two-part key, whose first half the caller makes"
        )
        fix = [
            "Give agent_key_half_digest too, as the agent access instructions say.",
            "Or leave agent_access_ticket out, for a key the control plane generates "
            "whole.",
        ]
    else:
        refuse_an_agent_key_half_digest_outside_the_rule(agent_key_half_digest)
        if agent_access_ticket is None:
            cause = (
                "agent_key_half_digest was given without agent_access_ticket: a "
                "two-part key needs the ticket from the agent access instructions"
            )
            fix = [
                "Open the whole link your AI agent sent, without changing it.",
                f"Or: {COPY_THE_INSTRUCTIONS_AGAIN}",
            ]
        elif request.store_secret_value:
            cause = (
                "store_secret_value asks for an encrypted copy of the key, and the "
                "control plane never has the whole of a two-part key"
            )
            fix = ["Leave store_secret_value out (false)."]
        elif "lifetime_days" not in request.model_fields_set and request.lifetime_hours is None:
            cause = "no lifetime was given, and a two-part key always ends"
            fix = [
                f"Give lifetime_hours, 1 to {MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS}"
                f" (at most {TWO_PART_KEY_LIFETIME_HOURS_WITHOUT_ADDRESS_LIMIT} without "
                "allowed_source_ranges), or lifetime_days, 1 to "
                f"{MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_HOURS // 24}."
            ]
        else:
            return agent_key_half_digest, agent_access_ticket
    raise ControlPlaneApiKeyRefused(operator_message(_NOT_CREATED, [cause], fix), name_taken=False)


def _refuse_a_ticket_that_is_not_accepted(agent_access_ticket: str, user: User) -> None:
    """Raise ``AgentAccessTicketNotAccepted`` unless the ticket is this account's and
    not older than its 15 minutes (``agent_access.check_agent_access_ticket``)."""
    try:
        check_agent_access_ticket(agent_access_ticket, user.user_id)
    except AgentAccessTicketRefused as refused:
        raise AgentAccessTicketNotAccepted(
            operator_message(_NOT_CREATED, [refused.cause], refused.fix)
        ) from refused


async def _confirm_identity_for_access_from_another_address(
    http_request: Request,
    database_session: AsyncSession,
    user: User,
    password: str | None,
    allowed_source_ranges: list[str] | None,
) -> None:
    """Ask a browser session that makes a two-part key for the confirmation of its own
    identity (``auth.confirm_own_identity``), unless the key works from exactly the
    address this request comes from and no other. A person who is tricked into
    confirming a link then gives access from their own address only; any other
    address, or none, takes their password (or, for a single sign-on account, a recent
    sign-in). A request made with a control plane API key is not asked: its key's own
    address limit bounds the new key
    (``refuse_source_ranges_beyond_the_creating_key``)."""
    if user.authentication_method is AuthenticationMethod.CONTROL_PLANE_API_KEY:
        return
    own_range = source_range_of_address(source_address_of(http_request))
    if own_range is not None and allowed_source_ranges == [own_range]:
        return
    await confirm_own_identity(
        http_request,
        database_session,
        user,
        password,
        (
            "Allowing an AI agent access from any network address"
            if allowed_source_ranges is None
            else "Allowing an AI agent access from an address other than your own"
        ),
    )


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

    The key works for ``lifetime_days`` or ``lifetime_hours`` (30 days when neither is
    given), and from any network address unless ``allowed_source_ranges`` limits it.

    With ``agent_key_half_digest`` and ``agent_access_ticket`` it makes a two-part key
    instead: the caller made the first half and keeps it, this response holds only the
    second half (``key_second_half``; ``key`` is null), and the key is
    ``<first half>.<second half>``. A two-part key needs a lifetime, of at most 168
    hours, and of at most 24 hours without ``allowed_source_ranges``. The same digest
    makes a key one time: a second request with it is refused with 409 ("This link has
    been used already"). A browser session confirms with ``password`` when the key is
    to work from anywhere but the request's own address.

    Made with a control plane API key (whose scopes must name the privileged
    control-plane-api-keys:write), the new key acts as the same account and gets at
    most the scopes, the lifetime and the address limit of the requesting key: a
    request for more is refused with 422 and no key is made."""
    control_plane_api_key: str | None = None
    second_half: str | None = None
    two_part_key_digest: str | None = None
    try:
        two_part_key_request = _two_part_key_request(request)
        lifetime = _lifetime_asked_for(request)
        allowed_source_ranges = (
            normalized_source_ranges(request.allowed_source_ranges)
            if request.allowed_source_ranges is not None
            else None
        )
        refuse_scopes_the_creating_key_does_not_hold(user, request.scopes)
        await refuse_a_lifetime_beyond_the_creating_key(database_session, user, lifetime)
        await refuse_source_ranges_beyond_the_creating_key(
            database_session, user, allowed_source_ranges
        )
        trigger = _api_trigger("/api/v1/control-plane/api-keys/create")
        if two_part_key_request is None:
            (
                control_plane_api_key_row,
                control_plane_api_key,
            ) = await create_control_plane_api_key_row(
                database_session,
                user_id=user.user_id,
                owner_words="of yours",
                name=request.name,
                lifetime=lifetime,
                store_secret_value=request.store_secret_value,
                scopes=request.scopes,
                allowed_source_ranges=allowed_source_ranges,
                trigger=trigger,
                actor=_actor(user),
                client_ip=source_address_of(http_request),
            )
        else:
            agent_key_half_digest, agent_access_ticket = two_part_key_request
            _refuse_a_ticket_that_is_not_accepted(agent_access_ticket, user)
            # Before the confirmation of identity: a request that would be refused
            # anyway never asks for a password first.
            refuse_a_two_part_key_lifetime_outside_the_rule(lifetime, allowed_source_ranges)
            await _confirm_identity_for_access_from_another_address(
                http_request, database_session, user, request.password, allowed_source_ranges
            )
            (
                control_plane_api_key_row,
                second_half,
            ) = await create_two_part_control_plane_api_key_row(
                database_session,
                user_id=user.user_id,
                owner_words="of yours",
                name=request.name,
                agent_key_half_digest=agent_key_half_digest,
                lifetime=lifetime,
                scopes=request.scopes,
                allowed_source_ranges=allowed_source_ranges,
                trigger=trigger,
                actor=_actor(user),
                client_ip=source_address_of(http_request),
            )
            two_part_key_digest = control_plane_api_key_row.key_digest
    except SourceRangesRefused as refused:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(refused)
        ) from refused
    except ControlPlaneApiKeyRefused as refused:
        raise _refusal_response(refused) from refused
    if two_part_key_digest is None:
        await _commit(database_session, "create the control plane API key")
    else:
        await _commit_a_two_part_key(database_session, two_part_key_digest)
    return CreatedControlPlaneApiKey(
        **(
            await _control_plane_api_key_view(database_session, control_plane_api_key_row, user)
        ).model_dump(),
        key=control_plane_api_key,
        key_second_half=second_half,
    )


@router.get("/agent-access-instructions/get", **admin_ui(shared_with_agents()))
async def get_agent_access_instructions(
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CONTROL_PLANE_API_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AgentAccessInstructions:
    """The instructions a person copies and gives to their own AI agent, to connect it
    to the MCP endpoint without creating or copying a key. Calling this changes nothing
    and stores nothing, and the answer holds no key.

    The text is for the agent: it names the control plane's address as this request
    reached it, the MCP endpoint and the calling account, and tells the agent to make
    the first half of a two-part key, to answer with a link, and what to do with the
    code the person brings back. The link opens the confirm page, where the signed-in
    person allows the access (POST /api/v1/control-plane/api-keys/create with
    ``agent_key_half_digest`` and ``agent_access_ticket``). The text carries a fresh
    ticket for the calling account, which works for 15 minutes
    (``agent_access_ticket_expires_at``) and alone opens nothing; each call answers a
    new one, and earlier ones keep working until their own 15 minutes end. The text
    also carries the control plane's root certificate, which is public, so the agent
    checks the control plane's certificate without asking the person for a file."""
    origin = browser_origin_url(http_request, "")
    mcp_endpoint_url = browser_origin_url(http_request, MCP_PATH)
    if origin is None or mcp_endpoint_url is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=operator_message(
                "The agent access instructions were not made.",
                [
                    "this request carried no Host header, so the control plane cannot "
                    "tell which address the agent should connect to"
                ],
                [
                    "Send the request to the control plane's own address, as the "
                    "browser does (for example https://10.0.4.10:3443)."
                ],
            ),
        )
    root = await active_root(database_session)
    if root is None:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail=operator_message(
                "The agent access instructions were not made.",
                [
                    "this control plane has no root certificate yet; it makes one when "
                    "it starts, and the instructions carry it"
                ],
                [
                    "Restart the control plane, then copy the instructions again.",
                    "If this persists: the control plane's startup log names the reason.",
                ],
            ),
        )
    ticket, ticket_expires_at = issue_agent_access_ticket(user.user_id)
    return AgentAccessInstructions(
        instructions_markdown=agent_access_instructions(
            origin=origin,
            mcp_endpoint_url=mcp_endpoint_url,
            username=user.username,
            ticket=ticket,
            ticket_expires_at=ticket_expires_at,
            root_certificate_pem=root.certificate_pem,
        ),
        agent_access_ticket_expires_at=ticket_expires_at,
    )


def _own_key_id(user: User) -> uuid.UUID:
    """The control plane API key this request was made with; 404 for a browser session."""
    if user.control_plane_api_key_id is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                "This request was made with a browser session, not with a control plane API "
                "key, so there is no own key. The account's keys are under Settings → MCP "
                "access (GET /api/v1/control-plane/api-keys/list)."
            ),
        )
    return user.control_plane_api_key_id


async def _own_key_row(database_session: AsyncSession, user: User) -> ControlPlaneApiKeyRow:
    control_plane_api_key_row = await database_session.get(
        ControlPlaneApiKeyRow, _own_key_id(user)
    )
    if control_plane_api_key_row is None:
        raise RuntimeError(
            f"the control plane API key {user.control_plane_api_key_id} authenticated this "
            "request but has no record"
        )
    return control_plane_api_key_row


@router.get("/get-own", **shared_with_agents())
async def get_own_control_plane_api_key(
    # Any key may read itself: what it may do is the first thing its holder has to know.
    user: Annotated[User, Depends(require_user)],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> OwnControlPlaneApiKey:
    """The control plane API key this request is made with: its name, the account it acts
    as, what it may do, and when it stops working. Needs no permission, so a key can check
    at the start of a task that it may do every step: ``permissions`` is what it may use,
    and ``permissions_missing`` is what its account may do and this key may not. A key's
    scopes never change: a missing permission needs a new key, made by a person.
    """
    control_plane_api_key_row = await _own_key_row(database_session, user)
    account_permissions = permissions_of_roles(frozenset(Role(role) for role in user.roles))
    return OwnControlPlaneApiKey(
        control_plane_api_key_id=str(control_plane_api_key_row.control_plane_api_key_id),
        name=control_plane_api_key_row.name,
        username=user.username,
        roles=user.roles,
        scopes=list(control_plane_api_key_row.scopes),
        permissions=sorted(user.permissions),
        permissions_missing=sorted(
            {permission.value for permission in account_permissions} - set(user.permissions)
        ),
        expires_at=control_plane_api_key_row.expires_at,
        allowed_source_ranges=(
            list(control_plane_api_key_row.allowed_source_ranges)
            if control_plane_api_key_row.allowed_source_ranges is not None
            else None
        ),
    )


@router.post("/revoke-own", **audited("control-plane-api-key.revoke"))
async def revoke_own_control_plane_api_key(
    http_request: Request,
    # Any key may revoke itself: giving up access needs no permission.
    user: Annotated[User, Depends(require_user)],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RevokedOwnControlPlaneApiKey:
    """Stop the control plane API key this request is made with from working, for good,
    from the next request on. Needs no permission. Do it as the last step of the work the
    key was made for: every later call with it is refused (401, a repeat of this one
    too), also for anyone else who uses the same key, and it cannot be undone. What was
    started with the key goes on. The key stays in the list as revoked, and the audit
    log records it.
    """
    control_plane_api_key_row = await _own_key_row(database_session, user)
    revoked_at = await revoke_control_plane_api_key_row(
        database_session,
        control_plane_api_key_row,
        trigger=_api_trigger("/api/v1/control-plane/api-keys/revoke-own"),
        actor=_actor(user),
        client_ip=source_address_of(http_request),
    )
    await _commit(database_session, "revoke the control plane API key")
    return RevokedOwnControlPlaneApiKey(
        control_plane_api_key_id=str(control_plane_api_key_row.control_plane_api_key_id),
        name=control_plane_api_key_row.name,
        revoked_at=revoked_at,
    )


async def revoke_control_plane_api_key_row(
    database_session: AsyncSession,
    control_plane_api_key_row: ControlPlaneApiKeyRow,
    *,
    trigger: AuditTrigger,
    actor: UserActor | SystemActor,
    client_ip: str | None,
) -> datetime:
    """Revoke one key and add its audit record, uncommitted: the one place a key is
    revoked, for the routes and the machine command. Returns when it was revoked; a key
    revoked before keeps its moment and gets no second record."""
    if control_plane_api_key_row.revoked_at is not None:
        return control_plane_api_key_row.revoked_at
    revoked_at = datetime.now(UTC)
    control_plane_api_key_row.revoked_at = revoked_at
    # The stored copy goes with the key it was a copy of: the key is dead, and less
    # material lingers. The record, the digest, and the audit trail remain.
    control_plane_api_key_row.encrypted_secret_value = None
    await record_audit(
        database_session,
        action="control-plane-api-key.revoke",
        trigger=trigger,
        actor=actor,
        targets=[_audit_target(control_plane_api_key_row)],
        client_ip=client_ip,
        outcome="succeeded",
    )
    return revoked_at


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
        await revoke_control_plane_api_key_row(
            database_session,
            control_plane_api_key_row,
            trigger=_api_trigger("/api/v1/control-plane/api-keys/revoke"),
            actor=_actor(user),
            client_ip=source_address_of(http_request),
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
