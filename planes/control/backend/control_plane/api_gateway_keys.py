"""Managing the API gateway keys the API gateway accepts.

The control plane owns the lifecycle -- create, revoke, regenerate -- and the API
gateway owns the checking, holding this table in memory and refreshing it from the
same PostgreSQL once a second. One database, no notification channel: a key revoked
here stops being accepted by every gateway instance within about a second.

The SHA-256 digest of a secret is always stored, and it is the only value the API
gateway reads -- the cross-plane digest contract. The secret itself exists in the
body of the creation or regeneration response, exactly once, and nowhere else --
not in a log line, not in an error report package (the access ring records method,
route, status and user, never a response body), and not in any list. The request
bodies here carry only a name or an id, so even a captured request reveals nothing.

An administrator may opt in, per key, at the moment the secret is generated (create
or regenerate -- the only moments a copy exists), to keeping an encrypted copy in
``encrypted_secret_value``: AES-GCM under the same config encryption secret as the
license key, with associated data binding the ciphertext to this purpose. The copy
serves exactly one need -- the playground and the code examples can offer a working
key -- and it is read back only by the per-key administrator command
``reveal-secret``. It is cleared by revocation, and never returned by any list.
Without the opt-in the column stays NULL: the empty cell, and the digest remains the
only thing derived from the secret.

Revocation is the only way a key stops working; there is no delete. A deleted row
would erase who created what and when, and the honest answer to "why does this client
keep failing?" is "its key was revoked on Tuesday", which only an audit trail can give.
A name belongs to its key forever -- revoked included -- so an operator reusing a name
is told so and picks another.
"""

import asyncio
import hashlib
import logging
import uuid
import secrets
import string
from datetime import UTC, datetime
from typing import Annotated
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import (
    holds_permission,
    require_permission,
)
from control_plane.permissions import Permission
from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.database import get_session
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.models import ApiGatewayKeyRow, UserRow
from control_plane.request_identity import AuthenticationMethod
from control_plane.schemas import User
from control_plane.log_expectations import log_expected_exception
from control_plane.admin_ui import admin_ui

_STRICT = ConfigDict(extra="forbid", strict=True)

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/api-gateway/keys", tags=["api gateway keys"])

#: What a key's name may be: the shape a shell, a URL and a human can all carry.
KEY_NAME_PATTERN = r"^[a-z0-9][a-z0-9-]{0,63}$"

#: The fixed head of every key: recognisable in a paste, a log, or a secret scanner.
API_GATEWAY_KEY_SCHEME = "onprem-gw-"

#: The alphabet of a key's random part: letters and digits only, so a key survives a
#: double-click selection, a shell, and a URL without quoting.
_KEY_RANDOM_ALPHABET = string.ascii_letters + string.digits

#: How many random characters a key carries. 32 characters of a 62-character alphabet
#: is about 190 bits -- far past anything guessable, short enough to paste.
_KEY_RANDOM_CHARACTERS = 32

#: The recognisable head of a key, stored for lists: the scheme plus six random
#: characters. Long enough to tell two keys apart at a glance; a fraction of the
#: secret, and not one anyone could use. Fits the 16-character `key_prefix` column.
_KEY_PREFIX_CHARACTERS = 16

#: The single spelling of how a secret becomes the value both planes store and query.
#: One function, because a digest computed two ways is a key nobody can use.
_KEY_DIGEST_ALGORITHM = "sha256"


def hash_api_gateway_key(secret: str) -> str:
    """The digest of one API gateway key secret, as both the control plane and the API gateway
    compute it. The gateway imports nothing from here -- it spells its own query -- so
    this docstring is the contract: lowercase hex SHA-256 of the UTF-8 secret."""
    return hashlib.new(_KEY_DIGEST_ALGORITHM, secret.encode("utf-8")).hexdigest()


def generate_api_gateway_key() -> tuple[str, str, str]:
    """A new secret, its display prefix, and its digest -- for operator and service
    keys alike, so every key the API gateway accepts has one shape."""
    random_part = "".join(
        secrets.choice(_KEY_RANDOM_ALPHABET) for _ in range(_KEY_RANDOM_CHARACTERS)
    )
    secret = f"{API_GATEWAY_KEY_SCHEME}{random_part}"
    return secret, secret[:_KEY_PREFIX_CHARACTERS], hash_api_gateway_key(secret)


# ---------------------------------------------------------------------------
# The opt-in stored copy of the secret
# ---------------------------------------------------------------------------

#: The config encryption key (``control_plane.config_encryption``), shared with the env
#: file versions and kept apart from them by this associated data: a ciphertext written
#: for one purpose fails authentication when read as another.
_API_GATEWAY_KEY_SECRET_ASSOCIATED_DATA = b"onprem-ai:control-plane:api-gateway-key-secret:v1"


def _encrypt_api_gateway_key_secret(secret: str) -> str:
    """The stored copy: ``v1:`` + base64(nonce + AES-GCM ciphertext of the secret)."""
    return encrypt_under_config_encryption_key(
        secret.encode("utf-8"), _API_GATEWAY_KEY_SECRET_ASSOCIATED_DATA
    )


def _decrypt_api_gateway_key_secret(encrypted_secret_value: str) -> str:
    """The secret back from its stored copy, with the complete reason when it cannot.

    Raises ``ValueError`` or ``RuntimeError`` -- never returns a guess -- because a copy
    that cannot be decrypted is a state the caller must be told about, not an empty
    secret.
    """
    return decrypt_under_config_encryption_key(
        encrypted_secret_value, _API_GATEWAY_KEY_SECRET_ASSOCIATED_DATA
    ).decode("utf-8")


class ApiGatewayKeyView(BaseModel):
    """One key as any list shows it: identifying, never usable.

    The two usage fields come from the API gateway's own metrics in VictoriaMetrics, so
    they are None exactly when the metrics could not be asked -- a key nobody has used
    and a key whose usage could not be read are different states, and a column that
    showed 0 for both would hide an outage behind a quiet key.
    """

    model_config = _STRICT

    api_gateway_key_id: str
    name: str
    key_prefix: str
    created_at: datetime
    created_by_username: str
    revoked_at: datetime | None
    # Whether an encrypted copy of the secret exists -- the "stored" cell. A boolean
    # and nothing more: it tells a list which keys the reveal command can serve,
    # and it is usable by nobody.
    secret_stored: bool
    # Why the signed-in user cannot read this key back with reveal-secret, in operator
    # words; None exactly when they can. The page disables Show Key with this reason.
    secret_unavailable_reason: str | None
    # Why the signed-in user cannot regenerate this key, in operator words; None
    # exactly when they can. The page disables Regenerate with this reason.
    regenerate_unavailable_reason: str | None
    # Why the signed-in user cannot revoke this key, in operator words; None exactly
    # when they can. The page disables Revoke with this reason.
    revoke_unavailable_reason: str | None
    last_used_at: datetime | None = None
    total_tokens: int | None = None


class CreatedApiGatewayKey(ApiGatewayKeyView):
    """A key together with its secret, exactly once.

    This is the only response in the system that carries the secret as a matter of
    course: it is not logged, and not returned again -- except by the administrator's
    explicit, per-key reveal of an opted-in stored copy.
    """

    model_config = _STRICT

    key: str


class ApiGatewayKeyListResponse(BaseModel):
    model_config = _STRICT

    api_gateway_keys: list[ApiGatewayKeyView]


class CreateApiGatewayKeyRequest(BaseModel):
    """A name, and whether to keep an encrypted copy of the secret.

    There is deliberately no field for supplying a secret: an operator-chosen key is
    a password an operator chose, and this plane refuses to store low-entropy secrets
    under the name of an API gateway key. ``store_secret_value`` is the opt-in, off by
    default: the only moment a copy exists to store is this one, when the secret is
    generated here.
    """

    model_config = _STRICT

    name: Annotated[
        str,
        Field(
            pattern=KEY_NAME_PATTERN,
            description=(
                "The key's name: lowercase letters, digits and hyphens, up to 64 "
                "characters, for example 'ci-model-test'. A name belongs to one key "
                "forever, revoked included: a name already taken is refused with 409 "
                "naming the key that holds it. The API gateway's usage figures and the "
                "audit log name the key by it."
            ),
        ),
    ]
    store_secret_value: bool = Field(
        default=False,
        description=(
            "Keep an AES-GCM-encrypted copy of the secret so the playground and the "
            "code examples can offer this key. Off by default; when off, the secret "
            "exists only in this request's response."
        ),
    )


class RevokeApiGatewayKeyRequest(BaseModel):
    model_config = _STRICT

    api_gateway_key_id: str = Field(
        description=(
            "The UUID of the API gateway key to revoke, from the api_gateway_key_id "
            "field of GET /api/v1/api-gateway/keys/list. A malformed id or an id no "
            "key has is refused."
        )
    )


class RegenerateApiGatewayKeyRequest(BaseModel):
    """A new secret for a key, and optionally a change to its storage choice.

    ``store_secret_value`` left unset keeps the key's current choice; set it to
    change it -- regenerating with it on is the documented way to start keeping a
    copy (the old secret cannot be recovered to store), and with it off is the way
    to stop.
    """

    model_config = _STRICT

    api_gateway_key_id: str = Field(
        description=(
            "The UUID of the API gateway key to give a new secret, from the "
            "api_gateway_key_id field of GET /api/v1/api-gateway/keys/list. Its old "
            "secret stops working at once, for every client that uses it; a revoked key "
            "is refused."
        )
    )
    store_secret_value: bool | None = Field(
        default=None,
        description=(
            "Keep an encrypted copy of the new secret. Unset keeps this key's "
            "current storage choice."
        ),
    )


class RevealApiGatewayKeySecretRequest(BaseModel):
    model_config = _STRICT

    api_gateway_key_id: str = Field(
        description=(
            "The UUID of the API gateway key whose stored secret to show, from "
            "GET /api/v1/api-gateway/keys/list; only a key created or regenerated with "
            "store_secret_value has one (its secret_stored is true)."
        )
    )


class RevealedApiGatewayKeySecret(BaseModel):
    """The secret of one key, by an administrator's explicit act.

    Minimal on purpose: the name, to confirm which key was revealed, and the
    secret. Every other field is already in the list, and a smaller response is a
    smaller thing to log by mistake.
    """

    model_config = _STRICT

    name: str
    key: str


_BROWSER_SESSION_REQUIRED_REASON = (
    "This needs signing in to the control plane in a browser; a control plane API "
    "key cannot do it."
)


def _secret_unavailable_reason(row: ApiGatewayKeyRow, user: User) -> str | None:
    """Why ``user`` cannot read this key back, in operator words; None when they can.
    The same conditions the reveal-secret command refuses on."""
    if not holds_permission(user, Permission.API_GATEWAY_KEYS_REVEAL):
        return (
            f"Showing an API gateway key needs the permission "
            f"{Permission.API_GATEWAY_KEYS_REVEAL.value} (the Administrator role): reading "
            "it lets the reader use the key."
        )
    if user.authentication_method is not AuthenticationMethod.SESSION:
        return _BROWSER_SESSION_REQUIRED_REASON
    if row.revoked_at is not None:
        return (
            "This API gateway key is revoked; its stored copy was deleted with the "
            "revocation."
        )
    if row.encrypted_secret_value is None:
        return (
            "This API gateway key was made without 'Store API secret value', so only "
            "its digest is kept and the key cannot be shown again. Regenerate it with "
            "that option on if you need to read it back."
        )
    return None


def _regenerate_unavailable_reason(row: ApiGatewayKeyRow, user: User) -> str | None:
    """Why ``user`` cannot regenerate this key, in operator words; None when they can.
    The same conditions the regenerate command refuses on."""
    if not holds_permission(user, Permission.API_GATEWAY_KEYS_WRITE):
        return (
            f"Regenerating an API gateway key needs the permission "
            f"{Permission.API_GATEWAY_KEYS_WRITE.value} (the Administrator role)."
        )
    if user.authentication_method is not AuthenticationMethod.SESSION:
        return _BROWSER_SESSION_REQUIRED_REASON
    if row.revoked_at is not None:
        return (
            "This API gateway key is revoked and is not regenerated; create a new key "
            "so the audit trail keeps the two lifetimes apart."
        )
    return None


def _revoke_unavailable_reason(row: ApiGatewayKeyRow, user: User) -> str | None:
    """Why ``user`` cannot revoke this key, in operator words; None when they can.
    The same conditions the revoke command refuses on (revoking a revoked key is
    accepted there as a no-op, and offered nowhere)."""
    if not holds_permission(user, Permission.API_GATEWAY_KEYS_WRITE):
        return (
            f"Revoking an API gateway key needs the permission "
            f"{Permission.API_GATEWAY_KEYS_WRITE.value} (the Administrator role)."
        )
    if row.revoked_at is not None:
        return "This API gateway key is already revoked."
    return None


async def _key_view(
    database_session: AsyncSession, row: ApiGatewayKeyRow, user: User
) -> ApiGatewayKeyView:
    created_by = await database_session.get(UserRow, row.created_by_user_id)
    return ApiGatewayKeyView(
        api_gateway_key_id=str(row.api_gateway_key_id),
        name=row.name,
        key_prefix=row.key_prefix,
        created_at=row.created_at,
        created_by_username=created_by.username if created_by is not None else "<removed user>",
        revoked_at=row.revoked_at,
        secret_stored=row.encrypted_secret_value is not None,
        secret_unavailable_reason=_secret_unavailable_reason(row, user),
        regenerate_unavailable_reason=_regenerate_unavailable_reason(row, user),
        revoke_unavailable_reason=_revoke_unavailable_reason(row, user),
    )


async def _require_key(
    database_session: AsyncSession, api_gateway_key_id: str
) -> ApiGatewayKeyRow:
    try:
        parsed = UUID(api_gateway_key_id)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"api_gateway_key_id {api_gateway_key_id!r} is not a valid API gateway key id: "
                "it must be the id the creation response or the key list shows"
            ),
        ) from exc
    row = await database_session.get(ApiGatewayKeyRow, parsed)
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No API gateway key with id {api_gateway_key_id} exists.",
        )
    return row


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_api_gateway_keys(
    request: Request,
    _authenticated_user: Annotated[User, Depends(require_permission(Permission.API_GATEWAY_KEYS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
    include_revoked: Annotated[
        bool,
        Query(
            description=(
                "True to list revoked API gateway keys as well; false (the default) "
                "lists only keys that still work."
            )
        ),
    ] = False,
    include_system: Annotated[
        bool,
        Query(
            description=(
                "True to list the control plane's own service keys as well (named "
                "service-<service>, created by the system user, used by the smoke "
                "tests and the playground); false (the default) lists only keys "
                "operators made."
            )
        ),
    ] = False,
) -> ApiGatewayKeyListResponse:
    """The keys, with who created them and when: active operator keys only, unless
    ``include_revoked`` asks for the revoked ones too and ``include_system`` for the
    control plane's own service keys (the ones the system user created).

    Reading is open to any signed-in operator -- knowing which keys exist is diagnosis
    ("is this the client whose key we revoked?"), while making and unmaking keys is an
    administrator's act.
    """
    query = select(ApiGatewayKeyRow).order_by(
        ApiGatewayKeyRow.created_at, ApiGatewayKeyRow.name
    )
    if not include_revoked:
        query = query.where(ApiGatewayKeyRow.revoked_at.is_(None))
    if not include_system:
        query = query.where(
            ApiGatewayKeyRow.created_by_user_id.not_in(
                select(UserRow.user_id).where(UserRow.account_kind == "service-account")
            )
        )
    rows = (await database_session.scalars(query)).all()
    views = [await _key_view(database_session, row, _authenticated_user) for row in rows]
    await _enrich_with_reported_usage(request, views)
    return ApiGatewayKeyListResponse(api_gateway_keys=views)


@router.post("/create", status_code=status.HTTP_201_CREATED, **admin_ui(audited("api-gateway-key.create")))
async def create_api_gateway_key(
    request: CreateApiGatewayKeyRequest,
    _administrator: Annotated[User, Depends(require_permission(Permission.API_GATEWAY_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> CreatedApiGatewayKey:
    """Make a key. The secret in this response is the only copy that will ever exist
    -- unless the administrator opted in to an encrypted one, which only the
    per-key reveal command reads back.

    A browser session and a control plane API key holding api-gateway-keys:write make
    the same key: an agent that deployed a model makes the key it tests the model with
    through the API gateway. The key's creator is the account the control plane API key
    acts as, and the audit record also names the control plane API key itself. An API
    gateway key reaches only the API gateway; it never reaches the control plane's API.
    The API gateway reads new keys once a second: for about 2 seconds after this answer
    it can refuse the key with HTTP 401, so wait or retry before calling the key wrong.
    A name is taken once and forever, so a retried create is refused with 409 naming
    the key that holds it."""
    existing = await database_session.scalar(
        select(ApiGatewayKeyRow).where(ApiGatewayKeyRow.name == request.name)
    )
    if existing is not None:
        state = "a revoked" if existing.revoked_at is not None else "an active"
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The name {request.name!r} already belongs to {state} API gateway key created "
                f"at {existing.created_at.isoformat()}. Names are kept forever -- revoked "
                "included -- so an operator can always tell which key did what; choose "
                "another name."
            ),
        )
    # The acting administrator's row, for who-created-what. The public User the
    # dependency returns deliberately carries no ids; the username is unique, so the
    # row is one query away on this rare path.
    creator = await database_session.scalar(
        select(UserRow).where(UserRow.username == _administrator.username)
    )
    if creator is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The acting administrator {_administrator.username!r} no longer exists, "
                "so there is nobody to record as this key's creator."
            ),
        )
    secret, prefix, digest = generate_api_gateway_key()
    # The stored copy, when the administrator asked for one, is computed before the
    # row is written so digest and ciphertext land in the same commit: a copy that
    # disagrees with the digest would serve examples that fail at the gateway.
    encrypted_secret_value = (
        await asyncio.to_thread(_encrypt_api_gateway_key_secret, secret)
        if request.store_secret_value
        else None
    )
    row = ApiGatewayKeyRow(
        api_gateway_key_id=uuid.uuid4(),
        name=request.name,
        key_prefix=prefix,
        key_digest=digest,
        encrypted_secret_value=encrypted_secret_value,
        created_by_user_id=creator.user_id,
        created_at=datetime.now(UTC),
    )
    database_session.add(row)
    # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="api-gateway-key.create",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/api-gateway/keys/create",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_administrator),
        targets=[AuditTarget(kind="api-gateway-key", id=str(row.api_gateway_key_id))],
        parameters={"name": request.name},
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Could not store the API gateway key: the control plane failed while "
                "writing its records. An error report has been generated; "
                "contact support with the error report id in this response."
            ),
        ) from exc
    await database_session.refresh(row)
    # The prefix, never the secret: an operator grepping logs finds the key this line
    # is about without the log line being able to authenticate anything.
    return CreatedApiGatewayKey(
        **(await _key_view(database_session, row, _administrator)).model_dump(),
        key=secret,
    )


@router.post("/revoke", **admin_ui(audited("api-gateway-key.revoke")))
async def revoke_api_gateway_key(
    request: RevokeApiGatewayKeyRequest,
    _administrator: Annotated[User, Depends(require_permission(Permission.API_GATEWAY_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ApiGatewayKeyView:
    """Stop a key from working at every API gateway, within about 2 seconds.

    Idempotent: revoking a revoked key returns the key as it is, because the state the
    caller asked for is already the truth.
    """
    row = await _require_key(database_session, request.api_gateway_key_id)
    if row.revoked_at is None:
        row.revoked_at = datetime.now(UTC)
        # The stored copy goes with the secret it was a copy of: the secret is dead,
        # and less material lingers. The row, the digest, and the audit trail remain.
        row.encrypted_secret_value = None
        # The audit record joins this transaction.
        await record_audit(
            database_session,
            action="api-gateway-key.revoke",
            trigger=AuditTrigger(
                kind="api",
                context={
                    "method": "POST",
                    "route": "/api/v1/api-gateway/keys/revoke",
                    "request_id": str(uuid.uuid4()),
                },
            ),
            actor=UserActor.of(_administrator),
            targets=[
                AuditTarget(kind="api-gateway-key", id=str(row.api_gateway_key_id)),
            ],
            outcome="succeeded",
        )
        try:
            await database_session.commit()
        except Exception as exc:
            await database_session.rollback()
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail=(
                    "Could not revoke the API gateway key: the control plane failed "
                    "while writing its records. An error report has been "
                    "generated; contact support with the error report id in "
                    "this response."
                ),
            ) from exc
    return await _key_view(database_session, row, _administrator)


@router.post("/regenerate", **admin_ui(audited("api-gateway-key.regenerate")))
async def regenerate_api_gateway_key(
    request: RegenerateApiGatewayKeyRequest,
    _administrator: Annotated[User, Depends(require_permission(Permission.API_GATEWAY_KEYS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> CreatedApiGatewayKey:
    """Give a key a new secret under the same name.

    The old secret stops working the moment this commits -- there is no grace period,
    because the one reason to regenerate is that the old secret is somewhere it should
    not be. A revoked key is not regenerated; make a new one, so the audit trail keeps
    the two lifetimes apart. Like create, open to a browser session and to a control
    plane API key holding api-gateway-keys:write.
    """
    row = await _require_key(database_session, request.api_gateway_key_id)
    if row.revoked_at is not None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The API gateway key {row.name!r} was revoked at {row.revoked_at.isoformat()} and "
                "is not regenerated; create a new key so the audit trail keeps the two "
                "lifetimes apart."
            ),
        )
    # Unset keeps the key's storage choice; set changes it -- the two ways an
    # administrator moves a key into or out of keeping a stored copy, since the only
    # moment a secret exists to store is this one.
    keep_stored_copy = (
        row.encrypted_secret_value is not None
        if request.store_secret_value is None
        else request.store_secret_value
    )
    secret, prefix, digest = generate_api_gateway_key()
    encrypted_secret_value = (
        await asyncio.to_thread(_encrypt_api_gateway_key_secret, secret)
        if keep_stored_copy
        else None
    )
    row.key_prefix = prefix
    row.key_digest = digest
    row.encrypted_secret_value = encrypted_secret_value
    # The audit record joins this transaction.
    await record_audit(
        database_session,
        action="api-gateway-key.regenerate",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/api-gateway/keys/regenerate",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(_administrator),
        targets=[
            AuditTarget(kind="api-gateway-key", id=str(row.api_gateway_key_id)),
        ],
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Could not regenerate the API gateway key: the control plane failed "
                "while writing its records. An error report has been "
                "generated; contact support with the error report id in this "
                "response."
            ),
        ) from exc
    await database_session.refresh(row)
    return CreatedApiGatewayKey(
        **(await _key_view(database_session, row, _administrator)).model_dump(),
        key=secret,
    )


@router.post("/reveal-secret", **admin_ui(audited("api-gateway-key.reveal-secret")))
async def reveal_api_gateway_key_secret(
    request: RevealApiGatewayKeySecretRequest,
    _administrator: Annotated[User, Depends(require_permission(Permission.API_GATEWAY_KEYS_REVEAL))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RevealedApiGatewayKeySecret:
    """The stored copy of one key's secret, back out, by an administrator's act.

    This is the one command that returns a stored secret, and it is shaped to be the
    smallest such surface there is: one key per call, administrators only, refused
    for revoked keys and for keys whose administrator never opted in. The name, and
    never the secret, is what the log line carries -- until the audit log lands and
    the reveal joins its inventory as who revealed which key's secret, when.
    """
    row = await _require_key(database_session, request.api_gateway_key_id)
    if row.revoked_at is not None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The API gateway key {row.name!r} was revoked at {row.revoked_at.isoformat()}; "
                "its stored copy was cleared with the revocation. Create a new key with "
                "'Store API secret value' if you need one the playground can offer."
            ),
        )
    if row.encrypted_secret_value is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"No stored copy of API gateway key {row.name!r} exists -- 'Store API secret "
                "value' was not chosen when its secret was generated, and the secret "
                "cannot be recovered afterwards. Regenerate the key with the choice "
                "made to keep one."
            ),
        )
    try:
        secret = await asyncio.to_thread(
            _decrypt_api_gateway_key_secret, row.encrypted_secret_value
        )
    except (RuntimeError, ValueError) as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The stored copy of API gateway key {row.name!r} cannot be read: the "
                "control plane's encryption secret does not unlock it. The API "
                "gateway still accepts this key -- only the stored copy is "
                "affected. Restore the control plane's encryption secret, or "
                "regenerate the key with 'Store API secret value' to write a "
                "fresh copy."
            ),
        ) from exc
    # The name, never the secret: this line is the paper trail until the audit log
    # records the reveal properly.
    logger.info(
        "Revealed the stored API gateway key secret of %r to administrator %r",
        row.name,
        _administrator.username,
    )
    return RevealedApiGatewayKeySecret(name=row.name, key=secret)


async def _enrich_with_reported_usage(
    request: Request, views: list[ApiGatewayKeyView]
) -> None:
    """Fill each key's last-used and total-tokens from the gateway's own metrics.

    The counts are the API gateway's -- the same series it pushes to VictoriaMetrics,
    labelled by key name, so no request ever crosses a plane to answer "when did this
    key last work?". Failure to ask leaves the fields None and says why in the log: the
    list itself must not fail because the metrics store is unreachable, and a None is
    honest where a zero would be a lie.
    """
    from control_plane.victoria_metrics import VictoriaMetricsQueries, get_victoria_metrics_queries

    queries: VictoriaMetricsQueries | None = get_victoria_metrics_queries(request)
    if queries is None or not views:
        return
    try:
        totals, last_used = await asyncio.gather(
            queries.sum_by_key("onprem_ai_api_gateway_tokens_total"),
            queries.last_sample_by_key("onprem_ai_api_gateway_requests_total"),
        )
    except Exception as error:  # noqa: BLE001 -- the reason is preserved verbatim below
        log_expected_exception(
            "Could not read API gateway key usage from VictoriaMetrics (%s): %s -- the key list "
            "shows no usage columns rather than zeros that would mean 'never used'",
            type(error).__name__,
            error,
        )
        return
    for view in views:
        view.last_used_at = last_used.get(view.name)
        view.total_tokens = totals.get(view.name)
