import asyncio
import hashlib
import re
import time
from datetime import UTC, datetime, timedelta
from typing import NoReturn
import uuid

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pwdlib import PasswordHash
from sqlalchemy import func, select, update
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.account_passwords import change_own_password_unavailable_reason
from control_plane.audit import (
    AuditTarget,
    AuditTrigger,
    SystemActor,
    UserActor,
    record_audit,
    record_refusal,
)
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.failed_key_limit import (
    FAILED_KEY_LIMIT,
    FAILED_KEY_WINDOW_SECONDS,
    failed_key_limit,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.models import ControlPlaneApiKeyRow, UserRoleRow, UserRow
from control_plane.permissions import (
    PRIVILEGED_PERMISSIONS,
    ROLE_DISPLAY_NAMES,
    Permission,
    Role,
    narrowed_by_key_scopes,
    permissions_of_roles,
    roles_holding,
)
from control_plane.oidc import (
    ID_TOKEN_SESSION_KEY,
    SIGN_IN_METHOD_SESSION_KEY,
    end_session_url,
    https_requirement_failure,
    signed_out_uri_of,
    single_sign_on_error_messages,
)
from control_plane.sessions import (
    SESSION_STARTED_AT_KEY,
    session_has_expired,
    session_predates_password_change,
    start_session,
)
from control_plane.schemas import (
    AccountRecovery,
    AuthStatus,
    LoginRequest,
    LogoutResult,
    RecoveryLinkView,
    RecoverySetPasswordRequest,
    RecoverySignInRequest,
    SetupRequest,
    SingleSignOnStatus,
    User,
)
from control_plane.single_sign_on_settings import (
    SingleSignOnSettings,
    current_single_sign_on_settings,
)
from control_plane.admin_ui import admin_ui
from control_plane.request_identity import (
    AUTHENTICATION_KEY,
    AuthenticationMethod,
    mark_authenticated,
    mark_rejected,
    mark_route_audited,
    mark_unauthenticated,
    source_address_of,
)
from control_plane.smoke_test_failures import operator_message
from control_plane.source_ranges import source_address_is_allowed
from control_plane.web_ui_port import signed_in_browser
from control_plane.recovery import (
    RECOVERY_CREATE_ADMINISTRATOR_COMMAND,
    RECOVERY_SIGN_IN_LINK_COMMAND,
    RECOVERY_SHOW_SIGN_IN_COMMAND,
)

router = APIRouter(prefix="/api/auth", tags=["auth"])
password_hash = PasswordHash.recommended()

#: The scheme a control plane API key is presented under: ``Authorization: Bearer <key>``.
_BEARER_SCHEME = "bearer"

#: How stale ``last_used_at`` may grow before a request refreshes it. The column
#: answers "is this control plane API key in use?", which a minute of lag does not change; writing
#: it on every request would put a database write on every agent call.
_LAST_USED_REFRESH_INTERVAL = timedelta(minutes=1)


def control_plane_api_key_has_expired(control_plane_api_key_row: ControlPlaneApiKeyRow) -> bool:
    """Whether a control plane API key is past its expiry; a key without one never is."""
    expires_at = control_plane_api_key_row.expires_at
    if expires_at is None:
        return False
    if expires_at.tzinfo is None:
        # A driver that drops the zone (SQLite) returns the UTC wall time naive.
        expires_at = expires_at.replace(tzinfo=UTC)
    return datetime.now(UTC) >= expires_at


#: The shape of a two-part key: anything, a dot, and the eight base32 characters of the
#: second half (``control_plane.agent_access.key_second_half``). The first half is
#: deliberately not held to a shape. A two-part key's stored digest is the SHA-256 of
#: ``<digest of the first half>.<second half>``, and that text has this shape itself: so
#: whoever presents it (the digest travels in the agent's link) is digested the two-part
#: way and misses, and only the first half itself opens the key. Were the first half held
#: to ``onprem-cp-...``, that text would be digested whole and would match. A value of
#: any other shape is digested whole, a dot in it included: a key a provisioning system
#: made itself (``control_plane.provisioned_control_plane_api_key``) keeps its digest.
_TWO_PART_CONTROL_PLANE_API_KEY = re.compile(
    r"(?P<first_half>.+)\.(?P<second_half>[A-Z2-7]{8})", re.DOTALL
)


def hash_control_plane_api_key(control_plane_api_key: str) -> str:
    """The digest of one control plane API key: lowercase hex SHA-256 of the UTF-8 key.

    The one spelling, used both where a key is issued and where it is checked,
    because a digest computed two ways is a key nobody can use. A plain hash
    suffices -- a control plane API key is 30 bytes of randomness, not a password,
    so there is nothing a slow hash would protect against that its entropy does not.

    A two-part key (``<first half>.<second half>``, ``control_plane.agent_access``) is
    digested the two-part way: a value that ends in a dot and a second half
    (``_TWO_PART_CONTROL_PLANE_API_KEY``) is split at that dot, and the digest is
    ``two_part_control_plane_api_key_digest`` of the first half's own digest and the
    second half. Neither half can contain a dot (the first is url-safe base64 after
    ``onprem-cp-``, the second is base32), and a key the control plane generates whole
    has none. Any other value is digested whole, as it always was. Every way a key
    is presented (a Bearer header, git's Basic password, the MCP endpoint's gate) comes
    through here, so a two-part key works wherever a key works.
    """
    two_part = _TWO_PART_CONTROL_PLANE_API_KEY.fullmatch(control_plane_api_key)
    if two_part is None:
        return hashlib.sha256(control_plane_api_key.encode("utf-8")).hexdigest()
    return two_part_control_plane_api_key_digest(
        hashlib.sha256(two_part.group("first_half").encode("utf-8")).hexdigest(),
        two_part.group("second_half"),
    )


def two_part_control_plane_api_key_digest(first_half_digest: str, second_half: str) -> str:
    """The stored digest of a two-part key: lowercase hex SHA-256 of
    ``<digest of the first half>.<second half>``, where the digest of the first half is
    the lowercase hex SHA-256 of its UTF-8 bytes. The create route computes it from the
    digest the agent sent, which is all the control plane ever learns of the first
    half; ``hash_control_plane_api_key`` computes the same from a presented key."""
    return hashlib.sha256(f"{first_half_digest}.{second_half}".encode("utf-8")).hexdigest()


async def roles_of_account(session: AsyncSession, user_id: uuid.UUID) -> frozenset[Role]:
    """The roles an account holds, read from ``user_roles`` on every call: a role an
    administrator adds or removes applies to the account's next request."""
    stored = (
        await session.scalars(select(UserRoleRow.role).where(UserRoleRow.user_id == user_id))
    ).all()
    return frozenset(Role(role) for role in stored)


def user_from_roles(
    row: UserRow,
    roles: frozenset[Role],
    authentication_method: AuthenticationMethod = AuthenticationMethod.SESSION,
    control_plane_api_key: ControlPlaneApiKeyRow | None = None,
) -> User:
    """The ``User`` a request acts as: the account, its roles, and what the request may
    do -- what the roles allow, narrowed by the key's scopes when a control plane API
    key authenticated it."""
    held = permissions_of_roles(roles)
    if control_plane_api_key is not None:
        held = narrowed_by_key_scopes(held, control_plane_api_key.scopes)
    return User(
        has_password=row.password_hash is not None,
        change_own_password_unavailable_reason=change_own_password_unavailable_reason(
            row, held, with_control_plane_api_key=control_plane_api_key is not None
        ),
        user_id=row.user_id,
        username=row.username,
        email=row.email,
        roles=[role.value for role in Role if role in roles],
        permissions=sorted(permission.value for permission in held),
        authentication_method=authentication_method,
        control_plane_api_key_id=(
            control_plane_api_key.control_plane_api_key_id
            if control_plane_api_key is not None
            else None
        ),
    )


async def _public_user(
    session: AsyncSession,
    row: UserRow,
    authentication_method: AuthenticationMethod = AuthenticationMethod.SESSION,
    control_plane_api_key: ControlPlaneApiKeyRow | None = None,
) -> User:
    return user_from_roles(
        row,
        await roles_of_account(session, row.user_id),
        authentication_method,
        control_plane_api_key,
    )


async def _key_user(
    request: Request, control_plane_api_key: str, session: AsyncSession
) -> User:
    """The ``User`` a control plane API key acts as: its account, narrowed by its scopes."""
    key_row, user_row = await _verified_control_plane_api_key_user(
        request, control_plane_api_key, session
    )
    return await _public_user(
        session, user_row, AuthenticationMethod.CONTROL_PLANE_API_KEY, key_row
    )


async def _has_users(session: AsyncSession) -> bool:
    """Whether a person's account exists -- a service account does not count.

    Setup gating answers "can the first operator still create their account?": the
    system account is installed by migration before any operator exists, and
    counting it would lock a fresh install out of setup forever.
    """
    return bool(
        await session.scalar(
            select(func.count()).select_from(UserRow).where(
                UserRow.account_kind == "person"
            )
        )
    )


def single_sign_on_refusal(
    row: UserRow, single_sign_on_settings: SingleSignOnSettings
) -> str | None:
    """Why a single sign-on account may not act right now, or None when it may.

    Checked on every request, against the settings in effect: switching single sign-on
    off, or replacing the identity provider, stops these accounts' sessions and control
    plane API keys at once, and switching it back on lets them act again with nothing
    to restore. ``is_active`` is not touched: it is an administrator's decision about
    one person. A local account is never refused here.
    """
    if row.oidc_issuer is None:
        return None
    if not single_sign_on_settings.single_sign_on_enabled:
        return (
            "This account signs in with single sign-on, which is switched off for this "
            "control plane. An administrator can switch it back on under Configuration → "
            "Access → Sign-in."
        )
    if row.oidc_issuer != single_sign_on_settings.oidc_issuer_url:
        return (
            "This account signs in with an identity provider this control plane no longer "
            f"uses ({row.oidc_issuer}). Sign in again with "
            f"{single_sign_on_settings.effective_display_name}; it creates a new account."
        )
    return None


async def _single_sign_on_refusal(row: UserRow, session: AsyncSession) -> str | None:
    if row.oidc_issuer is None:
        # A local account: no settings read at all.
        return None
    return single_sign_on_refusal(row, await current_single_sign_on_settings(session))


async def _session_user(request: Request, session: AsyncSession) -> UserRow | None:
    user_id = request.session.get("user_id")
    if not isinstance(user_id, str):
        return None
    try:
        user_uuid = uuid.UUID(user_id)
    except ValueError:
        request.session.clear()
        return None
    single_sign_on_settings = await current_single_sign_on_settings(session)
    if session_has_expired(request.session, single_sign_on_settings.session_max_age_seconds):
        request.session.clear()
        return None
    row = await session.get(UserRow, user_uuid)
    if (
        row is None
        or not row.is_active
        # A service account never signs in, so no session can be its own.
        or row.account_kind != "person"
        # A password change signs out every other session of the account.
        or session_predates_password_change(request.session, row.password_changed_at)
        or await _single_sign_on_refusal(row, session) is not None
    ):
        request.session.clear()
        return None
    return row


def _single_sign_on_status(
    request: Request, single_sign_on_settings: SingleSignOnSettings
) -> SingleSignOnStatus:
    """What the login page draws for single sign-on, decided here."""
    unavailable_reason: str | None = None
    if not single_sign_on_settings.single_sign_on_enabled:
        unavailable_reason = (
            "Single sign-on is not switched on. An administrator can set it up under "
            "Configuration → Access → Sign-in."
        )
    elif not single_sign_on_settings.identity_provider_complete:
        unavailable_reason = (
            "Single sign-on is not completely set up. An administrator can complete it "
            "under Configuration → Access → Sign-in."
        )
    else:
        https_failure = https_requirement_failure(request, single_sign_on_settings)
        if https_failure is not None:
            unavailable_reason = (
                "Single sign-on needs the control plane to be reached over HTTPS "
                f"({https_failure}). Open the control plane through its HTTPS address."
            )
    return SingleSignOnStatus(
        login_methods=single_sign_on_settings.login_methods,
        display_name=single_sign_on_settings.effective_display_name,
        available=unavailable_reason is None,
        unavailable_reason=unavailable_reason,
        # Single sign-on is the only login method, and it works: the browser goes
        # straight to the identity provider instead of drawing this control plane's
        # sign-in page.
        redirect_to_identity_provider=(
            single_sign_on_settings.login_methods == ["oidc"] and unavailable_reason is None
        ),
        error_messages=single_sign_on_error_messages(single_sign_on_settings),
    )


@router.get("/status", response_model=AuthStatus, **admin_ui())
async def auth_status(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> AuthStatus:
    user = await _session_user(request, session)
    single_sign_on_settings = await current_single_sign_on_settings(session)
    return AuthStatus(
        # Without password sign-in there is no first local administrator to create: the
        # first member of the administrator group to sign in is the administrator.
        setup_required=(
            single_sign_on_settings.password_sign_in_enabled
            and not await _has_users(session)
        ),
        authenticated=user is not None,
        user=await _public_user(session, user) if user else None,
        single_sign_on=_single_sign_on_status(request, single_sign_on_settings),
        account_recovery=AccountRecovery(
            status_command=RECOVERY_SHOW_SIGN_IN_COMMAND,
            sign_in_link_command=RECOVERY_SIGN_IN_LINK_COMMAND,
            create_administrator_command=RECOVERY_CREATE_ADMINISTRATOR_COMMAND,
        ),
        # A single sign-on account is managed at the identity provider; a password
        # account here, so it gets no link.
        account_management_url=(
            single_sign_on_settings.oidc_account_url
            if user is not None and user.oidc_issuer is not None
            else None
        ),
    )


@router.post("/setup", response_model=User, status_code=status.HTTP_201_CREATED, **admin_ui())
async def setup(
    body: SetupRequest,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> User:
    if await _has_users(session):
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="Setup is complete")
    if not (await current_single_sign_on_settings(session)).password_sign_in_enabled:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This control plane accepts single sign-on only, so it has no local "
                "administrator to set up. Sign in with the identity provider: members of "
                "its administrator group are administrators."
            ),
        )

    digest = await asyncio.to_thread(password_hash.hash, body.password)
    now = datetime.now(UTC)
    row = UserRow(
        username=body.username,
        email=None,
        password_hash=digest,
        is_active=True,
        account_kind="person",
        created_at=now,
        # Setup signs the new administrator in.
        last_sign_in_at=now,
    )
    session.add(row)
    try:
        await session.flush()
        session.add(UserRoleRow(user_id=row.user_id, role=Role.ADMINISTRATOR.value))
        await session.commit()
    except IntegrityError as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail="Setup was completed by another request",
        ) from exc
    await session.refresh(row)
    start_session(request.session, str(row.user_id), row.password_changed_at)
    request.session[SIGN_IN_METHOD_SESSION_KEY] = "local"
    # The auth event: a login is not a mutation, but the security signal
    # (who authenticated, from where, when) is the trail's to carry.
    await record_audit(
        session,
        action="auth.login",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/auth/login",
                "request_id": str(uuid.uuid4()),
                "sign_in_method": "local",
            },
        ),
        actor=UserActor(actor_user_id=row.user_id, actor_username=row.username),
        client_ip=source_address_of(request),
        outcome="succeeded",
    )
    await session.commit()
    return await _public_user(session, row)


@router.post("/login", response_model=User, **admin_ui())
async def login(
    body: LoginRequest,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> User:
    if not await _has_users(session):
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail="Setup is required")

    row = (
        await session.execute(select(UserRow).where(UserRow.username == body.username))
    ).scalar_one_or_none()
    # An account without a password (the system user, every single sign-on
    # account) never signs in with one: refused like a wrong password, without
    # asking the hasher, which has nothing to verify against.
    stored_password_hash = row.password_hash if row is not None else None
    valid = stored_password_hash is not None and await asyncio.to_thread(
        password_hash.verify, body.password, stored_password_hash
    )
    trigger = AuditTrigger(
        kind="api",
        context={
            "method": "POST",
            "route": "/api/auth/login",
            "request_id": str(uuid.uuid4()),
            "sign_in_method": "local",
        },
    )
    client_ip = source_address_of(request)
    if not valid or row is None or not row.is_active:
        # The failed attempt is a security signal: the attempted username
        # and the client IP, never any credential material.
        from control_plane.database import session_factory
        await record_refusal(
            session_factory,
            action="auth.login-failed",
            trigger=trigger,
            actor=SystemActor(),
            client_ip=client_ip,
            parameters={"attempted_username": body.username},
            outcome_reason="invalid-credentials",
        )
        # A credential that does not verify; its audit record is the one above.
        mark_rejected(request.scope)
        mark_route_audited(request.scope)
        raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail="Invalid credentials")

    single_sign_on_settings = await current_single_sign_on_settings(session)
    if not single_sign_on_settings.password_sign_in_enabled:
        # The password was right, so the refusal can say why: password sign-in is not
        # a login method.
        from control_plane.database import session_factory
        await record_refusal(
            session_factory,
            action="auth.login-failed",
            trigger=trigger,
            actor=UserActor(actor_user_id=row.user_id, actor_username=row.username),
            client_ip=client_ip,
            parameters={"attempted_username": body.username},
            outcome_reason="login-method-refused",
        )
        mark_rejected(request.scope)
        mark_route_audited(request.scope)
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                "This control plane accepts single sign-on only: sign in with "
                f"{single_sign_on_settings.effective_display_name} instead."
            ),
        )

    row.last_sign_in_at = datetime.now(UTC)
    await record_audit(
        session,
        action="auth.login",
        trigger=trigger,
        actor=UserActor(actor_user_id=row.user_id, actor_username=row.username),
        client_ip=client_ip,
        outcome="succeeded",
    )
    await session.commit()
    start_session(request.session, str(row.user_id), row.password_changed_at)
    request.session[SIGN_IN_METHOD_SESSION_KEY] = "local"
    return await _public_user(session, row)


def _recovery_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={
            "method": "POST",
            "route": route,
            "request_id": str(uuid.uuid4()),
            "sign_in_method": "recovery",
        },
    )


async def _refuse_recovery_link(
    request: Request, session: AsyncSession, trigger: AuditTrigger, refused: Exception
) -> NoReturn:
    """The audited refusal of a recovery link that cannot be used, with its reason."""
    from control_plane.database import session_factory

    await session.rollback()
    await record_refusal(
        session_factory,
        action="auth.login-failed",
        trigger=trigger,
        actor=SystemActor(),
        client_ip=source_address_of(request),
        parameters={"detail": str(refused)},
        outcome_reason="recovery-link-refused",
    )
    mark_rejected(request.scope)
    mark_route_audited(request.scope)
    raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail=str(refused)) from refused


@router.post("/recovery/check", response_model=RecoveryLinkView, **admin_ui())
async def recovery_check(
    body: RecoverySignInRequest,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> RecoveryLinkView:
    """What a recovery link made on the machine (``onprem-ai-ctl recovery
    sign-in-link``) does, without using it: set the account's new password (a local
    account while password sign-in is on), or sign in once. Refused with the reason
    when the link expired, was used, or its account is gone."""
    from control_plane.recovery import (
        RecoveryLinkRefused,
        recovery_sets_password,
        recovery_token_account,
    )

    try:
        row = await recovery_token_account(session, body.token)
    except RecoveryLinkRefused as refused:
        await _refuse_recovery_link(request, session, _recovery_trigger("/api/auth/recovery/check"), refused)
    password_sign_in = (await current_single_sign_on_settings(session)).password_sign_in_enabled
    return RecoveryLinkView(
        username=row.username,
        recovery_action="set-password" if recovery_sets_password(row, password_sign_in) else "sign-in",
    )


@router.post("/recovery/set-password", response_model=RecoveryLinkView, **admin_ui())
async def recovery_set_password(
    body: RecoverySetPasswordRequest,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> RecoveryLinkView:
    """Set a local account's new password with a recovery link, which this uses up.
    Signs nobody in: the person signs in with the new password next. Every browser
    session of the account is signed out, as with any new password; its control plane
    API keys keep working. Refused for an account the link signs in instead
    (``recovery/check`` says which)."""
    from control_plane.recovery import (
        RecoveryLinkRefused,
        recovery_sets_password,
        use_recovery_token,
    )

    trigger = _recovery_trigger("/api/auth/recovery/set-password")
    # Hashed before the account is locked: the slow work holds no row lock.
    digest = await asyncio.to_thread(password_hash.hash, body.new_password)
    try:
        row = await use_recovery_token(session, body.token)
    except RecoveryLinkRefused as refused:
        await _refuse_recovery_link(request, session, trigger, refused)
    password_sign_in = (await current_single_sign_on_settings(session)).password_sign_in_enabled
    if not recovery_sets_password(row, password_sign_in):
        # Read before the rollback expires the row.
        detail = (
            f"This recovery link signs {row.username} in instead of setting a password: "
            + (
                "the account signs in with single sign-on, so the identity provider keeps its password."
                if row.oidc_issuer is not None
                else "password sign-in is switched off on this control plane."
            )
            + " Open the link again and choose Sign in."
        )
        await session.rollback()
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=detail)
    changed_at = datetime.now(UTC)
    row.password_hash = digest
    row.password_changed_at = changed_at
    # The link is spent by the password it set; the account has not signed in.
    row.last_sign_in_at = changed_at
    await record_audit(
        session,
        action="auth.recovery-set-password",
        trigger=trigger,
        actor=UserActor(actor_user_id=row.user_id, actor_username=row.username),
        targets=[AuditTarget(kind="user", id=str(row.user_id))],
        client_ip=source_address_of(request),
        parameters={"username": row.username},
        outcome="succeeded",
    )
    await session.commit()
    mark_route_audited(request.scope)
    return RecoveryLinkView(username=row.username, recovery_action="set-password")


@router.post("/recovery/sign-in", response_model=User, **admin_ui())
async def recovery_sign_in(
    body: RecoverySignInRequest,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> User:
    """Sign in once with a recovery link made on the machine (``onprem-ai-ctl
    recovery sign-in-link``), for an account a password cannot help: a single sign-on
    account, or any account while password sign-in is off (the identity provider may
    be what is broken). A local account sets a new password with the link instead
    (``recovery/set-password``) and signs in with it. One time, for 15 minutes."""
    from control_plane.recovery import (
        RecoveryLinkRefused,
        recovery_sets_password,
        use_recovery_token,
    )

    trigger = _recovery_trigger("/api/auth/recovery/sign-in")
    try:
        row = await use_recovery_token(session, body.token)
    except RecoveryLinkRefused as refused:
        await _refuse_recovery_link(request, session, trigger, refused)
    password_sign_in = (await current_single_sign_on_settings(session)).password_sign_in_enabled
    if recovery_sets_password(row, password_sign_in):
        # Read before the rollback expires the row.
        detail = (
            f"This recovery link sets a new password for {row.username} instead of "
            "signing in: open the link again, set the new password, then sign in with it."
        )
        await session.rollback()
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=detail)
    await record_audit(
        session,
        action="auth.login",
        trigger=trigger,
        actor=UserActor(actor_user_id=row.user_id, actor_username=row.username),
        client_ip=source_address_of(request),
        outcome="succeeded",
    )
    await session.commit()
    start_session(request.session, str(row.user_id), row.password_changed_at)
    request.session[SIGN_IN_METHOD_SESSION_KEY] = "recovery"
    return await _public_user(session, row)


@router.get("/me", response_model=User)
async def me(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> User:
    """The account this request acts as: the browser session's, or a control plane API
    key's (``onprem-ai-ctl login`` checks a key with it and names the account).
    """
    control_plane_api_key = _bearer_control_plane_api_key(request)
    if control_plane_api_key is not None:
        return await _key_user(request, control_plane_api_key, session)
    row = await _authenticated_session_user(request, session)
    if row is None:
        raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail="Not authenticated")
    user = await _public_user(session, row)
    sign_in_method = request.session.get(SIGN_IN_METHOD_SESSION_KEY)
    # A session started before the sign-in method was recorded carries none, and says
    # so with no value rather than a guess.
    user.sign_in_method = (
        sign_in_method if sign_in_method in ("local", "oidc", "recovery") else None
    )
    return user


@router.post("/logout", response_model=LogoutResult, **admin_ui())
async def logout(
    request: Request,
    database_session: AsyncSession = Depends(get_session),
) -> LogoutResult:
    """End the session, and say where the browser goes next.

    A single sign-on session also ends at the identity provider when it offers a
    sign-out address: the answer names it, and the identity provider sends the browser
    back to ``/signed-out``. Without it, with single sign-on as the only login method,
    the next page load would
    sign the person straight back in.
    """
    # The auth event: who logged out, from where.
    user_id = request.session.get("user_id")
    logout_user = (
        await database_session.get(UserRow, uuid.UUID(str(user_id)))
        if user_id
        else None
    )
    if logout_user is not None:
        await record_audit(
            database_session,
            action="auth.logout",
            trigger=AuditTrigger(
                kind="api",
                context={
                    "method": "POST",
                    "route": "/api/auth/logout",
                    "request_id": str(uuid.uuid4()),
                },
            ),
            actor=UserActor(
                actor_user_id=logout_user.user_id, actor_username=logout_user.username
            ),
            client_ip=source_address_of(request),
            outcome="succeeded",
        )
        await database_session.commit()
    end_session_location: str | None = None
    if request.session.get(SIGN_IN_METHOD_SESSION_KEY) == "oidc":
        single_sign_on_settings = await current_single_sign_on_settings(database_session)
        end_session_location = await end_session_url(
            database_session,
            single_sign_on_settings,
            request.session.get(ID_TOKEN_SESSION_KEY),
            signed_out_uri_of(request),
        )
    request.session.clear()
    return LogoutResult(next_location=end_session_location or "/signed-out")


def _bearer_control_plane_api_key(request: Request) -> str | None:
    """The control plane API key of an ``Authorization: Bearer`` header, or None when
    the request carries no Authorization header at all.

    A header that is present but is not a bearer credential is refused here, with the
    reason: a client that sends a credential meant it to count, and silently
    falling back to the session cookie would hide its misconfiguration.
    """
    header = request.headers.get("authorization")
    if header is None:
        return None
    scheme, _, control_plane_api_key = header.partition(" ")
    control_plane_api_key = control_plane_api_key.strip()
    if scheme.lower() != _BEARER_SCHEME or not control_plane_api_key:
        # A credential was presented, and it is not one this control plane accepts.
        mark_rejected(request.scope)
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=(
                "The Authorization header must be 'Bearer <control plane API key>'. "
                "Create a control plane API key under Settings → MCP access."
            ),
            headers={"WWW-Authenticate": "Bearer"},
        )
    return control_plane_api_key


def _source_address_refusal(
    control_plane_api_key_row: ControlPlaneApiKeyRow, source_address: str | None
) -> HTTPException:
    """The 401 for a key presented from outside its address limit. It names the key and
    the address the request came from, which the caller knows already, and never the
    addresses the key works from: those would tell a thief where to go."""
    name = control_plane_api_key_row.name
    if source_address is None:
        what = f"The control plane API key {name!r} was refused for this request."
        cause = (
            "the key works only from the network addresses chosen when it was created, "
            "and the control plane could not tell which address this request came from"
        )
    else:
        what = f"The control plane API key {name!r} does not work from {source_address}."
        cause = (
            "the key works only from the network addresses chosen when it was created, "
            f"and this request came from {source_address}"
        )
    return HTTPException(
        status_code=status.HTTP_401_UNAUTHORIZED,
        detail=operator_message(
            what,
            [cause],
            [
                "Create or confirm access again from this address under "
                "Settings → MCP access.",
                "Or run the agent or script on a machine the key works from.",
            ],
        ),
        headers={"WWW-Authenticate": "Bearer"},
    )


def _too_many_failed_keys(source_address: str | None, retry_after_seconds: int) -> HTTPException:
    """The 429 for a new key from an address that presented too many wrong ones. It says
    that the key was not checked, so a right key is not taken for a wrong one."""
    where = f"from {source_address}" if source_address is not None else "from this address"
    minutes = max(1, round(FAILED_KEY_WINDOW_SECONDS / 60))
    return HTTPException(
        status_code=status.HTTP_429_TOO_MANY_REQUESTS,
        detail=operator_message(
            "The control plane API key was not checked.",
            [
                f"{FAILED_KEY_LIMIT} different control plane API keys that do not work came "
                f"{where} in the last {minutes} minutes. Until that stops, only keys that "
                "worked in the last day are checked from there, and this one did not. It may "
                "be a right key."
            ],
            [
                f"Try again with the same key in {retry_after_seconds} seconds.",
                "If it happens again, ask an administrator to find the program that sends "
                "the wrong keys: the control plane's audit log lists its requests as "
                "request.refused, with the address.",
            ],
        ),
        headers={"Retry-After": str(retry_after_seconds)},
    )


async def _control_plane_api_key_user(
    control_plane_api_key: str, session: AsyncSession, source_address: str | None
) -> tuple[ControlPlaneApiKeyRow, UserRow]:
    """The user a control plane API key acts as, or a 401 with the reason it does not.

    One refusal text for an unknown and a revoked key alike: telling a caller that
    a guessed key once existed is information for the guesser, and the operator
    who owns a revoked key reads its state in the list.

    ``source_address`` is where the request came from
    (``request_identity.source_address_of``), None when it is not known. A key with an
    address limit (``allowed_source_ranges``) is refused from any address outside it,
    an unknown one included, and a refused request does not count as a use of the key:
    ``last_used_at`` stays as it was. The address is a parameter so that no way into
    this check can leave it out.
    """
    refusal = HTTPException(
        status_code=status.HTTP_401_UNAUTHORIZED,
        detail=(
            "The control plane API key is not valid: it is unknown or has been "
            "revoked. Create a new one under Settings → MCP access."
        ),
        headers={"WWW-Authenticate": "Bearer"},
    )
    control_plane_api_key_row = await session.scalar(
        select(ControlPlaneApiKeyRow).where(
            ControlPlaneApiKeyRow.key_digest == hash_control_plane_api_key(control_plane_api_key)
        )
    )
    if control_plane_api_key_row is None or control_plane_api_key_row.revoked_at is not None:
        raise refusal
    if control_plane_api_key_has_expired(control_plane_api_key_row):
        # The key is real (its digest matched), so the refusal can name the date.
        expires_at = control_plane_api_key_row.expires_at
        assert expires_at is not None
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=(
                f"The control plane API key {control_plane_api_key_row.name!r} expired on "
                f"{expires_at.isoformat()}. Create a new one under Settings → MCP access, "
                "and choose how long it works."
            ),
            headers={"WWW-Authenticate": "Bearer"},
        )
    allowed_source_ranges = control_plane_api_key_row.allowed_source_ranges
    if allowed_source_ranges is not None and not source_address_is_allowed(
        source_address, allowed_source_ranges
    ):
        raise _source_address_refusal(control_plane_api_key_row, source_address)
    user_row = await session.get(UserRow, control_plane_api_key_row.user_id)
    if user_row is None or not user_row.is_active:
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=(
                "The control plane API key belongs to an account that is "
                "deactivated, so it cannot sign in. Reactivate the account, or sign in "
                "as an active one and create a control plane API key under Settings → MCP access."
            ),
            headers={"WWW-Authenticate": "Bearer"},
        )
    refusal_reason = await _single_sign_on_refusal(user_row, session)
    if refusal_reason is not None:
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=f"The control plane API key cannot be used. {refusal_reason}",
            headers={"WWW-Authenticate": "Bearer"},
        )
    now = datetime.now(UTC)
    last_used_at = control_plane_api_key_row.last_used_at
    # A driver that drops the zone (SQLite) hands back the UTC wall time naive;
    # the column is always written in UTC, so the zone is restored, not guessed.
    if last_used_at is not None and last_used_at.tzinfo is None:
        last_used_at = last_used_at.replace(tzinfo=UTC)
    if last_used_at is None or now - last_used_at >= _LAST_USED_REFRESH_INTERVAL:
        await session.execute(
            update(ControlPlaneApiKeyRow)
            .where(
                ControlPlaneApiKeyRow.control_plane_api_key_id
                == control_plane_api_key_row.control_plane_api_key_id
            )
            .values(last_used_at=now)
        )
        await session.commit()
    return control_plane_api_key_row, user_row


async def require_user(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> User:
    """The signed-in user: a control plane API key when the request carries one, the
    browser session otherwise. Every route guarded by this dependency is reachable
    by both, so an automated client can do exactly what its user may do.

    The route shares this session, which stays open until the whole response is sent, so
    the transaction that read the account ends here: a route that waits for something
    else would otherwise hold the account tables all that time."""
    control_plane_api_key = _bearer_control_plane_api_key(request)
    if control_plane_api_key is not None:
        user = await _key_user(request, control_plane_api_key, session)
    else:
        row = await _authenticated_session_user(request, session)
        if row is None:
            raise HTTPException(
                status_code=status.HTTP_401_UNAUTHORIZED, detail="Not authenticated"
            )
        user = await _public_user(session, row)
    await end_transaction_before_waiting(session)
    return user


async def git_http_user(request: Request, session: AsyncSession, required: Permission) -> User:
    """The person behind a git request to a catalog (control_plane.catalog_git_server),
    holding ``required``.

    git presents credentials as HTTP Basic, and asks the person for them only when the
    server answers 401 with a ``Basic`` challenge, so this is that challenge: the
    password is a control plane API key (the username is not read), or a Bearer header
    carries it. A browser session does not count: git has none.
    """
    from control_plane.catalog_git_server import basic_credentials_password

    header = request.headers.get("authorization")
    control_plane_api_key = basic_credentials_password(header)
    if control_plane_api_key is None and header is not None and header.lower().startswith("bearer "):
        control_plane_api_key = header[len("bearer ") :].strip() or None
    if control_plane_api_key is None:
        mark_unauthenticated(request.scope)
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=(
                "git needs a control plane API key: enter it as the password when git asks "
                "(any username). Create one on the API / MCP page."
            ),
            headers={"WWW-Authenticate": 'Basic realm="onprem.ai catalogs"'},
        )
    try:
        user = await _key_user(request, control_plane_api_key, session)
    except HTTPException as exc:
        if exc.status_code == status.HTTP_401_UNAUTHORIZED:
            exc.headers = {"WWW-Authenticate": 'Basic realm="onprem.ai catalogs"'}
        raise
    if required.value not in user.permissions:
        raise permission_refusal(user, required)
    return user


async def _verified_control_plane_api_key_user(
    request: Request, control_plane_api_key: str, session: AsyncSession
) -> tuple[ControlPlaneApiKeyRow, UserRow]:
    """The key and the account it acts as, with the request marked for the error trace
    policy: authenticated, or rejected (the key does not verify: unknown, revoked,
    expired, presented from an address outside its limit, or not checked because the
    address presented too many wrong ones: ``control_plane.failed_key_limit``). Every
    caller that verifies a key comes through here, so the address the request came from
    is read, and its failed keys are counted, in this one place."""
    source_address = source_address_of(request)
    key_digest = hash_control_plane_api_key(control_plane_api_key)
    retry_after_seconds = failed_key_limit.seconds_until_checked(source_address, key_digest)
    if retry_after_seconds is not None:
        mark_rejected(request.scope)
        raise _too_many_failed_keys(source_address, retry_after_seconds)
    try:
        key_row, row = await _control_plane_api_key_user(
            control_plane_api_key, session, source_address
        )
    except HTTPException:
        mark_rejected(request.scope)
        raise
    except BaseException:
        failed_key_limit.not_checked(source_address, key_digest)
        raise
    failed_key_limit.verified(source_address, key_digest)
    mark_authenticated(
        request.scope,
        authentication_method=AuthenticationMethod.CONTROL_PLANE_API_KEY,
        user_id=str(row.user_id),
        username=row.username,
        control_plane_api_key_id=str(key_row.control_plane_api_key_id),
    )
    return key_row, row


async def verify_bearer_control_plane_api_key(
    request: Request, database_sessions: async_sessionmaker[AsyncSession]
) -> None:
    """Verify the control plane API key a request presents as ``Authorization: Bearer``,
    for a gate in front of code no route's dependency guards (the MCP endpoint, before
    its protocol layer answers anything).

    The same check, the same refusal texts and the same marks for the error trace
    policy as ``require_user`` gives a route: returns when the key verifies (known, not
    revoked, not expired, presented from an address inside its limit when it has one,
    its account active and allowed by the single sign-on rule),
    with the request marked authenticated; raises the 401 with the reason otherwise,
    with the request marked rejected (unauthenticated when it carries no Authorization
    header at all), and the 429 with its ``Retry-After`` when the address presented too
    many wrong keys. A browser session is not read: the caller takes keys only. Refreshes
    the key's ``last_used_at`` as every verification does, at most once a minute.
    """
    control_plane_api_key = _bearer_control_plane_api_key(request)
    if control_plane_api_key is None:
        mark_unauthenticated(request.scope)
        raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail="Not authenticated")
    async with database_sessions() as session:
        await _verified_control_plane_api_key_user(request, control_plane_api_key, session)


async def _authenticated_session_user(request: Request, session: AsyncSession) -> UserRow | None:
    """The browser session's user, with the request marked for the error trace policy:
    authenticated; rejected when the session named a user it may no longer act as
    (expired, deactivated, refused single sign-on); unauthenticated when it named none."""
    presented_a_session = isinstance(request.session.get("user_id"), str)
    row = await _session_user(request, session)
    if row is not None:
        mark_authenticated(
            request.scope,
            authentication_method=AuthenticationMethod.SESSION,
            user_id=str(row.user_id),
            username=row.username,
        )
        signed_in_browser.note(request)
    elif presented_a_session:
        mark_rejected(request.scope)
    else:
        mark_unauthenticated(request.scope)
    return row


async def identify_request(
    request: Request, database_sessions: async_sessionmaker[AsyncSession] | None
) -> None:
    """Mark a request no authentication has looked at yet, for the error trace policy.

    A request that failed before any authentication ran -- a path no route serves,
    the MCP endpoint's trailing-slash 404 -- is identified here, the way
    ``require_user`` would have: a control plane API key when it carries one, the
    browser session otherwise. A request already marked keeps its marks. A credential
    that cannot be checked (no database in this process, or the check itself failed)
    is not authenticated: it is marked rejected, and the failure to check is logged.
    Never raises.
    """
    if (request.scope.get("state") or {}).get(AUTHENTICATION_KEY) is not None:
        return
    try:
        control_plane_api_key = _bearer_control_plane_api_key(request)
    except HTTPException:
        return  # marked rejected where it was refused
    has_session_user = isinstance(
        (request.scope.get("session") or {}).get("user_id"), str
    )
    if control_plane_api_key is None and not has_session_user:
        mark_unauthenticated(request.scope)
        return
    if database_sessions is None:
        mark_rejected(request.scope)
        return
    try:
        async with database_sessions() as session:
            if control_plane_api_key is not None:
                try:
                    await _verified_control_plane_api_key_user(
                        request, control_plane_api_key, session
                    )
                except HTTPException:
                    return
            else:
                await _authenticated_session_user(request, session)
    except Exception as exc:
        mark_rejected(request.scope)
        log_expected_exception(
            "Could not check the credential of the failed request %s %s (%s): %s; the "
            "error trace policy treats it as a credential that does not verify",
            request.method,
            request.url.path,
            type(exc).__name__,
            exc,
        )


def permission_refusal(user: User, required: Permission) -> HTTPException:
    """The 403 for a request that may not use a permission. When the account holds it
    and the control plane API key's scopes leave it out, the key is what to change, and
    the refusal says so; otherwise: which roles hold it, and where an administrator
    gives one."""
    account_permissions = permissions_of_roles(
        frozenset(Role(role) for role in user.roles)
    )
    if user.authentication_method is AuthenticationMethod.CONTROL_PLANE_API_KEY and required in account_permissions:
        privileged = (
            f" {required.value} is a privileged permission: all-of-account does not "
            "include it, so it must be named in the key's scopes."
            if required in PRIVILEGED_PERMISSIONS
            else ""
        )
        return HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                f"This needs the permission {required.value}. The account "
                f"{user.username} holds it, but the control plane API key this request "
                f"used does not name it in its scopes.{privileged} Create a key whose "
                f"scopes include {required.value} under Settings → MCP access, and "
                "use it instead; a key's scopes never change."
            ),
        )
    holders = ", ".join(ROLE_DISPLAY_NAMES[role] for role in roles_holding(required))
    return HTTPException(
        status_code=status.HTTP_403_FORBIDDEN,
        detail=(
            f"This needs the permission {required.value}, which the account "
            f"{user.username} does not hold. The roles that hold it: {holders}. An "
            "administrator gives an account a role under Configuration → Access → Users."
        ),
    )


def require_permission(required: Permission):  # noqa: ANN201 -- a FastAPI dependency factory
    """The dependency a route asks for its one permission with:
    ``Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))``.

    It is both the route's declaration and its check: it answers the signed-in user,
    a browser session or a control plane API key alike, when the account holds the
    permission, and refuses with 403 and the roles that hold it otherwise. The
    permission is carried on the dependency so the route walk (the test that every
    route asks for one, the MCP catalog) can read it.
    """

    async def _require(user: User = Depends(require_user)) -> User:
        if required.value not in user.permissions:
            raise permission_refusal(user, required)
        return user

    _require.required_permission = required  # type: ignore[attr-defined]
    _require.__name__ = f"require_permission_{required.name.lower()}"
    return _require


def holds_permission(user: User, permission: Permission) -> bool:
    """Whether the account holds a permission: for a route that does more for an
    account that holds a second one (every account's keys rather than its own)."""
    return permission.value in user.permissions


#: How recent a sign-in must be for an account without a password (single sign-on) to
#: confirm its own identity: it cannot type a password, so a fresh sign-in is its
#: confirmation.
RECENT_SIGN_IN_SECONDS = 10 * 60


#: The response header of a refusal by ``confirm_own_identity``: which confirmation the
#: signed-in person is asked for. A page reads it instead of the refusal's sentence.
CONFIRM_IDENTITY_HEADER = "X-Onprem-Ai-Confirm-Identity"
#: The account's own password is missing or not correct: ask for it.
CONFIRM_IDENTITY_BY_PASSWORD = "password"
#: A single sign-on account's last sign-in is too old: it signs in again.
CONFIRM_IDENTITY_BY_RECENT_SIGN_IN = "recent-sign-in"


async def confirm_own_identity(
    request: Request,
    session: AsyncSession,
    user: User,
    password: str | None,
    what: str,
) -> None:
    """The confirmation a sensitive action asks of the signed-in person, that it is
    still them at the browser: their own password, or, for an account without one
    (single sign-on), a sign-in within the last ``RECENT_SIGN_IN_SECONDS``. Asked by an
    administrator's certificate actions, and by any account that allows an agent access
    from an address other than its own browser's
    (``control_plane_api_keys.create_control_plane_api_key``). ``what`` starts the
    refusal: the action in operator words ("Rotating the root certificate"). Refused
    with 403 and the next step; never 401, which would end the session.

    Every refusal carries the response header ``X-Onprem-Ai-Confirm-Identity``
    (``CONFIRM_IDENTITY_HEADER``), which tells a page which confirmation to ask for, so
    no page parses the sentence: ``password`` when the account's password is missing or
    not correct, ``recent-sign-in`` when a single sign-on account must sign in again."""
    row = await session.get(UserRow, user.user_id)
    stored_password_hash = row.password_hash if row is not None else None
    if stored_password_hash is None:
        started_at = request.session.get(SESSION_STARTED_AT_KEY)
        if isinstance(started_at, int) and int(time.time()) - started_at <= RECENT_SIGN_IN_SECONDS:
            return
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                f"{what} needs a recent sign-in: your account signs in with single sign-on, "
                "and the last sign-in is more than 10 minutes old. Sign out, sign in "
                "again, and repeat it within 10 minutes."
            ),
            headers={CONFIRM_IDENTITY_HEADER: CONFIRM_IDENTITY_BY_RECENT_SIGN_IN},
        )
    if not password:
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=f"{what} needs your password to confirm it. Enter it and try again.",
            headers={CONFIRM_IDENTITY_HEADER: CONFIRM_IDENTITY_BY_PASSWORD},
        )
    if not await asyncio.to_thread(password_hash.verify, password, stored_password_hash):
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail=(
                "The password is not correct, so nothing was changed. Enter your own "
                "password and try again."
            ),
            headers={CONFIRM_IDENTITY_HEADER: CONFIRM_IDENTITY_BY_PASSWORD},
        )
