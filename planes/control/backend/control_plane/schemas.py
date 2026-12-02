import uuid
from typing import Literal

from pydantic import BaseModel, Field


class LoginRequest(BaseModel):
    username: str = Field(min_length=1, max_length=128)
    password: str = Field(min_length=1, max_length=1024)


class RecoverySignInRequest(BaseModel):
    #: The token of a recovery sign-in link, from the link's fragment.
    token: str = Field(min_length=1, max_length=4096)


class RecoveryLinkView(BaseModel):
    """What a recovery link does, read before it is used; reading spends nothing."""

    #: The account the link is for.
    username: str
    #: "set-password": the link sets the account's new password, and the person then
    #: signs in with it. "sign-in": the link signs the account in once, because a
    #: password cannot help (a single sign-on account, or password sign-in is off).
    recovery_action: Literal["set-password", "sign-in"]


class RecoverySetPasswordRequest(BaseModel):
    #: The token of a recovery link, from the link's fragment.
    token: str = Field(min_length=1, max_length=4096)
    #: The account's new password: 12 to 1024 characters, the setup page's rule.
    new_password: str = Field(min_length=12, max_length=1024)


class SetupRequest(BaseModel):
    username: str = Field(min_length=1, max_length=128)
    password: str = Field(min_length=12, max_length=1024)


class SingleSignOnStatus(BaseModel):
    """What the login page draws for single sign-on, decided by the control plane."""

    #: The ways a browser may sign in: ``local`` (a password), ``oidc`` (single
    #: sign-on), or both. Without ``local`` the page draws no password form at all.
    login_methods: list[Literal["local", "oidc"]]
    #: The identity provider's name for the "Sign in with ..." button.
    display_name: str
    #: Whether the single sign-on button works; when False, ``unavailable_reason`` says why.
    available: bool
    unavailable_reason: str | None
    #: True when a browser without a session goes straight to the identity provider:
    #: single sign-on is the only way in, and it is available.
    redirect_to_identity_provider: bool
    #: The sentence for each code a failed single sign-on returns to the login page
    #: with (``/login?sso_error=<code>``).
    error_messages: dict[str, str]


class LogoutResult(BaseModel):
    """Where the browser goes after signing out: the identity provider's sign-out
    address when the session was a single sign-on one and the identity provider offers
    one, else the control plane's signed-out page."""

    next_location: str


class AccountRecovery(BaseModel):
    """What the login page's "Forgot your password?" dialog says: how a person who
    cannot sign in gets back in. Commands only, never a secret: running them needs a
    shell on the control plane machine, the bar for changing the deployment itself."""

    #: The command that shows how people sign in and lists the administrators
    #: (``recovery show-sign-in``).
    status_command: str
    #: The command that prints a one-time sign-in link for one account.
    sign_in_link_command: str
    #: The command that creates a new administrator and prints its sign-in link.
    create_administrator_command: str


class AuthStatus(BaseModel):
    setup_required: bool
    authenticated: bool
    user: "User | None"
    single_sign_on: SingleSignOnStatus
    account_recovery: AccountRecovery
    #: Where the signed-in person manages their own account at the identity provider:
    #: the account management URL, for a single sign-on account only (a password
    #: account is managed here); None otherwise, or when none is set. The user menu
    #: shows Account only when this is set.
    account_management_url: str | None = None


#: How a request proved who it is: a signed-in browser session, or a control
#: plane API key presented as ``Authorization: Bearer``. Both reach every route; a key
#: reaches a privileged permission (``control_plane.permissions.PRIVILEGED_PERMISSIONS``)
#: only when its scopes name it.
AuthenticationMethod = Literal["session", "control_plane_api_key"]

#: How a browser session was started: a password stored in the control plane, single
#: sign-on through the identity provider, or a recovery link made on the machine.
SignInMethod = Literal["local", "oidc", "recovery"]


class User(BaseModel):
    user_id: uuid.UUID
    username: str
    email: str | None
    #: The roles the account holds (``control_plane.permissions.Role`` values), in
    #: their listed order.
    roles: list[str]
    #: What the account may do: the union of its roles' permissions, computed by the
    #: control plane (the frontend enables controls from this, never from a table of
    #: its own).
    permissions: list[str]
    authentication_method: AuthenticationMethod = "session"
    #: The control plane API key the request authenticated with; None for a browser
    #: session. ``permissions`` is then narrowed to the key's scopes.
    control_plane_api_key_id: uuid.UUID | None = None
    #: Answered by ``/api/auth/me`` only; None everywhere else, and for a session
    #: that did not record it.
    sign_in_method: SignInMethod | None = None
    #: Whether the account has a password: "Change my password" asks for the current
    #: one only when it does (an account made by the recovery commands has none yet).
    has_password: bool
    #: Why this request may not change the account's own password
    #: (``POST /api/v1/users/change-own-password``); None when it may.
    change_own_password_unavailable_reason: str | None
