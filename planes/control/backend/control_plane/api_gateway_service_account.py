"""The API gateway's service account and its control plane API key.

The gateway submits its error reports to the control plane
(``POST /api/v1/error-reports/submit``) with a key of its own. The installer generates the
key: the gateway receives the key itself (the secret
``api_gateway_outbound_control_plane_api_key``), and the control plane receives only its
digest (the secret ``api_gateway_control_plane_api_key_digest``, named by
``API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE``).

At every start this module makes sure that:

- the service account ``api-gateway`` exists, holding exactly the Error report
  submitter role: the account reads nothing, so a leaked gateway key can only submit
  error reports;
- the key with that digest exists, owned by the account, scoped to
  ``error-reports:submit``, never expiring;
- any other unrevoked key of the account is revoked: the installer made a new key, and
  the one it replaced must stop working.

Every key it makes or revokes is audited with the system actor; an account it creates
is recorded with its first key. The setting unset (a development
run without the secret) applies nothing: the gateway then has no key and keeps its
reports in its log, saying so.
"""

import asyncio
import logging
import re
import uuid
from datetime import UTC, datetime
from pathlib import Path

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy import delete, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, record_audit
from control_plane.config import Settings
from control_plane.control_plane_api_keys import add_control_plane_api_key_row
from control_plane.models import ControlPlaneApiKeyRow, UserRoleRow, UserRow
from control_plane.permissions import Permission, Role

logger = logging.getLogger("uvicorn.error")

API_GATEWAY_SERVICE_ACCOUNT_USERNAME = "api-gateway"
#: The key's name in the key list: what holds it and what it is for.
API_GATEWAY_CONTROL_PLANE_API_KEY_NAME = "api-gateway-error-reports"
API_GATEWAY_CONTROL_PLANE_API_KEY_SCOPES = (Permission.ERROR_REPORTS_SUBMIT.value,)
_DIGEST_PATTERN = re.compile(r"^[0-9a-f]{64}$")
#: Taken by instances starting together (the ASCII bytes of "gwapikey").
API_GATEWAY_SERVICE_ACCOUNT_ADVISORY_LOCK_KEY = 0x677761706B6579
_TRIGGER = AuditTrigger(
    kind="internal", context={"function": "control_plane.api_gateway_service_account"}
)


class ApiGatewayServiceAccountError(RuntimeError):
    """The gateway's key cannot be applied; the message says why and what to do."""


class ApiGatewayServiceAccountOutcome(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    control_plane_api_key_id: uuid.UUID
    created_account: bool
    created_key: bool
    revoked_key_count: int


def _read_digest(path: str) -> str:
    try:
        digest = Path(path).read_text(encoding="utf-8").strip()
    except (OSError, UnicodeDecodeError) as exc:
        raise ApiGatewayServiceAccountError(
            f"API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE cannot be used: {path} cannot be "
            f"read ({type(exc).__name__}): {exc}. The installer writes it; run the installer "
            "again to repair the control plane's secrets."
        ) from exc
    if _DIGEST_PATTERN.fullmatch(digest) is None:
        raise ApiGatewayServiceAccountError(
            f"API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE ({path}) does not hold a control "
            "plane API key's digest (64 lowercase hexadecimal characters). The installer "
            "writes it; run the installer again to repair the control plane's secrets."
        )
    return digest


async def _service_account(database_session: AsyncSession) -> tuple[UserRow, bool]:
    """The ``api-gateway`` service account holding exactly its role, and whether it was
    created now. A person of that name is refused, never taken over."""
    user_row = await database_session.scalar(
        select(UserRow).where(UserRow.username == API_GATEWAY_SERVICE_ACCOUNT_USERNAME)
    )
    created = False
    if user_row is None:
        user_row = UserRow(
            user_id=uuid.uuid4(),
            username=API_GATEWAY_SERVICE_ACCOUNT_USERNAME,
            email=None,
            password_hash=None,
            is_active=True,
            account_kind="service-account",
            created_at=datetime.now(UTC),
        )
        database_session.add(user_row)
        await database_session.flush()
        created = True
    elif user_row.account_kind != "service-account":
        raise ApiGatewayServiceAccountError(
            f"The API gateway's service account cannot be made: a person's account is named "
            f"{API_GATEWAY_SERVICE_ACCOUNT_USERNAME!r}. Rename that account, then start the "
            "control plane again."
        )
    # Exactly its one role, whatever was there: the account must not read anything.
    await database_session.execute(
        delete(UserRoleRow).where(
            UserRoleRow.user_id == user_row.user_id,
            UserRoleRow.role != Role.ERROR_REPORT_SUBMITTER.value,
        )
    )
    held = await database_session.scalar(
        select(UserRoleRow).where(
            UserRoleRow.user_id == user_row.user_id,
            UserRoleRow.role == Role.ERROR_REPORT_SUBMITTER.value,
        )
    )
    if held is None:
        database_session.add(
            UserRoleRow(user_id=user_row.user_id, role=Role.ERROR_REPORT_SUBMITTER.value)
        )
        await database_session.flush()
    if not user_row.is_active:
        user_row.is_active = True
    return user_row, created


async def _apply_once(
    database_session: AsyncSession, key_digest: str
) -> ApiGatewayServiceAccountOutcome:
    if database_session.bind is not None and database_session.bind.dialect.name == "postgresql":
        await database_session.execute(
            sa.text("SELECT pg_advisory_xact_lock(:key)"),
            {"key": API_GATEWAY_SERVICE_ACCOUNT_ADVISORY_LOCK_KEY},
        )
    user_row, created_account = await _service_account(database_session)
    existing = await database_session.scalar(
        select(ControlPlaneApiKeyRow).where(ControlPlaneApiKeyRow.key_digest == key_digest)
    )
    if existing is not None and existing.user_id != user_row.user_id:
        raise ApiGatewayServiceAccountError(
            "The API gateway's control plane API key cannot be applied: its digest is "
            f"already the key {existing.name!r} of another account. Run the installer again "
            "to generate a new key for the gateway."
        )
    if existing is not None and existing.revoked_at is not None:
        raise ApiGatewayServiceAccountError(
            "The API gateway's control plane API key was revoked under Settings → MCP access, "
            "so the gateway cannot submit its error reports. Run the installer again to "
            "generate a new key for the gateway."
        )
    created_key = False
    if existing is None:
        # A name is unique per account and kept by a revoked key, so each key the
        # installer makes is named with the start of its own digest: one name per key,
        # and the name tells two of the gateway's keys apart in the key list.
        existing = await add_control_plane_api_key_row(
            database_session,
            user_id=user_row.user_id,
            name=f"{API_GATEWAY_CONTROL_PLANE_API_KEY_NAME}-{key_digest[:12]}",
            key_prefix=None,
            key_digest=key_digest,
            encrypted_secret_value=None,
            lifetime_days=None,
            scopes=list(API_GATEWAY_CONTROL_PLANE_API_KEY_SCOPES),
            trigger=_TRIGGER,
            actor=SystemActor(),
            # The control plane's own act at start: no request, so no address.
            client_ip=None,
            parameters={
                "username": API_GATEWAY_SERVICE_ACCOUNT_USERNAME,
                # The account's creation is recorded with its first key, as the
                # machine command and the provided key record theirs.
                "created_account": created_account,
                "store_secret_value": False,
                "lifetime_days": None,
                "scopes": list(API_GATEWAY_CONTROL_PLANE_API_KEY_SCOPES),
            },
            additional_targets=[AuditTarget(kind="user", id=str(user_row.user_id))],
        )
        await database_session.flush()
        created_key = True
    others = (
        await database_session.scalars(
            select(ControlPlaneApiKeyRow).where(
                ControlPlaneApiKeyRow.user_id == user_row.user_id,
                ControlPlaneApiKeyRow.control_plane_api_key_id
                != existing.control_plane_api_key_id,
                ControlPlaneApiKeyRow.revoked_at.is_(None),
            )
        )
    ).all()
    now = datetime.now(UTC)
    for replaced in others:
        replaced.revoked_at = now
        replaced.encrypted_secret_value = None
        await record_audit(
            database_session,
            action="control-plane-api-key.revoke",
            trigger=_TRIGGER,
            actor=SystemActor(),
            targets=[
                AuditTarget(kind="control-plane-api-key", id=str(replaced.control_plane_api_key_id)),
                AuditTarget(kind="user", id=str(user_row.user_id)),
            ],
            parameters={"name": replaced.name, "reason": "replaced by the installer's new key"},
            outcome="succeeded",
        )
    await database_session.commit()
    return ApiGatewayServiceAccountOutcome(
        control_plane_api_key_id=existing.control_plane_api_key_id,
        created_account=created_account,
        created_key=created_key,
        revoked_key_count=len(others),
    )


async def apply_api_gateway_service_account(
    control_plane_settings: Settings,
    database_sessions: async_sessionmaker[AsyncSession],
) -> ApiGatewayServiceAccountOutcome | None:
    """Make sure the gateway's account and key match the installed digest; None when the
    deployment names no digest file. Raises ``ApiGatewayServiceAccountError`` with the
    reason and the next step."""
    digest_file = control_plane_settings.api_gateway_control_plane_api_key_digest_file
    if digest_file is None:
        logger.warning(
            "API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE is not set: the API gateway has "
            "no control plane API key, so its error reports stay in its own log"
        )
        return None
    key_digest = await asyncio.to_thread(_read_digest, digest_file)
    async with database_sessions() as database_session:
        try:
            outcome = await _apply_once(database_session, key_digest)
        except IntegrityError as conflict:
            await database_session.rollback()
            logger.info(
                "Another control-plane backend instance applied the API gateway's key at the "
                "same moment (%s); reading its result",
                type(conflict).__name__,
            )
            outcome = await _apply_once(database_session, key_digest)
    logger.info(
        "The API gateway's service account %r holds its key %s%s%s",
        API_GATEWAY_SERVICE_ACCOUNT_USERNAME,
        outcome.control_plane_api_key_id,
        " (created now)" if outcome.created_key else "",
        f"; {outcome.revoked_key_count} replaced key(s) revoked" if outcome.revoked_key_count else "",
    )
    return outcome
