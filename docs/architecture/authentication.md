# Authentication

How a person or a program proves to the control plane who it is, what it may do once it
has, how the control plane remembers it, and how an operator gets back in when nobody can
sign in. This document is
the map; the code that holds each rule is named beside it. The operator's view, with the
setup of common identity providers, is the guide
`docs/guides/authentication/single-sign-on.md`.

## Rules

- **One account record per person or service account.** Every way in ends at a row in
  `users`, and everything the control plane does afterwards (roles, sessions, control
  plane API keys, the audit trail, deactivation) points at its `user_id`. There is no
  second identity store.
- **The identity provider vouches; the control plane decides.** The identity provider
  says who the person is and which groups they are in. Whether the account may act right
  now -- deactivated, single sign-on switched off, the identity provider replaced -- is
  decided by the control plane on every request.
- **The browser decides nothing.** Which sign-in methods exist, whether the login page
  redirects, and every error sentence come from `GET /api/auth/status`. The frontend
  renders them.
- **No state on an instance.** Every value a sign-in needs between two requests rides in
  the signed session cookie, so any control-plane backend instance can handle any step.
  The settings in effect are cached per process for five seconds, never longer.
- **Credentials are never shown twice and never logged.** Passwords are argon2 hashes,
  control plane API keys are SHA-256 digests, the client secret is AES-GCM ciphertext
  under the config encryption key, and none of them reaches an error, a log line, an
  error report or the audit trail.

## The ways in

| Way in | Who uses it | Starts the session | Code |
|---|---|---|---|
| Password | Local accounts | `POST /api/auth/login` | `control_plane/auth.py` |
| Single sign-on | Accounts of the identity provider | `GET /api/auth/oidc/login` and `/callback` | `control_plane/oidc.py` |
| Recovery link | An operator with a shell on the machine | `POST /api/auth/recovery/set-password` (a local account while password sign-in is on), `POST /api/auth/recovery/sign-in` (otherwise) | `control_plane/recovery.py` |
| Control plane API key | Scripts and agents, as their user, until it expires (30 days by default; days, hours or never, chosen when it is created), from any address or only from the network addresses it is limited to | Every request (`Authorization: Bearer`) | `control_plane/auth.py` |
| Two-part control plane API key (agent access by confirmation) | A person's own AI agent: the agent makes one half, the signed-in person confirms, the control plane gives the other half; for hours or days, at most 7 | Every request (`Authorization: Bearer <first half>.<second half>`) | `control_plane/agent_access.py`, `control_plane/control_plane_api_keys.py` |
| Control plane API key made on the machine | A provisioning system or an agent, with a shell on the machine and nobody signing in | Every request (`Authorization: Bearer`) | `control_plane/recovery.py` (`api-key create --bypass-sign-in`), run by `onprem-ai-ctl api-key create --bypass-sign-in` |
| Control plane API key provided as a secret | A provisioning system, from the first start, with nobody signing in | Every request (`Authorization: Bearer`) | `control_plane/provisioned_control_plane_api_key.py` |
| First setup | The first administrator of a fresh install | `POST /api/auth/setup` | `control_plane/auth.py` |

A browser session is the signed cookie of Starlette's `SessionMiddleware`
(`SESSION_SECRET_FILE`, `SECURE_COOKIES`). It lasts its **session length** from its
sign-in, whatever happens in between: 24 hours by default, set under Configuration →
Access → Sign-in (`control_plane_settings.session_max_age_seconds`, 5 minutes to 30 days), and
overridden by `SESSION_MAX_AGE` in the deployment. Every request and every new
Socket.IO connection checks the session's start time against the length in effect
(`control_plane/sessions.py`), so shortening it signs out every older session on its
next request. It holds the `user_id`
and how the session started (`sign_in_method`: `local`, `oidc` or `recovery`). A single
sign-on session also holds its ID token, for sign-out at the identity provider.

`require_user` accepts a session or a control plane API key, and every route asks for its
permission with `require_permission`, which both pass when they hold it: everything a
browser can do is possible programmatically, through the API, MCP or the CLI. No route
refuses a key outright; `tests/control_plane/test_permissions.py` fails one that tries.
What a key reaches is its scopes' decision (see **Scopes**): the privileged permissions
are reached only when named on the key. API gateway keys are not privileged, revealing
a stored secret included: an API gateway key reaches only the API gateway, never the
control plane's API.
Revealing a stored API gateway key secret stays a session's.

The MCP endpoint (`/mcp`, `/mcp/flat`) takes a control plane API key only, never a
session. Its gate (`control_plane/mcp_endpoint.py`) verifies the key of every request
with the routes' own check (`verify_bearer_control_plane_api_key` in
`control_plane/auth.py`) before the protocol layer answers anything, the tool list
included: a missing key, or one that is unknown, revoked, expired, presented from an
address outside its limit, or whose account may not act, is answered 401 with the `WWW-Authenticate: Bearer` challenge and the same
reason a route gives. The route call behind a tool verifies the key again.

## Permissions and roles

What an account may do is decided by its roles (`control_plane/permissions.py`):

- A **permission** is the smallest right, one per API domain and verb, named in the
  route's own words: `inference-services:write` allows every route of
  `/api/v1/inference-services` that changes something, `metrics:read` every route of
  `/api/v1/usage` and `/api/v1/time-series` that changes nothing, whatever its HTTP method,
  and `prometheus:read` every route of `/api/v1/prometheus`, the Prometheus HTTP API a
  Grafana data source reads (`docs/architecture/metrics-and-observability.md`).
- Every route asks for its one permission as its dependency:
  `Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))`, the one way a
  route asks for a permission. The dependency is both the declaration and the check; a refusal is a 403 naming the
  permission and the roles that hold it. `tests/control_plane/test_permissions.py` fails a
  route that asks for none, and the sign-in and health routes are the only ones open.
- A **role** is a built-in set of permissions. An account holds one or more roles
  (`user_roles`) and may do what any of them allows:

| Role | What it allows |
|---|---|
| Administrator | everything |
| Operator | deploy, scale, restart and remove models, download and remove model files on inference nodes, and read everything except the audit log, error reports, software updates, accounts and the single sign-on settings |
| Viewer | read everything; change nothing but the account's own control plane API keys and its own password |
| Error report submitter | hand new error reports to this control plane; read nothing |

- `GET /api/v1/users/list-roles` serves the roles with their permissions and the one
  line shown wherever a role is picked. An administrator adds and removes an account's
  roles one at a time (`POST /api/v1/users/add-role`, `remove-role`), refused for the
  account's last role, for taking the Administrator role from the only active
  administrator or from oneself, and for a single sign-on account, whose roles come from
  its groups.
- A role change applies to the account's next request: the roles are read on every
  request (`roles_of_account`), never kept in a session.
- `GET /api/auth/me` answers the account's roles and its permissions; the frontend
  enables a control with `auth.can("inference-services:write")` and holds no table of its
  own. A control the account cannot use is drawn disabled with the reason.
- A Socket.IO subscription needs the read permission of the channel's domain
  (`CHANNEL_PERMISSIONS` in `control_plane/socketio_server.py`), checked at every
  subscription; a refused one answers `subscription_refused` with the reason.
- An account is a **person**, who signs in, or a **service account**
  (`users.account_kind`), which never signs in (no password, no single sign-on identity)
  and exists to own control plane API keys for a component. Two exist:
  - `system`, owner of the control plane's own API gateway keys, with the Viewer role;
  - `api-gateway`, with the one role Error report submitter, owner of the key the API
    gateway submits its error reports with (`control_plane/api_gateway_service_account.py`).
    The installer generates that key: the gateway receives it as the secret
    `api_gateway_outbound_control_plane_api_key`, the control plane only its digest as
    `api_gateway_control_plane_api_key_digest`
    (`API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE`). At every start the control plane
    makes sure the account holds exactly that role and the key with that digest exists,
    scoped to `error-reports:submit` and never expiring; any other key of the account is
    revoked, so a new key from the installer replaces the old one. A revoked gateway key
    stops the start with the next step: run the installer again.

Every route under `/api/v1/control-plane/api-keys/` needs `control-plane-api-keys:write`,
a privileged permission (see **Scopes**): a key reaches it only when an administrator
named it on the key, and then makes keys with at most its own scopes, its own expiry
and its own address limit (see **Address limit and lifetime of a key**). A deployment that
is operated with nobody signing in gets its first key from the machine or from its own
configuration (see "Control plane API keys without a person" below); the trust boundary
of those paths is the deployment's configuration and the machine, as it is for recovery
and for the join token of `control_plane.join_token_local`.

## Login methods

The login methods say which ways in a browser may use: `local` (a password), `oidc`
(single sign-on), or both. They are stored in `control_plane_settings.login_methods`, a
PostgreSQL text array whose check constraint refuses an empty list and any other value,
or set by the deployment with `LOGIN_METHODS=local,oidc`.

| Login methods | Password sign-in | Single sign-on | Without a session, the browser goes to | Setup of a first administrator |
|---|---|---|---|---|
| `local` (default) | yes | no | the login page | yes |
| `local`, `oidc` | yes | yes | the login page | yes |
| `oidc` | no | yes | the identity provider, directly | no |

- `oidc` alone is for a deployment where people know only the identity provider: they
  never see the control plane's login page. It needs an administrator group
  (`OIDC_ADMINISTRATOR_GROUP`), because with no passwords the group is the only way
  anyone becomes an administrator; the first member who signs in is the first
  administrator.
- `AUTH_FORCE_LOCAL_LOGIN=true` adds `local` to the login methods on the instances that
  set it.
- The account management URL (`OIDC_ACCOUNT_URL`, or
  `control_plane_settings.oidc_account_url` under Configuration) is where a single
  sign-on account is managed at the identity provider. The control plane decides who
  gets it: the auth status carries `account_management_url` only for an account that
  signed in through single sign-on (its `oidc_issuer` is set), and the user menu draws
  **Account** only then.
- `oidc` needs HTTPS (`SECURE_COOKIES=true`, the request arriving over HTTPS, an
  `https://` issuer), unless `OIDC_ALLOW_INSECURE_HTTP=true`, which is for development
  and CI only.
- With more than one identity provider in the future, each provider becomes a row of
  its own with an `enabled` column, and the list keeps its meaning: `local` and the
  enabled providers.

The settings in effect are `SingleSignOnSettings`
(`control_plane/single_sign_on_settings.py`): the stored values, or the deployment's
`OIDC_*` variables as a whole block when `OIDC_ISSUER_URL` is set, with `LOGIN_METHODS`
managed on its own. A deployment whose variables cannot be used does not start, and its
log names every problem.

| Setting | Stored in | Deployment variable |
|---|---|---|
| Login methods | `control_plane_settings.login_methods` | `LOGIN_METHODS` |
| Issuer URL | `control_plane_settings.oidc_issuer_url` | `OIDC_ISSUER_URL` |
| Client ID | `control_plane_settings.oidc_client_id` | `OIDC_CLIENT_ID` |
| Client secret | `control_plane_secrets` row `oidc_client_secret`, encrypted | `OIDC_CLIENT_SECRET_FILE` |
| Display name | `control_plane_settings.oidc_display_name` | `OIDC_DISPLAY_NAME` |
| Groups claim (default `groups`) | `control_plane_settings.oidc_groups_claim` | `OIDC_GROUPS_CLAIM` |
| Username claim (default `preferred_username`) | `control_plane_settings.oidc_username_claim` | `OIDC_USERNAME_CLAIM` |
| Allowed group | `control_plane_settings.oidc_allowed_group` | `OIDC_ALLOWED_GROUP` |
| Role groups | `control_plane_settings.oidc_administrator_group`, `oidc_operator_group`, `oidc_viewer_group` | `OIDC_ADMINISTRATOR_GROUP`, `OIDC_OPERATOR_GROUP`, `OIDC_VIEWER_GROUP` |
| Account management URL | `control_plane_settings.oidc_account_url` | `OIDC_ACCOUNT_URL` |
| Recovery override | (environment only) | `AUTH_FORCE_LOCAL_LOGIN` |
| Single sign-on over HTTP (development and CI only) | (environment only) | `OIDC_ALLOW_INSECURE_HTTP` |

- **The identity provider block is deployment-managed as a whole**: a mix of
  per-field sources would leave the operator unable to tell which value is in effect.
  The Configuration page draws deployment-managed fields filled in and disabled, with
  the variable that sets them; a `PUT` on one is refused with where to change it.
  Removing the variables returns the control plane to the stored values. Every
  control-plane backend instance must receive the same variables.
- **The client secret comes from a file**, following the `*_SECRET_FILE` convention: a
  secret in an environment variable shows up in `docker inspect` and in compose files.
  Stored, it is AES-GCM ciphertext under the config encryption key with its own
  associated data, write-only in the UI and never returned by any API.
- **Automated provisioning uses the deployment variables, not the API.** The settings
  routes (`GET` and `PUT /api/config/single-sign-on`) need the privileged permissions
  `single-sign-on-settings:read` and `:write`, because the client secret is a
  credential.
- The identity provider's certificate is checked against the trusted certificate
  authorities (`control_plane/trusted_certificate_authorities.py`), so a provider with a
  certificate from the organization's own certificate authority needs that authority in
  the trusted certificate authorities folder
  ([`control-plane-file-layout.md`](control-plane-file-layout.md)).
  `OIDC_CA_BUNDLE_FILE` is no longer read; a deployment that still sets it is told
  where the file belongs.
- **Test connection** (`POST /api/config/single-sign-on/test-connection`) tests the
  values in the form, saved or not, without saving them: it fetches the discovery
  document with the sign-in's trust, checks that the issuer it declares is the tested
  one and that the signing keys are reachable, and says whether the sign-in asks for
  the `groups` scope. It reads only what the identity provider publishes, so it takes
  no client secret; the first real sign-in checks the secret.
- Adding `oidc` to the login methods runs the connection test and is refused with its
  reason when it fails. Removing it needs `confirm_single_sign_on_accounts_stop`,
  because every single sign-on account and its control plane API keys stop working
  until it is switched on again. `AUTH_FORCE_LOCAL_LOGIN` only adds `local`, so a
  recovery never switches single sign-on off.

We do not put an authenticating proxy (such as oauth2-proxy) in front of the control
plane: it would take sign-in out of the audit trail, account linking and control
plane API keys, and pass identity in headers the control plane would have to trust.
The flow runs in the control-plane backend with Authlib on the async `httpx2`
transport, so no extra container, port or state component exists for it.

## Single sign-on

The control plane is a confidential OpenID Connect client; Authlib does the protocol.

```
browser             control plane                         identity provider
   |  GET /api/auth/oidc/login?return_to=/servers  |                   |
   |---------------------------------------------->| state, nonce,     |
   |                                               | PKCE verifier,    |
   |                                               | return path       |
   |<------ 302 to the authorization endpoint -----| into the cookie   |
   |---------------------------------------------------------------- ->| person signs in
   |<------------------------------------ 302 to /api/auth/oidc/callback
   |  GET /api/auth/oidc/callback?code&state       |                   |
   |---------------------------------------------->| code for tokens --->
   |                                               |<-- ID token -------|
   |                                               | validate, link the account
   |<------------------ 302 to /servers -----------|                   |
```

- The sign-in asks for the scopes `openid profile email groups`, and leaves `groups`
  out when the identity provider's discovery document lists `scopes_supported`
  without it (`scope_for` in `control_plane/oidc.py`). Keycloak refuses a scope it
  does not know, and Okta sends groups only for this scope; a missing list says
  nothing, because OpenID Connect Discovery only recommends it. The connection test
  says which case applies, and warns when role groups or the allowed group are set
  but the scope is not offered.
- The ID token is validated against the identity provider's signing keys, and its
  issuer, audience, expiry and nonce are checked.
- The account is linked by issuer and subject only, never by username or email. The
  first sign-in creates it; every sign-in updates the email and sets the account's roles
  from its groups (`roles_from_groups` in `control_plane/oidc.py`): the role of every
  role group it is a member of (`OIDC_ADMINISTRATOR_GROUP`, `OIDC_OPERATOR_GROUP`,
  `OIDC_VIEWER_GROUP`, or the same three settings under Configuration). With none of the
  three set, every account is an Operator; with any set, an account in none of them is a
  Viewer, never more by default.
- A new account's username is the username claim, or `email` when that claim is
  absent. A username another account already holds is refused (`sso-username-taken`),
  and so is a token with neither claim (`sso-claim-missing`): accounts are never
  merged and never given an invented username. A local account is never linked to the
  identity provider by itself, and a single sign-on account has no password.
- With an allowed group set, a person whose groups claim does not contain it is
  refused (`sso-not-in-allowed-group`). Entra ID sends group object IDs, not names, so
  the groups are entered as object IDs for it.
- The issuer is compared character for character (OpenID Connect Discovery), so it is
  stored exactly as entered, trailing slash included: Authentik states its issuer with
  one, Keycloak without.
- The redirect URI is built from the callback request's Host header and scheme, which
  the edge proxy passes through (`redirect_uri_of` in `control_plane/oidc.py`); the
  Configuration page shows it for registering at the identity provider.
- The return path is kept only when it is a path on this control plane, so a sign-in
  can never send a browser to another site.
- A failure returns the browser to `/login?sso_error=<code>` (with `error_report_id`
  for a defect). The page shows the sentence `/api/auth/status` gives for the code. In
  single-sign-on-only setup that page shows the error and a "Try again" button, and does not
  redirect by itself, so a broken identity provider cannot cause a redirect loop.
  The code is the only thing taken from the URL; the page never shows URL text.
  Errors never contain the client secret, the authorization code or a token.

The control plane learns that the identity provider removed a person only at that
person's next sign-in: there is no provisioning from the identity provider (SCIM) and
no refresh token. Until then the person's browser session lives out its session length
and their control plane API keys keep working, so the Users card (`GET
/api/v1/users/list`, `POST /api/v1/users/deactivate`, `reactivate`) deactivates any
account at once. Deactivation in the control plane wins over the identity provider;
only Reactivate undoes it. An account is deactivated, never deleted, so its audit
history keeps pointing at a real record. A person appears on the card only after their
first sign-in.

One identity provider is supported. An organization with several directories joins
them inside its identity provider, so the control plane still sees one; each account
already stores its `oidc_issuer`, so more providers can be added later. SAML and LDAP
are not supported: the identity providers that speak them also speak OpenID Connect.

Most single sign-on tests (`tests/control_plane/test_single_sign_on.py`) run against
a fake identity provider on an `httpx2.MockTransport`
(`tests/control_plane/fake_identity_provider.py`). `test_single_sign_on_dex.py` runs
against the Dex of the development compose file (`planes/control/dev/dex/config.yaml`)
when `ONPREMAI_RUN_DEX_TESTS=1`; Dex is one small binary configured by one YAML file
with test users and their groups.

## Passwords

A local account's password (`users.password_hash`) is set in three places, all with the
setup page's rule (12 to 1024 characters) and the hash of `control_plane.auth`:

- **First setup** (`POST /api/auth/setup`), for the first administrator.
- **Change my password** (`POST /api/v1/users/change-own-password`, the account menu):
  the person changes their own, with their current password. An account without one
  (made by `--create-administrator` while password sign-in is off, then signed in with
  a recovery link) sets its first one without it. It needs `users:change-own-password`, which every role but Error report
  submitter holds. The permission is privileged: a control plane API key that could
  give its account a first password could sign in with a browser, so a key reaches it
  only when its scopes name it.
- **Set password** (`POST /api/v1/users/set-password`, the Users card): an administrator
  (`users:write`) replaces another account's password or gives it its first one. Their
  own goes through Change my password, which asks for the current one.

Both commands refuse a single sign-on account (the identity provider keeps its password)
and a service account (it never signs in). Whose password may be changed, and why not,
is `control_plane/account_passwords.py`, sent with the account
(`change_own_password_unavailable_reason` in `/api/auth/me`,
`set_password_unavailable_reason` in the user list). Both write
`users.password_changed_at`; a browser session carries the value its account had when it
started (`password_changed_at` in the session), so every session started before the
change is signed out on its next request or Socket.IO connection. The session that
changed its own password starts again and stays signed in. The account's control plane
API keys keep working: deactivate the account or revoke the keys to stop them.

## Sign-out

`POST /api/auth/logout` ends the session and answers where the browser goes next. A
single sign-on session ends at the identity provider too, when its discovery document
names an `end_session_endpoint` (OpenID Connect RP-Initiated Logout); the identity
provider then sends the browser to `/signed-out`. Without that address (Dex has none),
and for every other session, the browser goes to `/signed-out` directly.

`/signed-out` never redirects by itself: with `oidc` as the only login method, the login page would sign
the person straight back in. The person signs in again only when they click.

## When an account may act

Checked on every request (`_session_user` and `_control_plane_api_key_user` in
`control_plane/auth.py`) and on every new Socket.IO connection
(`control_plane/socketio_server.py`):

- the session is younger than the session length, or the control plane API key is
  neither revoked nor past its `expires_at`, and the request comes from an address
  inside the key's `allowed_source_ranges` when it has them;
- the account exists, is active, and is a person (a service account acts only through
  its control plane API keys);
- a browser session started after the account's last password change (see
  **Passwords**);
- a single sign-on account is refused while `oidc` is not a login method, or while its
  issuer is not the configured one (the identity provider was replaced). Switching
  single sign-on back on lets these accounts act again; nothing is written to them.

An identity provider that cannot be reached refuses no account: new sign-ins fail with
the reason, and existing sessions and API keys keep working.

## Recovery from the machine

When nobody can sign in -- the identity provider is down or misconfigured in
`oidc` is the only login method, or every administrator password is lost -- the way back in is a shell
on the machine:

```
sudo onprem-ai-ctl recovery show-sign-in
sudo onprem-ai-ctl recovery sign-in-link --username NAME
sudo onprem-ai-ctl recovery sign-in-link --create-administrator NAME
```

`onprem-ai-ctl recovery` runs `python -m control_plane.recovery` in the installed
stack's backend container (`docker compose exec`) and passes its arguments and answer
through unchanged: the control plane validates them and writes the audit trail.

- `sign-in-link` prints a link to `/recovery#token=...`, which works one time, for 15
  minutes. What it does depends on the account:
  - A local account while password sign-in is on: the link sets the account's new
    password (`POST /api/auth/recovery/set-password`), and the person then signs in with
    it. The link authorizes that one change; it starts no session, and every earlier
    session of the account is signed out, as with any new password.
  - A single sign-on account, or any account while password sign-in is off: a password
    cannot help, so the link signs the account in once (`POST /api/auth/recovery/sign-in`),
    with no identity provider and no password.
  `--create-administrator` first makes a local administrator without a password.
- The token is in the fragment: a browser never sends a fragment to a server, so the
  token reaches no access log, proxy log or error report. The `/recovery` page removes it
  from the address bar, asks `POST /api/auth/recovery/check` what the link does (which
  spends nothing), and posts it once.
- The token is signed with the session secret under its own salt and carries the
  account's `last_sign_in_at`. Using it (setting the password, or signing in) changes
  that value, so a used link, or one made before a later sign-in, no longer matches.
  This needs no table of its own.
- The audit trail records each link the command makes (`auth.recovery-link-issued`) and
  each use (`auth.login` with `sign_in_method` `recovery`).
- To correct the identity provider settings, an operator changes the deployment's
  environment and restarts the control plane: a shell on the machine as well.

## Control plane API keys without a person

Everything a person does in the browser can be done with a control plane API key, so a
deployment can be operated by automation and agents from its first minute. Neither path
below is on by default: each needs a shell on the machine or the deployment's own
configuration, and each key it makes is recorded in the audit log as
`control-plane-api-key.create` by the control plane acting for the machine (the system
actor, an `internal` trigger naming the command or the module). Both keys are ordinary
control plane API keys afterwards: listed under Settings → MCP access, acting with their
account's permissions, revoked there.

**Made on the machine**, the way a recovery link is:

```
sudo onprem-ai-ctl api-key create --bypass-sign-in --username NAME --name KEY_NAME
sudo onprem-ai-ctl api-key create --bypass-sign-in --create-administrator NAME --name KEY_NAME
```

- It prints the key alone on standard output, once; refusals go to standard error with
  the reason and the next step, and the exit status is 1.
- `--username` names an existing active account; `--create-administrator` first makes a
  local administrator without a password, and refuses a name already in use.
- `--name` follows the same rule as a key made in the browser; `--lifetime-days`
  (30 by default, at most 3650) or `--never-expires` sets how long it works.
- The key is made by the create route's own implementation
  (`control_plane_api_keys.create_control_plane_api_key_row`): the same shape, digest,
  name rule and audit record. Only the digest is stored; no copy is kept.
- `sudo onprem-ai-ctl api-key revoke --username NAME --name KEY_NAME` (or `--id ID`)
  revokes any account's key on the machine; creation prints that command on standard
  error. The audit log records it as `control-plane-api-key.revoke` by the system actor.

**Every key reads and revokes itself.** `GET /api/v1/control-plane/api-keys/get-own`
answers the key a request is made with (its account, scopes, permissions, the ones its
account has and it lacks, and its expiry), and `POST .../revoke-own` revokes it. Both need
an authenticated caller and no permission: the holder of a key has to know what it may
do, and giving up access needs no privilege.

**Provided as a secret.** A provisioning system makes a key itself (`onprem-cp-` and
random characters), keeps it, and gives the deployment only its digest: the lowercase hex
SHA-256 of the key (`printf %s "$KEY" | sha256sum`, the spelling of
`hash_control_plane_api_key`), as a file. Four settings switch it on:

| Setting | Meaning |
|---|---|
| `PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE` | The file holding the digest; unset, nothing is provided |
| `PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME` | The account the key acts as |
| `PROVISIONED_CONTROL_PLANE_API_KEY_NAME` | The key's name, under the usual name rule |
| `PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR` | `true` creates the account as a local administrator without a password when no account has the name |
| `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES` | The key's scopes, comma-separated (see **Scopes**); `all-of-account` when unset. Applied when the key's row is created |

- Every control-plane backend instance applies them at its start, before it serves:
  when no key has the digest, the key's row is created; when one has, nothing changes.
  Instances starting together take one PostgreSQL advisory lock for it, so one row and
  one audit record exist.
- The row holds the digest and nothing else derived from the key: no display prefix
  (`key_prefix` is NULL, and the list shows the absence marker) and no stored copy. It
  never expires.
- A row once created is the control plane's record, not the file's. Removing the
  settings or changing the file leaves it as it is: a working key keeps working until an
  administrator revokes it, and a revoked one stays revoked. A new digest under a name
  the account already uses is refused, so a rotation provides the new key under a new
  name and the old one is revoked once nothing uses it.
- Settings that cannot be applied stop the start with every reason and the next step: an
  empty file, a file that is not a digest (the key itself, upper case), an unknown or
  deactivated account, a name outside the rule, or a digest that already belongs to
  another key. No part of the file reaches the message or the log.
- The installer creates `secrets/control_plane_api_key_digest` empty and mounts it at
  `/run/secrets/control_plane_api_key_digest`; the settings go into `settings.env`.

The development stack uses the machine path: `dev/run-dev.sh` writes a key for the first
active administrator to `.dev-runtime/tmp/control-plane-api-key` (mode 0600) once one
exists, and `dev/check-dev-stack.sh` reads it from there.

## Scopes

A control plane API key carries **scopes** (`control_plane_api_keys.scopes`): what it
may do within its account's roles. A request with the key may do what the account's
roles allow **and** its scopes name (`narrowed_by_key_scopes` in
`control_plane/permissions.py`); a scope never widens it.

- A scope is `all-of-account` (everything the account's roles allow but the privileged
  permissions, now and after a release adds permissions) or a permission name. A key of
  a Viewer with `all-of-account` can still only read.
- **Privileged permissions** (`PRIVILEGED_PERMISSIONS` in `control_plane/permissions.py`)
  are reached only when named on the key, never through `all-of-account`: managing
  control plane API keys (`control-plane-api-keys:read`, `:write`, `:revoke-any`),
  revealing env file values (`env-files:reveal`), managing accounts (`users:read`,
  `users:write`), changing the account's own password (`users:change-own-password`),
  the single sign-on settings (`single-sign-on-settings:read`, `:write`),
  rotating the root certificate (`certificates:rotate-root`), changing model catalogs
  (`model-catalog:write`: adding, pushing, updating and removing them, because a
  catalog's compose files decide what runs on the inference nodes) and storing or
  clearing a model weight provider's access token
  (`model-weight-provider-access-tokens:write`, because it hands the control plane a
  credential every inference node then downloads with). A key that leaks
  without them cannot make more keys, read stored secrets, change who may sign in, or
  change what the inference nodes may be told to run. An
  administrator grants one by naming it, beside `all-of-account` or alone, in the browser
  or in `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES`.
- A key that holds `control-plane-api-keys:write` makes keys with at most the scopes it
  can use itself: a scope beyond them is refused with 422 and no key is made.
- A browser session confirms rotating the root and changing a certificate source with the
  administrator's password; a control plane API key is its own confirmation.
- A key is given its scopes when it is created: `scopes` in
  `POST /api/v1/control-plane/api-keys/create` (`all-of-account` when omitted), the
  machine command, or `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES`. An empty list, a
  scope that names no permission, and `all-of-account` beside a permission it already
  includes are refused, never ignored. A key's scopes never change: a provided key whose
  `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES` no longer matches its row stops the start
  with the reason, as a changed account or name does.
- The key list shows each key's scopes. `GET /api/auth/me` with a key answers the
  account's roles and the permissions that key may use.
- A key with `all-of-account` made before `model-catalog:write` became privileged no
  longer changes model catalogs; it reads them as before. A script that pushes catalogs
  needs a new key that names `model-catalog:write`.

## Address limit and lifetime of a key

Both are chosen when the key is created (`POST /api/v1/control-plane/api-keys/create`)
and never change.

- **Lifetime.** `lifetime_days` (1 to 3650, 30 when nothing is given, `null` for a key
  that never expires) or `lifetime_hours` (1 to 168), never both: a request that names
  both is refused with 422, `lifetime_days: null` included. The row stores the moment
  (`expires_at`), whichever unit was given.
- **Address limit.** `allowed_source_ranges` names the network addresses the key works
  from: up to 8 entries, each one IPv4 or IPv6 address or a CIDR range
  (`control_plane/source_ranges.py`). An address is stored as its range (`/32`, `/128`),
  and an IPv4 address written as IPv6 (`::ffff:203.0.113.7`) as the IPv4 one. No limit is
  NULL: an empty list and a range that holds every address (`0.0.0.0/0`, `::/0`) are
  refused, so "no limit" has one spelling. A range with host bits set (`10.0.0.5/24`)
  and a scope id (`fe80::1%eth0`) are refused with the entry to give instead.
- **The check** is in the one place that verifies a key (`_control_plane_api_key_user` in
  `control_plane/auth.py`), so it holds for the API, the MCP endpoint and git alike. The
  address compared is the one `source_address_of` answers
  (`control_plane/request_identity.py`): for an MCP tool call the agent's own address,
  otherwise the peer of the request's connection. A request from outside the limit, or
  whose address is not known, is refused with 401. The refusal names the key and the
  address the request came from, never the addresses the key works from, and it does
  not count as a use of the key (`last_used_at` stays). It is a rejected credential for
  the error trace policy, like an expired key: no error report, one `request.refused`
  audit record with the reason and the address.
- **A key never makes a key that can do more, live longer or work from more addresses
  than itself.** A request made with a key is held to three rules, each refused with 422
  and no key made: the new key's scopes are ones the requesting key can use, it expires
  no later than the requesting key, and, when the requesting key has an address limit,
  the new key's `allowed_source_ranges` are given and each lies inside one of the
  requesting key's ranges. A browser session is bounded by the account's roles only.
- The key list answers each key's `allowed_source_ranges` and, as
  `request_source_address`, the address the list request itself came from as the control
  plane sees it, for a form to prefill the limit with.
- A key made on the machine or provided as a secret has no address limit.

## Limit on failed keys

After 50 different control plane API keys that do not work from one address within 10
minutes, a key the control plane has not seen work is refused before it is checked: HTTP
429 with `Retry-After`, on the API, the MCP endpoint and git alike
(`control_plane/failed_key_limit.py`, applied in the one place that verifies a key).

- **Different keys count, not requests.** Guessing needs a new key each time. A client that
  repeats one revoked key counts once, keeps its 401 with the reason, and never locks out
  the other clients behind its address.
- **A key that worked within the last day is always checked**, so agents and scripts keep
  working while something else behind their address guesses. A new key from that address
  waits until the oldest failure is 10 minutes old. The refusal says that the key was not
  checked, so a right key is not taken for a wrong one.
- An IPv6 address counts as its /64 network.
- The refusal is a rejected credential for the error trace policy, like every key that
  does not verify.
- **The counts are in each control-plane backend instance's memory.** They start again at
  a restart, and with several instances each holds its own limit. The control plane keeps
  no record of guesses in PostgreSQL: a row per guess would hand the caller the database.

## Agent access by confirmation

A person connects their own AI agent to the MCP endpoint without creating or copying a
key. The key that results is an ordinary `control_plane_api_keys` row, so the list,
revocation, scopes, expiry, the address limit and the audit log apply to it unchanged.
No table, no column and no route open to anyone belongs to it
(`control_plane/agent_access.py`, `control_plane/control_plane_api_keys.py`).

1. **The instructions.** `GET /api/v1/control-plane/api-keys/agent-access-instructions/get`
   (permission `control-plane-api-keys:write`, as the key list) answers Markdown text
   written for the agent, and when its ticket ends. The text is
   `control_plane/agent_access_instructions.md` with this control plane's values put
   in: the address the request reached it on, the MCP endpoint, the calling account's
   username and its ticket. Calling the route writes nothing.
2. **The ticket** is a signed value naming the account, valid for 15 minutes. It is made
   and checked the way a recovery link is (`URLSafeTimedSerializer` with the session
   secret) under its own purpose label, `onprem-ai:control-plane:agent-access-ticket:v1`,
   so a ticket is no recovery link and no session cookie. It is not stored and not
   single use: one ticket serves every request of its account within its 15 minutes,
   and alone it opens nothing.
3. **The first half** is made by the agent: `onprem-cp-` and 30 random bytes as url-safe
   base64, kept in a file only the agent's user reads. The agent answers with a link,
   `/mcp-access/confirm#agent-key-half-digest=<digest>&ticket=<ticket>&name=<name>`. The
   values are in the fragment, which a browser never sends, so no server logs them. The
   digest is the lowercase hex SHA-256 of the first half's UTF-8 bytes: the control
   plane never learns the half itself.
4. **The confirmation** is `POST /api/v1/control-plane/api-keys/create` with
   `agent_key_half_digest` and `agent_access_ticket`, by the signed-in person (or by a
   caller with a key that holds `control-plane-api-keys:write`, under the rules every
   key-made key is held to). A ticket that is expired, not this control plane's or
   another account's is refused with 403, and a digest that is not 64 lowercase hex
   characters with 422, each with the next step: copy the instructions again.
5. **The second half** is made by the control plane and answered once, as
   `key_second_half` (`key` is null): the first 8 characters of the base32 text
   (RFC 4648 alphabet, uppercase) of HMAC-SHA-256 over the first half's digest. The
   HMAC's key is HMAC-SHA-256 of the purpose label
   `onprem-ai:control-plane:agent-key-second-half:v1` under the session secret. It
   cannot be predicted without that secret, and it is worth exactly as long as the
   key's row.
6. **The key** is `<first half>.<second half>`. Neither half can contain a dot. The one
   function that digests a key (`hash_control_plane_api_key` in `control_plane/auth.py`)
   splits a presented value at its last dot when eight base32 characters follow it, and
   digests every other value whole: the API, the MCP endpoint and git take a two-part
   key wherever they take a key, and a key a provisioning system made keeps its digest.
   The text the stored digest is made of (`<digest of the first half>.<second half>`)
   has that shape itself, so presenting it misses: the digest from the agent's link
   and the code together are not a key.

**What is stored:** `key_digest`, the SHA-256 of `<digest of the first half>.<second
half>`, with `key_prefix` NULL and no stored copy, as for a key provided as a secret.
Neither half, no digest of one half, no ticket and no marker is stored. The audit
record `control-plane-api-key.create` says `two_part_key: true`; the audit log drops a
parameter named `key_second_half`, `agent_key_half_digest` or `agent_access_ticket`,
and an error report's captured request leaves them and `password` out.

**A link works once.** The same first half always gives the same `key_digest`, which is
unique, and rows are never deleted. A second request with the same digest is refused
with 409, "This link has been used already", in the same words for every account and
without naming the key. The route checks before it writes, and two requests at the
same moment end the same way: the one that loses the unique `key_digest` is answered
the same refusal.

**A two-part key always ends.** A lifetime must be given. One that ends later than 168
hours (in hours or in days), `lifetime_days: null`, and one that ends later than 24
hours without `allowed_source_ranges` are refused with 422. `store_secret_value` is
refused: the control plane never has the whole key.

**The confirmation of identity.** A browser session that makes a two-part key is asked
to confirm that it is still the same person (`confirm_own_identity` in
`control_plane/auth.py`: the account's password, or for an account without one a
sign-in within the last 10 minutes; refused with 403 and the next step, and with the
response header `X-Onprem-Ai-Confirm-Identity`, `password` or `recent-sign-in`, which
tells a page which confirmation to ask for, so no page reads the sentence), unless
`allowed_source_ranges` is exactly the address the request itself comes from, as one
range. So a person who is brought to confirm a link they did not ask for gives access
from their own address only, and the code that completes the key is shown to them, not
to whoever made the link. A request made with a key is not asked: the requesting key's
own address limit binds the new key.

The key list answers what the confirm page offers, so the page computes nothing:
`agent_access_lifetime_hour_choices` (1, 8, 24, 72, 168),
`agent_access_default_lifetime_hours` (8),
`agent_access_lifetime_hours_without_address_limit` (24) and `read_only_scope_choices`,
the account's permissions that end in `:read` and are not privileged.

**The pages.** Settings → MCP access (`McpAccessPage.vue`) has the button "Copy
instructions for my AI agent": it reads the instructions, copies the text and shows
until when its ticket is valid. The confirm page (`AgentAccessConfirmPage.vue`, route
`/mcp-access/confirm`, sign-in required) reads the link's three values from the
address's fragment and the key list for the facts above. Opening it sends no command.
Its fields are Access name, Allowed IPs (prefilled with `request_source_address`),
Expires in and Permission scope; "Allow access" sends the create command, and the code
(`key_second_half`) is shown once, in the page's state only. A link without all three
values draws the form disabled. The scope picker and the "Allowed IPs" field are shared
with the create dialog (`ControlPlaneApiKeyScopePicker.vue`,
`AllowedSourceRangesField.vue`).

The page does not decide when the password is needed, and draws no password field at
first. When the control plane refuses "Allow access" with
`X-Onprem-Ai-Confirm-Identity: password`, the page draws the field "Your password"
with the refusal's sentence as its reason, keeps the other fields as filled, and the
next "Allow access" sends the password. A password that is not correct answers the
same header: the field stays, emptied, with the new sentence. With `recent-sign-in`
no field is drawn, and the sentence, which says to sign out and sign in again, is
shown as every other refusal.

**The scope picker.** "Permission scope" has four choices: "Same scope as you" (`all-of-account`
and every privileged permission the account holds), "Same scope as you, without
privileged permissions" (`all-of-account`), "Read only" (`read_only_scope_choices`) and
"Custom scope" (the permissions ticked). The account's two permission lists, ordinary
and privileged, are in a part that "Show permissions" opens; it is closed at first, and
"Custom scope" opens it. The ticks show what the choice gives the key, a line beside
the button counts them, and a changed tick makes the choice "Custom scope", starting
from the ticks that were shown. The create dialog starts with "Same scope as you,
without privileged permissions". The confirm page starts with "Same scope as you": the
person's own agent gets what the person may do, and "Allow access" waits until the
key list answered the account's privileged permissions.

**The link across the sign-in.** The fragment never leaves the browser, also when the
person has to sign in first. A browser without a session is sent to the login page
with the page to come back to as its `redirect` value, and with single sign-on that
value goes on to `GET /api/auth/oidc/login` as `return_to`; neither ever holds a
fragment. `buildLoginPathWithRedirect` (`utils/authRedirect.ts`), the one function that
builds the login address for the router's guard and for a session that ended
mid-page, cuts the fragment off and keeps it in the tab's `sessionStorage`: one entry,
holding the path and the fragment, replaced or cleared by the next sign-in target.
`sessionStorage` belongs to one tab and one origin and survives the trip to the
identity provider and back, so the password sign-in and single sign-on work alike.
After the sign-in the confirm page takes the entry for its own path
(`takeKeptFragment`, which removes it: one use) and puts the fragment back into the
address, so a reload still has it. A browser that refuses `sessionStorage` signs in
all the same and arrives without the fragment; the page then says the link is
incomplete, and the person opens the agent's link again, now signed in.

## API gateway keys

An API gateway key authenticates a client of the inference API at the API gateway, not
at the control plane. The control plane owns its lifecycle (`control_plane/api_gateway_keys.py`:
create, revoke, regenerate, under `/api/v1/api-gateway/keys/`); the API gateway owns the
checking (`api_gateway/api_key_auth.py`).

- A row of `api_gateway_keys` holds the key's `name`, a 12-character `key_prefix` for
  display and `key_digest`, the lowercase hex SHA-256 of the secret. The digest is the
  only value the API gateway reads: it holds every row in memory, refreshed from
  PostgreSQL once a second, hashes what a client presents and looks the digest up. A
  key revoked or regenerated in the control plane stops working at every gateway
  instance within about a second. When a refresh fails, the last good snapshot keeps
  serving for up to 30 seconds, and then authentication fails closed.
- The control plane generates every secret; the create request has no field for one,
  because a key an operator chose is a password with too little randomness.
  The secret is in the create or regenerate response once, and in no list, log line or
  error report.
- Revocation is the only way a key stops working; there is no delete, so the audit
  trail can still answer why a client's requests fail. A name belongs to its key for
  ever, revoked included.
- **Stored API key secret.** An administrator may keep an encrypted copy of a key's
  secret, so the playground, the curl examples and the code panel can offer a working
  key instead of a pasted one. The choice exists only when a secret is generated:
  `store_secret_value` on create (default off) and on regenerate (unset keeps the key's
  current choice). Regenerating with it on starts storing, with it off stops. The copy
  is `encrypted_secret_value`: `v1:` followed by base64 of the nonce and the AES-GCM
  ciphertext, under the config encryption key, with its own associated data
  (`onprem-ai:control-plane:api-gateway-key-secret:v1`) so a ciphertext of another
  purpose cannot be decrypted into this one. The `v1:` envelope lets a future rotation of
  the encryption key find and re-wrap every copy. Without the choice the column is NULL.
  Digest and copy are written in one commit; revocation clears the copy.
- The list answers only `secret_stored` per key. The copy comes back through
  `POST /api/v1/api-gateway/keys/reveal-secret` (`{ api_gateway_key_id }`, answered with
  `{ name, key }`): one key per call, the permission `api-gateway-keys:reveal` in a
  browser session, refused for a revoked key and for a key without a copy, and recorded
  as `api-gateway-key.reveal-secret` in the audit log. No surface selects a stored key by
  itself: a request runs only under a key the operator picked.
- A copy the current config encryption key cannot decrypt is refused with the key's
  name, the fact that the API gateway still accepts the key, and the fix: restore the
  encryption secret, or regenerate the key with the copy on.
- What storing costs: without a stored copy, a full PostgreSQL dump cannot impersonate
  a client. With one, an attacker needs the dump and the config encryption key file, a
  separate secret outside PostgreSQL and its backups. That is why the copy is opt-in per
  key, revealed only to an administrator, recorded on every reveal, and cleared on
  revocation.

## Audit

Every audit record of a request names the account that acted and, when a control plane
API key authenticated the request, the key (`actor_control_plane_api_key_id`, NULL for a
browser session): the same for a refused request. The audit log's list answers the
key's name beside the id (`actor_control_plane_api_key_name`). A record of an action an
agent took through the MCP endpoint carries `trigger_kind` `mcp` and, as `client_ip`,
the agent's address; every other request is `api`
([Audit log](audit-log.md), Triggers).

| Event | Action | Notes |
|---|---|---|
| Any successful sign-in | `auth.login` | `sign_in_method` in the trigger; single sign-on adds the issuer |
| A refused sign-in | `auth.login-failed` | `outcome_reason` says why; the attempted identity only when a token was validated |
| Sign-out | `auth.logout` | |
| First setup | `auth.login` | |
| A recovery link made | `auth.recovery-link-issued` | The account; never the token |
| A password set with a recovery link | `auth.recovery-set-password` | The account; never the token or the password |
| A control plane API key made by a request | `control-plane-api-key.create` | The account, the key it was made with when one was, and the address the request came from; the parameters hold the new key's name, scopes, lifetime (`lifetime_days` or `lifetime_hours`, as given), `allowed_source_ranges` and `two_part_key` (whether the caller made the key's first half itself); never the key, a half of it, a digest or the ticket |
| A control plane API key made on the machine or provided as a secret | `control-plane-api-key.create` | The system actor; the account and the key's name; never the key or its digest |
| A key that does not verify: unknown, revoked, expired, or presented from an address outside its limit | `request.refused` | No account (the credential was rejected); `outcome_reason` names the key when it is real, and `client_ip` the address |
| Single sign-on settings changed | `settings.single-sign-on.update` | Whether the client secret was replaced, never the secret |
| Account deactivated or reactivated | `user.deactivate`, `user.reactivate` | |
| A stored API gateway key secret revealed | `api-gateway-key.reveal-secret` | The key; never the secret |
| A role given or taken | `user.add-role`, `user.remove-role` | The account and the role |
| A password set by an administrator | `user.set-password` | The account; never the password |
| A person's own password changed | `user.change-own-password` | The account, and whether it had a password before; never a password |

## Where each fact lives

| Fact | Home |
|---|---|
| Accounts, their kind, their passwords and when they last changed, their link to the identity provider, their last sign-in | `users` |
| The roles each account holds | `user_roles` |
| What each role allows | `control_plane/permissions.py` (code, served by `list-roles`) |
| Control plane API keys | `control_plane_api_keys` (digest only, `expires_at` and `scopes`; `key_prefix` NULL for a key provided as a secret and for a two-part key, whose digest is the digest of both halves; `allowed_source_ranges`, the network ranges the key works from, NULL for any address) |
| A control plane API key provided as a secret | The deployment's `PROVISIONED_CONTROL_PLANE_API_KEY_*` settings and its digest file, until its row is created |
| The session length | `control_plane_settings.session_max_age_seconds`, or `SESSION_MAX_AGE` |
| Login methods and identity provider settings | `control_plane_settings`, or the deployment's environment |
| The client secret | `control_plane_secrets` row `oidc_client_secret` (encrypted), or `OIDC_CLIENT_SECRET_FILE` |
| API gateway keys | `api_gateway_keys` (digest; `encrypted_secret_value` only when the stored API key secret was chosen) |
| The ticket of the agent access instructions, the second half of a two-part key | Nowhere: both are computed from the session secret (`SESSION_SECRET_FILE`), each under its own purpose label, and checked by computing them again |
| A browser session, a sign-in in progress | The signed session cookie |
| Who signed in, who was refused, who changed what | `control_plane_audit_log` |
