# Software Update Step Outcomes Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every software update request of an inference node gets a stored, definite outcome, and every wait of an update step ends by itself, so that an update run can later decide "this step is healthy, take the next one".

**Architecture:** The inference node's request row gets the outcome columns the control plane's request row already has. The control plane decides the outcome once, from the node's reported release, its notices and a deadline, in one module that three callers use (notice ingest, node hello, a periodic runner). The pin and the notices carry the request's id so a notice belongs to exactly one request. The control plane's update job gets a limit for its migration and download phases.

**Tech Stack:** Python 3 (FastAPI, SQLAlchemy async, Alembic, Pydantic), Protobuf, Go (lifecycle manager, `onprem-ai-ctl`), Vue 3 + TypeScript.

**Spec:** `docs/proposals/update-run.md`, sections "First: a step has a definite outcome" and "Retries and timeouts". This is part 1 of 4 of that proposal's plan. Parts 2 to 4 (the run, the log, download progress) get their own plans.

## Global Constraints

- Follow `CLAUDE.md` of the repository. The rules that bite here: no invented values (no "unknown" outcome; NULL means open), error transparency, one function writes an error report (`record_error_report`), naming consistency, tolerant readers for everything two releases read, no emojis, no customer or machine names.
- The platform compares no releases as older or newer. This plan compares a node's reported release with a request's release for equality only.
- The contract only grows: new Protobuf fields, no renumbering. A node or control plane without the new fields must still work.
- Outcome vocabulary, exact: `healthy`, `failed`, `rolled-back`. NULL while the request is open.
- An open request of a node is: the request row the node's pin row points at, with `outcome IS NULL`. Rows written before this change are never open.
- Paths: backend = `planes/control/backend`, node = `planes/inference/lifecycle-manager`, ctl = `planes/control/ctl/internal`, frontend = `planes/control/frontend/src`.
- Tests and gates run on the Linux dev server, never on the macOS laptop: push the branch, check it out in a worktree there, run `dev/gates.sh <gate>`. A gate that did not run is not a pass.
- Commit subjects: Conventional Commits with the repository's scopes (`contracts`, `control-plane-backend`, `lifecycle-manager`, `frontend`, `software-updates` for ctl). Each commit body names the gates run and their result. Each commit carries the co-author trailer of `CLAUDE.local.md`.
- Every changed interface (column, Protobuf field, API field) is listed in the pull request text with a cold read (`.claude/skills/cold-read/SKILL.md`).

## Review Focus

1. **A node on a release without the request id in its notices.** Its notices arrive with an empty id. They must still close the open request, matched by time (`occurred_at >= requested_at`), as today. Test in Task 4.
2. **A late notice of an earlier attempt.** A `failed` or `rolled-back` notice that names request A arrives after the operator made request B. It must not close B or withdraw B's pin. Test in Task 4.
3. **`failed` followed by `healthy` for one attempt.** The node can send both (`consumer.go` 496, 503). The request must end `healthy`, not `failed`. Test in Task 4.
4. **A node that reconnects on its old release during the update.** A hello that reports the old release must neither close the request nor count as failure before the deadline. Test in Task 4.
5. **Two control-plane backend instances decide at the same moment.** The outcome is written once: the second writer changes nothing and writes no second error report or audit entry. Test in Task 4.

---

### Task 1: The contract carries the request's id

**Files:**
- Modify: `contracts/proto/onprem_ai/platform/v1/inference_management.proto` (messages `LifecycleManagerReleaseSpec` at 608 and `SoftwareUpdateNotice` at 1886)
- Regenerate: `contracts/gen/go/...`, `contracts/gen/python/...` and the copies under `planes/control/backend/onprem_ai/` and `planes/control/api-gateway/onprem_ai/`

**Interfaces:**
- Produces: `LifecycleManagerReleaseSpec.software_update_request_id` (string, field 4) and `SoftwareUpdateNotice.software_update_request_id` (string, field 4). Empty string means "not stated".

- [ ] **Step 1: Add the two fields**

```proto
// In LifecycleManagerReleaseSpec:
  // The id of the software update request that pinned this release, so the node's
  // notices can name the request they belong to. Empty from a control plane that
  // does not state it.
  string software_update_request_id = 4;

// In SoftwareUpdateNotice:
  // The software_update_request_id of the pin this notice reports on, repeated
  // unchanged. Empty from a node that does not state it.
  string software_update_request_id = 4;
```

- [ ] **Step 2: Regenerate and check**

Run: `contracts/gen/generate.sh go && contracts/gen/generate.sh python && contracts/gen/generate.sh go --check && contracts/gen/generate.sh python --check`
Expected: exit 0, generated files changed for both languages.

- [ ] **Step 3: Run the gate**

Run: `dev/gates.sh contracts-compatibility`
Expected: PASS (two fields added, nothing broken).

- [ ] **Step 4: Commit**

`feat(contracts): carry the software update request id in the pin and its notices`

---

### Task 2: The columns

**Files:**
- Create: `planes/control/backend/migrations/versions/0137_update_request_outcome.py`
- Create: `planes/control/backend/tests/control_plane/test_migration_0137.py` (pattern: `test_migration_0125.py`)
- Modify: `planes/control/backend/control_plane/models.py` (1319-1340, 1375-1403, 1406-1436)
- Modify: every reader and writer of `rolled_back_at`: `desired_state.py:722,818`, `inference_nodes.py:1992`, `software_updates/ingest.py:143,147`, `software_updates/routes.py:779`, and their tests

**Interfaces:**
- Produces, on `InferenceNodeSoftwareUpdateRequestRow`: `from_version: str | None` (String(64)), `outcome: str | None` (String(32)), `outcome_message: str | None` (Text), `finished_at: datetime | None`, `error_report_id: str | None` (String(64)). Check constraint `ck_inference_node_software_update_requests_outcome`: `outcome IS NULL OR outcome IN ('healthy', 'failed', 'rolled-back')`.
- Produces, on `SoftwareUpdateNoticeRow`: `inference_node_software_update_request_id: uuid.UUID | None` (the request the node named; NULL when it named none).
- Produces, on `DesiredInferenceNodeLifecycleManagerReleaseRow`: `inference_node_software_update_request_id: uuid.UUID | None` (the request that wrote this pin; NULL for a pin written before this change), and the column `rolled_back_at` renamed to `withdrawn_at`.

`withdrawn_at` replaces `rolled_back_at` because a pin is now withdrawn after `failed` too. Rename every occurrence in the same change; leave no alias. Update the column's comment: "The request for this pin ended failed or rolled-back. The control plane sends this pin no more; a new request clears it."

- [ ] **Step 1: Write the failing migration test**

`test_migration_0137.py`, following `test_migration_0125.py`: upgrade a database at `0136_drop_deploy_profile_index` that holds one request row and one pin row with `rolled_back_at` set, then assert:

```python
assert request_row.outcome is None and request_row.from_version is None
assert pin_row.withdrawn_at == the_rolled_back_at_written_before
assert pin_row.inference_node_software_update_request_id is None
# the check constraint refuses an invented outcome
with pytest.raises(IntegrityError):
    insert_request(outcome="unknown")
```

and that the downgrade restores `rolled_back_at` with its value.

- [ ] **Step 2: Run it to see it fail**

Run: `dev/gates.sh backend-pytest` Expected: `test_migration_0137` FAILS (revision not found).

- [ ] **Step 3: Write the migration and the model changes**

`revision = "0137_update_request_outcome"`, `down_revision = "0136_drop_deploy_profile_index"`. Use `op.batch_alter_table` as `0125_rolled_back_pin.py` does, and `batch_op.create_check_constraint` as `0123_inference_node_maintenance.py` does. The rename uses `batch_op.alter_column("rolled_back_at", new_column_name="withdrawn_at")`. Existing rows are not backfilled: their outcome is not known, so it stays NULL.

- [ ] **Step 4: Rename `rolled_back_at` everywhere and run the tests**

Run: `grep -rn "rolled_back_at" planes/ docs/ contracts/` Expected: no hit outside migration `0125` and `0137` and their tests.
Run: `dev/gates.sh backend-pytest backend-pyright` Expected: PASS, including `test_schema_verification.py` and `test_migration_graph.py`.

- [ ] **Step 5: Commit**

`feat(control-plane-backend): give the inference node update request its outcome columns`

---

### Task 3: The request names itself, refuses a second one, and is audited

**Files:**
- Modify: `planes/control/backend/control_plane/software_updates/routes.py` (handler at 646-804)
- Modify: `planes/control/backend/control_plane/desired_state.py` (pin spec built at 859-866 and in `build_software_update_pin_only` at 700)
- Modify: `planes/control/backend/control_plane/audit.py` (`AUDIT_ACTIONS` at 51), `docs/architecture/audit-log.md` (vocabulary at 78)
- Test: `planes/control/backend/tests/control_plane/test_software_updates.py`, `test_desired_state_builder.py`

**Interfaces:**
- Consumes: the columns of Task 2, the Protobuf field of Task 1.
- Produces: `open_software_update_request(database_session: AsyncSession, inference_node_id: uuid.UUID) -> InferenceNodeSoftwareUpdateRequestRow | None` in a new module `software_updates/request_outcomes.py`: the row the node's pin points at when its `outcome` is NULL, else None.
- Produces: refusal code `software-update-already-requested` (HTTP 409, header `REFUSAL_CODE_HEADER`).
- Produces: audit action `inference-node.request-software-update`, target kind `inference-node-software-update-request`.

- [ ] **Step 1: Write the failing tests** (in `test_software_updates.py`, with the `software_updates_api` fixture and `add_connected_inference_node`)

```python
async def test_request_records_from_version_and_pin_names_the_request():
    # node reports lifecycle_manager_version "5.10.2"; request 5.10.4
    assert request_row.from_version == "5.10.2"
    assert request_row.outcome is None
    assert pin_row.inference_node_software_update_request_id == request_row.inference_node_software_update_request_id
    assert pin_row.withdrawn_at is None

async def test_second_request_while_one_is_open_is_refused():
    assert response.status_code == 409
    assert response.headers[REFUSAL_CODE_HEADER] == "software-update-already-requested"
    assert "is being updated to 5.10.4" in response.json()["detail"]
    assert request_row_count == 1

async def test_request_after_a_closed_request_is_accepted():
    # the first request has outcome "failed"
    assert response.status_code == 200

async def test_request_writes_an_audit_entry():
    assert audit_entry.action == "inference-node.request-software-update"
    assert audit_entry.targets[0].kind == "inference-node-software-update-request"
    assert audit_entry.outcome == "succeeded"
```

In `test_desired_state_builder.py`:

```python
def test_pin_spec_carries_the_request_id():
    assert desired_state.lifecycle_manager_release.software_update_request_id == str(request_id)

def test_pin_written_before_the_change_carries_an_empty_request_id():
    assert desired_state.lifecycle_manager_release.software_update_request_id == ""
```

- [ ] **Step 2: Run them to see them fail**

Run: `dev/gates.sh backend-pytest` Expected: the six tests FAIL.

- [ ] **Step 3: Implement**

- The refusal goes after the existing refusal 2 (`software_update_unavailable_reason`) and before the manifest is fetched. Operator message layout: one line, then `Cause:` and `Fix:` ("Wait until the update ends. Its state is on the Updates page.").
- The decorator becomes `**admin_ui(audited("inference-node.request-software-update"))` and the handler calls `record_audit` before the commit, the way `control_plane_updates.py` 636-656 does, with parameters `version`, `manifest_sha256`, `enter_maintenance_before_switch`.
- `from_version` is `InferenceNodeRow.lifecycle_manager_version` at the time of the request.

- [ ] **Step 4: Run the tests**

Run: `dev/gates.sh backend-pytest backend-pyright` Expected: PASS, including `test_audit_refusals.py`.

- [ ] **Step 5: Commit**

`feat(control-plane-backend): name the request in the pin, refuse a second open request, audit it`

---

### Task 4: The control plane decides the outcome, once

**Files:**
- Modify: `planes/control/backend/control_plane/software_updates/request_outcomes.py` (created in Task 3)
- Modify: `planes/control/backend/control_plane/software_updates/ingest.py` (46-157), `domain.py` (`SoftwareUpdateNoticeRecord`, `software_update_notice_record_from_protobuf`)
- Modify: `planes/control/backend/control_plane/inference_nodes.py` (`register_connection` at 727)
- Test: `planes/control/backend/tests/control_plane/test_software_update_request_outcomes.py` (new)

**Interfaces:**
- Consumes: `open_software_update_request` (Task 3), the columns (Task 2).
- Produces, in `request_outcomes.py`:

```python
INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE = timedelta(minutes=30)
# A failed notice is final only when no healthy notice followed within the node's
# health window (120 s) plus a margin.
FAILED_NOTICE_SETTLE_TIME = timedelta(seconds=150)

class RequestOutcome(BaseModel):          # strict
    outcome: Literal["healthy", "failed", "rolled-back"]
    outcome_message: str | None
    finished_at: datetime

def decide_request_outcome(
    *,
    request_version: str,
    requested_at: datetime,
    reported_version: str | None,
    connected: bool,
    notices: Sequence[SoftwareUpdateNoticeRecord],   # this request's, oldest first
    now: datetime,
) -> RequestOutcome | None: ...

async def settle_open_software_update_request(
    database_session: AsyncSession, inference_node_id: uuid.UUID, *, now: datetime
) -> RequestOutcome | None: ...
```

`decide_request_outcome` is pure. Its rules, in this order:

1. `connected` and `reported_version == request_version`: `healthy`, `finished_at = now`.
2. A `rolled-back` notice: `rolled-back`, with that notice's message and time.
3. A `healthy` notice: nothing yet (rule 1 decides when the node is connected on the release).
4. A `failed` notice, no later `healthy` notice, and `now >= that notice's time + FAILED_NOTICE_SETTLE_TIME`: `failed`, with that notice's message.
5. `now >= requested_at + INFERENCE_NODE_SOFTWARE_UPDATE_DEADLINE`: `failed`, message in the operator layout: "The update of inference node <name> to <version> did not finish in 30 minutes." / `Cause:` the last notice's phase and message, or "the inference node sent no report" / `Fix:` "1. Check that the inference node is connected (Servers). 2. Start the update again (Updates)."
6. Otherwise None.

`settle_open_software_update_request` loads the open request, selects its notices (rows whose `inference_node_software_update_request_id` equals the request's id; plus rows with that column NULL and `occurred_at >= requested_at`), calls `decide_request_outcome`, and writes the result with one conditional UPDATE (`WHERE outcome IS NULL`), the way `close_updates_without_a_job` claims its row. Only the writer whose UPDATE changed a row goes on: for `failed` and `rolled-back` it sets the pin's `withdrawn_at`; for a deadline failure (rule 5) it calls `record_error_report` and stores the id; for a `failed` notice it stores the error report id found by the lookup `connection_status.py:424` already uses. It returns the outcome it wrote, or None.

- Produces: `SoftwareUpdateNoticeRecord.software_update_request_id: uuid.UUID | None`, filled from the notice (empty string becomes None; a value that is no UUID becomes None and is logged with the value).
- Callers: `SoftwareUpdateIngester.record_software_update_notice` stores the notice's request id and then calls `settle_open_software_update_request`; it returns True when the pin was withdrawn (so `management.py:1740` still pushes a new desired state). The direct `rolled_back_at` write at `ingest.py:133-148` is removed: settling does it. `InferenceNodeRegistry.register_connection` calls `settle_open_software_update_request` after it stored the hello's `lifecycle_manager_version`.

- [ ] **Step 1: Write the failing tests for the pure function**

```python
T0 = datetime(2026, 12, 5, 9, 0, tzinfo=UTC)

def decide(**overrides): ...   # defaults: request_version="5.10.4", requested_at=T0,
                               # reported_version="5.10.2", connected=True, notices=[], now=T0+1min

def test_connected_on_the_requested_release_is_healthy():
    assert decide(reported_version="5.10.4").outcome == "healthy"

def test_requested_release_but_not_connected_is_open():
    assert decide(reported_version="5.10.4", connected=False) is None

def test_reconnect_on_the_old_release_is_open():                     # Review Focus 4
    assert decide(reported_version="5.10.2", now=T0 + timedelta(minutes=10)) is None

def test_rolled_back_notice_ends_it():
    assert decide(notices=[notice("rolled-back", "went back to 5.10.2", T0 + 5min)]).outcome == "rolled-back"

def test_failed_notice_is_not_final_before_the_settle_time():
    assert decide(notices=[notice("failed", "m", T0 + 60s)], now=T0 + 60s + 149s) is None

def test_failed_notice_is_final_after_the_settle_time():
    out = decide(notices=[notice("failed", "marker not cleared", T0 + 60s)], now=T0 + 60s + 150s)
    assert out.outcome == "failed" and out.outcome_message == "marker not cleared"

def test_failed_then_healthy_is_not_failed():                         # Review Focus 3
    notices = [notice("failed", "m", T0 + 60s), notice("healthy", "ok", T0 + 70s)]
    assert decide(notices=notices, now=T0 + 10min) is None
    assert decide(notices=notices, reported_version="5.10.4", now=T0 + 10min).outcome == "healthy"

def test_deadline_fails_with_the_last_report():
    out = decide(notices=[notice("downloading", "file 2 of 3", T0 + 1min)], now=T0 + 30min)
    assert out.outcome == "failed"
    assert "did not finish in 30 minutes" in out.outcome_message
    assert "Cause: downloading: file 2 of 3" in out.outcome_message and "Fix:" in out.outcome_message

def test_deadline_with_no_report_says_so():
    assert "sent no report" in decide(connected=False, now=T0 + 30min).outcome_message
```

- [ ] **Step 2: Run them to see them fail**, then implement `decide_request_outcome`, then run them to see them pass.

Run: `dev/gates.sh backend-pytest`

- [ ] **Step 3: Write the failing tests for settling** (database tests with `create_sqlite_sessions`, `add_connected_inference_node`)

```python
async def test_notice_without_a_request_id_closes_the_open_request_by_time():   # Review Focus 1
    # rolled-back notice, request id "" , occurred_at after requested_at
    assert request_row.outcome == "rolled-back" and pin_row.withdrawn_at is not None

async def test_late_notice_of_an_earlier_request_does_not_touch_the_new_one():  # Review Focus 2
    # request A closed failed; request B open; a rolled-back notice naming A arrives
    assert request_b.outcome is None and pin_row.withdrawn_at is None

async def test_failed_request_withdraws_the_pin_and_keeps_the_report_id():
    assert request_row.outcome == "failed" and pin_row.withdrawn_at is not None
    assert request_row.error_report_id == the_report_the_node_sent

async def test_deadline_failure_writes_one_error_report():
    assert request_row.outcome == "failed" and request_row.error_report_id is not None
    assert error_report_count == 1

async def test_settling_twice_writes_once():                                    # Review Focus 5
    first = await settle_open_software_update_request(session_one, node_id, now=late)
    second = await settle_open_software_update_request(session_two, node_id, now=late)
    assert first is not None and second is None
    assert error_report_count == 1

async def test_hello_on_the_requested_release_closes_the_request_healthy():
    # through InferenceNodeRegistry.register_connection
    assert request_row.outcome == "healthy" and pin_row.withdrawn_at is None

async def test_node_with_no_open_request_is_left_alone():
    assert await settle_open_software_update_request(session, node_id, now=now) is None
```

- [ ] **Step 4: Run them to see them fail, implement settling and the two callers, run them to see them pass**

Run: `dev/gates.sh backend-pytest backend-pyright backend-typed-query-results backend-invented-values`
Expected: PASS. The existing tests of `ingest.py` for `rolled-back` still pass with the write moved.

- [ ] **Step 5: Commit**

`feat(control-plane-backend): decide an inference node update's outcome once and withdraw a failed pin`

---

### Task 5: The outcome is recorded without anybody reading a page

**Files:**
- Create: `planes/control/backend/control_plane/software_updates/outcome_runner.py`
- Modify: `planes/control/backend/control_plane/main.py` (start near 951, stop near 1040-1042)
- Test: `planes/control/backend/tests/control_plane/test_software_update_outcome_runner.py` (new)

**Interfaces:**
- Consumes: `settle_open_software_update_request` (Task 4); `record_finished_update` and `close_updates_without_a_job` (`control_plane_updates.py` 271, 345); `try_advisory_transaction_lock` (`atomicity.py:126`).
- Produces:

```python
SOFTWARE_UPDATE_OUTCOME_INTERVAL = timedelta(seconds=5)

async def record_software_update_outcomes_once(
    database_sessions, update_sidecar_client, *, now: datetime
) -> None: ...

def start_software_update_outcome_runner(app) -> asyncio.Task[None]: ...
```

One pass does two things: for the control plane, it reads the update-sidecar's status and calls `record_finished_update` and `close_updates_without_a_job`, exactly as the status route does at 516-518 (the route keeps doing it too; both go through the same conditional UPDATE); for the inference nodes, it calls `settle_open_software_update_request` for every node whose pin points at an open request. A pass runs under an advisory transaction lock with its own key, as `catalog_update_checks.py:138` does, so one control-plane backend instance works per pass. The runner follows `certificate_maintenance.py` (`_run_forever` at 113): an exception in a pass is logged with its full text, reported with `record_error_report`, and the loop continues. With no update-sidecar in the deployment the control plane half is skipped.

- [ ] **Step 1: Write the failing tests**

```python
async def test_pass_closes_a_node_request_past_its_deadline():
    assert request_row.outcome == "failed"

async def test_pass_records_a_finished_control_plane_update():
    # fake sidecar status: phase "healthy" for the open request id
    assert control_plane_request_row.outcome == "healthy" and control_plane_request_row.finished_at is not None

async def test_pass_without_a_sidecar_still_settles_node_requests():
    assert request_row.outcome == "failed"

async def test_a_failing_pass_writes_one_error_report_and_does_not_raise():
    # the sidecar client raises
    assert error_report_count == 1

async def test_second_instance_skips_the_pass_while_the_lock_is_held():
    assert sidecar_fake.status_calls == 1
```

- [ ] **Step 2: Run to fail, implement, run to pass**

Run: `dev/gates.sh backend-pytest backend-pyright backend-banned-api`

- [ ] **Step 3: Commit**

`feat(control-plane-backend): record update outcomes from a runner, not only from the status route`

---

### Task 6: Readers show the stored outcome

**Files:**
- Modify: `planes/control/backend/control_plane/software_updates/components.py` (`_inference_node_status` 252-276), `routes.py` (history 821-915; models `SoftwareUpdateAttempt` 276)
- Modify: `planes/control/frontend/src/utils/inferenceNodeApiCommands.ts` (234-252), `components/SoftwareUpdateDialog.vue` (68-82)
- Test: `tests/control_plane/test_software_components.py`, `test_software_updates.py`; the dialog's vitest file

**Interfaces:**
- Produces, on `SoftwareUpdateAttempt` (API and TypeScript, same names): `from_version: str | None`, `outcome_message: str | None`, `finished_at: datetime | None`, `error_report_id: str | None`. `outcome` keeps its name and vocabulary.

Rules:
- `_inference_node_status` answers in flight from `open_software_update_request(...) is not None`. Its label stays the newest notice's phase label while the request is open, and the stored outcome's label when the newest request is closed.
- The history's `outcome` is the row's stored `outcome`. A row written before this change (stored outcome NULL and not the open request) keeps the existing derivation from its time window, with a comment that says why: those rows were never settled.
- The dialog shows, per attempt: `from_version -> version`, the outcome, the outcome message, and the error report link when `error_report_id` is set (the shared error report link component). All four are always drawn; an absent value shows the absence marker. `'in flight'` stays for an open request.

- [ ] **Step 1: Write the failing tests**

```python
async def test_node_with_an_open_request_is_in_flight_even_with_a_failed_notice():
    # a failed notice inside the settle time: the request is still open
    assert in_flight is True and view.update_unavailable_reason is not None

async def test_history_answers_the_stored_outcome_and_its_message():
    assert attempt["outcome"] == "failed"
    assert attempt["outcome_message"].startswith("The update of inference node")
    assert attempt["from_version"] == "5.10.2" and attempt["error_report_id"] == report_id

async def test_history_of_a_row_from_before_the_change_derives_its_outcome_from_the_notices():
    assert attempt["outcome"] == "healthy" and attempt["outcome_message"] is None
```

Vitest: the dialog renders the outcome message and the error report link for a failed attempt, and the absence marker for an attempt with neither.

- [ ] **Step 2: Run to fail, implement, run to pass**

Run: `dev/gates.sh backend-pytest backend-pyright frontend-lint frontend-vtsc frontend-vitest`

- [ ] **Step 3: Commit**

`feat(control-plane-backend): show the stored outcome of an inference node update`

---

### Task 7: The node repeats the request's id in its notices

**Files:**
- Modify: `planes/inference/lifecycle-manager/internal/updater/updater.go` (`Pin` at 48), `internal/updater/consumer.go` (`EmitNotice` at 81, `notice` at 592, every caller), `cmd/onprem-ai-node/main.go` (599-613, 683, 1635-1670), `internal/managementstream/version_compatibility.go:120` (the pin-only merge must keep the new field)
- Test: `internal/updater/consumer_test.go`, the test beside `version_compatibility.go`

**Interfaces:**
- Consumes: the Protobuf fields of Task 1.
- Produces: `updater.Pin.SoftwareUpdateRequestID string`; `Consumer.EmitNotice func(ctx context.Context, revision uint64, softwareUpdateRequestID, phase, message string)`.

The id travels with the attempt, not with "the current pin": a notice sent after a restart (`watchMarker`, `healthy` at 503, `rolled-back` at 530) must name the request that started the switch. So the `.pending-switch` marker records the id, and the watch reads it from there. A marker written by a release without the field reads as an empty id.

- [ ] **Step 1: Write the failing tests**

```go
func TestNoticesCarryThePinsRequestID(t *testing.T)            // downloading, installing, switching: id == "req-1"
func TestHealthyNoticeAfterRestartCarriesTheMarkersRequestID(t *testing.T)
func TestRolledBackNoticeCarriesTheMarkersRequestID(t *testing.T)
func TestMarkerWithoutARequestIDGivesAnEmptyID(t *testing.T)   // tolerant reader
func TestPinOnlyDesiredStateKeepsTheRequestID(t *testing.T)    // version_compatibility
```

Each asserts on the `softwareUpdateRequestID` argument the fake `EmitNotice` recorded. No sleeps: use the existing gates of `consumer_test.go`.

- [ ] **Step 2: Run to fail, implement, run to pass**

Run: `dev/gates.sh go-test go-quality`

- [ ] **Step 3: Commit**

`feat(lifecycle-manager): repeat the software update request id in every notice`

---

### Task 8: The control plane's update job ends its own long phases

**Files:**
- Modify: `planes/control/ctl/internal/controlplane/update.go` (constants near 48; the pull at 367-368; the dump at 378; the migrations at 393-398)
- Test: `planes/control/ctl/internal/controlplane/update_test.go` (with `engine.Fake` and the injected `Updater.Now`)

**Interfaces:**
- Produces:

```go
// The longest the images of a release may take to download. Part 4 of the update
// run replaces this total limit with a stall limit per image.
const UpdateImagePullTimeout = 60 * time.Minute
// The longest the database dump and the migrations of this release may take
// together. They run while the installed release still serves, so ending them
// changes nothing for the users. A release with a longer migration raises it.
const UpdateMigrationTimeout = 30 * time.Minute
```

Each limit is a `context.WithTimeout` around the phase's calls (`PullImages`, `dumpDatabase`, `RunOnce`). A phase that passes its limit fails the update before the switch, with `CauseExpected` and a message in the operator layout that names the phase, the limit and the next step ("Fix: 1. Check the connection to the registry / the size of the database. 2. Start the update again."). Nothing has changed on the machine at that point, so there is no rollback; the status ends `failed`. `engine.Fake` gets a way to block a call until its context ends.

- [ ] **Step 1: Write the failing tests**

```go
func TestUpdateFailsWhenTheImagePullPassesItsLimit(t *testing.T)
// fake PullImages blocks until ctx.Done(); assert status.Phase == PhaseFailed,
// status.Cause == CauseExpected, message contains "60 minutes" and "Fix:",
// the compose file was not switched, RunOnce was never called.

func TestUpdateFailsWhenTheMigrationsPassTheirLimit(t *testing.T)
// fake RunOnce("init") blocks; assert PhaseFailed, CauseExpected, "30 minutes",
// not switched, the installed release was not stopped.

func TestUpdateWithinTheLimitsIsUnchanged(t *testing.T)
```

Use `testing/synctest` so the limits pass in virtual time; no real waiting.

- [ ] **Step 2: Run to fail, implement, run to pass**

Run: `dev/gates.sh go-test go-quality`

- [ ] **Step 3: Commit**

`feat(software-updates): end the update job's download and migration phases at a limit`

---

### Task 9: The documents say what is true now

**Files:**
- Modify: `docs/architecture/updates.md` ("Carrying out one step", "What the platform still checks")
- Modify: `docs/proposals/update-run.md` (mark plan step 1 as built; keep the rest)
- Modify: `docs/proposals/software-update-audit-and-reporting.md` only where it describes the notices as the outcome

**Interfaces:** none.

- [ ] **Step 1: Write the current state** in `updates.md`: an inference node's update request has a stored outcome (`healthy`, `failed`, `rolled-back`), who decides it and from what, the deadline of 30 minutes, that a failed request withdraws its pin, that one update at a time holds for a node too, and the two limits of the update job. Present tense, no history.

- [ ] **Step 2: Check** `grep -rn "rolled_back_at\|progress, not outcome" docs/ planes/` Expected: no stale statement.

- [ ] **Step 3: Commit**

`docs(software-updates): describe the stored outcome of an inference node update`

---

## After the last task

- Run every gate once on the dev server: `dev/gates.sh` (all). Report each gate's result; a gate that did not run is named as not run.
- Real test on the dev stack: request an update of the inference node through the MCP endpoint, watch the request row's outcome through the history route, and check a failure path by stopping the node's service during the download (the request must end `failed` at its deadline and the pin must be withdrawn). Follow the `investigate-deployment` skill.
- Open the pull request with the cold reads of: the two Protobuf fields, the new columns, the new fields of the history route, the refusal code.
