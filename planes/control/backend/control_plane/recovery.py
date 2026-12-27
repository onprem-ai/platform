"""The machine's own way in: a sign-in link when nobody can sign in, and a control
plane API key made without signing in.

With single sign-on as the only login method nobody has a password, so when the identity provider is down
or misconfigured, the way back in is this command, run on the machine over SSH.
``onprem-ai-ctl`` runs it in the backend container and passes its arguments through
unchanged, so each line below is also ``sudo onprem-ai-ctl`` followed by the same
words (``recovery show-sign-in``, ``api-key create --bypass-sign-in ...``)::

    docker compose exec backend python -m control_plane.recovery show-sign-in
    docker compose exec backend python -m control_plane.recovery sign-in-link --username NAME
    docker compose exec backend python -m control_plane.recovery sign-in-link --create-administrator NAME
    docker compose exec -T backend python -m control_plane.recovery api-key create --bypass-sign-in --username NAME --name KEY_NAME

``sign-in-link`` prints a recovery link for one account. It works one time, for 15
minutes. For a local account while password sign-in is on, it sets the account's new
password (``POST /api/auth/recovery/set-password``), and the person then signs in with
it: the link authorizes that one change and starts no session. Where a password cannot
help (a single sign-on account, or password sign-in is off), it signs the account in
once, with no identity provider (``POST /api/auth/recovery/sign-in``). ``api-key create --bypass-sign-in``
makes a control plane API key that acts as one account, for a script, a provisioning
system or an agent that operates the control plane with no person signing in; it prints
the key alone on standard output, once. These two are the operations here that grant
access, and reaching them needs a shell on the machine -- the same bar as changing the
deployment's environment. Both are recorded in the audit log as the control plane
acting for the machine.

The token rides in the link's fragment (``/recovery#token=...``): a browser never
sends a fragment to a server, so the token reaches no access log, proxy log or error
report. The ``/recovery`` page asks ``POST /api/auth/recovery/check`` what the link does,
which spends nothing, then posts it to ``recovery/set-password`` or ``recovery/sign-in``.

What makes a link work once, without a new table: the link carries the account's
``last_sign_in_at`` from when it was made, and using it (setting the password, or
signing in) changes ``last_sign_in_at``. A used link, and a link made before any later sign-in of
the account, no longer matches and is refused. The link is signed with the session
secret, under its own salt, so nothing else signed with that secret is a link.

To correct the identity provider settings, change the deployment's environment and
restart the control plane; that is a shell on the machine too.
"""

import argparse
import asyncio
import shlex
import sys
import uuid
from datetime import UTC, datetime
from typing import Any

from itsdangerous import BadSignature, SignatureExpired, URLSafeTimedSerializer
from sqlalchemy import select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTarget, AuditTrigger, SystemActor, record_audit
from control_plane.config import settings
from control_plane.control_plane_address import admin_address_in_effect_of, this_machine
from control_plane.control_plane_addresses import admin_url, is_hostname_or_ip_address
from control_plane.models import ControlPlaneApiKeyRow, UserRoleRow, UserRow
from control_plane.permissions import Role
from control_plane.single_sign_on_settings import read_single_sign_on_settings_uncached

#: The commands, as an operator runs them on the control plane machine: the login
#: page's "Forgot your password?" dialog shows them (auth.py), and this module's
#: docstring and the single sign-on guide spell the same lines.
RECOVERY_COMMAND_PREFIX = "docker compose exec backend python -m control_plane.recovery"
RECOVERY_SHOW_SIGN_IN_COMMAND = f"{RECOVERY_COMMAND_PREFIX} show-sign-in"
RECOVERY_SIGN_IN_LINK_COMMAND = f"{RECOVERY_COMMAND_PREFIX} sign-in-link --username NAME"
RECOVERY_CREATE_ADMINISTRATOR_COMMAND = (
    f"{RECOVERY_COMMAND_PREFIX} sign-in-link --create-administrator NAME"
)
#: The control plane API key command, ``-T`` because its standard output is the key and
#: is usually captured by a script.
RECOVERY_API_KEY_COMMAND = (
    "docker compose exec -T backend python -m control_plane.recovery "
    "api-key create --bypass-sign-in --username NAME --name KEY_NAME"
)

#: The subcommand lines as the operator types them after the program, in refusals that
#: name the line to run instead.
SIGN_IN_LINK_WORDS = "sign-in-link"
API_KEY_CREATE_WORDS = "api-key create --bypass-sign-in"

#: How long a recovery sign-in link works.
RECOVERY_LINK_SECONDS = 15 * 60
#: The page the link opens; the token follows in the fragment.
RECOVERY_PAGE_PATH = "/recovery"
#: Keeps a recovery link apart from everything else the session secret signs.
_RECOVERY_LINK_SALT = "onprem-ai:control-plane:recovery-sign-in-link:v1"
_TRIGGER_FUNCTION = "control_plane.recovery"


class RecoveryRefused(Exception):
    """A recovery command that cannot do what it was asked; the message says why and what
    to do, in operator terms."""


class RecoveryLinkRefused(RecoveryRefused):
    """A recovery link that cannot be used; the message says why, in operator terms."""


def _serializer() -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(settings.session_secret_key, salt=_RECOVERY_LINK_SALT)


def _sign_in_marker(user_row: UserRow) -> str | None:
    """The account's last sign-in as the link carries it; None before the first one."""
    last_sign_in_at = user_row.last_sign_in_at
    if last_sign_in_at is None:
        return None
    if last_sign_in_at.tzinfo is None:
        # A driver that drops the zone (SQLite) returns the UTC wall time naive.
        last_sign_in_at = last_sign_in_at.replace(tzinfo=UTC)
    return last_sign_in_at.isoformat()


def recovery_token(user_row: UserRow) -> str:
    return _serializer().dumps(
        {"user_id": str(user_row.user_id), "last_sign_in_at": _sign_in_marker(user_row)}
    )


def _internal_trigger(command: str) -> AuditTrigger:
    return AuditTrigger(kind="internal", context={"function": f"{_TRIGGER_FUNCTION} {command}"})


async def _account_for(
    database_session: AsyncSession, *, username: str, create_administrator: bool, command: str
) -> UserRow:
    """The account a recovery command acts for, flushed, not committed.

    With ``create_administrator``, a local administrator without a password is made
    first; an account that already has the name is refused rather than reused, so the
    command never hands out an account it did not mean to. ``command`` is the
    subcommand, so a refusal names the line to run instead.
    """
    user_row = await database_session.scalar(select(UserRow).where(UserRow.username == username))
    if create_administrator:
        if user_row is not None:
            raise RecoveryRefused(
                f"An account named {username!r} already exists. Use "
                f"'{command} --username {username}' for it, or choose another name."
            )
        user_row = UserRow(
            user_id=uuid.uuid4(),
            username=username,
            email=None,
            password_hash=None,
            is_active=True,
            account_kind="person",
            created_at=datetime.now(UTC),
        )
        database_session.add(user_row)
        try:
            await database_session.flush()
            database_session.add(UserRoleRow(user_id=user_row.user_id, role=Role.ADMINISTRATOR.value))
            await database_session.flush()
        except IntegrityError as exc:
            await database_session.rollback()
            raise RecoveryRefused(
                f"The account {username!r} could not be created ({type(exc).__name__}): {exc}"
            ) from exc
    elif user_row is None or user_row.account_kind == "service-account":
        raise RecoveryRefused(
            f"No account is named {username!r}. 'show-sign-in' lists the administrators; "
            f"'{command} --create-administrator NAME' makes a new one."
        )
    if not user_row.is_active:
        raise RecoveryRefused(
            f"The account {username!r} is deactivated. Use an active administrator, "
            "reactivate this account under Configuration → Access → Users after "
            "signing in, or use --create-administrator."
        )
    return user_row


async def issue_sign_in_link(
    database_session: AsyncSession, *, username: str, create_administrator: bool
) -> str:
    """The recovery token for an account, recorded on the audit trail. Commits."""
    try:
        user_row = await _account_for(
            database_session,
            username=username,
            create_administrator=create_administrator,
            command=SIGN_IN_LINK_WORDS,
        )
    except RecoveryRefused as refused:
        raise RecoveryLinkRefused(str(refused)) from refused
    await record_audit(
        database_session,
        action="auth.recovery-link-issued",
        trigger=_internal_trigger("sign-in-link"),
        actor=SystemActor(),
        targets=[AuditTarget(kind="user", id=str(user_row.user_id))],
        parameters={
            "username": user_row.username,
            "created_administrator": create_administrator,
            "valid_for_seconds": RECOVERY_LINK_SECONDS,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    return recovery_token(user_row)


async def issue_control_plane_api_key(
    database_session: AsyncSession,
    *,
    username: str,
    create_administrator: bool,
    name: str,
    lifetime_days: int | None,
    scopes: list[str] | None = None,
) -> str:
    """A new control plane API key that acts as an account, recorded on the audit trail
    as the control plane acting for the machine. Commits. The key is returned and
    exists nowhere else: only its digest is stored, and no copy is kept.

    The key is made by the same implementation as the create route
    (``control_plane_api_keys.create_control_plane_api_key_row``): the same name rule,
    shape, digest and audit action, ``control-plane-api-key.create``, here with the
    system actor and this command as its trigger.
    """
    # Imported here: control_plane.auth imports this module for its command lines, and
    # control_plane_api_keys imports control_plane.auth.
    from control_plane.control_plane_api_keys import (
        ControlPlaneApiKeyLifetime,
        ControlPlaneApiKeyRefused,
        create_control_plane_api_key_row,
    )

    user_row = await _account_for(
        database_session,
        username=username,
        create_administrator=create_administrator,
        command=API_KEY_CREATE_WORDS,
    )
    try:
        _row, control_plane_api_key = await create_control_plane_api_key_row(
            database_session,
            user_id=user_row.user_id,
            owner_words=f"of {user_row.username!r}",
            name=name,
            lifetime=ControlPlaneApiKeyLifetime(lifetime_days=lifetime_days),
            store_secret_value=False,
            scopes=scopes,
            trigger=_internal_trigger(API_KEY_CREATE_WORDS),
            actor=SystemActor(),
            # A command on the machine: no request, so no address.
            client_ip=None,
            additional_parameters={
                "username": user_row.username,
                "created_administrator": create_administrator,
            },
            additional_targets=[AuditTarget(kind="user", id=str(user_row.user_id))],
        )
    except ControlPlaneApiKeyRefused as refused:
        await database_session.rollback()
        raise RecoveryRefused(str(refused)) from refused
    try:
        await database_session.commit()
    except IntegrityError as exc:
        # Two commands naming the same key at once: the second loses the unique name.
        await database_session.rollback()
        raise RecoveryRefused(
            f"The control plane API key {name!r} of {username!r} could not be recorded "
            f"({type(exc).__name__}): {exc}. Another key with that name was made at the "
            "same moment; run the command again with another name."
        ) from exc
    return control_plane_api_key


API_KEY_REVOKE_WORDS = "api-key revoke"


async def revoke_control_plane_api_key_on_the_machine(
    database_session: AsyncSession,
    *,
    username: str | None,
    name: str | None,
    control_plane_api_key_id: str | None,
) -> str:
    """Revoke one key, named by its account and name or by its id, recorded on the audit
    trail as the control plane acting for the machine. Commits. Answers what was done;
    a key revoked before is answered as that."""
    from control_plane.control_plane_api_keys import revoke_control_plane_api_key_row

    query = select(ControlPlaneApiKeyRow, UserRow.username).join(
        UserRow, UserRow.user_id == ControlPlaneApiKeyRow.user_id
    )
    if control_plane_api_key_id is not None:
        try:
            key_id = uuid.UUID(control_plane_api_key_id)
        except ValueError as exc:
            raise RecoveryRefused(
                f"--id {control_plane_api_key_id!r} is not a control plane API key id (a "
                "UUID). Name the key with --username NAME --name KEY_NAME instead. Nothing "
                "was changed."
            ) from exc
        query = query.where(ControlPlaneApiKeyRow.control_plane_api_key_id == key_id)
        what = f"the id {key_id}"
    else:
        query = query.where(UserRow.username == username, ControlPlaneApiKeyRow.name == name)
        what = f"the name {name!r} on the account {username!r}"
    found = (await database_session.execute(query)).tuples().one_or_none()
    if found is None:
        raise RecoveryRefused(
            f"No control plane API key has {what}. Settings -> MCP access lists every key "
            "with its account. Nothing was changed."
        )
    key_row, owner = found
    already_revoked = key_row.revoked_at is not None
    revoked_at = await revoke_control_plane_api_key_row(
        database_session,
        key_row,
        trigger=_internal_trigger(API_KEY_REVOKE_WORDS),
        actor=SystemActor(),
        client_ip=None,
    )
    await database_session.commit()
    done = "was already revoked" if already_revoked else "is revoked and no longer works"
    return (
        f"The control plane API key {key_row.name!r} of {owner!r} {done} "
        f"(since {revoked_at.isoformat(timespec='seconds')})."
    )


async def recovery_token_account(
    database_session: AsyncSession, token: str, *, lock: bool = False
) -> UserRow:
    """The account a recovery link is for, checked but not spent: the link is valid,
    unexpired, unused, and its account active. Raises ``RecoveryLinkRefused`` with the
    reason otherwise."""
    try:
        payload: Any = _serializer().loads(token, max_age=RECOVERY_LINK_SECONDS)
    except SignatureExpired as exc:
        raise RecoveryLinkRefused(
            "This recovery sign-in link expired: it works for 15 minutes. Make a new one "
            "on the machine with 'onprem-ai-ctl recovery sign-in-link'."
        ) from exc
    except BadSignature as exc:
        raise RecoveryLinkRefused(
            "This recovery sign-in link is not valid. Copy the whole link the recovery "
            "command printed, or make a new one."
        ) from exc
    try:
        user_id = uuid.UUID(str(payload["user_id"]))
        expected_marker = payload["last_sign_in_at"]
    except (KeyError, TypeError, ValueError) as exc:
        raise RecoveryLinkRefused(
            "This recovery sign-in link is not valid. Make a new one."
        ) from exc
    query = select(UserRow).where(UserRow.user_id == user_id)
    user_row = await database_session.scalar(query.with_for_update() if lock else query)
    if user_row is None or user_row.account_kind == "service-account" or not user_row.is_active:
        raise RecoveryLinkRefused(
            "The account this recovery sign-in link is for no longer exists or is "
            "deactivated. Make a link for another administrator."
        )
    if _sign_in_marker(user_row) != expected_marker:
        raise RecoveryLinkRefused(
            "This recovery sign-in link was already used, or the account signed in after "
            "it was made. A link works one time; make a new one."
        )
    return user_row


def recovery_sets_password(user_row: UserRow, password_sign_in_enabled: bool) -> bool:
    """What a recovery link does for this account: set a new password (a local account
    while password sign-in is on), or sign in once (a single sign-on account, or no
    password sign-in at all, where a password could not help)."""
    return password_sign_in_enabled and user_row.oidc_issuer is None


async def use_recovery_token(database_session: AsyncSession, token: str) -> UserRow:
    """The account a recovery link is for, after making the link unusable. Commits
    nothing itself: the caller records what the link did and commits, in one
    transaction with the change that spends the link."""
    user_row = await recovery_token_account(database_session, token, lock=True)
    user_row.last_sign_in_at = datetime.now(UTC)
    return user_row


async def _show_sign_in(database_session: AsyncSession) -> str:
    single_sign_on_settings = await read_single_sign_on_settings_uncached(database_session)
    administrators = (
        await database_session.scalars(
            select(UserRow)
            .join(UserRoleRow, UserRoleRow.user_id == UserRow.user_id)
            .where(
                UserRoleRow.role == Role.ADMINISTRATOR.value,
                UserRow.account_kind == "person",
            )
            .order_by(UserRow.username)
        )
    ).all()
    lines = [
        f"Login methods: {', '.join(single_sign_on_settings.login_methods)}"
        f" (from the {single_sign_on_settings.login_methods_source} settings)",
        "Identity provider settings: from the "
        f"{single_sign_on_settings.identity_provider_source} settings",
        f"Issuer URL: {single_sign_on_settings.oidc_issuer_url or 'not set'}",
        f"Client ID: {single_sign_on_settings.oidc_client_id or 'not set'}",
        "Client secret: "
        + ("set" if single_sign_on_settings.oidc_client_secret_configured else "not set"),
        f"Administrator group: {single_sign_on_settings.oidc_administrator_group or 'not set'}",
        f"Allowed group: {single_sign_on_settings.oidc_allowed_group or 'not set'}",
        f"AUTH_FORCE_LOCAL_LOGIN: {single_sign_on_settings.force_local_login}",
        "",
        "Administrators:",
    ]
    if not administrators:
        lines.append("  none")
    for administrator in administrators:
        kind = "single sign-on" if administrator.oidc_issuer is not None else "local"
        state = "active" if administrator.is_active else "deactivated"
        lines.append(f"  {administrator.username} ({kind}, {state})")
    return "\n".join(lines)


_SHOW_SIGN_IN_DESCRIPTION = """\
Print how people sign in to this control plane: the login methods, the identity
provider settings (never the client secret), and every administrator with whether the
account is local or single sign-on and active. Reads only; changes nothing."""

_SIGN_IN_LINK_DESCRIPTION = """\
Print a recovery link for the account. It works once, within 15 minutes. For a local
account while password sign-in is on, the link opens a page that sets the account's new
password, and the person then signs in with it. Where a password cannot help (a single
sign-on account, or password sign-in is off), the link signs the account in once,
whatever the sign-in settings say. The audit log records the link. Treat the link as a
password: it lands in the terminal's scrollback."""

_API_KEY_CREATE_DESCRIPTION = """\
Print a new control plane API key, shown this once, for a script, a provisioning system
or an agent. --bypass-sign-in says why this command runs on the control plane's
machine, as root: nobody signs in to make the key.

The key is an ordinary control plane API key. It acts as the account, with the
account's rights on the control plane's API and MCP, except the privileged ones (making
keys, revealing stored secrets, managing accounts and sign-in, changing model catalogs):
the same as a key made under Settings -> MCP access with the default scope. --scope names
the privileged ones it needs as well. It works from any machine that
reaches the control plane's admin address, and the audit log names the account and the
key for everything it does. Revoke it with api-key revoke on this machine, or under
Settings -> MCP access, where every key of the account is listed. Treat it as a password: it lands in the terminal's scrollback,
so capture it with $(...) in a script."""

_API_KEY_REVOKE_DESCRIPTION = """\
Stop a control plane API key from working, from its next request on. This cannot be
undone; the key stays in the list as revoked, and the audit log records it. It revokes any
account's key, however it was made. Name the key by its account and name, or by its id."""

_ACCOUNT_HELP = (
    "The account the {what} acts as: an existing account, by its username."
)
_CREATE_ADMINISTRATOR_HELP = (
    "Create a local administrator named NAME first, and {what} acts as it. A name an "
    "account already has is refused: use --username for that account. The new account "
    "has no password until one is set: by the person, with Change my password in the "
    "account menu after signing in, or by an administrator, with Set password under "
    "Configuration -> Access -> Users. Deactivate it there when it is no longer needed."
)


def _argument_parser() -> argparse.ArgumentParser:
    # Imported here for the reason issue_control_plane_api_key gives.
    from control_plane.control_plane_api_keys import (
        DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
        MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
    )

    parser = argparse.ArgumentParser(
        prog="python -m control_plane.recovery",
        description=(
            "The control plane machine's own way in: a sign-in link when nobody can sign "
            "in, and a control plane API key made without signing in. onprem-ai-ctl runs "
            "it with the same words: onprem-ai-ctl recovery show-sign-in | sign-in-link, "
            "onprem-ai-ctl api-key create --bypass-sign-in."
        ),
    )
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser(
        "show-sign-in",
        help="Show the sign-in settings in effect and the administrators.",
        description=_SHOW_SIGN_IN_DESCRIPTION,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    link = commands.add_parser(
        "sign-in-link",
        help="Print a recovery link: it sets a new password, or signs in once where a password cannot help.",
        description=_SIGN_IN_LINK_DESCRIPTION,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    target = link.add_mutually_exclusive_group(required=True)
    target.add_argument("--username", metavar="NAME", help=_ACCOUNT_HELP.format(what="link"))
    target.add_argument(
        "--create-administrator",
        metavar="NAME",
        help=_CREATE_ADMINISTRATOR_HELP.format(what="the link"),
    )
    link.add_argument(
        "--admin-address",
        metavar="HOST",
        help=(
            "The host name or IP address to put into the link, when you open the control "
            "plane's pages at another one than this machine's (ADMIN_ADDRESS, else "
            "API_ADDRESS in its config file, else its network address). For this link "
            "only: no setting is changed, and nothing is sent to the address."
        ),
    )
    api_key = commands.add_parser(
        "api-key",
        help="Make or revoke a control plane API key on this machine.",
        description=(
            "Control plane API keys on this machine: api-key create --bypass-sign-in makes "
            "one, api-key revoke stops one from working."
        ),
    )
    api_key_commands = api_key.add_subparsers(dest="api_key_command", required=True)
    create = api_key_commands.add_parser(
        "create",
        help="Print a new control plane API key that acts as an account. Only the key is printed, once.",
        description=_API_KEY_CREATE_DESCRIPTION,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    create.add_argument(
        "--bypass-sign-in",
        action="store_true",
        required=True,
        help=(
            "Required: make the key without signing in. Only root on the control plane's "
            "machine can run this command."
        ),
    )
    account = create.add_mutually_exclusive_group(required=True)
    account.add_argument("--username", metavar="NAME", help=_ACCOUNT_HELP.format(what="key"))
    account.add_argument(
        "--create-administrator",
        metavar="NAME",
        help=_CREATE_ADMINISTRATOR_HELP.format(what="the key"),
    )
    create.add_argument(
        "--name",
        metavar="KEY_NAME",
        required=True,
        help=(
            "The key's name, unique among the account's keys: name it after the script or "
            "agent that will use it. Lowercase letters, digits and hyphens."
        ),
    )
    create.add_argument(
        "--scope",
        metavar="SCOPE",
        action="append",
        dest="scopes",
        help=(
            "What the key may use, given once per scope. A scope never gives more than "
            "the account's roles allow: one the account does not hold has no effect. "
            "'all-of-account' (the default when no --scope is given) is every permission "
            "of the account except the privileged ones (control-plane-api-keys:*, "
            "env-files:reveal, alert-notification-secrets:reveal, users:*, "
            "single-sign-on-settings:*, certificates:rotate-root, model-catalog:write). A "
            "privileged permission is reached only when named, beside all-of-account or "
            "alone: --scope all-of-account --scope model-catalog:write. A key with only "
            "model-catalog:write can change catalogs but not read them."
        ),
    )
    lifetime = create.add_mutually_exclusive_group()
    lifetime.add_argument(
        "--lifetime-days",
        metavar="N",
        type=int,
        default=DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS,
        help=(
            f"How many days the key works, 1 to {MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS}"
            f" ({DEFAULT_CONTROL_PLANE_API_KEY_LIFETIME_DAYS} when left out)."
        ),
    )
    lifetime.add_argument(
        "--never-expires", action="store_true", help="The key works until it is revoked."
    )
    _add_revoke_command(api_key_commands)
    return parser


def _add_revoke_command(api_key_commands: "argparse._SubParsersAction[argparse.ArgumentParser]") -> None:
    revoke = api_key_commands.add_parser(
        "revoke",
        help="Stop a control plane API key from working, for good.",
        description=_API_KEY_REVOKE_DESCRIPTION,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    revoke.add_argument("--username", metavar="NAME", help="The account the key acts as.")
    revoke.add_argument(
        "--name", metavar="KEY_NAME", help="The key's name on that account; with --username."
    )
    revoke.add_argument(
        "--id", metavar="ID", help="The key's id, in place of --username and --name."
    )


def _lifetime_days(arguments: argparse.Namespace) -> int | None:
    from control_plane.control_plane_api_keys import MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS

    if arguments.never_expires:
        return None
    lifetime_days: int = arguments.lifetime_days
    if not 1 <= lifetime_days <= MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS:
        raise RecoveryRefused(
            f"--lifetime-days {lifetime_days} is out of range: a control plane API key works "
            f"for 1 to {MAXIMUM_CONTROL_PLANE_API_KEY_LIFETIME_DAYS} days, or use "
            "--never-expires."
        )
    return lifetime_days


async def _link_base(database_session: AsyncSession, named: str | None) -> str:
    """``https://HOST:PORT`` of this machine's web UI, on the ``--admin-address`` named
    for this link, else on the machine's own; "" when it has no address at all."""
    if named is not None:
        address = named.strip()
        if not is_hostname_or_ip_address(address):
            raise RecoveryRefused(
                f"--admin-address {named!r} is not a host name or an IP address. Give it "
                "without https://, a port or a path, for example 10.0.4.10 or "
                f"admin.example.com: the port is this machine's, {settings.admin_https_port}."
            )
        return admin_url(address, settings.admin_https_port)
    machine = await this_machine(database_session)
    own = admin_address_in_effect_of(machine) if machine is not None else None
    return admin_url(own, settings.admin_https_port) if own is not None else ""


async def run(arguments: argparse.Namespace, sessions: async_sessionmaker[AsyncSession]) -> str:
    async with sessions() as database_session:
        if arguments.command == "show-sign-in":
            return await _show_sign_in(database_session)
        if arguments.command == "api-key" and arguments.api_key_command == "revoke":
            if (arguments.username is None) != (arguments.name is None) or (
                (arguments.username is None) == (arguments.id is None)
            ):
                raise RecoveryRefused(
                    "Name the key one way: --username NAME --name KEY_NAME, or --id ID. "
                    "Nothing was changed."
                )
            return await revoke_control_plane_api_key_on_the_machine(
                database_session,
                username=arguments.username,
                name=arguments.name,
                control_plane_api_key_id=arguments.id,
            )
        create = arguments.create_administrator is not None
        if arguments.command == "api-key":
            # The key alone, one line, so a script captures it with $(...).
            username = arguments.create_administrator if create else arguments.username
            control_plane_api_key = await issue_control_plane_api_key(
                database_session,
                username=username,
                create_administrator=create,
                name=arguments.name,
                lifetime_days=_lifetime_days(arguments),
                scopes=arguments.scopes,
            )
            # On standard error, so $(...) still captures the key alone.
            print(
                "When the key is no longer needed, remove it on this machine: sudo "
                f"onprem-ai-ctl api-key revoke --username {shlex.quote(username)} --name "
                f"{shlex.quote(arguments.name)}",
                file=sys.stderr,
            )
            return control_plane_api_key
        base_url = await _link_base(database_session, arguments.admin_address)
        token = await issue_sign_in_link(
            database_session,
            username=arguments.create_administrator if create else arguments.username,
            create_administrator=create,
        )
    path = f"{RECOVERY_PAGE_PATH}#token={token}"
    link = f"{base_url}{path}" if base_url else path
    # A machine that detected no address and has none in its config file.
    where = (
        "" if base_url else f" after this machine's address (https://HOST:{settings.admin_https_port})"
    )
    return (
        f"Open this link in a browser{where}. It works one time, for 15 minutes:\n\n"
        f"{link}\n"
    )


#: Command lines this module no longer takes, each with what replaced it: a renamed
#: command is refused under its old name, never accepted as a second spelling.
_REMOVED_COMMANDS: dict[tuple[str, ...], str] = {
    ("status",): "show-sign-in",
    ("api-key", "--username"): "api-key create --bypass-sign-in",
    ("api-key", "--create-administrator"): "api-key create --bypass-sign-in",
}


def _removed_command_refusal(argv: list[str]) -> str | None:
    for words, replacement in _REMOVED_COMMANDS.items():
        if tuple(argv[: len(words)]) == words:
            return f"'{' '.join(words)}' is now '{replacement}'. Nothing was changed."
    if argv[:1] == ["sign-in-link"]:
        for removed in ("--base-url", "--control-plane-admin-address"):
            if any(argument.split("=", 1)[0] == removed for argument in argv):
                return (
                    f"sign-in-link no longer takes {removed}: use --admin-address HOST. "
                    "Nothing was changed."
                )
    return None


def main(argv: list[str] | None = None) -> int:
    from control_plane.database import session_factory

    refusal = _removed_command_refusal(sys.argv[1:] if argv is None else argv)
    if refusal is not None:
        print(f"Refused: {refusal}", file=sys.stderr)
        return 2
    arguments = _argument_parser().parse_args(argv)
    try:
        print(asyncio.run(run(arguments, session_factory)))
    except RecoveryRefused as refused:
        print(f"Refused: {refused}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
