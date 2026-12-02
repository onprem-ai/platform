# Alert notifications: the Alertmanager configuration from the control plane

Status: accepted: decisions D1, E2, F1, H2,
K1, L1, M1, N2, I2 and I3 (I1 declined), the columns `alertmanager_config` and
`alertmanager_templates`, and the privileged permission `alert-notification-secrets:reveal`.

Implemented. Where the implementation differs from the design below, it says so here:

- The rename is migration 0103 (`control_plane_config` to `control_plane_secrets`,
  `config_key` to `secret_name`); the two columns are migration 0104.
- The shipped default is
  `planes/control/backend/control_plane/alertmanager_default.yaml`, so the backend image
  carries the one text the control plane writes when none is stored.
- The alert rule is `AlertNotificationDeliveryFailures`: every rule of the `alerting`
  group starts with `Alert`.
- The config get answers `notification_configured` (a receiver that sends somewhere), so
  the page enables "Send test notification" from the control plane's answer.
- A reload that cannot reach Alertmanager is a wait, not a defect: the file is written,
  Alertmanager loads it when it starts, and the applied state says so. A reload that
  Alertmanager answers with a refusal writes an error report.
- The backend writes the file before it reports healthy, and Alertmanager starts after
  it; in the development stack both run as root, because the development backend image
  has no user of its own.

## Problem

The control plane evaluates alert rules in vmalert and sends firing alerts to
Alertmanager (`docs/architecture/metrics-and-observability.md`). Alertmanager can send
notifications to Microsoft Teams, email, Slack, PagerDuty, webhooks and about 20 other
receivers, but its configuration is a file in the repository
(`planes/control/backend/control_plane/alertmanager_default.yaml`) that routes every alert to the `blackhole`
receiver. No operator can change it from the control plane, so no alert leaves the
platform. The `/notifications` page shows a placeholder.

An operator who wants alerts in a Teams channel must today edit a file on the machine
and reload a container. That breaks the operator surface rule: every capability must be
reachable from the control plane, and programmatically.

## Decision

- The operator writes the Alertmanager configuration as YAML, in Alertmanager's own
  format, on the `/notifications` page or through the API and MCP. The control plane does
  not model receivers, routes or their settings: there are too many, and they change with
  each Alertmanager release. The YAML has no meaning for the control plane beyond the
  `${NAME}` references it fills in; it is a string the control plane stores, validates
  with Alertmanager's own tool, and hands over.
- Secrets (webhook URLs, SMTP passwords, API keys) never appear in that YAML. The YAML
  refers to them as `${NAME}`. Their values are one dotenv text, stored encrypted.
- The control plane fills in the references, writes the result to a file that the
  Alertmanager container reads, and asks Alertmanager to reload.

We do not use environment variable expansion in Alertmanager: it has none, and the
Prometheus maintainers refused it on purpose (prometheus/alertmanager#504, prometheus/alertmanager#2533), because
filling in secrets is the job of the configuration management around Alertmanager. Here,
the control plane is that configuration management.

## Storage

| Data | Where | Encrypted |
|---|---|---|
| The operator's Alertmanager YAML, with `${NAME}` references | `control_plane_settings.alertmanager_config` (new column, `TEXT NULL`) | no |
| The operator's notification templates, Go template text with `{{ define }}` blocks | `control_plane_settings.alertmanager_templates` (new column, `TEXT NULL`) | no |
| The values of the references, as dotenv text | `control_plane_secrets`, row `alertmanager_dotenv` | yes, AES-GCM under the config encryption key, its own associated data |
| The final configuration, references filled in, and the templates file | files on a volume shared with Alertmanager | no; scratch, rebuilt from the rows above |

`alertmanager_config` NULL means the shipped default: every alert to the `blackhole`
receiver, nothing sent. The default is the file the repository ships today; the get
operation answers it beside the stored value, so the page can show it.

`alertmanager_templates` NULL means Alertmanager's built-in templates only.

The final files are derived, never state. Any control-plane backend instance can rebuild it
from PostgreSQL, so the control plane stays stateless.

### Rename: `control_plane_config` becomes `control_plane_secrets`

The table that holds the encrypted values is named `control_plane_config` with the columns
`config_key` and `encrypted_value`. Every row in it is a secret (`license_key`,
`oidc_client_secret`), and its name is easy to confuse with `control_plane_settings`,
which holds plain settings. It is renamed in its own change, before this work:

- table `control_plane_config` to `control_plane_secrets`;
- column `config_key` to `secret_name`;
- model `ControlPlaneConfigRow` to `ControlPlaneSecretRow`, and every constant named
  `*_CONFIG_KEY` for a row of it to `*_SECRET_NAME`;
- every use in code, tests, `test_table_inventory.py` and the documents
  (`docs/architecture/authentication.md`, `docs/architecture/data-architecture.md`).

Migrations already written keep the old name; they run before the rename.

## The dotenv

The dotenv text follows the grammar the env files already use
(`control_plane/env_file_syntax.py`, compose-go's dotenv grammar), so one parser serves
both. A name is what a `${NAME}` reference in the YAML uses.

## Filling in the references

1. Parse the dotenv into names and values.
2. Replace each `${NAME}` in the YAML with its value. The replacement is a YAML string,
   quoted, so a value with a colon or a `#` cannot change the YAML's structure.
3. A `${NAME}` that the dotenv does not define is refused, naming the reference. A name in
   the dotenv that no reference uses is allowed and reported as unused.
4. A `$$` writes a literal `$`, for an Alertmanager template that needs one.

## Secrets in the YAML

Secrets belong in the dotenv, referenced as `${NAME}`. The control plane does not check
the YAML for secrets written in plain text: the operator who writes the configuration
decides, and the page says beside the editor that the configuration is shown to every
account with `settings:read` and that secrets go under "Edit secrets".

## Templates (N2)

Alertmanager templates set the text of a notification (a Teams card's title and body,
an email's subject). The operator writes them as one text of `{{ define "name" }}`
blocks, in Alertmanager's own template language, and uses them from the configuration
(`title: '{{ template "teams.title" . }}'`).

- The control plane writes the text to `templates.tmpl` beside the final configuration
  and adds that file to the configuration's `templates:` list when it writes the final
  file. The operator never writes a path: a `templates:` key in `alertmanager_config` is
  refused, naming the templates editor instead.
- No `${NAME}` is filled in inside templates, and they hold no secrets: a template is
  message text. A secret written there would reach every message; the editor says so.
- `amtool check-config` parses the templates file with the configuration, so a template
  that does not parse is refused before it is stored. A template that names a field an
  alert does not have renders empty at send time; amtool cannot see that, and the test
  notification is how the operator checks the result.
- A `define` with the name of a built-in template (`teams.default.title`, ...) replaces
  the built-in one. That is Alertmanager's own way to change a default text, and it is
  allowed.

## Validation (F1)

Before the control plane stores a change, it fills in the references and runs
`amtool check-config` on the result, from the same Alertmanager release that runs. The
backend image copies `amtool` from the pinned `prom/alertmanager` image in a build stage,
so the two versions cannot differ. The call is an asyncio subprocess with a timeout. A
refusal answers 422 with amtool's complete reason; secret values are redacted from it
before it is returned, logged or put into an error report.

A change that fails validation is not stored. The running Alertmanager keeps the
configuration it has.

## Getting the configuration to Alertmanager (D1)

- A volume `alertmanager-config` is shared by the control-plane backend instances and the
  `vmalertmanager` container. Alertmanager starts with
  `--config.file=/etc/alertmanager/generated/alertmanager.yaml`. The compose `configs:`
  entry with the repository file goes; the shipped default becomes the file a backend
  instance writes when `alertmanager_config` is NULL.
- After a stored change, the instance that stored it writes the final file (to a temporary
  file in the same directory, then `rename`, so Alertmanager never reads half a file) and
  calls `POST /-/reload` on Alertmanager.
- At start, each control-plane backend instance writes the file from PostgreSQL and
  reloads Alertmanager, so a change made while Alertmanager or the volume was gone is
  applied. Writing the same content twice is harmless.

### Control-plane backend instances on several machines (L1)

The volume exists only on the machine that runs Alertmanager, so only the instances on
that machine mount it. An instance knows it can write the file when the mount is present
(`ALERTMANAGER_CONFIG_DIRECTORY`, set only for those instances).

- The instance that stores a change commits it to PostgreSQL first, then publishes
  `alert_notifications.config_changed` on the existing notification bus
  (`control_plane/notifications.py`), with its `cp_backend_instance_id`. This is one more
  event type on the existing channel and message, not a new channel.
- Every instance that mounts the volume re-reads both rows from PostgreSQL, writes the file
  and reloads Alertmanager. An instance that published and mounts the volume has already
  written; it skips its own echo, as for `desired_state_revision_created`.
- The notice carries no content: PostgreSQL stays the record, and Redis only says "read
  again". A lost notice is repaired by the write at start and is visible as
  `applied: false`.
- Two instances on Alertmanager's machine write the same bytes from the same rows; the
  atomic rename makes the order harmless.
- The answer to an update waits for nothing on the bus. It carries `applied` as read from
  Alertmanager right after the local write, or, when the storing instance does not mount
  the volume, `applied: false` with the reason "the change is being applied"; the page
  reads the state again until it is applied.
- The file holds the secret values in plain text. It is mode 0600, owned by uid 1000.
- Alertmanager runs as uid 1000, like the control-plane backend (`user: "1000:1000"` on
  `vmalertmanager` in both compose files). The upstream image runs as `nobody` (uid
  65534), and its data directory `/alertmanager` belongs to `nobody`, so the
  `vmalertmanager-data` volume (silences and the notification log) is owned by 65534 in
  existing installations and, copied from the image, in new ones too. The one-shot
  `directory-preparation` service gives that volume and `alertmanager-config`, with what
  is inside them, to uid 1000 at every start (its list:
  `planes/control/deploy/directory-preparation.list`), and `vmalertmanager` starts after
  it completes, the way the backend waits for `init`. It changes nothing when the owner
  is already right.

### Applied or not

Whether Alertmanager runs the stored configuration is derived, never stored: the get
operation reads Alertmanager's `/api/v2/status`, whose `config.original` is the
configuration it runs, and compares its SHA-256 with that of the file the control plane
would write. The answer carries `applied` (true or false) and, when false, the reason in
operator words: Alertmanager could not be reached, or it runs a different configuration
(the reload failed; the reason is from its answer).

A failed reload is an unexpected error: the configuration passed `amtool`, so nothing the
operator does fixes it. It goes through `record_error_report`, and the answer, the toast and
the page carry the error report id. A failed write to the volume is the same.

## Permissions (E2)

| Operation | Permission |
|---|---|
| read the YAML, the default, the variable names, applied | `settings:read` |
| change the YAML or the templates | `settings:write` |
| send a test notification | `settings:write` |
| read the dotenv values | `alert-notification-secrets:reveal` (new, privileged) |
| replace the dotenv | `settings:write` and `alert-notification-secrets:reveal` |

`alert-notification-secrets:reveal` is in `PRIVILEGED_PERMISSIONS`: a control plane API
key reaches it only when its scopes name it, and `all-of-account` does not include it.
The Administrator role holds it, since it holds every permission. Its description in the
key create dialog: "Show the values of the secrets that alert notifications use (webhook
URLs, passwords, API keys)".

Replacing the dotenv needs the reveal permission too, because the edit dialog shows the
values and a write without them would delete what the writer cannot see.

## API

Command-oriented, under one domain. The MCP endpoint derives the area from the path, so
the routes become the operations of the `alert_notifications_read` and
`alert_notifications_change` tools with no MCP code of their own.

```text
POST /api/v1/alert-notifications/config/get
  request:  {}
  response: { alertmanager_config: string | null,        # null: the shipped default runs
              default_alertmanager_config: string,
              alertmanager_config_sha256: string,         # of the stored value or the default
              referenced_variable_names: string[],        # the ${NAME} the YAML uses
              defined_variable_names: string[],           # the names the dotenv sets
              applied: boolean,
              not_applied_reason: string | null,
              error_report_id: string | null }

POST /api/v1/alert-notifications/config/update
  request:  { alertmanager_config: string | null,         # null: back to the default
              expected_alertmanager_config_sha256: string,# refused with 409 when the
                                                          # stored value changed meanwhile
              dry_run: boolean }                          # validate and answer, store nothing
  response: same as config/get, plus { unused_variable_names: string[] }

POST /api/v1/alert-notifications/templates/get
  request:  {}
  response: { alertmanager_templates: string | null,     # null: built-in templates only
              alertmanager_templates_sha256: string | null,
              defined_template_names: string[] }          # the {{ define }} names

POST /api/v1/alert-notifications/templates/update
  request:  { alertmanager_templates: string | null,      # null: remove them
              expected_alertmanager_templates_sha256: string | null,
              dry_run: boolean }
  response: same as templates/get, plus { applied: boolean,
              not_applied_reason: string | null, error_report_id: string | null }

POST /api/v1/alert-notifications/secrets/reveal
  request:  {}
  response: { alertmanager_dotenv: string,                # "" when none is stored
              alertmanager_dotenv_sha256: string }

POST /api/v1/alert-notifications/secrets/update
  request:  { alertmanager_dotenv: string,                # the complete text; replaces it
              expected_alertmanager_dotenv_sha256: string,
              dry_run: boolean }
  response: { defined_variable_names: string[], unused_variable_names: string[],
              applied: boolean, not_applied_reason: string | null,
              error_report_id: string | null }

POST /api/v1/alert-notifications/send-test-notification
  request:  { labels: { string: string } | null,         # null: alertname NotificationTest,
                                                          # severity warning
              dry_run: boolean }                          # answer the routing, send nothing
  response: { labels: { string: string },                 # the labels the test alert carries
              routed_receiver_names: string[],            # where the routing sends it; not
                                                          # proof of delivery
              resolves_at: string | null }                # null on a dry run
```

- Every update replaces the whole value; neither merges. The SHA-256 the caller read last
  is the guard against two people overwriting each other, so no revision column is
  needed.
- `secrets/update` validates the stored YAML with the new values, so a dotenv that leaves
  a reference undefined is refused like a YAML that names an undefined variable.
- `secrets/reveal` answers the dotenv's SHA-256 beside its text, so the dialog sends it
  back as `expected_alertmanager_dotenv_sha256` on save.

## Test notification (M1)

- It posts one alert to Alertmanager's `POST /api/v2/alerts` with
  the labels given, the annotation `summary: Test notification sent from the control
  plane by <account>`, and `endsAt` five minutes ahead. Receivers that send resolved
  notices (`send_resolved`, true by default for Teams) send a second message then. The
  routing answer comes from `amtool config routes test` on the final file, so a dry run
  sends nothing and still names the receivers. Labels let the operator test one route,
  for example `severity: critical`. The test alert is not an alert rule: it never appears
  on the Alerts page or in the alert history, which vmalert writes.
- Whether a receiver delivered the message is Alertmanager's counter
  `alertmanager_notifications_failed_total` by integration. It is already scraped, and
  `AlertDeliveryFailures` covers vmalert's side; a rule `AlertNotificationDeliveryFailures` on
  Alertmanager's counter is added, so a Teams webhook that refuses the message becomes an
  alert on the Alerts page with the integration named.
- A send is audited (`alert-notifications.send-test-notification`, with the labels); a
  dry run is not. It needs `settings:write`, since it sends messages outside the platform.
- On the page, "Send test notification" sits beside "Edit secrets". It is always drawn;
  it is disabled with an info icon when the running configuration has no receiver other
  than `blackhole` (`notification_configured` false) or the account lacks
  `settings:write`. It opens a small dialog with the labels (prefilled), the routed
  receivers from a dry run, and Send.

## Audit

| Action | Audit record |
|---|---|
| `alert-notifications.config.update` | the old and new SHA-256; the YAML holds no secret, so its diff is safe to keep in the record's context |
| `alert-notifications.secrets.reveal` | that a reveal happened, with the account and the control plane API key |
| `alert-notifications.secrets.update` | the names added, removed and changed; never a value |
| `alert-notifications.templates.update` | the old and new SHA-256 and the diff (templates hold no secret) |
| `alert-notifications.send-test-notification` | the labels and the routed receivers |

A dry run is not audited; it changes nothing.

## The `/notifications` page (H2)

- The page body is a YAML editor (`CodeEditor.vue`, `language="yaml"`) with the stored
  configuration, or the shipped default when none is stored, marked as such. Save and
  Validate (the dry run) sit below it. Refusals show amtool's reason under the editor,
  with the line when amtool names one.
- Beside the title: the applied state ("Applied", or "Not applied" with the reason and the
  error report link), and the buttons "Edit templates", "Edit secrets" and "Send test notification", upper
  right. The button is always
  drawn; without `settings:write` or `alert-notification-secrets:reveal` it is disabled
  with an info icon naming the permission that is missing.
- "Edit templates" opens a dialog with a code editor (`language="text"`; Go templates
  have no CodeMirror mode we hold) with Validate and Save, and a link to Alertmanager's
  template reference. It is drawn and disabled like "Edit secrets", for `settings:write`.
- "Edit secrets" opens a dialog with the dotenv in a code editor in dotenv mode (a small
  `StreamLanguage` mode on `@codemirror/language`, already a dependency; `CodeEditor.vue`
  gets the language `dotenv`). Opening the dialog calls `secrets/reveal`. The dialog
  lists, below the editor, the names the YAML references and whether each is defined.
- A link to the Alertmanager configuration reference for the pinned version.
- Loading is a spinner for each of the two reads; nothing shows a value before the
  control plane answers.

## Error classification

| Failure | Class | Operator message (sense) |
|---|---|---|
| YAML does not parse | expected | The line and the parser's reason; fix it and save again. |
| `amtool` refuses | expected | amtool's reason, secrets redacted; fix it and save again. |
| A reference is not defined | expected | Name it; add it under "Edit secrets" or remove the reference. |
| A `templates:` key in the configuration | expected | Templates are edited under "Edit templates"; remove the key. |
| Stored value changed meanwhile (409) | expected | Someone else saved; reload the page and apply your change again. |
| Alertmanager not reachable on read | expected | Applied state unknown; the alerting containers are not running, see the Status page. |
| Volume write fails, reload refused, `amtool` missing or times out | unexpected | A defect; an error report has been written, contact support with its id. |

No message names the shared volume, the reload endpoint or amtool's binary path.

## The cold reads

Each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `CREATE TABLE control_plane_secrets (secret_name, encrypted_value)` with its three rows | A store of encrypted secrets, one per name; asked where the key lives, who may read values, whether a write reaches Alertmanager, and why the dotenv is one row | Passes with gaps. The key is the existing config encryption key; reading is the reveal permission; the write path is in "Getting the configuration to Alertmanager". One row for the dotenv is the decision: it is edited as one text. |
| `control_plane_settings.alertmanager_config TEXT NULL` | An Alertmanager YAML from the UI; unsure what NULL means; **expected secrets in it** | Passes with gaps. NULL is the shipped default, stated in the get answer (`default_alertmanager_config`). The expectation of secrets is answered on the page beside the editor, not by a check: the configuration is visible to every reader, and secrets go under "Edit secrets". |
| `alert-notification-secrets:reveal` (privileged) | Read-only, shows the notification secrets in plain text; asked whether it is audited; "alert-notification" could mean the alerts or the channels | Passes with gaps. Each reveal is audited with the key; the key create dialog's description names the channels. |
| `control_plane_settings.alertmanager_templates TEXT NULL` | Operator-written Go templates for message text; NULL the built-in ones; asked whether it is validated, how it reaches Alertmanager, whether secrets may go in, and whether custom names override the defaults | Passes with gaps. Validated by amtool before storing; written beside the configuration and listed by the control plane; secrets are not filled in there and the editor says so; overriding a built-in name is allowed, as in Alertmanager. |
| `send-test-notification` with an empty request and `matched_receiver_names` | Sends a real test alert through the routing; asked who gets it, whether there is a dry run, whether the receivers mean delivered, whether a resolved message follows, whether it shows in the alert history | Passes with gaps. `labels` added to choose the route; `dry_run` added; `matched_receiver_names` renamed `routed_receiver_names` and described as not proof of delivery; delivery failures become the `AlertNotificationDeliveryFailures` alert; the resolved message and the absence from the alert history are in the route's description. |
| The four routes above, without `expected_*_sha256` and `dry_run` | Read correctly; asked whether a bad YAML is refused or stored, whether two writers overwrite each other, whether undefined references are checked, whether there is a dry run | Passes with gaps. Refused before storing (stated in the route description); `expected_*_sha256` added (409); undefined references refused; `dry_run` added as a flag on each update; `applied: false` gets `not_applied_reason`. |

## Tests

- The fill-in: quoting of values with YAML syntax characters, `$$`, undefined and unused
  names; a value never appears in any error text.
- `amtool` refusal surfaces its reason with secrets redacted; a missing `amtool` writes an
  error report.
- The 409 on a stale SHA-256; a dry run stores nothing and writes no audit record.
- Permissions: reveal and secrets/update refused without the privileged permission, for a
  browser session and for a key with `all-of-account`; `test_permissions.py` passes.
- The applied state from a mocked `/api/v2/status`, both ways, and the error report on a
  refused reload.
- The rename: migration test, `test_table_inventory.py`, no remaining
  `control_plane_config` outside migrations already written.
- Compose render test: Alertmanager reads the generated file, no `configs:` entry for it,
  runs as `1000:1000`, and starts after `directory-preparation` completes.
- Templates: a template that does not parse is refused with amtool's reason; a
  `templates:` key in the configuration is refused; the final configuration lists the
  templates file only when the column is not NULL.
- Test notification: a dry run posts nothing to Alertmanager and names the routed
  receivers; a send posts one alert with `endsAt` five minutes ahead; refused without
  `settings:write`.
- Several instances: an instance without the mount writes nothing and publishes; an
  instance with the mount re-reads PostgreSQL on the notice and skips its own echo.
- Frontend: each button's disabled state and info icon; the spinner before each answer.

## Documentation

- `docs/architecture/metrics-and-observability.md`: Alertmanager's configuration source.
- `docs/architecture/data-architecture.md`: the two rows and the derived file.
- An operator guide under `planes/control/backend/docs_content/`: send alerts to a Teams
  channel, with a complete example (a Teams Workflows webhook, `msteamsv2_configs`, a
  `${TEAMS_WEBHOOK_URL}` reference), and email.
- `planes/control/backend/control_plane/alertmanager_default.yaml`: its comment states it is the shipped default.

## Implementation order

1. The rename `control_plane_config` to `control_plane_secrets` (its own change).
2. The two columns, the dotenv row, the fill-in, the validation and the config, templates
   and secrets routes, with `amtool` in the backend image.
3. The shared volume, the owner service, the write and reload, the notice on the bus,
   and the applied state.
4. The test notification and the `AlertNotificationDeliveryFailures` rule.
5. The `/notifications` page and the dotenv editor mode.
6. The operator guide.
