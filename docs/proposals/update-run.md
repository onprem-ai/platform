# The update run: one click through every update step

Status: proposed 2026-12-04. The stored outcome of an inference node's update request
exists in the code ("First: a step has a definite outcome"); the run itself and the
rest of the plan are proposed. It builds on
`docs/architecture/updates.md` and `docs/proposals/update-api.md` and changes one of
their decisions (D6), in the way the section "What changes in the update rules" says.
Everything else about the update path stays as it is.

## Why

The update machinery is robust, but the operator does its bookkeeping by hand:

- The control plane and each inference node are updated with separate clicks.
- The control plane never skips a minor release, so an installation that is three
  minor releases behind needs the sequence "update the control plane, wait, update
  each inference node, wait" several times. The operator has to come back to the
  Updates page after every step and know what comes next.
- While a step runs, the page shows one phase word and one line of text. During the
  control plane's own switch it shows nothing for minutes. A person cannot tell a
  slow download from a stuck update.

The ideal: the operator clicks once, and the platform takes every step the release
server offers, in the right order, until nothing is offered any more. Meanwhile the
page shows which steps are done, which one runs, and what that step is doing right
now.

## Goals

- **One click, one consent, the whole path.** A single action updates the control
  plane and every inference node through every step the release server offers.
- **The run continues without the browser** and across the control plane's own
  restarts.
- **The page shows the run:** a list of steps with their state, the phases of the
  running step, a small live log window, and download progress.
- **Everything the button does is possible over the API and MCP.**

## Not goals

- **No change to the update path.** The release server still names every step. The
  platform still holds no update rule and compares no releases as older or newer.
- **No second update mechanism.** A step of a run is the same update request, the
  same update job and the same node update as today, with the same rollback.
- **The two tables of the Updates page stay,** with their per-machine update buttons.
  An operator can still take one step by hand.
- **No air-gapped update** (still D8 of the update API) and no parallel node updates.

## What must never happen

- A run names or computes a target release. A run has no target: it ends when the
  release server offers nothing.
- A run takes a step the release server did not just offer, or takes a second step
  without asking again.
- A run continues after a failed or rolled-back step.
- A run takes a major release the operator did not consent to in its start dialog.
- The platform installs a release because it is on the roadmap. The roadmap is
  information; only the release server's `next_release` is a step.
- A machine starts or repeats an update after its run ended.
- A run hides a step's failure, or shows "running" without a deadline while nothing
  can answer.

## What changes in the update rules

`docs/architecture/updates.md` says: "A step is never skipped and never chained. After
each step the installation asks again." D6 says: "The control plane never chains
updates by itself; the operator starts each step."

The purpose of both is that every update path is one that was tested: each step is the
one defined next step from the release that is installed, decided by the release
server at that moment. An update run keeps all of this. It changes only who presses
the button for the next step:

| | Today | With an update run |
|---|---|---|
| Who names the release of a step | the release server | the release server |
| When is it asked | before every step | before every step |
| What starts the step | the operator's click | the operator's click, or the run the operator started |
| What a failed step does | goes back, stops | goes back, stops the run |

D6 becomes: **One update at a time. Every step is the one the release server names
when it is asked after the step before it. The operator starts each step, or starts
one update run that starts each step for them.**

The sentence in `updates.md` becomes: "A step is never skipped. After each step the
installation asks again; an update run asks for the operator." The principle "an
update has one defined next step, nobody picks a target" is untouched.

## Approaches

Three ways to drive the run were considered.

1. **The control plane drives it** (chosen). The run is a record in PostgreSQL. A loop
   in the control-plane backend looks at the facts, decides the one next action and
   requests it through the same code as the existing update requests. After the
   control plane's own update, the backend of the new release finds the unfinished
   run and continues it.
   - For: works with the browser closed, works over the API and MCP, survives the
     control plane's restart, fits "business logic resides in the backend".
   - Cost: a run started by one release is continued by the next one, so the run's
     record is read by more than one release (below, "A run is read by two
     releases").
2. **The browser drives it.** The page calls the existing routes one after the other.
   No backend change. Rejected: the run stops when the tab closes or the laptop
   sleeps, it does not exist for the API or MCP, and it puts ordering logic into the
   frontend.
3. **The program on the machine drives it** (`onprem-ai-ctl`). It is outside the
   containers, so the control plane's restart does not interrupt it. Rejected: it
   cannot update an inference node without the control plane, and the update replaces
   the program itself at every step, so it has the same hand-over as approach 1 with
   more parts.

## First: a step has a definite outcome

A loop that decides "the step ended healthy, take the next one" needs each step's
outcome as a stored fact. The control plane's step has one
(`control_plane_software_update_requests.outcome`), and so has the inference node's
step: its request row records how it ended, and a notice is progress, not the outcome.
This exists in the code and `docs/architecture/updates.md` ("Carrying out one step")
describes it. The sections below take it as given. It gives the Updates page and the
history a true outcome without a run.

- **The request row records how it ended.**
  `inference_node_software_update_requests` has `from_version`, `outcome` (`healthy`,
  `failed`, `rolled-back`), `outcome_message`, `finished_at` and `error_report_id`. A
  request written before outcomes were stored has no outcome (NULL) and is never "in
  progress"; the readers show the absence marker.
- **The control plane decides the outcome, once, in this order**
  (`software_updates/request_outcomes.py`):
  1. `rolled-back`: the node sent a `rolled-back` notice of this request. It ends the
     request first.
  2. `healthy`: the node is connected, reports the request's release as the one it
     runs (a check for the same release, not a comparison of older and newer), and
     either sent a `healthy` notice of this request or its current connection has
     lasted at least 150 seconds. The hello of the new release alone decides nothing:
     the node may still roll back inside its 120 second health window.
  3. `failed`: the node sent a `failed` notice, no `healthy` notice followed it, and
     150 seconds passed.
  4. `failed` at the deadline: 30 minutes after the request without an outcome. The
     request ends with an error report that names the last notice.
- **A notice names its request.** The pin in the desired state carries the request's
  id and the notice carries it too (`software_update_request_id`, field 4 of the
  pinned release and of the notice; the part of the contract that never breaks). A
  notice belongs to a request when it names the request's id. A notice that names no
  request belongs to it by time. A notice that names another id never belongs to it.
  The notice row stores the id the node named, as sent, with no foreign key.
- **A request that ended `failed` or `rolled-back` withdraws its pin.** The outcome is
  written once, together with the withdrawal. The pin row stores
  `withdrawal_announced_at`, when the node was told. The node is sent no update until
  somebody asks again.
- **A background pass decides open requests.** Every 5 seconds, on one control-plane
  backend instance at a time, it decides the open requests and repeats the
  announcement of a withdrawal until it succeeded. A failure while deciding an outcome
  writes an error report and never blocks the node's connection.
- **One update at a time for a node:** the request route refuses a second request
  while one is open, with HTTP 409 and the refusal code
  `software-update-already-requested`, and writes the audit action
  `inference-node.request-software-update`.

The proposal adds two things to this step: the node repeats the request id in its
notices, and every phase of the control plane's update job gets a limit of its own
("Retries and timeouts"). Until the node repeats the id, its notices belong to a
request by time.

## The update run

**An update run** (`software_update_run`) is one operator's consent to take every
update step the release server offers, until it offers none.

### The loop

The loop has no plan and no list of steps to come. Each time it runs, it reads the
facts and takes at most one action:

1. A control plane update is running, or an update request of an inference node is
   open: wait. (Every open request has a deadline, so this wait ends.)
2. The last step of this run ended `failed` or `rolled-back`: end the run as `failed`.
3. The operator asked to stop the run: end the run as `stopped`.
4. Ask the release server (`get-next-update`), as every update request does today.
5. Take the first inference node, in the order of the Updates page, whose update can
   be requested now: it is connected, it is offered a release with `in-place`, or
   with `in-place-with-maintenance` and the run has the consent, and nothing else
   makes its update unavailable. Request that one node's update.
6. Otherwise, the control plane is offered a release:
   - The offered release has another major version than the installed one, and the
     run may not take it ("A major release", below): end the run as
     `stopped-before-major-release`.
   - Otherwise request the control plane's update.
7. Otherwise nothing can be done: end the run. The outcome is `up-to-date` when no
   machine is offered a release, and `incomplete` when machines are left (below).

Because every pass starts from the facts, the loop needs no memory of its own. A
backend that starts in the middle of a run does the same as one that ran from the
start. A request that is refused in rule 5 or 6 ends the run as `failed` with the
refusal's reason; the loop never asks the same thing twice.

### The order

Rule 5 before rule 6 gives the order: **the inference nodes catch up first, then the
control plane takes its next step.**

- An inference node that is behind its control plane is updated before anything
  else. The release server says so: it offers the node a release exactly when the
  node does not run its control plane's release.
- When every node that can be updated runs the control plane's release, the control
  plane takes its next step. Then the nodes follow to that release, and so on.
- This holds for every step: a patch, a minor and a major release. The installation
  moves as one, one release at a time, and the control plane is never more than one
  step ahead of the nodes the run can update.
- A node the run leaves out (below) does not hold the control plane back. The
  release server's 3-minor window still does, when such a node falls too far behind.

The loop compares no releases to decide this. "Behind" is the release server's
answer, not a computation of the platform.

What this order costs: each node restarts once for every control plane step, and a
node whose update needs maintenance stops its models each time. We accept that: an
installation whose machines run the same release after every step is the state that
is tested most, and a run that fails or is stopped leaves the machines at most one
step apart.

Inference nodes are updated one at a time, so an installation with several nodes
never loses all of them at once. A node's step is `healthy` only when the node is
connected again on the new release, and the run waits until the node has left the
maintenance its update put it in before it takes the next node.

### A major release

A major release is a big step and a rare one. A run does not walk into it: it takes
every step up to the newest release of the installed major, stops there, and the
operator clicks "Update all" again.

- **The platform reads it from the version.** A step crosses a major version when
  the major of the offered release differs from the major of the installed one. The
  major version is already a fact the platform acts on: it is the promise of wire
  compatibility, and `software_updates/compatibility.py` reads it for the
  `update_required` state. This is no update rule: it does not change which release
  is taken, only whether the run asks first.
- **The second click is the consent.** When the control plane's next step crosses a
  major version, the dialog says so, with the release and its release notes, and
  the start carries `accept_next_major_release`.
- **The consent is for one major release.** The loop takes a step that crosses a
  major version only when the run has the consent and has taken no control plane
  step yet. After that step the run continues as usual, through the patch and minor
  releases of the new major, and stops before the major after it.
- A run started without the consent in front of a major step changes nothing and
  ends as `stopped-before-major-release` at once.

The inference nodes follow the control plane across the major as in every step: each
connects in the `update_required` state and is updated next.

### The consent

Starting a run is one consent for all of its steps, up to the next major release. It
carries `accept_maintenance`,
the same word as the single update request: the run may put an inference node into
maintenance when the release server says the node's update needs it. This includes a
node and a reason that appear only after a later control plane step. The dialog says
so, and lists the nodes that need maintenance now, with the release server's reason.
Without the consent the run still starts, and such a node is left out and listed.

### What a run leaves out

A run never blocks on a machine it cannot update. It leaves the machine out and says
so, in the panel while it runs and in the run's result:

- an inference node that is not connected;
- an inference node whose `update_method` is `reinstall` (the operator's own step);
- an inference node that needs maintenance, when the run has no consent for it;
- an inference node whose update is unavailable for another reason the control plane
  already names (`update_unavailable_reason`);
- the control plane, when the release server offers it nothing and gives a reason
  (for example the nodes above are too far behind).

A run that ends with a machine left out has the outcome `incomplete`. Its
`outcome_message` names each machine with its reason and the next step, in the
release server's own words where it gave them.

### How a run ends

| Outcome | Meaning |
|---|---|
| `up-to-date` | The release server offers no release to any machine. |
| `incomplete` | Nothing more can be done by the run, and machines are left. |
| `failed` | A step failed or went back, or the run itself could not continue. The run names the step, its message and its error report. |
| `stopped` | The operator stopped the run. |
| `stopped-before-major-release` | Every step of the installed major is taken. The next step is a major release, and it needs a new start with the operator's consent. |

- **Stop takes effect after the current step.** A running step is never interrupted:
  it ends healthy or goes back by itself, as today. Nothing is undone: the steps that
  ended healthy stay.
- **There is no resume.** After any outcome but `up-to-date`, the operator
  starts a new run. It begins from the facts, so it continues where the installation
  stands.
- **A failed or stopped run leaves the control plane at most one step ahead** of the
  inference nodes it can update. The panel says which machines are on which release.
- **The release server cannot be reached:** the run asks again for 10 minutes and
  shows that it does, with one error report for the streak. Then it ends as `failed`
  with today's operator message (`Cause:`, `Fix:`, `Report:`).

### One update at a time, also by hand

- While a run is active, an update request from the page or the API that is not the
  run's own is refused with HTTP 409 and the reason "an update run is active: stop it
  first". The buttons in the two tables are disabled with that reason.
- Starting a run is refused while a control plane update runs. Open requests of
  inference nodes do not refuse it: the loop waits for them (rule 1).
- `sudo onprem-ai-ctl update` on the machine is not refused: it works without the
  control plane, and it must keep doing so. The loop sees its update as a running
  control plane update, waits, and continues from the facts.

### A run is read by two releases

The control plane's own update is a step of the run, so the backend that starts the
run and the backend that continues it are of different releases. The rules for what
more than one release reads apply (`updates.md`, "read tolerantly"):

- The run's record holds only what the loop cannot derive: who started it, when, the
  consent, the stop request, and how it ended. The steps are not stored in it. They
  are the update request rows that carry the run's id.
- A later release only adds columns. It never changes the meaning of one.

The first release with update runs cannot be reached by a run: the installed release
has no loop. The operator takes the steps to it by hand, as today.

### A run and the database restore

A control plane update that goes back restores the database from the dump taken
before the switch. What that does to a run:

- **The step's own dump** is taken after the run's row and the step's request row
  were written. The restored backend finds both, reads the update job's final status
  and ends the run as `failed`.
- **A stop request made between the dump and the restore is lost.** It does not
  matter: the step went back, so the run ends as `failed` anyway.
- **An earlier, interrupted update is the hole.** A new update job first recovers an
  interrupted earlier update and restores that update's older dump
  (`RecoverInterruptedUpdate`). A run started after that dump would lose its row.
  So a run never starts on top of an interrupted update: `runs/start` asks the
  update job's recovery to finish first, and writes the run's row only after it. How
  the backend triggers the recovery alone is left to the builder; it must be solved
  in the first step of the plan, with a test.

## What a client of the inference API sees

A run changes no step, so each step interrupts inference as it does today. A run
only puts the interruptions in a row, and with the order "nodes follow after every
control plane step" a long path has more of them. Read from the code and the
documents on 2026-12-04; no duration but one is measured.

| Step | What a client of the API gateway sees |
|---|---|
| Control plane: download, database dump, migrations | Nothing. The installed release keeps serving. |
| Control plane: switch and health check | One gap for every model. The containers of the new release replace the old ones with no overlap, the API gateway and the nodes' connection endpoint among them. Every node's connection drops, and a request gets HTTP 503 `model_not_available` until the nodes are connected again. Requests in progress at the old API gateway get up to 600 seconds to finish. The one measured value is about 54 seconds for a restart of all containers. |
| Control plane: a step that goes back | A second, longer gap: every container stops, the database is restored, the previous release starts. |
| Inference node, `in-place` | The models stay loaded, but the node's requests travel through the node's own service, which restarts. Requests in progress on that node fail, and it takes no requests for the restart (at least 5 seconds, plus start and reconnect). Other nodes with the same model keep serving. |
| Inference node, `in-place-with-maintenance` | The node serves for the grace period of 3 minutes, then its models stop. After the update they start again by themselves. Loading takes seconds to minutes, up to 30 minutes for a large model. |

- The API gateway sends a request only to nodes that are connected, so a model on
  two nodes stays reachable during a node's step. It does not hold requests back
  while a node reconnects, and it does not repeat a request that a dropped
  connection cut off.
- With one node per model, every step is a gap for that model.

What the run adds for this:

- **The start dialog says it before the click:** how many control plane steps and
  node steps are expected (from the roadmap), which models run on one node only, and
  which nodes need maintenance.
- **The durations are measured.** `machine-e2e` sends requests through the API
  gateway during its run and records the gap of each step, so the dialog can name a
  real number.

Finding, outside this proposal: `docs/architecture/inference-mesh-connectivity.md`
says a node's models keep serving through the restart of an `in-place` update. That
holds for the model containers, not for requests through the API gateway.

## Retries and timeouts

An update step has two halves, and the switch is the line between them:

- **Before the switch, nothing on the machine has changed.** The step downloads
  files and images while the installed release keeps running. A failure here is
  mostly a network matter, and trying again costs only time.
- **After the switch, a failure means the new release did not work on this
  machine.** The step goes back by itself. A second try would run the same release
  on the same machine and very probably fail the same way, and each try costs a
  restart or a stop of the models.

From this, the rules:

| | Rule |
|---|---|
| Downloads (the control plane's images, a node's files) | The step tries again by itself, with a growing wait, for a limited time (about 15 minutes). The panel and the log show each try: "Download failed. Next try in 40 s (try 3)." One error report for the streak. |
| The switch and everything after it | Never tried again. The step goes back, and the run ends as `failed`. A person reads the error report. |
| The run | Passive. It repeats no step, also not one that failed before its switch. All retries are inside the step, so a step by hand behaves the same. |
| The release server cannot be reached | The run asks again for 10 minutes ("How a run ends"). |
| A node goes offline during its step | The run waits until the step's deadline, then the step ends as `failed` and its pin is withdrawn. |

Every wait has a limit, and the step that waits enforces it:

| Wait | Limit |
|---|---|
| A download | A stall limit, not a total one: a slow link is fine while progress arrives. With no progress for about 5 minutes the try fails, and the retry rule applies. For the control plane's images, progress is one finished image. |
| The database migrations | A total limit that the target release sets for its own migrations (about 30 minutes by default). They run while the installed release still serves, so ending them changes nothing for the users. |
| The health check after the switch | As today: 5 minutes for the control plane, 120 seconds for an inference node, then the step goes back. |
| A node's maintenance | As today: the grace period of 3 minutes. |
| "Queued" (the update job has not started) | A short limit (about 2 minutes), then the step fails with nothing changed. |

- **The step ends itself.** The update job or the node enforces each limit and cleans
  up. The run never declares a step failed that may still be running; it reads the
  outcome.
- **Every wait shows its deadline.** The answer of `runs/get` carries it, and the
  panel says "no progress since 09:20, fails at 09:25". After the deadline the panel
  shows the failure with its error report, never an endless "running".
- The numbers above are starting points. The builder takes the real ones from
  measurements.

## What is stored

Checked with the rule "extend existing data structures" (`CLAUDE.md`). One new table
is added, `software_update_runs`. The human approved it on 2026-12-04.

Where the update history lives today. Every one of these stays and stays the only
home of its facts; the run copies none of them:

| Structure | Holds |
|---|---|
| `control_plane_software_update_requests` | One row per update request of the control plane: from which release to which, who, when, how it ended, its message and error report. |
| `inference_node_software_update_requests` | One row per update request of an inference node: the release, `from_version`, who, when, whether it entered maintenance, how it ended (`outcome`, `outcome_message`, `finished_at`, `error_report_id`). |
| `software_update_notices` | One row per phase a node reported during an update. |
| `desired_inference_node_lifecycle_manager_releases` | The release pinned for a node now. Not history. |
| `state/update-status.json` and `state/updates/<request_id>.log` on the machine | The live phase and the log of the control plane's update job. |
| `control_plane_audit_log` | That a control plane update was requested, and by which key. |

The run adds only facts that have no home today: that somebody consented to take
every step, the consent for maintenance for all of them, the request to stop, and
how the run as a whole ended.

**New: `software_update_runs`** ("an operator's consent to take every offered update
step, and how that ended").

| Column | Meaning |
|---|---|
| `software_update_run_id` | The run's id. |
| `requested_by_user_id`, `requested_at` | Who gave the consent, and when; the user is NULL for a control plane API key, as on the update request rows (the audit entry names the key). |
| `accept_maintenance` | The consent for maintenance. |
| `accept_next_major_release` | The consent to take the one major release the start dialog showed. |
| `stop_requested_at`, `stop_requested_by_user_id` | The request to stop after the current step; NULL without one. |
| `finished_at`, `outcome` | NULL while the run is active; then one of the five outcomes (a check constraint). |
| `outcome_message` | Operator text for what only the run knows: the machines an `incomplete` run left out, or why the run itself could not continue. NULL when a step failed: the step's row holds that message. |
| `error_report_id` | The report of a failure of the run itself. NULL when a step failed: the step's row holds that report. |

At most one run is active: a partial unique index on the rows with no `finished_at`.

No fact is stored twice:

- **The steps are not in the run's row.** Which machine, from which release to which,
  when, and how each step ended is read from the request rows that carry the run's
  id.
- **A step's failure stays on the step.** A run that ended `failed` because of a step
  stores only the outcome; `runs/get` reads the message and the error report from
  the step's row.
- **Who asked stays on the run.** A request row made by a run leaves
  `requested_by_user_id` NULL and carries `software_update_run_id`; the person is
  read through the run. A request by hand carries the person and no run. A row never
  has both.
- **`accept_maintenance` and `enter_maintenance_before_switch` are two facts:** what
  the operator allowed for the run, and what one node's update did.
- **A node's stored outcome is a decision, not a copy of the notices.** The notices
  stay the record of what the node reported. The outcome is what the control plane
  concluded from them and from the node's connection, written once, as the control
  plane's request row does it for the update job's status file.

Existing structures considered, and why each does not fit:

- **`control_plane_software_update_requests` and
  `inference_node_software_update_requests`:** each row is one request for one
  machine. A run exists before its first step and between steps, when no request row
  is open, and its consent and stop request belong to no single step.
- **`control_plane_audit_log`:** records that something was done. No code may re-read
  it to decide what to do next.
- **Redis:** not authoritative. A run must survive every restart.
- **The update job's status file:** it is one machine's file about one step, and the
  control plane is stateless.

**Extended:** `control_plane_software_update_requests` and
`inference_node_software_update_requests` each get the nullable column
`software_update_run_id`: the run that made the request, NULL for a request by
hand. This is how a run's steps are found.

Already extended: `inference_node_software_update_requests` has `from_version`,
`outcome`, `outcome_message`, `finished_at` and `error_report_id`, and the pin in the
desired state and `SoftwareUpdateNotice` each carry the request's id ("First: a step
has a definite outcome").

Finding, outside this proposal: `desired_inference_node_lifecycle_manager_releases`
holds the release, the manifest digest, the maintenance flag, who and when of a
node's newest request a second time. The pin carries the request's id, so that row
can point at its request row and drop those columns.

The start, the stop request and the end of a run are audited. Each step is audited as
an update request (`inference-node.request-software-update` for a node).

## The API

Command-oriented routes in the existing `software-updates` domain. Every route is an
MCP operation.

| Route | Does |
|---|---|
| `POST /api/v1/software-updates/runs/start` | Starts a run. Body: `accept_maintenance`, `accept_next_major_release`, `dry_run`. Answers the run's id. With `dry_run` it changes nothing and answers what the run would do first and which machines it would leave out. Refused with 409 while a run is active or a control plane update runs. |
| `POST /api/v1/software-updates/runs/stop-after-current-step` | Asks the active run to stop. Body: `software_update_run_id`. Interrupts nothing and undoes nothing. |
| `GET /api/v1/software-updates/runs/get` | One run by its id, with its steps (below). |
| `GET /api/v1/software-updates/runs/list` | The runs, newest first, without their steps, paged (`limit`, a cursor), with `total`. The first row is the active run when there is one. |

The dialog before the start reads `runs/start` with `dry_run`. The two table routes
do not answer everything it needs: they carry no `update_method` and no reason code,
and "not connected" hides a reinstall verdict.

`runs/get` answers what the page draws. The backend assembles it from the request
rows, the node's notices and the update job's status. The frontend computes nothing.
Field names follow the existing update routes (`from_version`, `target_version`).

```yaml
software_update_run_id: 0b7e...
requested_at: 2026-12-04T09:12:03Z
requested_by: admin@example.com
accept_maintenance: true
accept_next_major_release: false
outcome: null                      # active; then up-to-date, incomplete, failed, stopped,
                                   # stopped-before-major-release
outcome_message: null
error_report_id: null
stop_requested_at: null
waiting_for_release_server_until: null
steps:                             # the run's update requests, in the order they were made
  - step_number: 1
    machine_kind: control-plane    # or inference-node
    machine_name: cp-1             # the machine's hostname, or the node's name
    from_version: 5.10.2
    target_version: 5.10.4
    outcome: healthy               # null while it runs; then healthy, failed, rolled-back
    requested_at: ...
    finished_at: ...
    outcome_message: null
    error_report_id: null
  - step_number: 2
    machine_kind: inference-node
    machine_name: node-a
    from_version: 5.10.2
    target_version: 5.10.4
    outcome: healthy
  - step_number: 3
    machine_kind: control-plane
    machine_name: cp-1
    from_version: 5.10.4
    target_version: 5.11.3
    outcome: null
    phases:                        # only for the step that runs
      - {phase: downloading, state: running, progress: {completed: 4, total: 11, unit: images}}
      - {phase: migrating, state: waiting}
      - {phase: switching, state: waiting}
      - {phase: verifying, state: waiting}
    deadline_at: 2026-12-04T09:41:00Z
    control_plane_answers_again_by: null   # set before the switch
    console_log_stream_id: null    # a node's step, when the node sends its update log
left_out:                          # machines the run cannot update, as of now; null once it ended
  - machine_kind: inference-node
    machine_name: node-b
    reason_code: reinstall-required
    message: "Releases before 5.4.0 cannot update in place. ..."
expected_later_steps:              # the roadmap: the release server's information, never a step
  - {machine_kind: control-plane, target_version: 5.12.1, crosses_major_version: false}
  - {machine_kind: control-plane, target_version: 6.0.2, crosses_major_version: true}
newest_version: 6.0.2              # the release server's information; not a target
```

- **The steps to come are the roadmap.** The platform does not know them: only the
  release server knows the path. Its answer names the control plane's expected later
  releases, and `runs/get` passes them on as `expected_later_steps`. The page draws
  them in grey below the running step, with "then the inference nodes" after each,
  and a line where the run stops before a major release. The roadmap can change
  from one answer to the next, and the loop never reads it.
- **Phases are shown for the running step only.** The update job's status holds its
  current phase, not a history, and a finished step needs none: it shows its outcome
  and its duration, and its log stays readable.
- **The two phase vocabularies stay.** A control plane step shows the update job's
  phases, a node step the node's. The backend gives each phase one of four states
  (`waiting`, `running`, `done`, `failed`), so the page draws both the same way.

## What the release server adds

One addition to the answer of `get-next-update`, on each `control_planes` entry.
Readers on both sides are tolerant, so the contract grows without a new version
(`docs/proposals/update-api.md`):

```yaml
control_planes:
  - machine_id: 3f6c2a9e-...
    next_release: 5.10.4
    expected_later_releases: [5.11.3, 5.12.1, 6.0.2]   # information only
```

- **`expected_later_releases`** is the roadmap: the releases the release server
  expects this control plane to take after `next_release`, in order, as its rules
  stand now. It is information only, like `newest_release`. No code installs from it
  or decides with it. An update request that names one of these releases is refused
  like any other release the release server does not offer now.
- An answer without the field (an older release server, a mirror) gives a run
  without a roadmap: the panel then says "Then: ask for the next step". Everything
  else works, the stop before a major release included.

## The page

The Updates page keeps its two tables. Two things are added. Both are always drawn.
While a run is active, the whole browser shows only the run ("The update view").

**The button "Update all"** at the top right of the page. With nothing offered to
any machine it is disabled, with the info text "Everything is up to date". While a
run is active it is disabled with "An update run is active".

A click opens the dialog. Each section is always there; an empty one says "None".

```
Update all                                                        [x]

The platform takes every update step that is offered, one after
the other. Inference nodes that are behind go first, then the
control plane, then the inference nodes again.
Until it ends, the platform shows only the update. You can close
the browser. The update continues.

First step        Control plane  5.10.2 -> 5.10.4
Then (expected)   5.11.3, 5.12.1
Stops before      6.0.2 (major release). Start again to take it.

Needs maintenance (models stop during the update)
  node-a          GPU driver interface changes in 5.11

Not updated by this run
  node-b          Reinstall needed: releases before 5.4.0 cannot
                  update in place.
  node-c          Not connected.

[x] Inference nodes may go into maintenance when their update
    needs it, also in a later step.
[ ] Take the major release 6.0.2.   (disabled: it is not the next
    step of the control plane)

                                        [Cancel]  [Start update]
```

**The run panel** above the two tables. It shows the active run, or else the newest
one. Before the first run it shows "No update run yet".

```
Update run   started 09:12 by admin@example.com        [Stop after this step]

 ok  1  Control plane   5.10.2 -> 5.10.4                 healthy, 3 min
 ok  2  node-a          5.10.2 -> 5.10.4                 healthy, 2 min
 >>  3  Control plane   5.10.4 -> 5.11.3                 running, 2 min
          ok  Download      11 of 11 images
          >>  Database      migrating
          --  Switch
          --  Health check
     ..  Inference nodes  -> 5.11.3                      expected
     ..  Control plane    -> 5.12.1, then the nodes      expected
     ||  Stops here. Next is the major release 6.0.2.

 Not updated by this run:  node-b (reinstall needed)   node-c (not connected)

 +--------------------------------------------------------------------------+
 | 09:17:41 pulled api-gateway (9 of 11)                                    |
 | 09:17:55 pulled frontend (11 of 11)                                      |
 | 09:17:56 database dump written (412 MB)                                  |
 | 09:17:58 migration 0231 ... ok                                           |
 | 09:18:02 migration 0232 ...                                              |
 +--------------------------------------------------------------------------+
```

- **States are never color alone:** each row has an icon and a word (WCAG 2.2 AA).
- **"Stop after this step"** is disabled, with the reason, when no run is active or a
  stop is already requested.
- **The log window** is about 6 lines high, follows the newest line, and opens to
  full height on a click. It shows the log of the running step, or of the step the
  operator selects. It is the existing `ConsoleLogPanel`.
- **Time is always moving.** The running step and its running phase each show the
  time since they started, counted up every second by the page.
- **While the control plane switches,** nothing can answer. The last answer before
  the switch carries `control_plane_answers_again_by`. The page then shows "The
  control plane is restarting: 2:14. It answers again by 09:24." The timer keeps
  counting and the page keeps asking. After that time it shows a failure with the
  next step, never an endless spinner. This is the rule of
  https://github.com/onprem-ai/platform/pull/14, used for the whole run.
- **A failed run** keeps its panel: the failed step is open, with its message in the
  `Cause:` / `Fix:` / `Report:` layout, the link to the error report, and its log.
- **Earlier runs** are in a history dialog, like the tables' histories.

### The update view

During a run, parts of the platform restart, and a person who moves around in the
pages meets errors that are no errors. So while a run is active, the platform shows
only the run:

- **One page, no menu.** The browser shows the run panel on the whole page: the step
  list with the roadmap, the timers, the log window and "Stop after this step". The
  menu, the other pages and the two tables are not drawn. This is a conditional
  element, asked for by the human who directs the UI.
- **For every person and every browser.** The control plane says that a run is
  active, and the frontend's frame asks for it when it loads and every 30 seconds.
  A person who opens any address of the platform, or reloads, lands in the update
  view. So does a person who signs in during a run.
- **Read-only without the permission.** A person who may not start an update sees
  the same view; "Stop after this step" is disabled with the reason.
- **It covers the whole run,** the inference nodes' steps included: a node that
  restarts gives the same false errors on its own pages.
- **The page loads itself again after a control plane step.** The pages in the
  browser belong to the release that served them. When the control plane answers
  again and names another release than the one the page was loaded from, the page
  reloads once and comes back in the update view. After a node's step nothing in the
  browser has changed, so nothing reloads.
- **The page never reloads while nothing answers.** A reload by hand during the
  control plane's restart shows the browser's own error page until the control plane
  is back; the platform cannot draw anything at that moment.
- **When the run ends, the view stays** and shows the result, with the button "Back
  to the platform". A failed run shows its failed step, the message and the link to
  the error report there. A reload after the end opens the normal pages; the Updates
  page then shows the same run in its run panel.
- **The API and MCP stay open.** The view is for people in a browser. A program is
  refused only what a run refuses anyway: another update request.

The page reads `runs/get` every 2 seconds while a run is active, as the control
plane's card does today. No new Socket.IO channel is needed: the control plane's
steps can only be polled anyway, because the connection drops during the switch. A
node's log lines arrive over the existing console log channel.

## The live detail

The log window and the download progress need new reporting in the two update
mechanisms.

### The log

| Step | Source today | Proposed |
|---|---|---|
| Control plane | `state/updates/<request_id>.log` on the machine. The update-sidecar answers its last 5 lines. | The update-sidecar answers the log from a byte offset (bounded size). A new read route `control-plane/software-updates/read-log` passes it on. The log is complete after the restart, because it is a file that the update job writes. |
| Inference node | Only the notices: one phase and one message each. | The node's updater sends its log as a console log stream with the source `CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE` (already in the contract, without a producer) and the update request's id as `operation_reference`. The stream gets replay and its archive from the existing machinery. |

Until a node runs a release that sends its update log, the window shows the node's
notices as lines. They always exist.

The control plane's log does not go into `console_log_streams`: that table's rows
belong to an inference node, and the log's home is already the update job's file.

### Download progress

| Step | Today | Proposed |
|---|---|---|
| Control plane images | `compose pull --quiet`: no progress. | The update job pulls the images one after the other and reports "image 4 of 11" with the image's name, in the status file and the log. Bytes per image are not proposed: the output of docker and podman differs and changes. |
| Inference node files | Each file is read whole into memory; the notice names the file. | The node downloads each file as a stream to disk and reports `completed_bytes` and `total_bytes` (two new fields on `SoftwareUpdateNotice`, at most one notice per 2 seconds). The page shows a bar and a rate, as it does for model downloads (`observed_progress.py`). |

### Which release brings what

The code that carries out a step is not always the newest:

- **A control plane step** is carried out by the target release's update job. So the
  image counter, the phase timeouts and the full log work from the first update to a
  release that has them.
- **A node step** is downloaded and installed by the node's installed release. So a
  node sends its request id, its update log and its byte progress only from the
  second update on. The first one is matched by time and shows the notices.

## Errors

- A step's failure is the step's own, classified and reported as today. The run
  shows the step's message and error report id on every surface: the panel, the
  `runs/get` answer and the toast. A node's step gets its report id as a column, not
  only inside the notice's text.
- A failure of the loop itself (an exception, a broken invariant) is unexpected:
  `record_error_report`, and the run ends as `failed` with the report's id.
- A stop the operator can resolve (the release server cannot be reached, the settings
  are not in the config file, a node went offline during its step) carries the
  operator message of the existing refusal, with where to fix it and "then start the
  update again". Each also leaves an error report, as every visible failure does.
- The run never retries a failed step by itself.

## Plan

Each step is useful on its own and needs the ones before it.

0. **The release server** answers `expected_later_releases`. Its code is not in this
   repository; the contract in `docs/proposals/update-api.md` gets the field. No
   other step waits for it: a run without the field has no roadmap, nothing else.
1. **Definite outcomes for a step** ("First: a step has a definite outcome"). The
   stored outcome of a node's request exists in the code
   (`docs/architecture/updates.md`). The proposal adds the node repeating the request
   id and a timeout for every phase of the update job.
2. **The run.** The table, the loop, the four routes, the refusals, the audit
   entries, the recovery before a run, the button, the dialog and the run panel. The
   log window shows what exists: the update job's last lines and the node's notices.
   This step removes the repeated clicks. `docs/architecture/updates.md` and D6 of
   `docs/proposals/update-api.md` get their new wording in the same change, and the
   operator guide for updates describes the run.
3. **The log.** The update-sidecar's log read with an offset and its route; the
   node's update log as a console log stream.
4. **Download progress.** The image counter of the update job; the streamed node
   download with byte progress.

Tests:

- The loop's decisions, as a table of facts and the one action each must give
  (rule 1 to 7), including a restart between any two actions.
- A node's outcome: every case of the table in "First: a step has a definite
  outcome", including `failed` then `healthy`, a failure with no last notice, and a
  node that disconnects during its update.
- The refusals: a second run, a request by hand during a run, a run during a control
  plane update.
- A run across a control plane step that goes back: the run's row is there after the
  restore, and the run ends as `failed`. A run started with an interrupted update on
  the machine: its row is there after the recovery.
- `machine-e2e`, fresh-install mode: a scratch release server offers two control
  plane steps and a node step, and one run takes all three.

## Left to the builder

- The loop's place in the backend and how exactly one control-plane backend instance
  takes a pass at a time (a row lock on the run is the plain pattern).
- The value of each deadline and timeout, from the timeouts in the code.
- How the backend lets the update job's recovery finish before a run starts.
- The permission of `runs/start` and `runs/stop-after-current-step`: the permissions
  the two update requests ask for today.
- Installations with more than one control-plane machine: the loop uses the control
  plane's update request as it is; what it reads as "the control plane's step ended"
  must cover every machine.
- The exact wording of the operator texts.

## Decided by the human

2026-12-04, in the review of this proposal:

- The new table `software_update_runs`.
- The order: inference nodes that are behind catch up first, then the control plane
  takes its next step.
  Accepted with its cost: each node has one interruption per control plane step
  ("What a client of the inference API sees").
- The one consent for maintenance covers every step of the run.
- The roadmap of expected steps, from the release server.
- A run stops before a major release; a new start with consent takes it. The platform
  reads the major release from the version.
- Retries only before the switch, inside the step. The run is passive.
- While a run is active, the browser shows only the update view, without the menu,
  with running timers.

## The cold reads

Run 2026-12-04, each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| The routes as first drafted: `start-run`, `stop-run`, `runs/get` (with `silent_until`, `left_out`), `runs/list` | Correct: one run walks the machines one release step at a time, the caller chooses no target, one at a time. For the tasks: "update everything" is the start call, with the note that left-out machines stay behind; "control plane only, one step" is not this interface; "abort and undo" does not exist, and stop is probably between steps. Questions: is there a preview; what `accept_maintenance: false` does; whether stop interrupts or undoes; what `silent_until` means; `incomplete` against `failed`. | Passes with gaps. Closed in the interface: `dry_run` on the start call; the stop call is named `runs/stop-after-current-step`; `silent_until` is `control_plane_answers_again_by`; `outcome_message` names what an `incomplete` run left out. The routes moved under `runs/`. |
| The table `software_update_runs` with the run id column on both request tables | Correct: one row is one "update everything" operation, and the request rows point back to it. Unsure: `accept_maintenance` (consent to downtime, or "proceed during a maintenance window"). Questions: is one active run enforced; who may request a stop with an API key; `incomplete` against `failed`; who ends a run after a crash. | Passes with gaps. Closed: a partial unique index allows one active run; `outcome` has a check constraint; the user columns are NULL for a control plane API key, as on the request rows. `accept_maintenance` keeps its name, because it is the existing word of the single update request with the same meaning. A run needs nobody to end it after a crash: the loop continues from the facts. |

| The release server's answer with `next_release_crosses_major_version` and `expected_later_releases`, and `runs/start` with `accept_major_release` | Correct: the flag marks the next step as a major release and triggers the consent; the list is a preview, and a client may not install from it; without the consent the run ends as `stopped-before-major-release`. Main ambiguity: whether the consent covers one major release or every one on the path. | Passes with one gap. Closed in the name: `accept_next_major_release`, one major release per start. After the read, `next_release_crosses_major_version` was removed and `expected_later_releases` became a plain list: the platform reads the major from the version, as it already does for `update_required`. |

The reshaped routes and the new columns of the node's request row are read cold
again when they are implemented, as the rule asks for every changed interface.
