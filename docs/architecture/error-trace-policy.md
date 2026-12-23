# Error trace policy

Which traces a failed request to the control plane leaves: an error report, an audit
event, a log line, a count in the refused-request series. The answer to the caller never depends on it: every failure still
carries its reason and next step, and the id of an error report when one was written.

The rule behind the defaults is the support email (CLAUDE.md, "Think from the support
email"): a customer writes "I get an error", support asks for the error report, and the
report must exist. The policy decides where that holds by default and lets an
administrator refine it, with the cost of every refinement said where it is made.

## Rules

The policy is an ordered list of rules. A failed request is matched against the rules
in order, and the first rule that matches decides its traces.

| Field | Matches | Values |
|---|---|---|
| `caller` | who sent the request | `ui` (a signed-in browser session), `api` (a control plane API key on `/api/`), `mcp` (a control plane API key on `/mcp` or `/mcp/flat`), `*` |
| `authentication` | whether the request was authenticated | `authenticated`, `unauthenticated` (no credential), `rejected` (a credential that does not verify: unknown, expired, revoked, a key presented from an address outside its limit, or one not checked because its address presented too many wrong keys), `*` |
| `status` | the answer's HTTP status | an exact code (`403`), a comma-separated list of codes (`401,403`), a class (`4xx`, `5xx`), `*` |
| `path` | the request path; for an MCP tool call the called route's path | a glob in which `*` stands for any characters and `?` for one (`/api/v1/inference-nodes/*`), `*` |

| Action | Values |
|---|---|
| `error_report` | on, off |
| `audit` | on, off |
| `log_level` | off, info, warning, error |
| `metric` | on, off: count the request in `onprem_ai_control_plane_requests_refused_total` |

`caller` follows how the request authenticated: a browser session is `ui`, a control
plane API key is `api`, or `mcp` on `/mcp` and for every route call an MCP tool call
makes. An unauthenticated or rejected request has no caller other than its path, so its
`caller` is the one its path belongs to (`/mcp` paths are `mcp`, `/api/` paths are
`api`, everything else `ui`).

`authentication` is decided where the request is authenticated (`control_plane/auth.py`
marks the request): `unauthenticated` when it carried no credential, `rejected` when it
carried one that does not verify (an unknown, expired or revoked control plane API key,
one presented from an address outside its limit, an `Authorization` header that is not a bearer credential, a browser session whose user
may no longer act, a refused sign-in or recovery link). The MCP endpoint verifies the
key of every request itself, before its protocol layer answers anything, and marks the
request the same way. A request that failed before anything authenticated it (a path no
route serves, the MCP endpoint's trailing-slash 404) is identified the same way when it
fails.

## Defaults

The control plane ships these rules, last in the list, so an administrator's rules above
them refine them:

| caller | authentication | status | path | error_report | audit | log_level | metric |
|---|---|---|---|---|---|---|---|
| `*` | `unauthenticated` | `*` | `*` | off | on | info | on |
| `*` | `rejected` | `*` | `*` | off | on | warning | on |
| `mcp` | `authenticated` | `4xx` | `*` | off | on | info | on |
| `*` | `authenticated` | `*` | `*` | on | on | warning | on |

- The UI is deterministic: a failure it meets is a defect of ours that the operator will
  meet again, so it always leaves a report.
- An API client is deterministic too, and its failure is what a customer emails about.
- An agent through MCP guesses: a wrong argument is its normal working loop, answered
  with the reason and the operation's schema, and a report per guess would bury the real
  ones. A 5xx through MCP is our defect and is reported.
- An unauthenticated or rejected request writes no report by default: anyone who can
  reach the control plane can send one, so it would let a stranger fill the report list.
  Its trace is the audit event.

## Warnings

Nothing in the policy is fixed: an administrator may write any rule. A rule that gives up
something the defaults protect is saved, and the control plane answers with a warning that
names the cost; the Configuration page shows the warning beside the rule, permanently,
not only when it is saved:

- error reports on for `unauthenticated` or `rejected`: "This rule writes an error report
  for requests from anyone who can reach the control plane. Anyone on the network can
  then create error reports."
- error reports off for an authenticated `5xx`: "This rule writes no error report when
  the control plane fails. A customer who meets the failure has no report to send to
  support."
- error reports off for `ui`: "The control plane's own pages only send what they were
  built to send. A failure there is a defect the operator will meet again; without a
  report, support cannot see it."
- audit off for `rejected`: "Attempts with a revoked or unknown credential leave no
  trace."

A rule that cannot match anything is refused, because it is a mistake, not a policy: a
status or glob that does not parse (a glob is `*` or starts with `/`; brackets are
refused rather than read as a character class), a status that names no failure (below
400), or a rule that an earlier rule already covers completely (unreachable: its caller,
authentication and failure statuses are within the earlier rule's, and the earlier path
is `*`, the same pattern, or a `prefix*` the later path's fixed beginning starts with).
The refusal is a 422 whose `detail` names each problem with its rule's index and field.

The warnings are decided from the rule alone, whatever comes before it: error reports on
while `authentication` is `unauthenticated`, `rejected` or `*`; error reports off while
the rule reaches an authenticated 5xx; error reports off while `caller` is `ui` or `*`
and the rule reaches authenticated requests; audit off while `authentication` is
`rejected` or `*`. The shipped defaults carry none.

Every change to the policy is an audit event (`settings.error-trace-policy.update`) with
the rules before and after (`rules_before`, `rules_after`).

## Where each failure meets the policy

Every failure path goes through one function, `trace_failed_request`
(`control_plane/error_reports/request_traces.py`), which asks the pure decision
`decide_error_traces` (`control_plane/error_trace_policy.py`) and carries it out:

- a route's own refusal (400, 401, 403, 404, 422, every 409 including an
  `ExpectedWaitRefusal`) and FastAPI's 422 keep their body and gain `error_report_id`
  when a report was written; the report's code is `operator-command-refused` for a 409
  and `request-refused-<status>` for any other;
- the router's 404 and 405, under `/api/` or anywhere else, keep their status; under
  `/api/` the body is the `ErrorReportResponse`, whose sentence promises a report only
  when one was written;
- a 5xx answers with the `ErrorReportResponse`, without `error_report_id` when the policy
  wrote no report;
- the MCP endpoint's 401 (no key, or a key that does not verify) and its trailing-slash
  404 are held, traced and sent with `error_report_id` added when a report was
  written; a tool call's route call is traced
  where it runs, as the `mcp` caller's, and the tool result carries the report's id;
- an authentication refusal is the route's 401 or 403 like any other; a refused sign-in
  writes its own `auth.login-failed` record, and the policy writes no second one.

The audit event of a failed request is `request.refused` (outcome `refused`, or `failed`
for a 5xx), with the caller, the authentication, the status, the path and the reason as
its parameters and the source address as its client address (for an MCP tool call, the
agent's own request's); never a credential. An audited command's own attempt (a route
declaring `audited(...)`) is recorded under the command's action instead, as before,
except for the route guard's 401, 403 and 404, which are `request.refused`.

The log line names the method, path, status, caller, authentication, source address,
the deciding rule's position, the reason and the report's id.

## The refused-request series

`onprem_ai_control_plane_requests_refused_total` is a counter per control-plane backend instance
(`control_plane/refused_request_series.py`), labelled `caller`, `authentication`,
`status_class` (`4xx`, `5xx`), `route` (the matched route's template, `unrouted` for a
request no route serves, the MCP endpoint's own path for its refusals; never the raw
path) and `cp_backend_instance_id`. It is held in memory and pushed, cumulative, with the
inference node liveness series once a minute to VictoriaMetrics' import endpoint; the
alert rules in `planes/control/alert-rules/control-plane-requests.yaml` read it with
`increase()` summed over the instances.

The alerts separate the callers whose failures mean different things: a deterministic
client (the UI, an API key) from an agent that guesses (MCP), and an authenticated caller
from an anonymous one and from a rejected credential. Each rule's file comment says why
its threshold does not fire in normal use.

| Alert | Fires on | For | Severity |
|---|---|---|---|
| `ControlPlaneRequestsRefusedForApiKey` | `api`, authenticated, 4xx: 5 or more in 15 minutes on one route | 5m | warning |
| `ControlPlaneRequestsFailing` | `ui` or `api`, authenticated, any 5xx in 10 minutes | 1m | warning |
| `ControlPlaneRequestsFailingSustained` | the same, held | 30m | critical |
| `ControlPlaneRequestsRefusedForAgent` | `mcp`, authenticated, 4xx: 30 or more in 15 minutes on one route | 5m | info |
| `ControlPlaneRequestsRefusedForAgentSustained` | `mcp`, authenticated, 4xx: 100 or more in 15 minutes on one route (an agent caught in a loop) | 15m | warning |
| `ControlPlaneRequestsFailingForAgent` | `mcp`, authenticated, any 5xx in 10 minutes | 1m | warning |
| `ControlPlaneRequestsAnonymous` | unauthenticated: 50 or more in 15 minutes | 5m | info |
| `ControlPlaneRequestsAnonymousHigh` | unauthenticated: 500 or more in 15 minutes | 5m | warning |
| `ControlPlaneRequestsRejectedCredentials` | rejected credential: 10 or more in 15 minutes (a client still using a revoked key, or guessing) | 5m | warning |
| `ControlPlaneRequestsRejectedCredentialsHigh` | rejected credential: 200 or more in 15 minutes | 5m | critical |

Each alert names the route or caller and the next step in operator words: check the
client that uses the API key, open Error reports, or look up the source address in the
audit log.

## Where it lives

The rules are records in PostgreSQL (`error_trace_rules`, migration
`0080_error_trace_rules`: the position, unique, and each field as a typed column with a
check constraint), read by every control-plane backend instance and cached in memory
(`control_plane/error_trace_policy_store.py`): a failed request reads them again once
the copy is older than 5 seconds, so a change reaches every instance within seconds. An
instance that cannot read them decides with the rules it last read (or the shipped
defaults alone) and logs why. At most 100 rules are stored. The shipped defaults are
code, applied after the stored rules; they are not rows, so a release can improve them.

The API reads and replaces the list (`POST /api/v1/settings/error-trace-policy/get` for
any signed-in user, `.../update` for an administrator), answering the whole ordered list
-- stored rules, then the shipped defaults, each with `position`, `source` (`stored` or
`shipped_default`) and its warnings; the MCP endpoint exposes the same operations
(`settings_read` / `settings_change`, operations `error_trace_policy_get` and
`error_trace_policy_update`). The Configuration page (Diagnostics tab, "Error trace
policy") shows the list with each rule's warnings beside it and edits the stored rules
in a dialog. The operator guide is `docs/guides/errors-and-debugging/error-trace-policy.md`, served in
the control plane's documentation.

## Coalescing

The policy decides whether a report is written; it does not replace coalescing. Identical
failures still merge into one report with a count, so a policy that writes reports for a
noisy source writes one report that counts, not thousands.

A repeat joins the report while it comes within a window of the report's last occurrence:
sixty seconds for a failure, an hour for a refused request or command
(`request-refused-*`, `operator-command-refused`). A client that sends the same refused
request again, a script polling a removed replica once a minute, repeats one situation;
with sixty seconds every poll landed just outside the window and wrote a report of its own.
Two separate failures of ours a minute apart stay two reports.

## The API gateway

The policy covers requests to the control plane. The API gateway, which serves the
inference API on its own origin, follows a fixed rule of its own: a refusal below 500
writes no error report. A wrong model name, a path the gateway has no route for, a
missing or invalid API gateway key, a malformed or too large request, and a container
port a replica does not answer requests on are the client's to correct, and the answer
says what to change (a 404 says that the API gateway has no such route, and that the
answer comes from the gateway, not from an inference engine). A failure no client caused
(an engine or a node that fails, a defect in the gateway) writes one error report, and
the answer carries its id. The gateway counts every refusal by its reason
(`onprem_ai_api_gateway_rejections_total`), so a client that keeps sending a wrong name is visible
without a report per request.

