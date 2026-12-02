"""Whose password may be set or changed, and why not.

A local account's password is set in two ways: the person changes their own
(``POST /api/v1/users/change-own-password``, the account menu's "Change my password"),
and an administrator sets another account's (``POST /api/v1/users/set-password``, the
Users card). Both are refused for a single sign-on account, whose password the identity
provider keeps, and for a service account, which never signs in. The reasons are
decided here and sent with the account (``User.change_own_password_unavailable_reason``,
``UserView.set_password_unavailable_reason``), so the page only renders them.

Both write ``users.password_hash`` and ``users.password_changed_at`` together; every
browser session of the account that started before the change is signed out
(``control_plane.sessions.session_predates_password_change``).
"""

from collections.abc import Collection

from control_plane.models import UserRow
from control_plane.permissions import Permission

#: The length rules of every password set in the control plane: the setup page's.
PASSWORD_MINIMUM_LENGTH = 12
PASSWORD_MAXIMUM_LENGTH = 1024

SERVICE_ACCOUNT_PASSWORD_REASON = (
    "This is a service account the control plane keeps for one of its own components: "
    "it never signs in, so it has no password."
)
SINGLE_SIGN_ON_PASSWORD_REASON = (
    "This account signs in with single sign-on, so the identity provider keeps its "
    "password. Change the password at the identity provider."
)
OWN_SINGLE_SIGN_ON_PASSWORD_REASON = (
    "Your account signs in with single sign-on, so the identity provider keeps your "
    "password. Change it at the identity provider."
)
SET_OWN_PASSWORD_REASON = (
    "This is your own account. Use Change my password in the account menu instead: it "
    "asks for your current password."
)


def set_password_unavailable_reason(user_row: UserRow, signed_in_user_id: object) -> str | None:
    """Why an administrator may not set this account's password; None when they may."""
    if user_row.account_kind == "service-account":
        return SERVICE_ACCOUNT_PASSWORD_REASON
    if user_row.oidc_issuer is not None:
        return SINGLE_SIGN_ON_PASSWORD_REASON
    if user_row.user_id == signed_in_user_id:
        return SET_OWN_PASSWORD_REASON
    return None


def change_own_password_unavailable_reason(
    user_row: UserRow, held: Collection[Permission], *, with_control_plane_api_key: bool
) -> str | None:
    """Why the account may not change its own password in this request; None when it
    may. ``held`` is what the request may do: the account's roles, narrowed by the
    scopes of the control plane API key that authenticated it."""
    if user_row.account_kind == "service-account":
        return SERVICE_ACCOUNT_PASSWORD_REASON
    if user_row.oidc_issuer is not None:
        return OWN_SINGLE_SIGN_ON_PASSWORD_REASON
    if Permission.USERS_CHANGE_OWN_PASSWORD not in held:
        if with_control_plane_api_key:
            return (
                "The control plane API key this request used does not name "
                f"{Permission.USERS_CHANGE_OWN_PASSWORD.value} in its scopes. Change the "
                "password in a browser, or use a key whose scopes name it."
            )
        return (
            "None of your roles allows changing your password. Ask an administrator to "
            "set it under Configuration → Access → Users."
        )
    return None
