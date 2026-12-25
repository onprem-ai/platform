"""Users: every account, its roles, and the administrator's switch for each.

The Configuration page's Users card lists every account, people (local and single
sign-on alike) and service accounts, with the roles each holds. An administrator
deactivates and reactivates an account, and adds and removes its roles one at a time
(``add-role``, ``remove-role``). What a role allows is ``control_plane.permissions``;
``list-roles`` serves the roles with the one-line description shown wherever a role
is picked.

An administrator also sets a local account's password (``set-password``): the way in
for an account the recovery commands made, which has none, and for a person who lost
theirs. A person changes their own password with ``change-own-password``. Whose password
may be set, and why not, is ``control_plane.account_passwords``. A password set either
way signs out every other browser session of the account; its control plane API keys
keep working (deactivate the account, or revoke them, to stop those).

Deactivating an account refuses it everywhere on its next request: its browser
sessions (``_session_user`` in ``control_plane.auth``) and its control plane API
keys (``_control_plane_api_key_user``) both read ``is_active``. That is why this
card covers single sign-on accounts too: removing a person at the identity provider
stops their next sign-in, but only this switch stops their control plane API keys.

``is_active`` records an administrator's decision about one person and nothing
else. Accounts are deactivated, never deleted, so the audit trail and the control
plane API keys an account created keep pointing at a real record.

Whether each command is available for an account is decided here and sent with the
account, with the reason when it is not; the card only renders it. Every command
needs its permission, users:read or users:write: privileged permissions, which a
control plane API key reaches only when its scopes name them
(``control_plane.permissions.PRIVILEGED_PERMISSIONS``).

A single sign-on account's roles are the identity provider's: they are set from its
groups at every sign-in (``control_plane.oidc``), so they are not changed here.
"""

import asyncio
import uuid
from datetime import UTC, datetime
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import delete, func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.account_passwords import (
    PASSWORD_MAXIMUM_LENGTH,
    PASSWORD_MINIMUM_LENGTH,
    change_own_password_unavailable_reason,
    set_password_unavailable_reason,
)
from control_plane.auth import password_hash, require_permission
from control_plane.database import get_session
from control_plane.models import ControlPlaneApiKeyRow, UserRoleRow, UserRow
from control_plane.permissions import (
    ROLE_DESCRIPTIONS,
    ROLE_DISPLAY_NAMES,
    ROLE_PERMISSIONS,
    Permission,
    Role,
)
from control_plane.oidc import SIGN_IN_METHOD_SESSION_KEY
from control_plane.schemas import User
from control_plane.sessions import start_session

_STRICT = ConfigDict(extra="forbid", strict=True)

router = APIRouter(prefix="/api/v1/users", tags=["users"])

#: How an account signs in: a password stored here (``local``), the identity provider
#: (``oidc``), or never (``service-account``: it only owns control plane API keys).
SignInKind = Literal["local", "oidc", "service-account"]

_DEACTIVATE_OWN_ACCOUNT_REASON = (
    "You cannot deactivate your own account: you would be signed out with no way back "
    "in. Ask another administrator to do it."
)
_DEACTIVATE_LAST_ADMINISTRATOR_REASON = (
    "This is the only active administrator. Deactivating it would leave nobody who can "
    "manage the control plane. Give another account the Administrator role first."
)
_REMOVE_LAST_ADMINISTRATOR_REASON = (
    "This is the only active administrator. Removing the Administrator role would leave "
    "nobody who can manage the control plane. Give another account the Administrator "
    "role first."
)
_REMOVE_OWN_ADMINISTRATOR_REASON = (
    "You cannot remove the Administrator role from your own account: you would lose the "
    "right to undo it. Ask another administrator to do it."
)
_REMOVE_LAST_ROLE_REASON = (
    "This is the account's only role, and every account holds at least one. Add the "
    "role it should hold instead first, then remove this one."
)
_SERVICE_ACCOUNT_REASON = (
    "This is a service account the control plane keeps for one of its own components: "
    "its roles and its status are set by the control plane, never changed here."
)
_SINGLE_SIGN_ON_ROLES_REASON = (
    "This account signs in with single sign-on, so its roles come from its groups at the "
    "identity provider and are set again at every sign-in. Change its groups there, or "
    "the group settings under Configuration → Access → Sign-in."
)
_ALREADY_INACTIVE_REASON = "This account is already deactivated."
_ALREADY_ACTIVE_REASON = "This account is already active."


class RoleView(BaseModel):
    """One built-in role, as a role picker shows it."""

    model_config = _STRICT

    role: str
    display_name: str
    #: What the role allows, in one line, shown wherever the role is picked.
    description: str
    permissions: list[str]


class RoleListResponse(BaseModel):
    """Every built-in role, in the order a picker lists them."""

    model_config = _STRICT

    roles: list[RoleView]


class UserView(BaseModel):
    """One account as the Users card shows it."""

    model_config = _STRICT

    user_id: str
    username: str
    email: str | None
    #: ``person`` or ``service-account``.
    account_kind: str
    sign_in_kind: SignInKind
    #: The roles the account holds, in their listed order.
    roles: list[str]
    #: Why the account's roles cannot be changed here; None when they can.
    roles_unavailable_reason: str | None
    is_active: bool
    created_at: datetime
    #: When the account last signed in with a browser; None until it first does.
    last_sign_in_at: datetime | None
    #: The control plane API keys of this account that are not revoked: what stops
    #: working, besides its browser sessions, when it is deactivated.
    active_control_plane_api_key_count: int
    #: Why Deactivate is not available for this account; None when it is.
    deactivate_unavailable_reason: str | None
    #: Why Reactivate is not available for this account; None when it is.
    reactivate_unavailable_reason: str | None
    #: Whether the account has a password it can sign in with.
    has_password: bool
    #: When the password was last set or changed after the account was created; None
    #: while that never happened.
    password_changed_at: datetime | None
    #: Why Set password is not available for this account; None when it is.
    set_password_unavailable_reason: str | None


class UserListResponse(BaseModel):
    """Every account that can sign in, oldest first."""

    model_config = _STRICT

    users: list[UserView]


class UserCommandRequest(BaseModel):
    """The account a command acts on, by the id the list shows."""

    model_config = _STRICT

    user_id: str = Field(description="The account's id, as the user list shows it.")


class UserRoleCommandRequest(BaseModel):
    """One role of one account, for adding or removing it."""

    model_config = _STRICT

    user_id: str = Field(description="The account's id, as the user list shows it.")
    role: Literal["administrator", "operator", "viewer", "error-report-submitter"] = Field(
        description=(
            "One role, by the name GET /api/v1/users/list-roles lists: administrator, "
            "operator, viewer or error-report-submitter."
        )
    )


_NEW_PASSWORD_DESCRIPTION = (
    f"The new password: {PASSWORD_MINIMUM_LENGTH} to {PASSWORD_MAXIMUM_LENGTH} characters, "
    "the same rule as the first administrator's password."
)


class SetPasswordRequest(BaseModel):
    """The new password of another local account."""

    model_config = _STRICT

    user_id: str = Field(description="The account's id, as the user list shows it.")
    new_password: str = Field(
        min_length=PASSWORD_MINIMUM_LENGTH,
        max_length=PASSWORD_MAXIMUM_LENGTH,
        description=_NEW_PASSWORD_DESCRIPTION,
    )


class ChangeOwnPasswordRequest(BaseModel):
    """The signed-in account's current password and its new one."""

    model_config = _STRICT

    current_password: str | None = Field(
        default=None,
        max_length=PASSWORD_MAXIMUM_LENGTH,
        description=(
            "Your password now. Required when your account has one; leave it out (or "
            "null) only when it has none yet, as an account the recovery commands made."
        ),
    )
    new_password: str = Field(
        min_length=PASSWORD_MINIMUM_LENGTH,
        max_length=PASSWORD_MAXIMUM_LENGTH,
        description=_NEW_PASSWORD_DESCRIPTION,
    )


class ChangeOwnPasswordResponse(BaseModel):
    """The account whose password changed, and when."""

    model_config = _STRICT

    user_id: str
    username: str
    password_changed_at: datetime


def _api_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _actor(user: User) -> UserActor:
    return UserActor.of(user)


def _audit_target(user_row: UserRow) -> AuditTarget:
    return AuditTarget(kind="user", id=str(user_row.user_id))


def _sign_in_kind(user_row: UserRow) -> SignInKind:
    if user_row.account_kind == "service-account":
        return "service-account"
    return "oidc" if user_row.oidc_issuer is not None else "local"


def _roles_unavailable_reason(user_row: UserRow) -> str | None:
    if user_row.account_kind == "service-account":
        return _SERVICE_ACCOUNT_REASON
    return _SINGLE_SIGN_ON_ROLES_REASON if user_row.oidc_issuer is not None else None


def _deactivate_unavailable_reason(
    user_row: UserRow,
    roles: frozenset[Role],
    signed_in_user: User,
    active_administrator_count: int,
) -> str | None:
    if user_row.account_kind == "service-account":
        return _SERVICE_ACCOUNT_REASON
    if not user_row.is_active:
        return _ALREADY_INACTIVE_REASON
    if user_row.user_id == signed_in_user.user_id:
        return _DEACTIVATE_OWN_ACCOUNT_REASON
    if Role.ADMINISTRATOR in roles and active_administrator_count <= 1:
        return _DEACTIVATE_LAST_ADMINISTRATOR_REASON
    return None


def _reactivate_unavailable_reason(user_row: UserRow) -> str | None:
    if user_row.account_kind == "service-account":
        return _SERVICE_ACCOUNT_REASON
    return _ALREADY_ACTIVE_REASON if user_row.is_active else None


def _active_administrators():  # noqa: ANN202 -- a SQLAlchemy select
    """The active people who hold the Administrator role."""
    return (
        select(UserRow.user_id)
        .join(UserRoleRow, UserRoleRow.user_id == UserRow.user_id)
        .where(
            UserRoleRow.role == Role.ADMINISTRATOR.value,
            UserRow.is_active.is_(True),
            UserRow.account_kind == "person",
        )
    )


async def _active_administrator_count(database_session: AsyncSession) -> int:
    return int(
        await database_session.scalar(
            select(func.count()).select_from(_active_administrators().subquery())
        )
        or 0
    )


async def _roles_by_account(database_session: AsyncSession) -> dict[uuid.UUID, frozenset[Role]]:
    rows = await database_session.execute(select(UserRoleRow.user_id, UserRoleRow.role))
    held: dict[uuid.UUID, set[Role]] = {}
    for user_id, role in rows.tuples().all():
        held.setdefault(user_id, set()).add(Role(role))
    return {user_id: frozenset(roles) for user_id, roles in held.items()}


async def _active_control_plane_api_key_counts(
    database_session: AsyncSession,
) -> dict[uuid.UUID, int]:
    rows = await database_session.execute(
        select(ControlPlaneApiKeyRow.user_id, func.count())
        .where(ControlPlaneApiKeyRow.revoked_at.is_(None))
        .group_by(ControlPlaneApiKeyRow.user_id)
    )
    return {user_id: int(count) for user_id, count in rows.tuples().all()}


def _user_view(
    user_row: UserRow,
    roles: frozenset[Role],
    signed_in_user: User,
    active_administrator_count: int,
    active_control_plane_api_key_counts: dict[uuid.UUID, int],
) -> UserView:
    return UserView(
        user_id=str(user_row.user_id),
        username=user_row.username,
        email=user_row.email,
        account_kind=user_row.account_kind,
        sign_in_kind=_sign_in_kind(user_row),
        roles=[role.value for role in Role if role in roles],
        roles_unavailable_reason=_roles_unavailable_reason(user_row),
        is_active=user_row.is_active,
        created_at=user_row.created_at,
        last_sign_in_at=user_row.last_sign_in_at,
        active_control_plane_api_key_count=active_control_plane_api_key_counts.get(
            user_row.user_id, 0
        ),
        deactivate_unavailable_reason=_deactivate_unavailable_reason(
            user_row, roles, signed_in_user, active_administrator_count
        ),
        reactivate_unavailable_reason=_reactivate_unavailable_reason(user_row),
        has_password=user_row.password_hash is not None,
        password_changed_at=user_row.password_changed_at,
        set_password_unavailable_reason=set_password_unavailable_reason(
            user_row, signed_in_user.user_id
        ),
    )


async def _user_view_of(
    database_session: AsyncSession, user_row: UserRow, signed_in_user: User
) -> UserView:
    return _user_view(
        user_row,
        (await _roles_by_account(database_session)).get(user_row.user_id, frozenset()),
        signed_in_user,
        await _active_administrator_count(database_session),
        await _active_control_plane_api_key_counts(database_session),
    )


async def _account_row(
    database_session: AsyncSession, raw_user_id: str, *, lock: bool
) -> UserRow:
    """The account a command names, or the refusal that says it does not exist."""
    try:
        user_id = uuid.UUID(raw_user_id)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"{raw_user_id!r} is not a valid user id: use the id the user list shows.",
        ) from exc
    query = select(UserRow).where(UserRow.user_id == user_id)
    if lock:
        query = query.with_for_update()
    user_row = await database_session.scalar(query)
    if user_row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No user with id {raw_user_id} exists. Reload Configuration → Access → Users to "
                "see the current accounts."
            ),
        )
    return user_row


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


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_users(
    user: Annotated[User, Depends(require_permission(Permission.USERS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserListResponse:
    """Every account, people and service accounts, active and deactivated, oldest
    first, with its roles and whether each command is available for it and why not.
    In a signed-in browser session."""
    user_rows = (
        await database_session.scalars(
            select(UserRow).order_by(UserRow.created_at, UserRow.username)
        )
    ).all()
    roles_by_account = await _roles_by_account(database_session)
    active_administrator_count = await _active_administrator_count(database_session)
    active_control_plane_api_key_counts = await _active_control_plane_api_key_counts(
        database_session
    )
    return UserListResponse(
        users=[
            _user_view(
                user_row,
                roles_by_account.get(user_row.user_id, frozenset()),
                user,
                active_administrator_count,
                active_control_plane_api_key_counts,
            )
            for user_row in user_rows
        ]
    )


@router.get("/list-roles", **admin_ui(shared_with_agents()))
async def list_roles(
    _user: Annotated[User, Depends(require_permission(Permission.USERS_READ))],
) -> RoleListResponse:
    """Every built-in role with what it allows: its one-line description and its
    permissions. The roles are fixed; an account holds one or more of them."""
    return RoleListResponse(
        roles=[
            RoleView(
                role=role.value,
                display_name=ROLE_DISPLAY_NAMES[role],
                description=ROLE_DESCRIPTIONS[role],
                permissions=sorted(permission.value for permission in ROLE_PERMISSIONS[role]),
            )
            for role in Role
        ]
    )


@router.post("/deactivate", **admin_ui(audited("user.deactivate")))
async def deactivate_user(
    request: UserCommandRequest,
    user: Annotated[User, Depends(require_permission(Permission.USERS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserView:
    """Stop an account from working: its browser sessions and its control plane API
    keys are refused from their next request. Nothing is deleted, and Reactivate
    undoes it. Refused for your own account and for the only active administrator.
    Needs users:write, a privileged permission: a control plane API key reaches it only
    when users:write is named in its scopes.
    """
    await _lock_administrators(database_session)
    user_row = await _account_row(database_session, request.user_id, lock=True)
    unavailable_reason = _deactivate_unavailable_reason(
        user_row,
        (await _roles_by_account(database_session)).get(user_row.user_id, frozenset()),
        user,
        await _active_administrator_count(database_session),
    )
    if unavailable_reason == _ALREADY_INACTIVE_REASON:
        # Idempotent: the outcome the operator asked for is already the state.
        return await _user_view_of(database_session, user_row, user)
    if unavailable_reason is not None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=f"The account {user_row.username} was not deactivated. {unavailable_reason}",
        )
    user_row.is_active = False
    await record_audit(
        database_session,
        action="user.deactivate",
        trigger=_api_trigger("/api/v1/users/deactivate"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={"username": user_row.username},
        outcome="succeeded",
    )
    await _commit(database_session, f"deactivate the account {user_row.username}")
    return await _user_view_of(database_session, user_row, user)


@router.post("/reactivate", **admin_ui(audited("user.reactivate")))
async def reactivate_user(
    request: UserCommandRequest,
    user: Annotated[User, Depends(require_permission(Permission.USERS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserView:
    """Let a deactivated account work again: it can sign in, and its control plane API
    keys that were not revoked work again. Idempotent: an active account is returned as
    it is."""
    user_row = await _account_row(database_session, request.user_id, lock=True)
    if user_row.account_kind == "service-account":
        raise _refused(user_row.username, "it was not reactivated", _SERVICE_ACCOUNT_REASON)
    if user_row.is_active:
        return await _user_view_of(database_session, user_row, user)
    user_row.is_active = True
    await record_audit(
        database_session,
        action="user.reactivate",
        trigger=_api_trigger("/api/v1/users/reactivate"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={"username": user_row.username},
        outcome="succeeded",
    )
    await _commit(database_session, f"reactivate the account {user_row.username}")
    return await _user_view_of(database_session, user_row, user)


async def _lock_administrators(database_session: AsyncSession) -> None:
    """Lock the administrators' accounts before counting them, so two administrators
    changing each other at once cannot both pass the last-administrator check."""
    await database_session.execute(
        select(UserRow.user_id)
        .where(UserRow.user_id.in_(_active_administrators()))
        .with_for_update()
    )


async def _account_roles(database_session: AsyncSession, user_id: uuid.UUID) -> frozenset[Role]:
    return (await _roles_by_account(database_session)).get(user_id, frozenset())


def _refused(username: str, what: str, reason: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=f"The account {username} was not changed: {what}. {reason}",
    )


@router.post("/add-role", **admin_ui(audited("user.add-role")))
async def add_user_role(
    request: UserRoleCommandRequest,
    user: Annotated[User, Depends(require_permission(Permission.USERS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserView:
    """Give an account one more role: afterwards it holds the role, and may do what any
    of its roles allows from its next request. Adding a role it holds already changes
    nothing. Refused for a single sign-on account, whose roles come from its groups."""
    role = Role(request.role)
    user_row = await _account_row(database_session, request.user_id, lock=True)
    reason = _roles_unavailable_reason(user_row)
    if reason is not None:
        raise _refused(user_row.username, f"the role {role.value} was not added", reason)
    if role in await _account_roles(database_session, user_row.user_id):
        return await _user_view_of(database_session, user_row, user)
    database_session.add(UserRoleRow(user_id=user_row.user_id, role=role.value))
    await record_audit(
        database_session,
        action="user.add-role",
        trigger=_api_trigger("/api/v1/users/add-role"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={"username": user_row.username, "role": role.value},
        outcome="succeeded",
    )
    await _commit(database_session, f"give the account {user_row.username} the role {role.value}")
    return await _user_view_of(database_session, user_row, user)


@router.post("/remove-role", **admin_ui(audited("user.remove-role")))
async def remove_user_role(
    request: UserRoleCommandRequest,
    user: Annotated[User, Depends(require_permission(Permission.USERS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserView:
    """Take one role from an account: afterwards it no longer holds it. Removing a role
    it does not hold changes nothing. Refused when it is the account's only role, when it
    would take the Administrator role from the only active administrator or from your
    own account, and for a single sign-on account, whose roles come from its groups."""
    role = Role(request.role)
    await _lock_administrators(database_session)
    user_row = await _account_row(database_session, request.user_id, lock=True)
    what = f"the role {role.value} was not removed"
    reason = _roles_unavailable_reason(user_row)
    if reason is not None:
        raise _refused(user_row.username, what, reason)
    roles = await _account_roles(database_session, user_row.user_id)
    if role not in roles:
        return await _user_view_of(database_session, user_row, user)
    if roles == {role}:
        raise _refused(user_row.username, what, _REMOVE_LAST_ROLE_REASON)
    if role is Role.ADMINISTRATOR:
        if user_row.user_id == user.user_id:
            raise _refused(user_row.username, what, _REMOVE_OWN_ADMINISTRATOR_REASON)
        if user_row.is_active and await _active_administrator_count(database_session) <= 1:
            raise _refused(user_row.username, what, _REMOVE_LAST_ADMINISTRATOR_REASON)
    await database_session.execute(
        delete(UserRoleRow).where(
            UserRoleRow.user_id == user_row.user_id, UserRoleRow.role == role.value
        )
    )
    await record_audit(
        database_session,
        action="user.remove-role",
        trigger=_api_trigger("/api/v1/users/remove-role"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={"username": user_row.username, "role": role.value},
        outcome="succeeded",
    )
    await _commit(
        database_session, f"take the role {role.value} from the account {user_row.username}"
    )
    return await _user_view_of(database_session, user_row, user)


async def _hashed(password: str) -> str:
    """The stored form of a password: the slow hash runs off the event loop."""
    return await asyncio.to_thread(password_hash.hash, password)


@router.post("/set-password", **admin_ui(audited("user.set-password")))
async def set_user_password(
    request: SetPasswordRequest,
    user: Annotated[User, Depends(require_permission(Permission.USERS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> UserView:
    """Replace another local account's password, or give it its first one (an account
    the recovery commands made has none). The person signs in with the new password;
    every browser session of the account is signed out, and its control plane API keys
    keep working. Refused for a single sign-on account (the identity provider keeps its
    password), a service account (it never signs in) and your own account (use
    change-own-password, which asks for your current password). Needs users:write, a
    privileged permission: a control plane API key reaches it only when users:write is
    named in its scopes.
    """
    # Hashed before the account is locked: the slow work holds no row lock.
    digest = await _hashed(request.new_password)
    user_row = await _account_row(database_session, request.user_id, lock=True)
    reason = set_password_unavailable_reason(user_row, user.user_id)
    if reason is not None:
        raise _refused(user_row.username, "its password was not set", reason)
    user_row.password_hash = digest
    user_row.password_changed_at = datetime.now(UTC)
    await record_audit(
        database_session,
        action="user.set-password",
        trigger=_api_trigger("/api/v1/users/set-password"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={"username": user_row.username},
        outcome="succeeded",
    )
    await _commit(database_session, f"set the password of the account {user_row.username}")
    return await _user_view_of(database_session, user_row, user)


@router.post("/change-own-password", **admin_ui(audited("user.change-own-password")))
async def change_own_password(
    body: ChangeOwnPasswordRequest,
    http_request: Request,
    user: Annotated[
        User, Depends(require_permission(Permission.USERS_CHANGE_OWN_PASSWORD))
    ],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ChangeOwnPasswordResponse:
    """Change the password of the account that makes the request (a browser session's,
    or the account of the control plane API key), with its current password; an account
    without one yet (made by the recovery commands) sets its first password without it.
    Every other browser session of the account is signed out; the session that made the
    request stays signed in, and the account's control plane API keys keep working.
    Refused for a single sign-on account, whose password the identity provider keeps.
    Needs users:change-own-password, which every role but the Error report submitter
    holds; a control plane API key reaches it only when its scopes name it.
    """
    # Locked for the whole change: two changes of one password at once run one after
    # the other, and the second must know the first one's password. The lock is the
    # account's own row, so holding it while the password is hashed blocks nobody else.
    user_row = await _account_row(database_session, str(user.user_id), lock=True)
    reason = change_own_password_unavailable_reason(
        user_row,
        frozenset(Permission(permission) for permission in user.permissions),
        with_control_plane_api_key=user.control_plane_api_key_id is not None,
    )
    if reason is not None:
        raise _refused(user_row.username, "the password was not changed", reason)
    stored_password_hash = user_row.password_hash
    if stored_password_hash is not None:
        if not body.current_password:
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail=(
                    "The password was not changed: your account has a password, so the "
                    "change needs it. Enter your current password and try again."
                ),
            )
        if not await asyncio.to_thread(
            password_hash.verify, body.current_password, stored_password_hash
        ):
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail=(
                    "The password was not changed: the current password is not correct. "
                    "Enter your own password and try again. If you lost it, an "
                    "administrator can set a new one under Configuration → Access → Users."
                ),
            )
    digest = await _hashed(body.new_password)
    changed_at = datetime.now(UTC)
    user_row.password_hash = digest
    user_row.password_changed_at = changed_at
    await record_audit(
        database_session,
        action="user.change-own-password",
        trigger=_api_trigger("/api/v1/users/change-own-password"),
        actor=_actor(user),
        targets=[_audit_target(user_row)],
        parameters={
            "username": user_row.username,
            "had_password": stored_password_hash is not None,
        },
        outcome="succeeded",
    )
    await _commit(database_session, f"change the password of the account {user_row.username}")
    if user.control_plane_api_key_id is None:
        # The browser session that made the change starts again, so it is not older
        # than the change and stays signed in, like a new sign-in. Its sign-in method
        # is kept.
        sign_in_method = http_request.session.get(SIGN_IN_METHOD_SESSION_KEY)
        start_session(http_request.session, str(user_row.user_id), changed_at)
        if sign_in_method is not None:
            http_request.session[SIGN_IN_METHOD_SESSION_KEY] = sign_in_method
    return ChangeOwnPasswordResponse(
        user_id=str(user_row.user_id),
        username=user_row.username,
        password_changed_at=changed_at,
    )
