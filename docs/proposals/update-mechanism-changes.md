# Changes to the two update procedures for the update run

Status: proposed 2026-12-05. Nothing of it is in the code. Each change is decided on
its own.

The control plane records how each update step ended
(`docs/architecture/updates.md`, "How an inference node's update ends"). That record
observes the two update procedures, the control plane's update job and the inference
node's updater, and changes nothing in them. The update run
(`docs/proposals/update-run.md`) needs more from them than they do today: a step that
ends for good, a notice that names its step, a limit for every wait, and a `healthy`
the next step can rely on.

This document proposes the five changes to the procedures that the run wants. Each
one changes a procedure that works today, so each names what it changes, why the run
wants it, and what could go wrong.

## 1. The inference node repeats the request id in its notices

**What it changes.** The pin in the desired state carries the request's id
(`LifecycleManagerReleaseSpec.software_update_request_id`), and the notice has a field
for it (`SoftwareUpdateNotice.software_update_request_id`). The inference node fills
that field: its updater keeps the id with the pin it handles, and every notice of that
update names it. The notices after the switch come from the new process (the pending
switch watch sends `healthy` or `rolled-back`), so the id is also kept in the record
the switch leaves for the new process. The contract does not change: both fields are
in the part that never breaks.

**Why the run wants it.** Today a notice belongs to the open request by its time, with
the node's clock against the control plane's. The control plane already matches a
notice that names a request to that request only, and a notice that names a request it
does not hold to none. With the id in every notice, the match is exact, also after a
database restore (a request the restored database does not hold) and after a node
moved to another control plane.

**What could go wrong.**

- **A pin with another request id is a new pin.** The updater compares pins as a whole
  to decide whether the pin it waits with is still the one in force. With the id in the
  pin, a new request for the same release (after a failed one) is a new pin: an update
  that waits for its maintenance ends that maintenance and starts again. This is the
  meaning a new request should have, but it is a change of behavior and needs its test.
- **Nodes of earlier releases do not send it.** Their notices stay matched by time, so
  the control plane keeps both ways. A node sends the id only from the update after the
  one that brought the change, because the installed release carries out the update.
- **A lost id after the restart.** If the record the switch leaves does not carry the
  id, the `healthy` or `rolled-back` notice after the restart names no request and is
  matched by time, as today. Nothing breaks, but the exact match is lost exactly where
  it matters most.

## 2. A failed update and the deadline withdraw the pinned release

**What it changes.** Today only a `rolled-back` notice withdraws the pin (the pin's
`rolled_back_at`), and the control plane then sends the node a desired state without
it. With this change, the control plane also withdraws the pin when a request ends
`failed`: at its deadline, and, if it is decided so, after a `failed` notice that no
`healthy` follows within the node's health window. The withdrawal and the outcome are
written together, and the node is sent its new desired state on whichever
control-plane backend instance holds its management stream; the pin records that the
node was told, so a send that failed is made again until it succeeds. The pin's column
`rolled_back_at` keeps its name, or a new column is added beside it. A column is never
renamed: the release that runs before the switch, or after a rollback, cannot read a
new name.

The same change refuses a second request for a node while its request is open. Today
a new request is accepted at any time, and the open request ends `replaced`. With a
step that ends for good, a request by hand during a run's step would take that step's
pin from under it; the refusal (HTTP 409 with its own refusal code, the message naming
the release the node is being updated to and what to do) keeps the step's pin until
the step has an outcome.

**Why the run wants it.** A step must end for good. Today, after `failed` and after the
deadline, the pin stays, and the node tries the same release again with every desired
state it receives (the first one of each connection included). A node could update, or
go into maintenance, after its run's step ended as `failed`, and the run would take
its next step next to it.

**What could go wrong.**

- **The node no longer retries by itself.** A failure that a later try would fix (a
  network failure during the download, a release server that answered late) now ends
  the update until an operator requests it again. Today the next desired state retries
  it without anybody noticing.
- **A withdrawal that races the switch.** The deadline can pass while the node is about
  to switch. The node handles one pin at a time, so the withdrawal waits for the step in
  progress; a node that switched already reports `healthy` or `rolled-back` after the
  request ended `failed`, and the record says `failed` for a node that runs the new
  release.
- **The node must hear of it.** A withdrawal that is written but not sent leaves the
  node with the pin it has. A node in the `update_required` state receives only the
  pin-only desired state, which today has no way to say "no pin"; that case needs its
  own answer before this change.
- **The refusal takes away today's retry.** After a `failed` notice the request stays
  open until it has an outcome (up to 30 minutes), and a refusal would block the
  operator's way to try again for that time. The refusal belongs with the withdrawal:
  only when a `failed` notice ends the request at once does it block nothing. Two
  requests that arrive together need a lock on the node's row, taken after the calls
  to the release server, so it is never held across the network.

## 3. Time limits in the control plane update job

**What it changes.** The update job has a limit for its health wait only (5 minutes,
then it goes back). This change gives every long phase before the switch a limit of
its own:

| Phase | Limit |
|---|---|
| Image download | 60 minutes |
| Database save (the dump before the switch) | 30 minutes |
| Database migration | 30 minutes |

At a limit, the update job ends the phase: it removes the migration container and ends
the database sessions it started, and the step ends `failed` with nothing switched.
A reached limit is an unexpected failure: the update job writes an error report, and
the operator message names it. The forced end applies only to the limited phases; the
switch and the health wait keep their own rules.

**Why the run wants it.** The run waits while a control plane update runs. A download,
a dump or a migration that hangs holds the step without end today, and the run with
it. With a limit for every wait, every step ends, and the page can show its deadline.

**What could go wrong.**

- **A limit that is too short fails a slow but healthy update,** for example a large
  database on slow storage. The values are starting points; the real ones come from
  measurements.
- **Ending a migration in the middle.** A migration that is not one transaction can
  leave a part done. Ending it is safe only when the database is then put back from the
  save taken before the migrations, as an update that goes back does; the forced end
  must lead to that.
- **Ending the wrong sessions.** The update job ends only the sessions it started; a
  rule that ends sessions by any wider test (a user, an application name shared with
  the running release) could cut off the release that still serves.

## 4. A stricter, deterministic "healthy"

**What it changes.** Each procedure decides `healthy` from its own check today: the
update job's health wait for the control plane; for a node, the new release passes its
health window and the node sends a `healthy` notice. The control plane's record then
stores `healthy` when it sees the node connected on that release with that notice, or
for 150 seconds without it (a notice that was lost); that rule belongs to the record,
not to the node's procedure. This change makes `healthy` a list of conditions that all
hold:

- **The control plane:** the database is connected, the API answers with the new
  release, and every container that must be healthy is healthy.
- **An inference node:** the new release runs, the node is connected, and the control
  plane sees the new release in the node's report.

**Why the run wants it.** The run takes the next step when a step ended `healthy`. A
`healthy` that holds while a container is still starting, or before the control plane
has the node's report, lets the next step start on a machine that is not fully back.

**What could go wrong.**

- **More updates go back.** A condition that is slow to hold (a container that needs
  long to start) fails the health wait and rolls back an update that would have worked.
  Each condition needs its own time within the health window.
- **The node's check depends on the control plane.** "The control plane sees the new
  release" is a fact of the control plane, not of the node: the node's health window
  would wait on its connection, and a control plane that is not reachable during the
  window would roll the node back.

**Open question.** Whether a model that does not start again after the update counts
against `healthy`. It is recorded as open: a model can fail for reasons the update did
not cause, and rolling back an update for it may not help.

## 5. The control plane update's outcome is recorded without a page open

**What it changes.** The control plane records how its own update ended
(`control_plane_software_update_requests.outcome`) when its status route reads the
update job's status, and when a new update of the control plane is requested. Nobody
reads the status while no page is open, so the outcome waits for the next reader. With
this change, the periodic pass that decides inference node requests also reads the
update job's status every 5 seconds and records the finished update, and the update
whose job is gone, through the same conditional update the status route uses.

**Why the run wants it.** The run takes its next step when the control plane's step
ended. A run is meant to go on without a page open; with the outcome written only by a
page, the run waits for an operator to look.

**What could go wrong.**

- **An unreachable update job is a wait, not a defect.** The update job restarts the
  control plane, so the pass cannot read its status during the switch, and during a
  restart of the machine. A failed read must not write an error report for each pass,
  and must not close the update: it is retried at the next pass, and only a streak of
  failures that outlasts the update's own limits writes one report.
- **Closing an update too early.** "The update whose job is gone" closes an update
  without an outcome. The pass sees the job's state more often than a page does, also
  in the moments between the job's end and its status being written; the rule must
  close an update only when its job is gone for good.
- **Two writers.** The status route keeps recording too. Both write through one
  conditional update, so one outcome is stored, but a test must hold that the route and
  the pass agree on every status they can read.
