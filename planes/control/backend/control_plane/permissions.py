"""Permissions and roles: what an account may do (docs/architecture/authentication.md,
"Permissions and roles").

A permission is the smallest right, named after the API domain it covers and a verb:
``inference-services:write`` allows every route of ``/api/v1/inference-services`` that
changes something, ``metrics:read`` every route of ``/api/v1/usage`` and ``/api/v1/time-series`` that changes
nothing, whatever the route's HTTP method, and ``prometheus:read`` every route of
``/api/v1/prometheus``. A role is a named set of permissions, and an
account holds one or more roles: it may do what any of them allows.

Every route asks for the one permission it needs as its dependency,
``Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))`` (``control_plane.auth``):
the dependency is both the declaration and the check. A test walks every route and fails
one that asks for none, so a route cannot be added without deciding who may call it.

The roles are built in and not editable. Their permissions are this module's tables,
which the control plane also serves (``GET /api/v1/users/list-roles``), so the
frontend, an agent and an operator read one list. The database stores only which
account holds which role (``user_roles``): a route added, removed or moved between
permissions, or a role given more or fewer rights, is a code change and needs no
migration.

A permission name is contract vocabulary, like an error code: a control plane API key's
scopes store permission names, so a released name is never renamed or removed without a
migration that rewrites the stored scopes.
"""

from __future__ import annotations

from enum import StrEnum


class Permission(StrEnum):
    """Every permission a route can declare, one per API domain and verb."""

    ALERTS_READ = "alerts:read"
    #: Acknowledging and silencing an active alert, and ending either.
    ALERTS_WRITE = "alerts:write"
    #: Showing the values of the secrets alert notifications use (webhook URLs,
    #: passwords, API keys): credentials, so not a read. Replacing them needs it too,
    #: because the editor shows them and a write without them would erase what the
    #: writer cannot see.
    ALERT_NOTIFICATION_SECRETS_REVEAL = "alert-notification-secrets:reveal"
    API_GATEWAY_KEYS_READ = "api-gateway-keys:read"
    API_GATEWAY_KEYS_WRITE = "api-gateway-keys:write"
    #: Showing an API gateway key's secret again: a credential, so not a read.
    API_GATEWAY_KEYS_REVEAL = "api-gateway-keys:reveal"
    AUDIT_LOG_READ = "audit-log:read"
    CERTIFICATES_READ = "certificates:read"
    CERTIFICATES_WRITE = "certificates:write"
    #: Rotating the root certificate every inference node and endpoint trusts.
    CERTIFICATES_ROTATE_ROOT = "certificates:rotate-root"
    CONTROL_PLANE_READ = "control-plane:read"
    #: Listing every account's control plane API keys (an account always lists its
    #: own with ``CONTROL_PLANE_API_KEYS_WRITE``).
    CONTROL_PLANE_API_KEYS_READ = "control-plane-api-keys:read"
    #: Creating, listing, revealing and revoking the account's own control plane API
    #: keys.
    CONTROL_PLANE_API_KEYS_WRITE = "control-plane-api-keys:write"
    #: Revoking another account's control plane API key.
    CONTROL_PLANE_API_KEYS_REVOKE_ANY = "control-plane-api-keys:revoke-any"
    #: Listing and reading the account's own DevOps agent conversations.
    DEVOPS_AGENT_READ = "devops-agent:read"
    #: Chatting with the DevOps agent and deleting the account's own conversations. The
    #: agent acts with the account's own permissions, so this opens nothing else.
    DEVOPS_AGENT_WRITE = "devops-agent:write"
    DOCUMENTATION_READ = "documentation:read"
    ENV_FILES_READ = "env-files:read"
    ENV_FILES_WRITE = "env-files:write"
    #: Showing an env file's values: secrets, so not a read.
    ENV_FILES_REVEAL = "env-files:reveal"
    #: Reading error reports, and asking an inference node to send a report's
    #: package so it can be read.
    ERROR_REPORTS_READ = "error-reports:read"
    #: Handing a finished error report to this control plane for storage.
    ERROR_REPORTS_SUBMIT = "error-reports:submit"
    #: Reading every log of an inference node: the model engines' output, its
    #: operations' logs (deployments, software updates, verification runs, model image
    #: cleanups), following a replica's output, and the node's own service and system
    #: logs. Engines log no prompts unless a deploy profile turns that on.
    INFERENCE_NODE_LOGS_READ = "inference-node-logs:read"
    #: Stopping another account's following of a replica's output (an account always
    #: stops its own).
    INFERENCE_NODE_LOGS_WRITE = "inference-node-logs:write"
    INFERENCE_NODES_READ = "inference-nodes:read"
    INFERENCE_NODES_WRITE = "inference-nodes:write"
    INFERENCE_SERVICES_READ = "inference-services:read"
    INFERENCE_SERVICES_WRITE = "inference-services:write"
    LIVE_CHANNELS_READ = "live-channels:read"
    METRICS_READ = "metrics:read"
    MODEL_ARTIFACTS_READ = "model-artifacts:read"
    MODEL_ARTIFACTS_WRITE = "model-artifacts:write"
    MODEL_CATALOG_READ = "model-catalog:read"
    MODEL_CATALOG_WRITE = "model-catalog:write"
    #: Storing and clearing the access token a model weight provider is downloaded with
    #: (Hugging Face): it hands the control plane a credential that every inference
    #: node then downloads with.
    MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE = "model-weight-provider-access-tokens:write"
    #: Reading the metrics through the Prometheus HTTP API (``/api/v1/prometheus``),
    #: and nothing else: the scope of the key a Grafana data source holds. It reads the
    #: same data ``metrics:read`` reads, but no Usage page read and no
    #: ``/api/v1/time-series`` route.
    PROMETHEUS_READ = "prometheus:read"
    SERVICE_UPTIME_READ = "service-uptime:read"
    SETTINGS_READ = "settings:read"
    SETTINGS_WRITE = "settings:write"
    #: Reading the single sign-on settings: they describe how accounts sign in and
    #: which groups hold which role.
    SINGLE_SIGN_ON_SETTINGS_READ = "single-sign-on-settings:read"
    #: Changing how accounts sign in and which groups hold which role, and testing it.
    SINGLE_SIGN_ON_SETTINGS_WRITE = "single-sign-on-settings:write"
    SOFTWARE_UPDATES_READ = "software-updates:read"
    SOFTWARE_UPDATES_WRITE = "software-updates:write"
    USERS_READ = "users:read"
    #: Setting another account's password, deactivating and reactivating accounts, and
    #: changing their roles.
    USERS_WRITE = "users:write"
    #: Changing the password of the account itself (a local account; the current
    #: password is asked for when it has one). Every person's role but the Error report
    #: submitter's holds it; a control plane API key reaches it only when its scopes
    #: name it, because a key that could set its account's first password could sign
    #: in with a browser.
    USERS_CHANGE_OWN_PASSWORD = "users:change-own-password"


class Role(StrEnum):
    """The built-in roles. The values are the names stored in ``user_roles.role``."""

    ADMINISTRATOR = "administrator"
    OPERATOR = "operator"
    VIEWER = "viewer"
    ERROR_REPORT_SUBMITTER = "error-report-submitter"


_EVERY_READ = frozenset(p for p in Permission if p.value.endswith(":read"))

#: The reads an Operator does not hold: what today's non-administrator could not see.
_OPERATOR_WITHHELD_READS = frozenset(
    {
        Permission.AUDIT_LOG_READ,
        Permission.CONTROL_PLANE_API_KEYS_READ,
        Permission.ERROR_REPORTS_READ,
        Permission.SINGLE_SIGN_ON_SETTINGS_READ,
        Permission.SOFTWARE_UPDATES_READ,
        Permission.USERS_READ,
    }
)

ROLE_PERMISSIONS: dict[Role, frozenset[Permission]] = {
    Role.ADMINISTRATOR: frozenset(Permission),
    # Exactly what an account without the administrator flag could do: every
    # read except the four above; acknowledging and silencing alerts; deploying, scaling, restarting and undeploying
    # inference services, following their output; downloading and removing model
    # artifacts on inference nodes; its own control plane API keys; submitting
    # error reports.
    Role.OPERATOR: (_EVERY_READ - _OPERATOR_WITHHELD_READS)
    | {
        Permission.ALERTS_WRITE,
        Permission.DEVOPS_AGENT_WRITE,
        Permission.INFERENCE_SERVICES_WRITE,
        Permission.MODEL_ARTIFACTS_WRITE,
        Permission.CONTROL_PLANE_API_KEYS_WRITE,
        Permission.ERROR_REPORTS_SUBMIT,
        Permission.USERS_CHANGE_OWN_PASSWORD,
    },
    # Every read, the audit log, the error reports and the accounts included;
    # changes nothing but its own control plane API keys, so it can hold a key for
    # a script that reads, and its own password.
    Role.VIEWER: _EVERY_READ
    | {
        Permission.CONTROL_PLANE_API_KEYS_WRITE,
        Permission.ERROR_REPORTS_SUBMIT,
        Permission.USERS_CHANGE_OWN_PASSWORD,
    },
    Role.ERROR_REPORT_SUBMITTER: frozenset({Permission.ERROR_REPORTS_SUBMIT}),
}

#: The one line shown wherever a role is picked, in the words of what it allows.
ROLE_DESCRIPTIONS: dict[Role, str] = {
    Role.ADMINISTRATOR: "Can do everything, including managing accounts, settings and certificates.",
    Role.OPERATOR: (
        "Can deploy, scale, restart and remove models, download and remove model files on "
        "inference nodes, acknowledge and silence alerts, and read everything except the audit log, error reports, software "
        "updates and accounts."
    ),
    Role.VIEWER: (
        "Can read everything, including the audit log and error reports. Cannot change "
        "anything but its own password."
    ),
    Role.ERROR_REPORT_SUBMITTER: (
        "Can hand new error reports to this control plane. Cannot read any report or "
        "anything else."
    ),
}

ROLE_DISPLAY_NAMES: dict[Role, str] = {
    Role.ADMINISTRATOR: "Administrator",
    Role.OPERATOR: "Operator",
    Role.VIEWER: "Viewer",
    Role.ERROR_REPORT_SUBMITTER: "Error report submitter",
}


#: The permissions a control plane API key reaches only when its scopes name them:
#: managing control plane API keys, reading secrets other than API gateway keys (env
#: files, the alert notification secrets),
#: managing accounts and the account's own password, how accounts sign in, the root
#: every inference node trusts, and what the model catalogs hold: a catalog's compose
#: files decide which containers run on the inference nodes.
#: Everything a browser session can do is possible with a key, but these never by
#: default -- ``all-of-account`` does not include them, so a key that leaks without them
#: cannot make more keys, read stored secrets, change who may sign in, or change what
#: the inference nodes may be told to run. An
#: administrator grants one by naming it, in the browser or in the deployment's
#: configuration, and a key never grants a scope it does not hold itself.
PRIVILEGED_PERMISSIONS: frozenset[Permission] = frozenset(
    {
        Permission.CONTROL_PLANE_API_KEYS_READ,
        Permission.CONTROL_PLANE_API_KEYS_WRITE,
        Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY,
        Permission.ENV_FILES_REVEAL,
        Permission.ALERT_NOTIFICATION_SECRETS_REVEAL,
        Permission.USERS_READ,
        Permission.USERS_WRITE,
        Permission.USERS_CHANGE_OWN_PASSWORD,
        Permission.SINGLE_SIGN_ON_SETTINGS_READ,
        Permission.SINGLE_SIGN_ON_SETTINGS_WRITE,
        Permission.CERTIFICATES_ROTATE_ROOT,
        Permission.MODEL_CATALOG_WRITE,
        Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE,
    }
)

#: What each privileged permission lets a key do, in the words the key create dialog
#: shows beside it: an administrator grants one knowing what it opens.
PRIVILEGED_PERMISSION_DESCRIPTIONS: dict[Permission, str] = {
    Permission.CONTROL_PLANE_API_KEYS_READ: "See every account's control plane API keys",
    Permission.CONTROL_PLANE_API_KEYS_WRITE: (
        "Create, list, show and revoke the account's control plane API keys (never with "
        "more scopes or a longer life than this key)"
    ),
    Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY: "Revoke any account's control plane API key",
    Permission.ENV_FILES_REVEAL: "Show the values of env files",
    Permission.ALERT_NOTIFICATION_SECRETS_REVEAL: (
        "Show and replace the secrets alert notifications use (webhook URLs, passwords, "
        "API keys)"
    ),
    Permission.USERS_READ: "List accounts and their roles",
    Permission.USERS_WRITE: (
        "Set other accounts' passwords, deactivate and reactivate accounts, and change "
        "their roles"
    ),
    Permission.USERS_CHANGE_OWN_PASSWORD: (
        "Change the account's own password, or set its first one when it has none"
    ),
    Permission.SINGLE_SIGN_ON_SETTINGS_READ: "Read the single sign-on settings",
    Permission.SINGLE_SIGN_ON_SETTINGS_WRITE: "Change and test the single sign-on settings",
    Permission.CERTIFICATES_ROTATE_ROOT: "Rotate the root certificate",
    Permission.MODEL_CATALOG_WRITE: (
        "Add, push, update and remove model catalogs, which decide what the inference "
        "nodes may run"
    ),
    Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE: (
        "Store and clear the access token the inference nodes download a model weight "
        "provider's gated and private repositories with"
    ),
}

#: The scope of a control plane API key that may do everything its account's roles
#: allow but the privileged permissions, now and after a release adds permissions.
#: Bounded by the account: a key of a Viewer with it can still only read. Combined with
#: privileged permission names, the key reaches those too.
KEY_SCOPE_ALL_OF_ACCOUNT = "all-of-account"

#: Every scope a key may hold: ``all-of-account`` and the permission names.
KEY_SCOPES: frozenset[str] = frozenset({KEY_SCOPE_ALL_OF_ACCOUNT}) | frozenset(
    permission.value for permission in Permission
)


def unknown_key_scopes(scopes: list[str] | tuple[str, ...]) -> list[str]:
    """The scopes a key is given that no permission or ``all-of-account`` names."""
    return [scope for scope in scopes if scope not in KEY_SCOPES]


def narrowed_by_key_scopes(
    held: frozenset[Permission], scopes: list[str] | tuple[str, ...]
) -> frozenset[Permission]:
    """What a request with a control plane API key may do: what the account holds,
    narrowed to what the key's scopes name. ``all-of-account`` names every permission
    but the privileged ones, which a key reaches only by naming them. A scope never
    widens what the account holds."""
    return frozenset(
        permission
        for permission in held
        if permission.value in scopes
        or (KEY_SCOPE_ALL_OF_ACCOUNT in scopes and permission not in PRIVILEGED_PERMISSIONS)
    )


def permissions_of_roles(roles: frozenset[Role] | set[Role]) -> frozenset[Permission]:
    """What an account holding these roles may do: the union of their permissions."""
    held: set[Permission] = set()
    for role in roles:
        held |= ROLE_PERMISSIONS[role]
    return frozenset(held)


def roles_holding(required: Permission) -> list[Role]:
    """The roles that hold a permission, in the order they are listed: what a refusal
    names, so the operator knows which role to ask for."""
    return [role for role in Role if required in ROLE_PERMISSIONS[role]]
