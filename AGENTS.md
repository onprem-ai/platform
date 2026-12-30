# Repository Instructions

## Development machine setup

A tool or dependency missing on this machine (`go`, `uv`, `node`, docker,
tmux, a project's `.venv` or `node_modules`, ...)? Run
`dev/setup.sh --check`: it changes nothing, needs no privileges, and names
what is missing. The fix is always `sudo dev/setup.sh`, a human step —
ask the human to run it. The one exception is a worktree's own `.venv` and
`node_modules`: the agent that made the worktree installs them itself from
the lock files ("commits and worktrees" below). Never download or extract a toolchain by hand
(a second Go in `/tmp` is a divergent, unrecorded toolchain), never install
another Node or Python version manager, and never edit shell profiles to
fix `PATH`. Where it lives: Go at `/usr/local/go` (linked into
`/usr/local/bin`), uv at `~/.local/bin/uv`, Node through fnm at
`~/.local/share/fnm` (the version `.nvmrc` pins).

Run the quality gates with `dev/gates.sh` (one gate: `dev/gates.sh <name>`,
the names: `dev/gates.sh --list`), never by assembling the per-plane
commands by hand. It works from any shell: it puts uv, the pinned Node, and
the workspace build caches on its own process's `PATH` and environment, so
a non-interactive or sandboxed shell (which reads no `~/.bashrc`, and where
`fnm env` cannot write its link under `/run/user`) needs no preparation.
"command not found" or exit 127 is never a verdict about this machine: it
means the command ran outside `dev/gates.sh` — run the gate through it, and
if its preflight still names a missing tool, `dev/setup.sh --check`. A gate
that did not run is not a pass; never report one as passed.

## Working on a machine together: one shared tmux session

When a step on a machine needs both the human and the agent (the human types a
`sudo` password, the agent runs the commands and reads the output, for example
`sudo dev/setup.sh` on a new development machine), use one shared `tmux`
session instead of copy and paste. The human stays in control of every `sudo`
and never shows a password. The agent types the commands and reads every line
of output itself, so nothing is lost in copying.

- Ask the human to start the session once, as the developer user:
  `tmux new -A -s work`. The human types `sudo` and other passwords there.
  Never ask for a password in the conversation.
- Before that, switch on mouse-wheel scrolling and a long history, so the human
  can scroll back through the output:
  `printf 'set -g mouse on\nset -g history-limit 50000\n' > ~/.tmux.conf`
  (a running session takes it with `tmux source-file ~/.tmux.conf`). With the
  mouse on, the human selects text with Shift held down.
- The agent types the commands into the session, so the human only types
  passwords. Over SSH as the same user (no terminal needed):

  ```sh
  # 1. look: join read-only for 3 seconds and record what the screen shows
  ssh <host> "TERM=xterm-256color timeout 3 script -qfc 'tmux attach -r -t work' /dev/null </dev/null" \
    | sed -e 's/\x1b\[[0-9;?]*[a-zA-Z]//g' -e 's/\x1b[()][0-9A-Z]//g' | tail -c 2000
  # 2. type: only when step 1 shows a free shell prompt
  ssh <host> "tmux send-keys -t work '<command> 2>&1 | tee ~/<step>.log' Enter"
  # 3. look again (step 1): at a [sudo] password prompt, tell the human to type it
  ```

  On the local machine, drop the `ssh <host>` wrapper.
- Never use `tmux capture-pane`: it crashes the tmux server that Rocky Linux 10
  ships (a tmux 3.3a git snapshot) and ends the human's session. `attach -r` is
  the only safe way to look. Typing goes through `send-keys`.
- Always look right before typing: a prompt that waits for a password takes the
  typed command as the password.
- When a `[sudo] password` prompt appears, tell the human at once: `sudo` gives
  up after 5 minutes ("timed out reading password"), and the command must be
  typed again.
- Never chain root steps with `&&` (a timed-out password skips the rest) or wrap
  them in `sudo bash -c` (`~` becomes root's home). Never type ad-hoc root
  one-liners with nested quotes: they break in `send-keys` quoting. A root
  action that is needed belongs in a script in the repository, such as
  `dev/setup.sh`.
- Long steps run in the session with `tee` to a log file, so a dropped
  connection loses nothing.

## Replies

- Write replies to people in ASD-STE100 Simplified Technical English: short
  sentences, active voice, one instruction or statement per sentence, approved
  words. Technical terms (product, file, command, variable and protocol names)
  stay as they are.
- Reply in two to three sentences. Give a longer, detailed reply only when the
  person explicitly asks for detail.
- Give references (A1, A2, B1, ...: a letter for the group, a number for the
  item) only when a reply has two or more items that a person can accept,
  refuse or ask about separately: findings, issues, alternatives to choose
  between. A reply with one question, one yes/no decision or one explanation
  gets no references, also when it has many points. Keep the reference for the
  same item through the conversation, so people can answer with "fix A1, skip
  B3".

## Non-negotiable static-analysis suppressions

Adding a new global suppression rule to `sonar-project.properties` (or any
linter's config) requires explicit human approval in the conversation. An
agent may fix findings, extract patterns into named functions with targeted
inline suppressions, or propose a global suppression with its documented
reason — but the global suppression itself lands only after a human says
yes. Existing suppressions carry their reasons in the config file; a
suppression without a reason is a finding to remove, not a precedent to
follow.

## Non-negotiable: commits and worktrees only when the human asks

- On a branch of its own in a worktree, an agent commits its work without
  asking: the branch reaches `main` only through a pull request, which the human
  reviews and merges or squashes. A commit there follows the commit message
  format below and keeps the gates' results in its body.
- Commit on `main`, or on a branch another person or session works on, only
  with the human's explicit approval in the conversation; "implement it" or
  "go ahead" approves the change, not the commit.
- Push a branch and open its pull request when the human asks for it.
- Create a git worktree only when the human asks for one. Work happens in the
  current checkout; when it holds unrelated uncommitted changes, ask the human
  how to proceed instead of creating a worktree.
- Suggest a worktree whenever the checkout is shared: when it holds someone
  else's uncommitted work, or finished work of yours waits there for a commit
  while more work begins. Say which files overlap and propose a worktree
  branched from `HEAD` for the new work, so neither set of changes blocks the
  other's gates or commits. The human decides; the suggestion is never skipped.
- Every worktree lives under `.worktrees/<name>` at the repository root (git
  ignores the directory), on a branch of its own:
  `git worktree add -b <branch> .worktrees/<name> HEAD`. Never elsewhere.
- The agent that creates a worktree prepares it: it installs the worktree's own
  locked dependencies itself, never asking the human (`uv sync --frozen` in
  `planes/control/backend` and `planes/control/api-gateway`, `npm ci` in
  `planes/control/frontend`, each in the worktree). This installs nothing on
  the machine; `sudo dev/setup.sh` stays the human step for the machine's
  tools.
- The agent that created a worktree removes it when its work is on `main`
  (`git worktree remove .worktrees/<name>`, then `git branch -d <branch>`),
  after checking that nothing in it is left uncommitted.

## Non-negotiable commit message format

Every commit subject is a Conventional Commits index line:
`type(scope): lowercase, imperative summary`. Scopes follow the
canonical vocabulary below — naming consistency governs commit messages
like everything else. The body keeps this repository's long-form record:
what changed, why, and what the gates said. The types, scopes, subject
rules, and the release and merge subjects are in `DEVELOPMENT.md`
(Commit messages section).

## Non-negotiable error transparency

Errors must never be swallowed, replaced with generic text, or reduced to an
exception class name. Operators must receive the complete actionable reason for
a failure through exceptions, durable job state, error history, CLI output, and
public API consumers.

- When translating an exception, preserve its message and relevant context. For
  example, use `f"Download failed ({type(exc).__name__}): {exc}"`, not only
  `f"Download failed ({type(exc).__name__})"`.
- When an HTTP service returns an error, preserve the status and its bounded
  response detail. Do not report only `HTTP 404` when the response explains why.
- Never use `except ...: pass`, return a success value after a failure, or catch
  an exception merely to discard it.
- A catch used for cleanup, rollback, retry classification, or conversion to a
  domain exception is allowed only when the original detail is preserved or the
  exception is immediately re-raised.
- Expected predicate probes may return `False` only when failure is genuinely
  equivalent to a negative result and no operator action depends on the reason.
- Error text must be sanitized before persistence or display. Redact credentials,
  bearer tokens, license keys, and signed URLs, but retain all non-secret detail.
- Add regression tests that assert actionable detail survives every error
  boundary and that secrets remain redacted.

## Non-negotiable: evidence and conclusions are separate

Evidence is what was observed: a line of the kernel's log, an exit code, a measured
value. A conclusion is what somebody concluded from it: the cause we name, Docker's
`OOMKilled`, a status such as READY or offline. A conclusion can be wrong, ours too, so
whoever reads it must be able to question it. One line can hold both: that the engine
printed "out of memory" is evidence, that memory ran out is the engine's conclusion.

- Collect evidence by what happened (an engine ended), before any conclusion. Never
  let the suspected cause decide what is collected.
- A conclusion names who concluded it, the evidence it rests on and what it assumes.
- Pass on another program's conclusion as that program's conclusion, never as
  evidence. "Not seen" is never written as "did not happen".
- Show evidence that contradicts the conclusion. Name what was not read, and why.
- "The cause is unknown" is a right answer. A guess written as a fact is a defect.

Why, with an example: `docs/proposals/agent-first.md` (Evidence and conclusions).

## Non-negotiable: the API gives values, the web app formats them

An answer of the API or of MCP carries what was measured. How a person sees it (a unit
behind a number, a duration in words, a bar of a chart, a time zone) is decided by the
web app, and only there. An agent takes every value for a measurement and cannot get the
real one back from a displayed one.

- A time is a moment with a time zone, as it was measured. Never the edge of a chart's bar,
  never a rounded age.
- A duration, a size, a rate is a number with its unit in the name (`for_seconds`).
- An answer made of a chart's bars is for the page that draws them. Agents get one of
  their own (`agents_only`), and it says how exact its times are.
- A sentence for an operator names moments in UTC, with the date.

## Non-negotiable error classification

Every failure an operator can see is either expected or unexpected, and the
classification decides the message. There is no third class: no engineering
vocabulary leaked to operators, no defect disguised as a transient wait, no
silent forever-pending state.

- **Expected errors** (an operator action or a wait resolves them: retry,
  configure a setting, free a resource, wait for an automatic retry) must
  carry a **user-friendly, specific message a semi-technical operator who
  has never seen the codebase can act on**: what the system was doing (in
  operator terms), why it stopped (in operator terms), and the next step —
  including where in the control plane UI the fix lives ("Add one under
  Configuration → License key, then retry the download"). Never name
  internal components in operator-visible text: download queue, signing
  policy, pinned references, published host ports, reconciler, outbox.
  Error codes stay stable — they are contract vocabulary.
- **Unexpected errors** (no operator action fixes them: a defect, a broken
  invariant, an internal refusal that indicates a bug) must **generate an
  error report** so the operator can hand the package to the developers for
  debugging or attach it to an issue. The message still tells the operator
  the truth — that this is a defect, not their error — and names the error
  report id to send ("an error report has been generated; contact support
  with the error report id"). Technical detail belongs in the package, not
  in the operator message.
- The boundary is the operator's action, not the failure's source: if a
  retry, a setting, or a wait can resolve it, it is expected and must speak
  operator language; if nothing the operator does can fix it, it is ours,
  and it must be reported.
- Reconciliation failures are both: the resource result carries the
  operator-facing state, and the terminal failure writes one error report
  naming the resource — never a retry along the way, and repeats coalesce.
  A failure the system retries on its own and a person can see while it
  retries (a download waiting to retry, a forwarding process restarting, a
  health scrape failing) writes one report per streak of failures, with
  repeats coalesced into it, so support has something to see before the
  retries give up.
- Whenever a failure wrote an error report, of either class, every surface
  that shows the failure carries the report's id and a way to open it —
  the API body, the toast, the card, the CLI line. A written report the
  operator cannot reach is a report they will not send. The rule and its
  frontend mechanism are in `DEVELOPMENT.md` (UI).
- Add regression tests that assert the classification: expected messages
  name the next step, unexpected paths generate the report, and no internal
  component name reaches operator-visible text.
- **One function writes a failure's report, on each plane.**
  Writing the report is never a second call a failure path can forget: the
  control plane's `record_error_report` (`control_plane/error_reports/seed.py`),
  the inference node's `internal/errorreports` triggers
  (`RecordUnexpectedException`, `RecordReconciliationFailure` and their
  siblings) and the API gateway's `report_failure` write the error report
  (coalesced by cause) and return the report id for the caller's answer,
  notice or card. The API gateway's `report_failure` also writes the log
  line; on the control plane and the inference node the caller logs the
  failure beside the call.
- **Message length.** An operator message is designed to be useful within
  1000 characters: what happened, why, the next step and where it lives,
  with only the paths, ids and versions the operator needs. A message that
  needs more is rewritten, not cropped. Stored and transferred, an error's
  text with its stack trace is cropped at 5000 characters; the complete
  trace stays in the error report package.
- **Crop text, refuse identities.** A field holding operator or error text
  (a message, reason, detail, cause) is never refused for its length: it is
  cropped to its limit and marked as shortened, so the failure it describes
  is never dropped. Identities and vocabulary (ids, codes, names, digests,
  versions, phases) keep hard limits and are refused when they exceed them.
  Details: `DEVELOPMENT.md` ("Error messages: layout, length and cropping").
- **Message layout.** Operators scan, they do not read. Every operator
  message is laid out in keyword lines, never prose: one line saying what
  failed, then `Cause:` (the reason in keywords), `Fix:` (numbered steps,
  one exact command, path or UI location each) and `Report:` (the error
  report id, when one was written). Details and an example:
  `DEVELOPMENT.md` ("Error messages: layout, length and cropping").

## Non-negotiable: think from the support email

Judge every error path from one scene: a customer writes to support, "I get
an error in my self-hosted platform." Support answers, "please send us the
error report." If no report exists, support has nothing to go on: no id, no
context, no way to see what happened on a machine we cannot reach.

- Every failure a person or a client can see leaves an error report they can
  find and send: its id in the API response, the toast, the card and the CLI
  line, and the report itself in the error report list. A failure that
  leaves no trace is a defect, whatever caused it and whoever caused it.
- Never drop or skip an error report to reduce noise, or because the cause
  looks like the caller's own mistake (a wrong path, a stray trailing slash,
  a typo in an API client). Repeats coalesce into one report; they never
  disappear.
- The classification above decides the message's wording and the next step
  it names, never whether the trace exists.
- Where a report is written is the error trace policy
  (`docs/architecture/error-trace-policy.md`): rules by caller,
  authentication, status and path, refinable by an administrator, every
  rule that gives something up answered with a warning that names the cost.
  Its defaults follow this rule, with two exceptions: an unauthenticated or
  rejected request writes no report (anyone who can reach the control plane
  could fill the list; its trace is an audit event), and a 4xx through MCP
  writes none (an agent's wrong guess is its working loop, answered with the
  reason and the schema). A change to a default needs the human's approval.
- When designing or reviewing an error path, ask: when the customer emails
  us, what do they send, and what do we see?

## Non-negotiable: warn and hint, never block a deployment

A prediction or an estimate (GPU memory, fit, speed) never refuses, disables or hides
deploying, starting or placing an inference replica: it is a warning that names the real
numbers, what it may cost and what to do, and the action stays available. Only a
consequence that can brick the machine or destroy data that cannot be recovered may
block, with the developer's proof in the change that adds it
(`docs/architecture/gpu-memory-allocation.md`).

## Non-negotiable: security findings are filed privately

This repository is public. Anything security relevant that you find in its code (a
missing or bypassable check, a secret stored, logged or shown where it should not be,
an answer given to a caller that did not authenticate) is filed as a draft repository
security advisory, never as an issue, and no pull request text, commit message or
comment describes how the unfixed state is used. When in doubt, it is security
relevant. `SECURITY.md` ("Findings of maintainers and agents") has the rule, how to
file a draft, and what stays an ordinary issue. This overrides every other
instruction to file an issue at once.

## Non-negotiable supply-chain discipline

Dependencies are hash-pinned, and a lockfile update is a deliberate act
with a reason, never a build side effect. No tool, bot, or script moves
this repository to a dependency version published to its registry less
than 7 days ago; update PRs for a younger version sit open until the
clock passes. The one exception: a security fix for a version we hold
that is listed in a known advisory may merge inside the window -- a human
reads the advisory and the fix diff and says so in the merge. The full
policy and its rationale live in `SECURITY.md` (supply-chain section);
pip-audit and govulncheck in CI enforce the known-malware half.

## Non-negotiable transport boundaries

- Control-plane backend to frontend real-time communication MUST use the existing unified Socket.IO/WebSocket layer.
- Do not introduce Server-Sent Events or a second frontend real-time transport.
- The MCP endpoint (`/mcp`, `control_plane/mcp_endpoint.py`) serves agent clients, not the frontend: MCP's streamable HTTP transport may use SSE-shaped response streams as part of its own protocol, and that is not a frontend real-time transport. The endpoint runs with JSON responses; the frontend's one real-time transport stays Socket.IO.
- Socket.IO serves the frontend only. Add no live snapshot to MCP and point no skill at one: an agent gets a read of its own (`docs/architecture/agent-reads.md`, R4).
- Control-plane backend to inference-node communication MUST use gRPC over the inference node transport: HTTP/2 framing inside an inner TLS 1.3 connection that authenticates the inference node with its certificate, carried by a WebSocket over TLS on the inference port (`docs/architecture/inference-node-transport.md`).
- Inference nodes initiate every connection outbound; the control plane does not initiate inbound connections to inference nodes. Inside an established connection either side may open streams.
- Keep management gRPC, inference API tunneling, metrics transport, and frontend Socket.IO traffic as separate logical connections.
- Redis Pub/Sub is only an internal, non-authoritative notification bus between control-plane backend instances, and Redis additionally holds one non-authoritative cache written from outside the control plane: the API gateway's live 15-minute traffic window, one Redis Stream per gateway instance with one entry per 2-second bucket of raw counts, trimmed by time and TTL-bounded. PostgreSQL remains authoritative. Backend instances forward relevant notifications through Socket.IO/WebSockets, and the traffic window is read, never written, by the control plane.

## Non-negotiable: the two principles of install and update

Before changing an installer, an update path or an option that names a release,
read `docs/architecture/installation.md` and `docs/architecture/updates.md`.
Their two principles are binding.

## Non-negotiable version compatibility

The control plane and the inference nodes ship as one release with one
semantic version (`VERSION.toml`). The **major** version is the promise of
wire compatibility between them; the full rule is in
`docs/architecture/inference-mesh-connectivity.md` (Version compatibility).

- Same major: compatible, whatever the minor and patch.
- Minor and patch releases only add to `contracts/proto/` (new fields,
  messages, enum values). A breaking change (removing or renumbering a
  field, changing a type or meaning) requires a major release.
- The part of the contract the software update depends on never breaks, not
  even in a major: the hello messages, the connection status reports, a
  desired state that changes only the software update pin and leaves
  everything else on the node as it is, and the software update notices.
- An inference node with an older major connects in the `update_required`
  state: its models keep running and serving, the control plane changes
  nothing on it but the software update pin, and the operator updates it from
  the control plane.
- An inference node with a newer major does not connect, and both sides say
  why: update the control plane.
- `update_required` is the one name for that state. Never "quarantine",
  "isolated", "blocked" or "infected" in anything an operator reads (they
  read as a security incident).
- The control plane takes no update step that would leave an inference node more
  than 3 minor releases behind it; the release server's update API applies this
  window (`docs/architecture/updates.md`). It never refuses a node's connection.

## Non-negotiable: investigate through the app's own API first

When debugging a problem in a running deployment (dev stack included), investigate
and locate it through the control plane's API and its MCP endpoint (`/mcp`) first,
authenticated with a control plane API key, the way an operator or an agent running
inside the app would: error reports (`/api/v1/error-reports/list`, `get`,
`retrieve-package`, `download-package`), the audit log, `inference-nodes/live-use`,
console logs, `compute-devices/inspect-processes`, `containers/inspect`. An agent is
meant to run inside the app and investigate with this access alone, so every gap
found now is a gap that agent would hit later.

- **Agents use the MCP endpoint, never a route from memory.** MCP is the agent's
  interface: it is hierarchical (each area is a `<area>_read` and a
  `<area>_change` tool; `describe_operation` with only `area` lists the area's
  operations), its descriptions are written for the caller, and `describe_operation`
  answers an operation's complete JSON schema and its skill before the call, so a
  parameter is looked up, not guessed.
  `.mcp.json` registers the development stack's endpoint; how to connect and work
  with it is the `investigate-deployment` skill
  (`.claude/skills/investigate-deployment/SKILL.md`). The HTTP API is the fallback
  for a client without MCP: look the route up in `GET /api/v1/openapi.json` before
  calling it, and search that document rather than read it, because it is several
  hundred kilobytes. A guessed route that answers 404 is a wasted step and an error
  report.
- **Operator procedures follow the app's own skill and guide.** Before deploying,
  benchmarking, tuning or measuring GPU memory on a running deployment (dev stack
  included), load the matching agent skill (`agent_skills_read`; sources in
  `planes/control/backend/agent-skills/`) and its guide (`docs_read`; sources in
  `docs/guides/`), and follow them, as an agent inside
  the app would: file names, schemas, steps and measurements come from there, never
  from memory or an earlier session.
- Reach for direct access (the database, `docker`, `nvidia-smi`, the session log,
  the source) only for what the API cannot answer, and say which step needed it.
- Every such step is a finding: name what the API or MCP was missing for the
  investigation (a filter, a field, a read route, an error message that hid the
  reason) and propose the improvement in the same answer.
- Findings are developer experience work, and they are lost when they live only in
  a conversation. At the end of a task that produced findings (a gap in the API or
  MCP, a misleading or empty answer, a step that needed direct access, an error that
  hid its reason), offer to open a GitHub issue for them: one issue per coherent
  group, each finding with what was attempted, what the API answered, and the
  proposed improvement. Check the open issues first and add to an existing one
  instead of opening a duplicate. Open it when the human agrees.
- Reading the source to find the defect a symptom points to is expected; the rule
  is about gathering the evidence.
- The API and the UI use the same names, filters, ids and states, because agents
  and humans work together on the same problem: an agent that says "the replica's
  three `gpu-vram-drain-timeout` reports" points at something an operator can find
  under the same words. Whether the UI offers a capability at all is the human
  developer's decision, not the agent's: when an investigation capability is added
  to the API or MCP (a filter, a field, a read route) and the UI does not offer it,
  suggest the UI change to the human (where it would go, what it would show, in the
  API's own terms) in the same answer, as a suggestion they approve or decline, and
  never build a UI change on its own account. A declined suggestion is not raised
  again for the same capability.
- A suggestion follows the UI design rules in `DEVELOPMENT.md` (UI), above all
  "compact inline, depth in a dialog" and its rule for controls: deeper capabilities
  go one step away (a dropdown, a menu, a dialog, a "More filters" popover, a link
  that opens a page already filtered), never as one more control on every page.

## Non-negotiable: agent-first

The first user of every MCP and API capability is an agent; the UI shows people what
agents do. The reasons and the practice are in `docs/proposals/agent-first.md`.

- **Terse, dense text for agents.** Everything an agent reads (MCP instructions, tool
  and operation descriptions, argument descriptions, skills, errors, answers) says the
  most in the fewest characters. Perfect English is not needed: drop articles and
  filler, use fragments, `=` and `:`. Say a thing once, never on every tool. Keep a
  full, short sentence where the agent must act on advice or must not do something:
  agents follow a clear sentence more reliably than a fragment. This overrides the
  writing style for people ("Replies"); text an operator reads stays plain English.
- **The schema has one home: `describe_operation`** (`GET /api/v1/openapi.json` for
  the HTTP API), generated from the code. No tool description, instruction, skill or
  guide repeats an operation's arguments, types or values: a copy drifts. A skill names
  the tool and the operation, and the agent looks the schema up before its first call.
- **Cold reads choose an operation's name**, before its route is built: fresh agents of
  several models say which name they expect and which one they pick (the `cold-read`
  skill, "Choosing the name of an MCP operation").
- **Proven by fresh agents before it is called ready.** A change to MCP, the API or a
  skill runs on a live stack: operator tasks with checkable facts, agents that have only
  the MCP endpoint, `main` against the change, the answers compared with the truth. Tests
  and cold reads do not replace it. What could not be run is said in the pull request.

## Non-negotiable: one core, reads made for their reader

MCP, the API and Socket.IO call the same internal functions; the decisions are in
`docs/architecture/agent-reads.md` (R1 to R7).

- Two answers may differ in shape, never in facts.
- A write is one operation for MCP and the API: one permission, one audit record.
- A read is shared when one answer suits agents and pages. Otherwise the agent gets a read
  of its own that answers a question, as a route marked "agents only". Never shorten or
  reshape an API answer only for agents.
- An agent's default answer holds at most 10,000 characters; more comes on request.
- Every read route declares who it answers, with one of the four marks of
  `control_plane/agent_reads.py`; the MCP catalog is not built when one is missing.

## Non-negotiable: everything is possible programmatically

Everything a person can do in the browser must also be possible programmatically, via
the API, MCP or the CLI, so a deployment can be provisioned and operated by automation
and agents from its first minute. The capability is what counts, not the gesture: a
drag-and-drop editor needs no API for dragging, but the layout it saves is read and
written programmatically. Pragmatically, one of the three paths is enough when the
others would only repeat it (a write route is an MCP operation already; reads: "One core,
reads made for their reader" above). No route
accepts only a browser session: every route asks for its permission with
`require_permission`, and a control plane API key is refused only for a permission its
scopes do not include (`tests/control_plane/test_permissions.py` fails a route that
asks another way).

Sensitive capabilities are possible programmatically too, but never by default. Their
permissions are privileged, and `PRIVILEGED_PERMISSIONS` in
`control_plane/permissions.py` is the complete list: managing control plane API keys,
revealing env file values, managing accounts, the single sign-on settings, rotating the
root certificate. A new capability that hands out a credential, reveals a stored secret,
or changes who may sign in or what they may do gets a privileged permission of its own.

- A key's scopes are the permissions it may use. `all-of-account` includes every
  permission of the account except the privileged ones, so a key that leaks with the
  default scope cannot make more keys, read stored secrets, or change who may sign in.
- A key reaches a privileged permission only when it is named in the key's scopes: by
  an administrator in the browser, in the deployment's configuration, or by a key that
  holds it itself.
- A key never makes a key that can do more or live longer than itself: a key holding
  `control-plane-api-keys:write` creates keys with at most its own scopes and its own
  expiry.
- Every audited action records the control plane API key it was made with, so the audit
  log answers which key did what.
- What reaches only the inference path is not privileged: API gateway keys, revealing
  their stored secret included, reach only the API gateway.
- A control plane API key can be provided to the deployment as a secret, for example
  the key's digest mounted as a file with its scopes in the configuration, so a
  provisioning system holds API access from the first start without anyone signing in.
- A control plane API key can be made on the machine the way a recovery sign-in link is
  made (`python -m control_plane.recovery`): a command run inside the control-plane
  backend container, which only root on the machine can reach.
- The development stack uses the same paths, so agents investigating it hold a key
  without a person creating one in the browser.

## Non-negotiable network requirements

Everything must work with plain IP addresses, with no DNS name anywhere: inference nodes,
browsers, API clients. Every design touching ports, names, certificates, proxies or paths
is checked against `docs/architecture/network-requirements.md` before it is proposed; a
design that breaks one of its requirements is not offered.

## Non-negotiable state placement

The two planes follow different philosophies, deliberately.

**The control plane is stateless.** Every control-plane backend instance is
interchangeable and disposable. Durable state lives only in dedicated state components:
PostgreSQL for records (authoritative), S3-compatible object storage for bytes (error
report packages and anything else bulky; MinIO in the default deployment),
VictoriaMetrics for metrics, Redis only as a non-authoritative notification bus. Those
components replicate or scale on their own terms; the application layer never
replicates, shards, or routes state between instances.

- Local disk on a control-plane backend instance is scratch only: staging for a transfer
  in flight, a temporary file. Losing it may cost a retry, never a record or a package.
- The one accepted instance affinity is a connection, not state: an inference node's
  management stream is held by exactly one instance at a time. A request that must reach
  that stream is handed to the holding instance over the Redis notification bus, with the
  PostgreSQL row as the authoritative record of the request. Nothing else may depend on
  which instance handled an earlier step.

**An inference node is a single instance that owns its state.** It holds terabytes of
model weights, its own SQLite database, and the GPUs, all bound to one machine.
Availability comes from more inference nodes, never from replicating one.

## Non-negotiable: no conditional UI elements

No UI element appears or disappears with data: facts, actions, menu items,
filters, and controls are always drawn. With nothing to show, an element shows
an absence marker; unavailable, it is disabled with an info icon saying why.
Only the human directing the UI may ask for a conditional element. Details:
`DEVELOPMENT.md` (UI).

## Non-negotiable: loading is shown, never a fallback value

Until the control plane has answered, the UI shows that it is loading -- a
small, subtle spinner, never loading text -- and never a fallback value:
`N/A`, `Not reported`, `0`, an empty list, "Up to date" or a disabled button
are answers, drawn only once the control plane gave them. A value that shows
`N/A` and is replaced by the real one a moment later told the operator a
false fact first. Every value the control plane supplies has distinct states
-- loading, a value, no value (the absence marker), failed (the reason) --
and the template branches on "not answered yet" before any `??` fallback.
One spinner per request: parallel reads each fill their own region the
moment they answer, never one combined wait for all of them.
Details: `DEVELOPMENT.md` (UI, "Loading is a state of its own").

## Non-negotiable: accessible UI (WCAG 2.2 AA)

Every page meets WCAG 2.2 level AA, in the light and the dark theme: text
contrast at least 4.5:1, at least 3:1 for a control's border and state (a
field's border, a focus ring), color never the only signal, everything
usable with the keyboard, every control named for a screen reader. Fix a
contrast in the theme's tokens and the shared components, never in one
page. Details: `DEVELOPMENT.md` (UI, "Accessible by default").

## Non-negotiable logic placement

Business logic resides in the backend. The frontend renders what the backend
sends and submits what the operator types; it computes nothing the backend
could compute. Detection, derivation, validation, policy, ordering, fallbacks
-- all of it is the backend's, whatever the vantage point. The browser's own
address is no exception: the backend derives it from the request the browser
already made (the request's Host header), and the frontend carries no
address-detection code of its own. A measurement the backend appears unable to
make is a backend design gap to close -- a proxy that must pass the request's
Host through, a port that must be reported in the response -- never a reason to
move logic into the browser.

## Non-negotiable documents vs. records

Documents stay documents; records stay records. A document is a file with its own
format (a deploy profile's files, a deployment plan, an error report package); it lives
in object storage byte for byte and is never stored in, mirrored into, or reconstructed
from database columns, as JSON or as columns. PostgreSQL holds records: typed columns
that point at documents by digest, path, or revision. A JSON column is accepted only for
a value no later code re-reads and acts on (audit, error context, an inference node's
report echo, a derived index), and every one is listed with its class and reason in
`planes/control/backend/tests/control_plane/test_json_column_allowlist.py`. Before
reaching for JSON, use the typed native SQL type that fits the value: a string or enum
column with a check constraint, a boolean, a timestamp, a text array (`TEXT[]`) for a
list of strings; JSON is never the default for a small structured value. Where each
kind of data lives is in `docs/architecture/data-architecture.md`.

## Non-negotiable: extend existing data structures

Every fact has one home. Before storing anything new, find where the fact (or its
closest relative) already lives and extend that, the way that structure is meant to
be used: a column on the table that owns the concept, a value in an existing
vocabulary, a label on an existing series, a field on an existing message. A new data
structure -- a table, a metric series, a Redis key, an object storage prefix, a
Protobuf message, a Socket.IO channel -- is the exception, and it requires explicit
human approval in the conversation before it is written.

The approval request names every existing candidate that was considered and why each
one does not fit: a real conflict with its purpose or its rules, not "it was easier".
A second copy of a fact that already exists somewhere is never the answer: copies
drift apart, and nobody can tell which one is true. When no existing structure fits,
say so and stop; do not build the new one first.

Run it with the `extend-before-adding` skill: `.claude/skills/extend-before-adding/SKILL.md`.
An agent without skill support reads that file and follows it. In this repository,
the places to search are listed in `DEVELOPMENT.md` (Data structures: extend before
adding), and every table is listed with its one purpose in
`planes/control/backend/tests/control_plane/test_table_inventory.py`.

## Non-negotiable: every store is bounded

Whatever grows with time or use (a table, a directory, an object storage prefix, a log, a
volume, a cache) has a limit enforced by the program that writes it: referenced, newest
N, age or size, reusing the mechanism of a store of the same kind. A new store states its
limit in the same change, in `docs/architecture/data-architecture.md` (Every store is
bounded). A store without one is a defect, however small each item is. A limit is generous: sized so normal
operation never reaches it, the larger value when in doubt. A limit that removes what a
person still needs (evidence, a log, a rollback version) is a worse defect than the disk
it saves. Audit records are
permanent evidence and never deleted silently: their limit is an export the operator
chooses, not a deletion.

## Non-negotiable: the deploy profile format stays generic

A field in the deploy profile format (`ai-deploy.yaml` and its schema) names a concept
that exists independently of any one model: a runtime option, an API standard, a
capability many models share. What only one model or one publisher defines (its prompt
protocol, its calibration data, its own server code) ships as the profile's files under
`container-files/`, wired up through the engine's own options in `compose.yaml`; it never
becomes a field of the format or a rule the control plane checks. Before proposing a
field, name a second, unrelated model that would use it with the same meaning; if there
is none, it is a container file. The rule and its example are in the format's
specification, https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md
("Generic fields only").

Deploy profiles (model cards) are authored in the official catalog repository,
https://github.com/onprem-ai/deployment-catalog, never in this repository.
`planes/control/backend/tests/fixtures/deploy-profiles/` is a test-fixture snapshot the
backend tests read; it is not a catalog, nothing deploys from it, and a new model never
gets a card there.

## Non-negotiable: familiar patterns over clever workarounds

When designing a data structure or a data flow, ask yourself: would a junior developer
joining the project understand this pattern quickly, just from reading the code? Is it
a self-explanatory, familiar pattern, or is it prone to misinterpretation?

- Prefer the plain pattern the problem calls for (a service calls the service that owns
  the work, with authentication and a retry) over a construct that routes around a rule
  (one component polling another for data that naturally flows the other way, a side
  channel, state parked somewhere it does not belong).
- When a rule seems to force a workaround, the rule's purpose is the constraint, not its
  letter. Name the purpose (for example: the gateway starts and serves without the
  control plane; the control plane holds no instance state), and build the familiar
  pattern that upholds that purpose. Raise the conflict with the human instead of
  inventing a construct to sidestep it.
- A workaround built "for security" is not automatically secure. An unfamiliar
  construct is one the next developer misreads, extends wrongly, or removes, and that
  costs security in the long run. A familiar, explicit path with its authentication
  and its limits written down is easier to keep secure.

## Non-negotiable: fix the base, not the symptom

- Before you fix a bug, name the design decision that made it possible. When changing
  that decision removes the bug with less code, change it instead of adding a check on
  top.
- Stop and rethink when a fix needs a new flag, a special case, a second check, or a
  match on another program's text.
- After several fixes, read the whole diff again and ask of each addition: would this
  exist if we designed it today?

How to do it, with examples: `DEVELOPMENT.md` (Fix the base, not the symptom).

## Non-negotiable: the cold-read test for every interface

Misreading what an interface does is the most common source of bugs. Every new or
changed interface passes a cold-read test before it is proposed: an API route, an MCP
tool, a CLI command or flag, a database table or column, a Protobuf message or field,
a configuration setting.

Run it with the `cold-read` skill: `.claude/skills/cold-read/SKILL.md`. An agent
without skill support reads that file and follows it. In short: a fresh agent sees
only the excerpt a newcomer would meet (one CLI line with its `--help`, one route with
its request and response shape, one table definition), with no project documentation,
no conversation history, no surrounding code, and no access to the repository. It says
what it thinks the interface does, what it changes, and what could go wrong when
calling it.

- Where the reading differs from what the interface does in anything that matters
  (what is written, deleted, or sent somewhere; what is only checked; what is
  irreversible), the name or shape is wrong: rename or reshape it, and test again. A
  comment or a document that explains the difference is not a fix.
- Prefer variants of a familiar command over new verbs: a dry run is a flag on the
  command it previews (`push --dry-run`), never a separate command whose name does not
  say what it previews.
- Name the excerpts tested, the readings, and the verdict in the proposal (a
  `## The cold reads` section) or the change description, so a reviewer can see the
  test ran. `docs/architecture/ai-deploy-profiles/cold-reads.md` is a complete example.

## Non-negotiable Python model design

- Use strict Pydantic `BaseModel` classes for structured application and domain data.
- Do not use `dataclasses.dataclass` in handwritten Python application packages. Generated code is the only exception.
- Use SQLAlchemy models only for persistence and Protobuf messages only for gRPC transport.
- Validate data with Pydantic when it crosses provider, transport, persistence, or API boundaries.
- Read every SQL result through a typed accessor, never as a bare SQLAlchemy `Row`:
  `.scalars()` (one column, or `select(Model)` for typed attributes) or `.tuples()`
  (typed tuples, unpacked by position). `row.name` on a `Row` is typed `Any`, so a
  column the select never named passes pyright and fails only at runtime; that
  skipped every model's smoke test for two weeks. The `backend-typed-query-results`
  gate enforces it.

## Non-negotiable operator surface

An operator installs inference-node software once. Every capability after that must be
reachable from the control plane: configuration, model acquisition, deployment,
diagnostics, verification, upgrade, rollback, restart.

- A control-plane path means the capability runs as the inference node's unprivileged
  service account and is expressible in the management contract. Design for that from
  the start; retrofitting it usually means a privilege or contract change.
- A local CLI equivalent may exist alongside, and for diagnostics it is valuable — it
  is how an operator inspects a node that cannot reach the control plane at all. The
  rule forbids a capability available ONLY through the CLI, not the CLI itself.
- Both paths may exist for one operation. Exactly one of them may not be missing.
- When a capability ships with only one path, say which path is missing and when it
  arrives. An interim state with a known completion is fine; an unnoticed permanent
  gap is not.
- Building the CLI path first is a legitimate development order where it is cheaper to
  test. A CLI trigger needs no management stream, no running control plane, and no
  privilege-mediating component, so the executor can be built and integration-tested
  on its own. The control-plane path is then added against an executor already proven,
  and the two must share one implementation rather than growing a second copy.

See the repository README for the full statement.

## Non-negotiable naming consistency

Use the same words for the same things. One concept has exactly one name, and that
name is identical in code, contracts, database columns, documentation, log lines,
UI strings, and commit messages. Two names for one thing will create confusion
later; it always does.

- Never introduce a synonym for an existing concept. The control plane is the
  control plane; do not also call it the backend, the server, or management.
- An established technology we build on keeps its own vocabulary wherever we
  expose it: git (commit, branch, HEAD, remote, upstream, fetch, pull, merge,
  fast-forward, rebase), S3 (bucket, object, key, prefix, version), OCI and
  Docker (registry, repository, image, tag, digest, pull, container, volume),
  Prometheus (series, label, sample, scrape), Hugging Face (repository,
  revision, gated). We chose it for what it does; agents and operators already
  know its words. Never invent a word for one of its concepts, and never use
  one of its words for something else: a call named `fetch` that merges
  misleads everyone who knows git. Our own name is right only for a concept
  the technology does not have, and its description then says which of the
  technology's operations it performs.
- The Protobuf contract is the source of truth for any concept that crosses the
  wire. Python and TypeScript names follow the contract, not the reverse. A class
  implementing `InferenceManagementService` is an `InferenceManagementClient`,
  never a `ManagementClient`.
- A name that provokes "of what?" is wrong. `management` names traffic, not a
  component; unqualified it reads as a component that does not exist.
- When a concept genuinely needs a new name, rename every occurrence in the same
  change. Do not leave an alias, a compatibility shim, or a deprecated spelling.
- A state value is an attribute of the thing it describes, so the thing namespaces
  it: `degraded` may be a value of an inference node's connection status and of a
  model's availability, the way `true` is the value of many fields. "One name for
  one thing" binds the thing and its field (`connection_status`, `availability`),
  which stay unique. Wherever a value reaches an operator, the text names its
  subject ("Connection degraded", "Availability: degraded"), so two states on one
  screen never read as one.

### Canonical vocabulary

| Concept | Name | Never |
|---|---|---|
| The API, state, and UI plane | control plane | backend, server, CP |
| One control-plane process | control-plane backend instance | backend, instance |
| A GPU host running our software | inference node | host agent, worker, server, node |
| The service process on an inference node | lifecycle manager | agent, daemon, node service |
| All inference nodes collectively | inference plane | fleet, cluster |
| The gRPC control channel | management stream | control stream, gRPC connection |
| The gRPC inference channel | inference API tunnel | tunnel, proxy |
| An accelerator | compute device | card, accelerator, device |
| Complete node configuration from the control plane | desired state | config, spec, generation |
| The name computed from a model weight's source, the same on every inference node, and the directory name of its cached files | model weights cache key (`model_weights_cache_key`) | model weight id, directory name |
| A pinned set of files from one source an inference node downloads once into its cache and keeps, of any content kind. One word, as in AIX, DFS and RFC 5732. Names that exist spell it `cached_file_set` / `cached-file-sets`; a new name says `cached_fileset` / `cached-filesets`, and an existing one changes when its code is changed anyway | cached fileset | cached file set, artifact, download, dataset |
| What a cached fileset's files are used for: `model-weights` or `benchmarks` | content kind (`content_kind`) | kind, type, purpose |
| Benchmark figures of how fast a model serves: throughput, latency, capacity | performance benchmark | speed test, load test |
| Benchmark figures of how correctly a model does the work: olmOCR-Bench score, correct decisions, agentic pass rate | accuracy benchmark | quality benchmark, eval |
| The control plane measuring one deployed replica with the load generator; performance figures, plus an accuracy figure from a full pass | replica benchmark | benchmark job, perf run |
| An accuracy benchmark of a model working as an agent (suites `coding`, `office`), run outside the platform; its file ends in `agentbench-<suite>.yaml` | agentic benchmark | agentbench, quality benchmark |
| A container that runs once next to one replica, on its inference node | replica job | task, one-off container |
| What was observed at a failure: a log line, an exit code, a measured value | evidence | proof, hint |
| What somebody (the platform, Docker, an engine, a person) concluded from evidence, such as a cause | conclusion | verdict, fact |

Some of these are internal vocabulary and must never reach an operator. `lifecycle
manager`, `management stream`, and `compute device` are engineering terms; in UI
strings, error messages, and the user-facing documentation (`docs/guides/`,
`docs/concepts/`, `docs/reference/`),
say `inference node`, `the node's connection to the control plane`, and `GPU`. The
mapping table in `docs/architecture/writing-skills-and-guides.md` is
authoritative for operator-facing wording.

## Non-negotiable: no emojis

No emojis anywhere: code, comments, documentation, READMEs, UI strings,
log lines, error messages, commit messages, and pull request text. The
one exception is an explicit request from the human in the conversation,
and it covers only what was asked for.

## Non-negotiable: no user or customer names

The names of users and of the companies they work for -- customers, their
staff, partners -- never enter this repository: code, comments, tests and
fixtures, documentation, examples, branch names, commit messages, issues,
and pull request text. The same holds for anything that identifies them
indirectly: their hostnames, machine and server names, domains, email
addresses, and deployment identifiers taken from their installations.

- Use neutral placeholders instead: `example.com`, `node-a`, `acme`, or the
  `___probe___` marker the tests already use.
- A finding from a real installation is written up without who it came from:
  "on a production control plane with 4 inference nodes", never the customer
  or the machine.
- Text pasted from a real system (a log, an error report, a screenshot) is
  stripped of such names before it is committed or posted.

## Non-negotiable current-state documentation

Every document in this repository describes the current state of the system, and only
the current state. There is no place for nostalgia.

- No document may describe a previous state — a retired component, an old name, a
  former layout, a superseded design — as reference material. When a thing is
  removed, renamed, or reorganized, every document that describes it is rewritten or
  removed in the same change. If it is gone, it is gone for good; git history is the
  only archive of the past.
- The one accepted backward-looking content is a brief "we do not do X, because Y"
  note where we want future developers to avoid a pattern. Even there it is present
  guidance, never a description of how things once were.
- Never leave a dated or retired document where a developer can mistake it for the
  current state. This has caused real incidents: new developers read legacy
  documents, took them for the current state, and the resulting mess cost real
  effort to clean up.
- Code and documentation carry no references to retired implementations: no
  citations of their source files, no "mirrors the reference" provenance, no
  port-era vocabulary (parity with a predecessor, greenfield, porting spec,
  porting-plan phase numbers), no identifier that names a retired
  implementation's language. The behavior a retired implementation defined is
  described as current behavior with its current reason, and pinned by tests;
  git history is the provenance. The one accepted backward-looking note
  ("we do not do X, because Y") still applies.

## Non-negotiable idiomatic patterns

Write each language in its own idioms, and never hand-roll what an
established pattern already solves.

- **Before hand-rolling, look for the established pattern.** Bounded
  concurrency, join-all fan-outs, first-error cancellation, timeouts,
  retries: the language's standard library and its satellite modules
  publish these (Go: `errgroup`, `sync.WaitGroup`, `context`,
  `time.After` in a `select`). Adopt the tool when its semantics are
  yours.
- **The match is semantic, not superficial.** `errgroup` is fail-fast
  (JS `Promise.all`, Python `gather()` without `return_exceptions`); a
  fan-out that gathers every result — where failures are data, not
  control flow — is allSettled semantics no fail-fast tool covers, and
  the honest spelling (Go: `WaitGroup` with an indexed results slice)
  IS the idiom. Wrapping the wrong semantics in the established tool is
  worse than the hand-rolled spelling it replaces.
- **When a rejected tool is nearby, say so.** A comment on the
  hand-rolled path names the established tool considered and the
  semantic that differs, so the next reader does not re-litigate the
  choice or "fix" it into the wrong semantics.
- **A comment gives the reason itself.** Never name this file or one of its
  rules in a comment, a docstring or a test. The reader wants to know why the
  code is like this, not where its author learned it.
- **Each language reads like itself.** Go: channels, `select`, context
  propagation, errors as values. Python: the async contract of the API
  rules, Pydantic at boundaries. Never write one language in another's
  idioms — a port inherits the reference's behavior, not its test
  sleeps and its callbacks.

## Non-negotiable deterministic test waits

A test never sleeps to let work finish. `time.Sleep` in a test is a race
with the scheduler: it passes when the machine is fast, flakes when a
runner is loaded, and costs wall-clock time even when the work finished in
microseconds. Establish the ordering you assert instead:

- **Join when the code owns the completion.** If the component exposes a
  done channel, a `Wait`/`Join`/`Drain`, or a start handshake, receive from
  it — a loop calling an observer until a fact appears polls something the
  join already establishes. Before writing any wait, look for the join; it
  is often already there (`pullAttempt.done`, the supervisor's
  `initialStart`, `WaitForTransitions`).
- **Gate the fake, do not time the real thing.** When the test needs work
  "in flight" or "landed", the fake blocks on a channel the test closes,
  or latches a wake token when the fact lands (capacity-one, non-blocking
  send; the waiter re-checks after every consume, so no wakeup is lost).
  Fakes expose signals, not just polled state.
- **`testing/synctest` for goroutines-and-timers logic**: virtual time
  makes backoffs, deadlines, and poll loops instant and exact.
- **The one sanctioned poll**: when the completion is genuinely outside
  this process — a real child process, a real daemon, a real database with
  no notification — use `testwait.Eventually` (deadline-bounded, loud
  failure naming what was waited for and what was seen). Never a
  hand-rolled `time.Now().Before` loop, never a bare sleep.

A fixed sleep is never accepted in review, and "increase the sleep" is
never the fix for a failing wait: a wait that needs a bigger sleep was
waiting on the wrong thing.

## API design: command-oriented HTTP

Use **command-oriented HTTP** (also called resource-oriented RPC) for APIs that
represent workflows, jobs, reconciliation, publication, or other inherently
procedural operations. Do not force these operations into artificial CRUD/REST
resource mappings.

The path should first scope the operation to its domain and then end with an
explicit, function-like method name. URL paths do not encode authorization:

```text
/api/v1/<domain>/<subdomain>/<method-name>
```

### Non-negotiable: a list answers short rows, one record is its own read

An agent's context is the scarce resource, and agents read most lists: a list
whose entries are long records (an inference node is tens of thousands of
characters) fills it and makes the agent misread it (#338). A page pays the same
cost: it reads, parses and holds every long record to draw one card per row. So a
collection answers:

| Method | Answers | For |
|---|---|---|
| `<domain>/list` | one short row per record, and `total` | the pages, agents, scripts |
| `<domain>/get` | one record in full, by its id | the record a row names |
| `<domain>/<part>/get` | one part of a record too long to answer with it | the view that shows the part |

- A row holds what a list page draws and filters by: a card, a table line, the
  fields a person scans. It is a subset of the full record under the record's own
  field names: a field is never renamed. A part too long for a row becomes the fields
  a person scans of it, named after the path they come from (`memory_total_bytes`
  from `hardware_inventory.memory_total_bytes`), or one verdict per item instead of
  the item's evidence. A row is projected from the full record by one function, so
  the two can never disagree.
- Every row carries the id `get` takes, and every collection has a `get`.
- A record whose parts are long (a benchmark file, a check report, a file tree)
  answers them by their own routes, one per kind of part, so a view reads only what
  it shows. Everything the UI shows stays readable over the API, and every fact it
  shows also over MCP: nothing is reachable only by a page.
- The list is a typed response model (never `dict[str, Any]`), with `total`: the
  number of records it answers. A collection that grows without bound pages its list
  (`limit` and a cursor, as `audit-log/list` does).
- A test holds each list to a size budget per row, measured as MCP answers it
  (compact JSON) with realistically heavy records, and checks that the full record
  is many times longer: the budget is what keeps the list from growing back into
  the records.
- The descriptions point at each other: the list names `get` for the full record,
  and `get` names the routes of its long parts.
- Inference nodes and inference services still answer full records in `list`, with a
  short `overview` beside it, and error reports full records in `list`, with reads made
  for agents beside it. Each moves to this shape
  in the next change to that collection's reads: its `list` takes the overview's
  rows, its pages read `get` for one record, and the `overview` route is removed.
  Until then, `overview` is a read-only verb for the MCP endpoint
  (`_READ_ONLY_VERBS`).

### Non-negotiable: no path words that browser privacy filters block

A path the browser calls never holds a word that privacy and ad filters block:
`metrics`, `analytics`, `telemetry`, `tracking`, `track`, `stats`, `beacon`,
`collect`, `pixel`, `ads`, `ad`, `advert`. Name the route after the page or
the domain it serves (`/api/v1/usage/...` for the Usage page, never
`/api/v1/metrics/...`). Filters such as uBlock Origin, AdGuard and Brave
Shields refuse a matching request inside the browser: the control plane never
receives it, no error report exists, and the page shows only "Network Error".
Before naming a new path the browser calls, search the current lists for it
(`easyprivacy.txt` and `easylist.txt` from easylist.to). The incident is
`docs/learnings/261104-privacy-filter-blocked-usage-page.md`.

## Non-negotiable data integrity: no invented values

When there is no real value, the field is NULL (or None, or absent from the
payload) -- never an invented placeholder. A string like "unknown",
"undefined", "system", "ghost", or any plausible-looking name written where a
real value should be is data compromise: it becomes indistinguishable from a
real record the day a user, process, or API caller happens to use that same
string, and a developer reading the data later cannot tell the difference.

- A field with no value is NULL. A username for a login that never
  authenticated is NULL (or the attempted name in a field explicitly named
  for attempts); it is never a name that looks like a real user.
- Test values written into production-shaped stores are unmistakably
  non-real: a `___probe___` prefix, a reserved domain, an impossible shape.
  A plausible test value is a real value with a bug in it.
- An enum or vocabulary member exists because the code uses it, not to fill
  a gap. "unknown" as a category means the model is missing a state, and
  the missing state is the work, not the string.
- A sentinel that survives into stored data was a design decision someone
  made without writing it down; this rule is the writing-down.

## Non-negotiable API design

Use asynchronous APIs whenever possible. Do not block an event loop with network,
filesystem, database, subprocess, cryptographic, or other blocking operations.

Use self-explanatory domain names for variables, fields, properties, tables, and API
objects. Avoid generic names such as `node_id`, `instance_id`, `session_id`, or
`generation` when the domain can be stated explicitly. Prefer longer unambiguous names
such as `inference_node_id`, `cp_backend_instance_id`, `inference_node_session_id`, and
`desired_state_revision`.

This is a deliberately async Python library. Avoid ambiguity: there is one public
execution model, and it is asynchronous.

- Public operations that can perform network, filesystem, database, subprocess,
  cryptographic, or other potentially blocking work MUST be `async def` and must
  not block the event loop.
- Public callbacks and providers MUST be async-only and explicitly typed as
  `Callable[..., Awaitable[T]]`. Do not accept both synchronous and asynchronous
  callback variants.
- Do not add synchronous client facades, synchronous alternatives, automatic
  sync/async detection, or dual execution paths for convenience.
- Do not run network I/O in worker threads. Use native async transports; HTTP
  uses one reusable `httpx.AsyncClient` connection pool.
- Async is a contract; offloading is an implementation detail. A public operation
  is `async def` so callers depend on one uniform execution model, not because
  its current implementation blocks. An `async def` whose work is bounded and
  in-memory may perform that work inline.
- Offload with `asyncio.to_thread()` or an executor behind clearly named internal
  adapters only when the worst case is unbounded or outside this process: network
  filesystem access, real disk I/O, native driver and vendor library calls,
  subprocesses, SQLite, and cryptographic work over large inputs. The test is
  duration and control, not whether the call is nominally I/O. A `stat` on a path
  that may resolve to a network mount is offloaded; a read from `/proc` or `/sys`
  is kernel memory, cannot block, and is not.
- Private helpers performing bounded in-memory work stay synchronous. Making them
  `async def` for symmetry adds ceremony without changing behaviour.
- Do not perform work inside a critical section that does not require it. Serialize
  payloads, compute hashes, and validate input before acquiring a lock or opening a
  transaction; hold it only for the operations that need it. An `asyncio.Lock`
  serializes this process only and is never a cross-process guarantee.
- Callback execution context must be explicit: callbacks are awaited on the
  event-loop thread. A callback that needs blocking work is responsible for
  explicitly offloading that work.
- Keep resource ownership explicit. Async clients must provide deterministic
  async cleanup (`aclose()` and/or async context management).
- Do not expose internal synchronous storage or transfer primitives as public
  library APIs.

When compatibility conflicts with this contract before the first stable release,
prefer the clean async contract. Do not retain deprecated aliases or compatibility
layers unless explicitly requested.
