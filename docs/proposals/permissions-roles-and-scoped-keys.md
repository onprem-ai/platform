# Permissions, roles and scoped control plane API keys

Status: approved 2026-10-12. Steps 1 to 3 built; step 4 is separate work.

## Why

Three needs meet in one place:

- **Users with restricted actions.** Today an account is an administrator or it is
  not (`users.is_admin`). That cannot say "may deploy models, may not change
  settings", and every finer rule is a special case in a route.
- **Keys that can do less than their owner.** A control plane API key acts as its
  owner with all of the owner's rights. A key for a script that only reads metrics
  can, if it leaks, do everything its owner can.
- **Components that call the control plane.** The API gateway must submit error
  reports, and later the browser and the transport endpoint will too. Without
  keys that can be limited, each one would need its own special credential.

The answer is the pattern Google Cloud, GitHub, Grafana and Kubernetes use:
permissions, roles that bundle them, scopes on keys, and service accounts.

## The model

```text
permission   the smallest right: "inference-services:write"
role         a named set of permissions: Administrator, Operator, Viewer,
             Error report submitter
account      a person or a service account; holds one or more roles
key          a control plane API key of one account; holds scopes

what a request may do = the union of the account's roles' permissions
                        AND, for a key, the key's scopes
```

A key can only narrow what its account may do, never widen it.

### Permissions

One name per domain of the API and one verb, the same words as the routes
(`/api/v1/<domain>/...`):

| Permission | Allows |
|---|---|
| `<domain>:read` | every route of the domain that changes nothing, whatever its HTTP method (`inference-services/get`, `containers/inspect` and `live-channels/get` are POSTs that read) |
| `<domain>:write` | every route of the domain that changes something |
| `error-reports:submit` | handing a finished error report to this control plane for storage (the one command that is neither a read nor a change of anything existing) |
| `model-artifacts:write` | downloading, retrying and removing model weights, images and deploy profiles on inference nodes (a subdomain of `inference-nodes` with its own permission, because today every user may do it while the rest of `inference-nodes:write` is the Administrator's) |

The domains are today's: `alerts`, `api-gateway-keys`, `audit-log`,
`inference-node-logs`, `control-plane`, `env-files`, `error-reports`,
`inference-nodes`, `inference-services`, `live-channels`, `metrics`, `model-catalog`,
`service-uptime`, `settings`, `software-updates`, `users`, `certificates`. The routes
outside `/api/v1` (`/api/config/*`, `/api/certificates/*`) take the permission of the
domain they belong to (`settings`, `certificates`).

What changes need a migration: none for the API itself. The permissions, the roles and
which permissions each role holds are code (`control_plane/permissions.py`), and every
route declares its permission on itself; the database holds only which account holds
which role. A new route in an existing domain, a removed route, a new domain with its
permission, or a role given more or fewer rights ships with the release. A new built-in
role changes the check constraint on `user_roles.role`. Permission names are contract
vocabulary: a key's scopes store them, so a released name is renamed or removed only
with a migration that rewrites the stored scopes.

Every route declares the one permission it needs, beside the declarations routes
already make (`admin_ui()`, `audited(...)`):

```python
@router.post("/deploy", **admin_ui(audited("inference-service.deploy"),
                                   permission("inference-services:write")))
```

One dependency, `require_permission`, checks it. A test walks every route and fails
one that declares no permission, the way `test_audit_refusals.py` already does for
audit actions. `require_admin` and the per-route `is_admin` checks go.

No route is session-only. The sensitive permissions (managing control plane API keys,
revealing env file values, accounts, the single sign-on settings, rotating the root
certificate) are privileged: a key reaches them only when they are named on it, never
through `all-of-account` (`docs/architecture/authentication.md`, Scopes).

### Roles

Four built-in roles, defined in code, not editable. An account holds one or more of
them, and may do what any of its roles allows. Any number of accounts may hold the
same role.

| Role | Permissions | Today's equivalent |
|---|---|---|
| Administrator | every permission | `is_admin = true` |
| Operator | every `:read` except `audit-log`, `error-reports` and `software-updates`; `:write` on `inference-services`, `model-artifacts` and `inference-node-logs`; creating and revoking the account's own keys; `error-reports:submit` | `is_admin = false` (exactly today's rights: the 25 routes a non-administrator may call with a method other than GET, listed by walking the routes on 2026-10-12) |
| Viewer | every `:read`, the audit log, error reports and software updates included; `error-reports:submit`; no `:write` | none (new) |
| Error report submitter | `error-reports:submit` only | none (new; the role of components that report their failures, the API gateway first) |

The Operator row is today's non-administrator, permission for permission, so the
migration changes nobody's rights. An Operator who should also see the audit log and
the error reports holds Viewer as well. Custom roles (an operator composing their own
bundle) are out of scope; the model allows them later as rows of their own.

Owner rules stay where they are: a console log follow is stopped by the user who
opened it or by one who holds `inference-node-logs:write` for everyone's; a key is
revealed only by its owner.

### Accounts

An account's roles are rows of a new table, because an account holds several:

```text
user_roles
  user_id   UUID  references users, part of the primary key
  role      TEXT  administrator | operator | viewer | error-report-submitter
                  (check constraint), part of the primary key
```

`users` gains one column and loses two:

| Column | Values |
|---|---|
| `account_kind` | `person`, `service-account` (string, check constraint) |
| `is_admin` | removed (becomes a `user_roles` row) |
| `is_system` | removed (becomes `account_kind = service-account`) |

Every account holds at least one role; an account whose last role is taken away is
refused, never left with none.

- A **person** signs in (password or single sign-on) and may hold keys.
- A **service account** never signs in: no password, no single sign-on identity. It
  exists to own keys for a component or an automation. The existing system user
  (`is_system`, owner of the smoke test's and the playground's API gateway keys)
  becomes a service account.
- The last-administrator guard counts people with the Administrator role.
- Single sign-on: `oidc_admin_group` becomes `oidc_administrator_group`, and
  `oidc_operator_group` and `oidc_viewer_group` are added. An account holds the role
  of every one of these groups it is a member of. With none of the three set, every
  account is an Operator (today's behavior); with any set, an account in none of
  them is a Viewer, never more by default. Set on every sign-in, as today.
- The Users card shows each account's roles. Two new commands change them, one role
  at a time, Administrator only, audited:
  - `POST /api/v1/users/add-role` `{"user_id", "role"}`: the account holds the role
    afterwards (adding a role it holds already changes nothing);
  - `POST /api/v1/users/remove-role` `{"user_id", "role"}`: the account no longer
    holds it. Refused when it is the account's last role, when it would take the
    Administrator role from the last active administrator, and when an account
    removes the Administrator role from itself.

  Both refuse an account whose roles single sign-on sets (those are the identity
  provider's, set again at every sign-in), and a role name the control plane does not
  know. A change takes effect on the account's next request: permissions are read per
  request, never cached in a session.
- Every role carries a one-line description the control plane serves with the role
  list, shown wherever a role is picked (Error report submitter: "Can hand new error
  reports to this control plane. Cannot read any report or anything else.").
- Accounts are deactivated, never deleted, so their `user_roles` rows stay with them.

### Scopes on keys

`control_plane_api_keys` gains `scopes TEXT[]`, not empty.

- A scope is a permission name, or `all-of-account`: everything the account's role
  allows, now and after a release adds permissions. The name says what it is bounded
  by: a key of a Viewer with `all-of-account` can still only read.
- The list is never empty (check constraint `cardinality(scopes) > 0`), and a scope
  the control plane does not know is refused when the key is created, never ignored.
- Creating a key names its scopes; the dialog offers `all-of-account` and the
  permissions of the creator's role.
- Every existing key becomes `all-of-account`, so nothing breaks on update.
- The provisioned key (`PROVISIONED_CONTROL_PLANE_API_KEY_*`) takes its scopes from
  `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES`, default `all-of-account`.

### Where the check applies

- **HTTP API:** `require_permission` on every route.
- **MCP:** a tool call is the route behind it, called with the caller's own key, so
  the same check applies with no MCP code of its own. A tool the key cannot use is
  left out of the key's tool list.
- **Socket.IO:** joining a channel needs the `:read` permission of the channel's
  domain, the one its HTTP reads ask for. A console log stream is joined with
  `inference-node-logs:read`, as its kept log is read over HTTP: watching another
  account's stream is reading; keeping it open or stopping it stays the opener's (or
  `inference-node-logs:write`). The log permissions are named by where a log is kept
  ([`gpu-memory-breakdown-and-logs.md`](gpu-memory-breakdown-and-logs.md)).
- **The frontend** asks `auth.can("inference-services:write")` instead of
  `auth.isAdmin`. `GET /api/auth/me` returns the account's role and its effective
  permissions, computed by the control plane; the browser holds no table of its own.
  It only decides which controls are enabled: the control plane checks every request
  regardless. Controls the account cannot use are
  disabled with the reason, never hidden (the rule on conditional UI elements); the
  seven places that hide them today with `v-if="auth.isAdmin"` change with it.
- **The audit log** records which key acted, `actor_control_plane_api_key_id`, beside
  the account, so an action by a service account's key names the key. The account is
  the actor; the key is how it acted (NULL for a browser session). Keys are revoked,
  never deleted, so the id always resolves.

## The API gateway, as the first service account

- The installer generates the key. The gateway receives the key itself as the secret
  `api_gateway_outbound_control_plane_api_key` (the key it sends to the control
  plane); the control plane receives only its digest, as the secret
  `api_gateway_control_plane_api_key_digest`, through the same file mechanism the
  provisioned key uses. The names say which side holds what.
- On start, the control plane ensures the service account `api-gateway`, holding the
  one role Error report submitter, and its key, scoped to `error-reports:submit`. The
  account itself can read nothing, so a leaked gateway key can only submit error
  reports.
- The gateway submits each report with `POST /api/v1/error-reports/submit`, with a
  retry. It keeps its read-only database role and gets no object storage key.
- `submit` stores the report in this control plane's own list, like every other
  report; nothing leaves the machine. The report id is the caller's (it already gave
  it to its client), so a retry of the same report is stored once. The files are
  limited in number and total size, their names may not contain a path, and their
  text is redacted like every other report's.

## Migration

One release, one migration:

1. One `user_roles` row per account from `is_admin` (true becomes `administrator`,
   false `operator`); `account_kind` from `is_system`; both old columns dropped.
2. `control_plane_api_keys.scopes` set to `{all-of-account}` for every key.
3. `oidc_admin_group` renamed to `oidc_administrator_group`; `oidc_operator_group`
   and `oidc_viewer_group` added, empty. `OIDC_ADMIN_GROUP` becomes
   `OIDC_ADMINISTRATOR_GROUP`. A deployment that set only the administrator group
   keeps today's behavior: an account in no group stays an Operator until an
   operator or viewer group is set.

The recovery command's `--create-administrator` and `CREATE_ADMINISTRATOR` keep their
names: the Administrator role still exists.

## New structures

| New | Existing candidates considered |
|---|---|
| table `user_roles` | a `role` column on `users`: holds one role, and an account holds several; `is_admin`: a boolean, replaced, not kept beside |
| `users.account_kind` | `is_system`: a boolean for one account; replaced by the kind every account has |
| `control_plane_api_keys.scopes` | none: keys have no field that limits them |
| `control_plane_audit_log.actor_control_plane_api_key_id` | `trigger` (JSON): the actor's key is part of who acted, not of what triggered it |
| `oidc_operator_group`, `oidc_viewer_group`, rename of `oidc_admin_group` | `oidc_admin_group` alone maps to two roles only |
| `POST /api/v1/users/add-role`, `POST /api/v1/users/remove-role` | none: the Users card cannot change anything about an account's rights today |
| `POST /api/v1/error-reports/submit` | the inference node's ingest over the management stream: the gateway has no management stream |
| secrets `api_gateway_outbound_control_plane_api_key` (gateway) and `api_gateway_control_plane_api_key_digest` (control plane) | `api_gateway_database_password`: a database credential, not an API one |
| setting `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES` | none |

## Order of work

1. Permissions and roles replace `is_admin`, behavior unchanged (every route
   declares its permission; Operator equals today's non-administrator).
2. Scopes on keys, service accounts, the audit column.
3. The API gateway's error reports on top: the gateway's service account and `error-reports/submit`.
4. Later, separately: the frontend's crash reports, custom roles.

## Cold-read test

Run 2026-10-12 on ten excerpts (the two routes, the four columns, the permission
names, the provisioning setting, the gateway's secret, the single sign-on settings and
the frontend helper), each handed alone to a fresh agent. What changed as a result:

- `full-access` was read as "everything, administrator included": renamed
  `all-of-account`.
- The gateway's secret name did not say which side holds it, or whether it is the key
  or its digest: split into `api_gateway_outbound_control_plane_api_key` (the key, in
  the gateway) and `api_gateway_control_plane_api_key_digest` (its digest, in the
  control plane).
- `submit` was read as possibly sending data off the machine: the section states it
  stores locally, idempotently by id.
- An empty scope list and unknown scopes: now refused.
- Single sign-on had no operator group, and "no group" silently meant Operator: an
  operator group is added, and with any group set the default is Viewer.
- `change-role` against single sign-on and the last administrator: both refusals
  stated.
- A second run on the multi-role version: `set-roles` (replace the list) was read as
  "add these roles", which would silently strip an administrator. Replaced by
  `add-role` and `remove-role`, one role each, the pattern Google Cloud IAM uses
  (`add-iam-policy-binding`, `remove-iam-policy-binding`).
- `error-report-submitter` with only its name was read as possibly reading or
  exporting report packages: every role now carries a one-line description shown
  where it is picked, saying it cannot read any report.

## Found along the way

- `ControlPlaneApiKeyRow` sets `__table_args__` twice (`models.py:117` and `:155`):
  the second replaces the first, so the check `expires_at > created_at` is not in
  the model. To verify against the migrations and fix in step 2.
- Socket.IO channels had no per-channel authorization (see "Where the check
  applies").

## Decided (human, 2026-10-12)

1. The gateway's service account holds a role that can only submit reports: Error
   report submitter.
2. Viewer sees everything: every read permission, GPU processes, the audit log and
   the error reports included.
3. An account holds several roles (the `user_roles` table).

## Cold-read test of step 2 (2026-10-12)

Excerpts given to a fresh agent with no other context: the create route
(`POST /api/v1/control-plane/api-keys/create` with `scopes`), the
`control_plane_api_keys.scopes` column, the audit log's
`actor_control_plane_api_key_id`, `PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES` among its
siblings, and the key list's Scopes column.

Read as built: a key's scopes narrow its account's roles; the audit names the key an
action was taken with. Differences that mattered, and what changed:

- "Applied when the key's row is created" read as a setting silently ignored after the
  first start. Now a provided key whose scopes no longer match its row stops the start
  with the reason, as a changed account or name already did.
- The list showed "all of the account" for the stored value `all-of-account`. It now
  shows the stored value.
- `all-of-account` could sit beside permission names. It is now refused unless alone.
- The route's description now says the check runs at every request against the
  account's roles at that moment, that role names are not scopes, and that a refusal is
  a 422 with no key made.

Kept: an empty scope list is refused (a key that may do nothing has no use); the
existing `store_secret_value` wording is outside this step.

## Cold-read test of step 3, the API gateway's error reports (2026-10-12)

Excerpts given to a fresh agent with no other context: the submit route with its request
and answer, the gateway's two settings, the control plane's digest setting, the two
secret files side by side, the `api-gateway` account as the Users page lists it, and the
error body a client receives.

Read as built: the gateway submits its reports with its own narrow key; the control
plane checks a digest and stores the report once per id. Differences that mattered, and
what changed:

- The submit answered the stored report, read as contradicting "cannot read any report"
  (and as letting a caller read another's report by id). It now answers the id and
  `stored_now` only.
- A resubmitted id with other content looked stored. `stored_now: false` now says in its
  description that nothing of the call's content is stored.
- The client's error body promised an error report even when it could not reach the
  operator (no key, no address). It now says "recorded in the API gateway's log" then,
  and says a retry may succeed.
- "Nothing leaves the machine" read oddly beside a control plane address: now "sent
  nowhere else".

Kept, with the reason:

- The exception's text in the client's answer: the error transparency rule requires the
  complete reason at every boundary; the text is redacted first.
- `http://backend:8437`: the compose network is private to the machine, as for every
  other service the gateway reaches.
- The pair's names (`api_gateway_outbound_control_plane_api_key`,
  `api_gateway_control_plane_api_key_digest`) were set by the first cold-read test; the
  installer writes them as a pair, and a missing half replaces both.

