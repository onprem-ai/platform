"""A control plane API key provided to the deployment, applied at every start.

A provisioning system that installs a control plane and operates it with no person
signing in needs API access from the first start. It makes a control plane API key
itself (``onprem-cp-`` and random characters, kept in its own secret store), and
gives the deployment only the key's digest, as a file, with four settings:

``PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE``
    The file holding the key's digest: the lowercase hex SHA-256 of the key's UTF-8
    bytes, 64 characters, the one spelling of ``control_plane.auth.
    hash_control_plane_api_key`` (``printf %s "$KEY" | sha256sum``). Unset, nothing
    here runs: the path is off unless the deployment switches it on.
``PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME``
    The account the key acts as, with that account's permissions.
``PROVISIONED_CONTROL_PLANE_API_KEY_NAME``
    The key's name in the list, under the same rule as every key's name.
``PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR``
    ``true`` creates the account as a local administrator without a password when no
    account has the name, the way ``recovery sign-in-link --create-administrator``
    does; an existing account is used as it is.

Every control-plane backend instance applies them at its start, before it serves:
when no key has the digest, the key's row is created and recorded in the audit log
(``control-plane-api-key.create``, the control plane acting for the deployment);
when the row exists, nothing changes. Instances starting together take one
PostgreSQL advisory lock for it, so exactly one row and one audit record exist.

The key itself never reaches the control plane: the row holds the digest and no
display prefix (``key_prefix`` is NULL) and no stored copy. It never expires; it stops
working when it is revoked, under Settings, MCP access, like any key. A row once
created belongs to the control plane's records, not to the file: removing the
setting or changing the file leaves the row as it is (a revoked key stays revoked,
a working key keeps working until it is revoked). A changed digest under a name the
account already uses is refused, so a rotation names its new key with a new name and
the operator revokes the old one.

A setting that cannot be used stops the start with every reason and the next step,
as the deployment's single sign-on settings do; the digest file's content never
reaches the message.
"""

import asyncio
import logging
import re
import uuid
from datetime import UTC, datetime
from pathlib import Path

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTarget, AuditTrigger, SystemActor
from control_plane.config import Settings
from control_plane.control_plane_api_keys import (
    ControlPlaneApiKeyRefused,
    add_control_plane_api_key_row,
    refuse_scopes_outside_the_vocabulary,
    refuse_a_control_plane_api_key_name_outside_the_rule,
    refuse_a_taken_control_plane_api_key_name,
)
from control_plane.models import ControlPlaneApiKeyRow, UserRoleRow, UserRow
from control_plane.permissions import KEY_SCOPE_ALL_OF_ACCOUNT, Role

logger = logging.getLogger("control_plane.provisioned_control_plane_api_key")

#: The shape of ``hash_control_plane_api_key``'s answer, and the only one accepted.
_DIGEST_PATTERN = re.compile(r"^[0-9a-f]{64}$")

#: The advisory lock instances starting together take while they apply the key (the
#: ASCII bytes of "cpapikey"), so the check and the insert happen once.
PROVISIONED_CONTROL_PLANE_API_KEY_ADVISORY_LOCK_KEY = 0x63706170696B6579

_TRIGGER = AuditTrigger(
    kind="internal", context={"function": "control_plane.provisioned_control_plane_api_key"}
)


class ProvisionedControlPlaneApiKeyError(RuntimeError):
    """The deployment's provided control plane API key cannot be applied; the message
    says why and what to change, and carries no part of the digest file."""


class ProvisionedControlPlaneApiKey(BaseModel):
    """The provided key's settings, validated: what is applied."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    key_digest: str
    username: str
    name: str
    create_administrator: bool
    #: What the key may do within its account's roles.
    scopes: tuple[str, ...]


class ProvisionedControlPlaneApiKeyOutcome(BaseModel):
    """What applying the provided key did, for the start's log line."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    control_plane_api_key_id: uuid.UUID
    created: bool
    created_administrator: bool
    revoked: bool


def _read_digest_file(path: str) -> str:
    """The digest file's content, stripped. Raises with the operating system's reason."""
    try:
        return Path(path).read_text(encoding="utf-8").strip()
    except (OSError, UnicodeDecodeError) as exc:
        raise ProvisionedControlPlaneApiKeyError(
            f"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE cannot be used: {path} cannot be "
            f"read ({type(exc).__name__}): {exc}. Mount the file holding the control plane "
            "API key's digest at that path, or unset the variable."
        ) from exc


async def read_provisioned_control_plane_api_key(
    control_plane_settings: Settings,
) -> ProvisionedControlPlaneApiKey | None:
    """The provided key's settings, or None when the deployment provides no key.

    Raises ``ProvisionedControlPlaneApiKeyError`` with every reason the settings cannot
    be used. The digest file is real disk I/O on an unknown mount, so it is read off
    the event loop.
    """
    digest_file = control_plane_settings.provisioned_control_plane_api_key_digest_file
    username = control_plane_settings.provisioned_control_plane_api_key_username
    name = control_plane_settings.provisioned_control_plane_api_key_name
    if digest_file is None:
        stray = [
            variable
            for variable, value in (
                ("PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME", username),
                ("PROVISIONED_CONTROL_PLANE_API_KEY_NAME", name),
                (
                    "PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR",
                    control_plane_settings.provisioned_control_plane_api_key_create_administrator
                    or None,
                ),
                (
                    "PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES",
                    control_plane_settings.provisioned_control_plane_api_key_scopes,
                ),
            )
            if value is not None
        ]
        if stray:
            raise ProvisionedControlPlaneApiKeyError(
                f"{', '.join(stray)} {'is' if len(stray) == 1 else 'are'} set but "
                "PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE is not, so no control plane "
                "API key is provided. Set the digest file too, or unset the others."
            )
        return None
    failures: list[str] = []
    key_digest = await asyncio.to_thread(_read_digest_file, digest_file)
    if not key_digest:
        failures.append(
            f"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE ({digest_file}) is empty. Write "
            "the control plane API key's digest into it (on a machine installed with "
            "install.sh, secrets/control_plane_api_key_digest in the control plane's "
            "folder), or unset the variable."
        )
    elif _DIGEST_PATTERN.fullmatch(key_digest) is None:
        failures.append(
            f"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE ({digest_file}) does not hold a "
            "control plane API key's digest: it must be exactly 64 lowercase hexadecimal "
            "characters, the SHA-256 of the key (printf %s \"$KEY\" | sha256sum), never the "
            "key itself."
        )
    if username is None:
        failures.append(
            "PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME is not set: name the account the key "
            "acts as."
        )
    if name is None:
        failures.append(
            "PROVISIONED_CONTROL_PLANE_API_KEY_NAME is not set: name the key after the "
            "system that holds it."
        )
    else:
        try:
            refuse_a_control_plane_api_key_name_outside_the_rule(name)
        except ControlPlaneApiKeyRefused as refused:
            failures.append(f"PROVISIONED_CONTROL_PLANE_API_KEY_NAME: {refused}")
    raw_scopes = control_plane_settings.provisioned_control_plane_api_key_scopes
    scopes = (
        [KEY_SCOPE_ALL_OF_ACCOUNT]
        if raw_scopes is None
        else [scope.strip() for scope in raw_scopes.split(",") if scope.strip()]
    )
    try:
        refuse_scopes_outside_the_vocabulary(scopes)
    except ControlPlaneApiKeyRefused as refused:
        failures.append(f"PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES: {refused}")
    if failures:
        raise ProvisionedControlPlaneApiKeyError(
            "The control plane API key provided to this deployment cannot be applied: "
            + " ".join(failures)
        )
    assert username is not None and name is not None
    return ProvisionedControlPlaneApiKey(
        key_digest=key_digest,
        username=username,
        name=name,
        create_administrator=(
            control_plane_settings.provisioned_control_plane_api_key_create_administrator
        ),
        scopes=tuple(scopes),
    )


async def _account(
    database_session: AsyncSession, provisioned: ProvisionedControlPlaneApiKey
) -> tuple[UserRow, bool]:
    """The account the key acts as, and whether it was created now (flushed)."""
    user_row = await database_session.scalar(
        select(UserRow).where(UserRow.username == provisioned.username)
    )
    if user_row is None or user_row.account_kind == "service-account":
        if user_row is not None or not provisioned.create_administrator:
            raise ProvisionedControlPlaneApiKeyError(
                "The control plane API key provided to this deployment cannot be applied: "
                f"no account is named {provisioned.username!r} "
                "(PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME). Name an existing account, or "
                "set PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR=true to create "
                "it as a local administrator without a password."
            )
        user_row = UserRow(
            user_id=uuid.uuid4(),
            username=provisioned.username,
            email=None,
            password_hash=None,
            is_active=True,
            account_kind="person",
            created_at=datetime.now(UTC),
        )
        database_session.add(user_row)
        await database_session.flush()
        database_session.add(UserRoleRow(user_id=user_row.user_id, role=Role.ADMINISTRATOR.value))
        await database_session.flush()
        return user_row, True
    if not user_row.is_active:
        raise ProvisionedControlPlaneApiKeyError(
            "The control plane API key provided to this deployment cannot be applied: the "
            f"account {provisioned.username!r} is deactivated. Reactivate it under "
            "Configuration → Access → Users, or name another account in "
            "PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME."
        )
    return user_row, False


async def _row_with_the_digest(
    database_session: AsyncSession, provisioned: ProvisionedControlPlaneApiKey
) -> ControlPlaneApiKeyRow | None:
    return await database_session.scalar(
        select(ControlPlaneApiKeyRow).where(
            ControlPlaneApiKeyRow.key_digest == provisioned.key_digest
        )
    )


async def _apply_once(
    database_session: AsyncSession, provisioned: ProvisionedControlPlaneApiKey
) -> ProvisionedControlPlaneApiKeyOutcome:
    if database_session.get_bind().dialect.name == "postgresql":
        await database_session.execute(
            sa.text("SELECT pg_advisory_xact_lock(:key)"),
            {"key": PROVISIONED_CONTROL_PLANE_API_KEY_ADVISORY_LOCK_KEY},
        )
    existing = await _row_with_the_digest(database_session, provisioned)
    if existing is not None:
        owner = await database_session.get(UserRow, existing.user_id)
        owner_username = owner.username if owner is not None else None
        if list(existing.scopes) != list(provisioned.scopes):
            raise ProvisionedControlPlaneApiKeyError(
                "The control plane API key provided to this deployment cannot be applied: "
                f"its key {existing.name!r} holds the scopes {', '.join(existing.scopes)}, "
                f"and PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES now names "
                f"{', '.join(provisioned.scopes)}. A key's scopes are set when it is made "
                "and never changed: set the variable back, or provide a new key (a new "
                "digest under a new name) with the new scopes and revoke the old one under "
                "Settings → MCP access."
            )
        if owner_username != provisioned.username or existing.name != provisioned.name:
            raise ProvisionedControlPlaneApiKeyError(
                "The control plane API key provided to this deployment cannot be applied: "
                f"its digest is already the key {existing.name!r} of the account "
                f"{owner_username!r}, not {provisioned.name!r} of {provisioned.username!r}. "
                "A key acts as one account under one name; set "
                "PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME and _NAME to those, or provide "
                "a new key."
            )
        outcome = ProvisionedControlPlaneApiKeyOutcome(
            control_plane_api_key_id=existing.control_plane_api_key_id,
            created=False,
            created_administrator=False,
            revoked=existing.revoked_at is not None,
        )
        # Nothing to write: the transaction (and the advisory lock with it) ends here.
        await database_session.rollback()
        return outcome
    user_row, created_administrator = await _account(database_session, provisioned)
    try:
        await refuse_a_taken_control_plane_api_key_name(
            database_session,
            user_id=user_row.user_id,
            name=provisioned.name,
            owner_words=f"of {provisioned.username!r}",
        )
    except ControlPlaneApiKeyRefused as refused:
        if await _row_with_the_digest(database_session, provisioned) is not None:
            # Another instance created it between the two reads (where no advisory
            # lock serializes the starts): its result is this one's.
            await database_session.rollback()
            return await _apply_once(database_session, provisioned)
        raise ProvisionedControlPlaneApiKeyError(
            "The control plane API key provided to this deployment cannot be applied: it is "
            f"a new key, under a name in use. {refused} Give the new key a new name in "
            "PROVISIONED_CONTROL_PLANE_API_KEY_NAME, and revoke the old key under "
            "Settings → MCP access once nothing uses it."
        ) from refused
    row = await add_control_plane_api_key_row(
        database_session,
        user_id=user_row.user_id,
        name=provisioned.name,
        key_prefix=None,
        key_digest=provisioned.key_digest,
        encrypted_secret_value=None,
        lifetime_days=None,
        scopes=list(provisioned.scopes),
        trigger=_TRIGGER,
        actor=SystemActor(),
        # The control plane's own act at start: no request, so no address.
        client_ip=None,
        parameters={
            "name": provisioned.name,
            "username": provisioned.username,
            "created_administrator": created_administrator,
            "store_secret_value": False,
            "lifetime_days": None,
            "scopes": list(provisioned.scopes),
        },
        additional_targets=[AuditTarget(kind="user", id=str(user_row.user_id))],
    )
    await database_session.commit()
    return ProvisionedControlPlaneApiKeyOutcome(
        control_plane_api_key_id=row.control_plane_api_key_id,
        created=True,
        created_administrator=created_administrator,
        revoked=False,
    )


async def apply_provisioned_control_plane_api_key(
    control_plane_settings: Settings,
    database_sessions: async_sessionmaker[AsyncSession],
) -> ProvisionedControlPlaneApiKeyOutcome | None:
    """Create the provided key's row when no key has its digest; None when the
    deployment provides no key. Raises ``ProvisionedControlPlaneApiKeyError`` when the
    settings cannot be applied.

    Safe for instances starting together: on PostgreSQL an advisory lock serializes
    them; elsewhere (and as a second guard) a unique conflict from an instance that won
    the race is answered by applying again, which then finds the row.
    """
    provisioned = await read_provisioned_control_plane_api_key(control_plane_settings)
    if provisioned is None:
        return None
    async with database_sessions() as database_session:
        try:
            outcome = await _apply_once(database_session, provisioned)
        except IntegrityError as first_conflict:
            await database_session.rollback()
            logger.info(
                "Another control-plane backend instance applied the provided control plane "
                "API key at the same moment (%s); reading its result",
                type(first_conflict).__name__,
            )
            outcome = await _apply_once(database_session, provisioned)
    if outcome.created:
        logger.info(
            "Created the control plane API key %r provided to this deployment, acting as "
            "%r%s",
            provisioned.name,
            provisioned.username,
            " (created as a local administrator)" if outcome.created_administrator else "",
        )
    elif outcome.revoked:
        logger.warning(
            "The control plane API key %r provided to this deployment is revoked, so it "
            "does not work; it stays revoked. Provide a new key under a new name in "
            "PROVISIONED_CONTROL_PLANE_API_KEY_NAME to restore access.",
            provisioned.name,
        )
    return outcome
