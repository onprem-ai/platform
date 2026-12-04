# Deploy Profile Revisions Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Revisions tab on the deploy profile page that lists the catalog commits that changed the profile, marks which revision each running replica was deployed from, and lets any applied revision be deployed or a running service be moved to it.

**Architecture:** The history is read on demand from the control plane's catalog git server (a fetch without file contents, `git log` on the profile directory) and cached in memory. A deploy at a revision reads that one profile directory at that commit from the same git server and continues through `loaded_profile_from_files`, the path every deploy already takes. No new table, column, object storage prefix or channel.

**Tech Stack:** Python 3 / FastAPI / SQLAlchemy / pytest (backend, `planes/control/backend`); Vue 3.5 / Pinia / axios / vitest (frontend, `planes/control/frontend`); git CLI.

**Spec:** `docs/proposals/deploy-profile-revisions.md`

## Global Constraints

- No new table, column, object storage prefix, Redis key or Socket.IO channel.
- Every new route asks for its permission with `require_permission`; new routes are GET or carry a read-only verb so MCP lists them as reads where they are.
- The same names in API and UI: `model_catalog_revision_id`, `deploy_profile_path`, `shown_on_revision_id`, `applied`.
- Refusals are complete sentences that name the next step (the style of the existing refusals in `catalog.py`).
- No U+2014 in any string a user reads.
- Gates run on the development server, not on the laptop: `dev/gates.sh backend-pyright backend-pytest`, and in `planes/control/frontend`: `npm run lint`, `npm run test`, `bash vtsc-gate.sh`.
- Interfaces answer the revision per replica; nothing new assumes one revision per service.

## Review Focus

- A catalog with `git_subdirectory`: the profile directory in git is `deploy_profile_path` (from the repository root), while stored revision content is relative to the subdirectory. Test in Task 1 and Task 3.
- A commit the repository does not hold (a rewritten upstream): placement gives `shown_on_revision_id: null`, a deploy of it is refused with 422, nothing raises 500. Tests in Task 1 and Task 3.
- An available (not applied) revision sent to deploy or redeploy: 422 naming `catalogs/fetch-updates`. Test in Task 4.
- A revision at which the profile directory does not exist or does not load: 422 with the loader's reason from every route that takes the revision. Test in Task 3 and Task 4.
- The tab while the overview fails, and the overview while the history fails. Test in Task 6.

---

### Task 1: The history of a profile, read from git

**Files:**
- Create: `planes/control/backend/control_plane/deploy_profile_revisions.py`
- Modify: `planes/control/backend/control_plane/catalog_repository_files.py` (`_Scratch`: a fetch without contents)
- Test: `planes/control/backend/tests/control_plane/test_deploy_profile_revisions.py`

**Interfaces (produces):**

```python
class ParsedSubject(BaseModel):   # frozen
    subject: str
    change_type: str | None
    scope: str | None
    breaking: bool
    text: str
    pull_request_number: int | None

def parse_commit_subject(subject: str, profile_name: str) -> ParsedSubject

class ProfileCommit(BaseModel):   # frozen
    model_catalog_revision_id: str      # 40 hex
    committed_at: datetime              # aware, UTC
    subject: str
    applied: bool

class CatalogHistory:
    branch_head: str
    current_revision_id: str
    def commits_of(self, profile_directory: str) -> list[ProfileCommit]          # newest first, no merges
    def shown_on(self, profile_directory: str, commit: str) -> str | None       # newest profile commit that is `commit` or an ancestor; None when the repository does not hold `commit`
    def is_applied(self, commit: str) -> bool                                    # `commit` is the current revision or an ancestor of it; False for an unknown commit

async def catalog_history(registry_row: ModelCatalogRow) -> CatalogHistory      # cached per (repository catalog id, branch head, current revision)
class CatalogHistoryError(Exception)                                             # the git server did not answer; the message is the complete reason
```

- `_Scratch.fetch_history(commit: str)`: `git fetch --quiet --filter=blob:none --no-tags -- <url> <commit>` (no `--depth`).
- `catalog_history` fetches the branch head (`current_branch_commit(registry_row)`); when the current revision is not an ancestor of it, it also fetches the current revision and reads from that alone (no available rows).
- One `git log --no-merges --name-only --format=<x1e>%H<x1f>%cI<x1f>%s <head>` for the whole catalog; a commit belongs to every profile directory of the catalog's built state that is a prefix of one of its paths. `commits_of` for a directory not seen in any commit answers `[]`.
- `is_applied` and `shown_on` use the parent map from one `git rev-list --parents <head> [<current>]`; no git call per question.
- Cache: a module-level dict of key → `asyncio.Task`, at most 8 entries, oldest dropped; a failed build is not cached.

Parser rules (from the spec, "Parsing a subject"), tested with these cases:

```python
@pytest.mark.parametrize(("subject", "profile", "expected"), [
    ("fix(catalog): drop shm_size from ten more profiles that do not use /dev/shm (#79)", "inkling-2-mini-nvfp4",
     ("fix", None, False, "Drop shm_size from ten more profiles that do not use /dev/shm", 79)),
    ("feat(catalog): inkling-2-mini-nvfp4: host memory limit 20G", "inkling-2-mini-nvfp4",
     ("feat", None, False, "Host memory limit 20G", None)),
    ("docs: story descriptions for all catalog models", "x", ("docs", None, False, "Story descriptions for all catalog models", None)),
    ("feat(engine)!: new flag", "x", ("feat", "engine", True, "New flag", None)),
    ("feat(inkling-2-mini-nvfp4): logo", "inkling-2-mini-nvfp4", ("feat", None, False, "Logo", None)),
    ("Update README", "x", (None, None, False, "Update README", None)),
    ("vLLM 0.9 pin", "x", (None, None, False, "vLLM 0.9 pin", None)),   # an upper-case or mixed first word is left as written
])
```

- [ ] Step 1: write the parser tests above and the history tests: a real bare repository served by `git_http_server` (as `test_catalog_files_api.py` builds one) with commits: two touching `gpu-a/model-x`, one touching `gpu-a/model-y`, one merge commit, one touching only `README.md`; assert `commits_of("gpu-a/model-x")` order, subjects and `applied`; with the registry row's current revision set to the second-newest commit assert the newest is `applied=False`; `shown_on` for a commit that touched only `README.md` is the newest earlier `model-x` commit; `shown_on` and `is_applied` for `"0" * 40` are `None` / `False`; a second call does not fetch again (count `_Scratch.fetch_history` calls); a catalog with `git_subdirectory="profiles"` and directory `profiles/model-z`.
- [ ] Step 2: run `uv run --frozen pytest tests/control_plane/test_deploy_profile_revisions.py -q`; expected: import error.
- [ ] Step 3: implement.
- [ ] Step 4: run again; expected: all pass.
- [ ] Step 5: commit `feat(model-catalog): read a deploy profile's commit history from the catalog git server`.

### Task 2: `GET deploy-profiles/revisions/list`

**Files:**
- Create: `planes/control/backend/control_plane/deploy_profile_revision_reads.py` (router, prefix `/api/v1/model-catalog/deploy-profiles/revisions`)
- Modify: `planes/control/backend/control_plane/main.py` (include the router where `deploy_profile_reads.router` is included)
- Test: `planes/control/backend/tests/control_plane/test_deploy_profile_revision_reads.py`

**Interfaces (produces):**

```python
class DeployProfileRevisionRow(BaseModel):
    model_catalog_revision_id: str
    committed_at: datetime
    subject: str
    change_type: str | None
    scope: str | None
    breaking: bool
    text: str
    pull_request_number: int | None
    commit_url: str | None
    pull_request_url: str | None
    applied: bool

class DeployedRevision(BaseModel):
    model_catalog_revision_id: str
    shown_on_revision_id: str | None

class DeployProfileRevisionListResponse(BaseModel):
    revisions: list[DeployProfileRevisionRow]
    read_at_model_catalog_revision_id: str
    catalog_current_model_catalog_revision_id: str
    current_revision_id: str | None      # the newest applied row; None only for a profile with no commit under its directory
    deployed_revisions: list[DeployedRevision] | None
    history_url: str | None
    next_cursor: str | None
```

- Query: `model_catalog_id`, `deploy_profile_path`, `limit` (1..200, default 100), `cursor` (the last row's commit).
- Permission `Permission.MODEL_CATALOG_READ`; `deployed_revisions` is `None` unless `holds_permission(user, Permission.INFERENCE_SERVICES_READ)`.
- 404 when the catalog is not registered or its built state holds no such profile (a profile that does not read still answers); 503 with the reason on `CatalogHistoryError`.
- Links only when `source_location` is `https://github.com/<owner>/<repo>[.git]`: `commit_url = <repo>/commit/<sha>`, `pull_request_url = <repo>/pull/<n>`, `history_url = <repo>/commits/<git_ref>/<deploy_profile_path>`.
- `deployed_revisions`: the distinct `model_catalog_revision_id` of `desired_inference_services` rows with this catalog id and path that have a replica with `removal_requested_at IS NULL`.

- [ ] Step 1: tests: the rows and links for a github.com source and `None` links for another; `applied` and `current_revision_id` with an update waiting; `deployed_revisions` for a service at a commit that touched only another path; `None` for an account with only `model-catalog:read`; 404; 503 when the git server is stopped; paging with `limit=1`.
- [ ] Step 2: run; expected: 404 from an unknown route.
- [ ] Step 3: implement.
- [ ] Step 4: run this file and `tests/control_plane/test_permissions.py`; expected: pass.
- [ ] Step 5: commit `feat(model-catalog): list a deploy profile's revisions`.

### Task 3: Load a profile at a revision

**Files:**
- Modify: `planes/control/backend/control_plane/catalog_repository_files.py`
- Modify: `planes/control/backend/control_plane/catalog.py` (`load_ai_deploy_profile`)
- Test: `planes/control/backend/tests/control_plane/test_deploy_profile_at_revision.py`

**Interfaces (produces):**

```python
# catalog_repository_files.py
async def read_repository_directory(registry_row: ModelCatalogRow, commit: str, directory: str, *, max_total_bytes: int) -> dict[str, bytes]
# every regular file under `directory` at `commit`, by path relative to it; RepositoryFileChangeError when the
# commit or the directory is not there, or the files exceed max_total_bytes (sizes read with ls-tree before any blob)

# catalog.py
async def load_ai_deploy_profile(database_session, object_store, model_catalog_id, deploy_profile_path,
                                 model_catalog_revision_id: str | None = None) -> LoadedAiDeployProfile
```

- `model_catalog_revision_id` absent, or equal to the revision the built state holds for the profile: today's path, unchanged.
- Otherwise: the catalog must be registered and enabled (the existing refusals); the value must match `GIT_COMMIT_PATTERN`; `(await catalog_history(row)).is_applied(commit)` must hold, else `DeployProfileError` saying the catalog has not been updated to that revision and naming `POST /api/v1/model-catalog/catalogs/fetch-updates` and the revisions route; `CatalogHistoryError` and `RepositoryFileChangeError` become `DeployProfileError` with their reason.
- Files from `read_repository_directory(row, commit, deploy_profile_path, max_total_bytes=MAX_DEPLOYED_PROFILE_SNAPSHOT_BYTES)`, then `loaded_profile_from_files` with `profile_directory` as the stored path uses it (without `git_subdirectory`) and a `DeployProfileReference` with `deploy_profile_digest=tree_digest(files)`, display name and subtitle from the marker document's `display` block, `deploy_profile_display_logo_url=None`.

- [ ] Step 1: tests against the git server fixture with a built current revision: loading at an older commit returns that commit's marker bytes and `model_catalog_revision_id`; at the current revision it does not call `read_repository_directory`; an unknown commit, an available commit, a commit at which the directory does not exist and a directory over the size bound each raise `DeployProfileError` with the reason; a catalog with `git_subdirectory`.
- [ ] Step 2: run; expected: `TypeError` for the unknown argument.
- [ ] Step 3: implement.
- [ ] Step 4: run this file and `tests/control_plane/test_catalog_files_api.py`; expected: pass.
- [ ] Step 5: commit `feat(model-catalog): load a deploy profile at a named revision`.

### Task 4: The revision on deploy, redeploy and the deploy page's reads

**Files:**
- Modify: `planes/control/backend/control_plane/inference_services.py`
- Modify: `planes/control/backend/control_plane/catalog.py` (`list_deploy_profile_files`, `read_deploy_profile_file`)
- Test: `planes/control/backend/tests/control_plane/test_deploy_at_revision.py`

**Interfaces (produces):** an optional field `model_catalog_revision_id: str | None = None` (pattern 40 hex) on `DeployInferenceServiceRequest`, `RedeployInferenceServiceRequest`, `ProposeReplicaPlacementRequest`, `ProposeGpuMemoryEditRequest`, and an optional query parameter of the same name on `deploy-profiles/list-files` and `read-file`. `_prepare_replicas(..., model_catalog_revision_id: str | None = None)` passes it to `load_ai_deploy_profile`. `SetInferenceServiceReplicasResponse` (the redeploy answer) gains `previous_model_catalog_revision_id: str | None` and `model_catalog_revision_id: str | None`, both `None` from `set-replicas`.

- Field description, the same sentence on each: "The catalog commit to read the deploy profile at, one of GET /api/v1/model-catalog/deploy-profiles/revisions/list with applied true. Absent: the catalog's current revision. The catalog itself stays at its revision."
- `list-files` and `read-file` with a revision read through `list_repository_files` / `read_repository_file` restricted to the profile directory, after the same applied check.
- The redeploy audit record gains `previous_model_catalog_revision_id`.

- [ ] Step 1: tests: deploy at an older applied revision writes the service row with that commit and the digests of that content; `dry_run` answers it and writes nothing; redeploy with the revision moves an existing service and answers both revision fields; redeploy of an edited service stays 409; an available revision is 422 naming `fetch-updates` on deploy, redeploy and placement; placement at a revision answers that revision's GPU count; `read-file` at a revision answers that revision's bytes.
- [ ] Step 2: run; expected: 422 for the unknown field (`extra="forbid"`).
- [ ] Step 3: implement.
- [ ] Step 4: run this file plus the existing deploy, redeploy and placement test files; expected: pass.
- [ ] Step 5: commit `feat(inference-services): deploy and redeploy a named revision of a deploy profile`.

### Task 5: The revision in the service list and the live channel

**Files:**
- Modify: `planes/control/backend/control_plane/inference_services.py` (`InferenceServiceView`, `InferenceServiceOverview`)
- Modify: `planes/control/backend/control_plane/inference_service_inventory.py` (`InferenceServiceReplicaView` and where it is built)
- Test: the existing tests of the list and the inventory snapshot, one assertion each

**Interfaces (produces):** `model_catalog_revision_id: str | None` on the three views; on the replica view it is filled from the replica's service row.

- [ ] Step 1: add the assertions. Step 2: run; expected: missing key. Step 3: implement. Step 4: run both files. Step 5: commit `feat(inference-services): answer the catalog revision of a service and of each replica`.

### Task 6: The Revisions tab

**Files:**
- Create: `planes/control/frontend/src/utils/deployProfileRevisions.ts` (types as Task 2's response; `fetchDeployProfileRevisions(modelCatalogId, deployProfilePath)`; `changeTypeLabel(type)`; `deployedGroups(replicas, deployedRevisions)`)
- Create: `planes/control/frontend/src/components/DeployProfileRevisions.vue`
- Modify: `planes/control/frontend/src/pages/DeployProfileManifestPage.vue` (third tab, `?tab=revisions`)
- Modify: `planes/control/frontend/src/stores/liveStats.ts` (replica type gains `model_catalog_revision_id`)
- Test: `planes/control/frontend/src/components/DeployProfileRevisions.test.ts`, `src/utils/deployProfileRevisions.test.ts`

**Interfaces (produces):**

```ts
changeTypeLabel('feat') === 'Feature'; 'fix' → 'Fix'; 'perf' → 'Performance'; 'docs' → 'Docs'; 'journal' → 'Journal';
'chore' | 'refactor' | 'style' | 'build' | 'ci' → 'Maintenance'; any other → the type as written; null → null

interface DeployedGroup { inferenceServiceId: string; modelCatalogRevisionId: string; shownOnRevisionId: string | null; replicaCount: number; edited: boolean }
deployedGroups(replicas, deployedRevisions): DeployedGroup[]   // replicas of this profile grouped by (service, commit)
```

- Component props: `modelCatalogId`, `deployProfilePath`, `builtFromRevisionId`, `updateAvailable`. It owns its loading, failure (`ApiFailureMessage` with retry) and data; it refetches when either of the last two props changes or the set of (service, commit) in the inventory changes.
- Rows as the spec's sketch: available rows first under "N changes available, not applied yet", dimmed, "Available" instead of Deploy; "Catalog's current" on the newest applied row; "Deployed: <service>, N replicas" markers, with "(at <short commit>)" when the group's commit differs from the row's; replicas whose commit has no row listed under the table; Deploy links to `/deploy?catalog=…&profile=…&revision=<commit>`, without `revision` on the newest applied row; "Full history" when `history_url`.
- `deployed_revisions === null`: one line "Deployments are not shown: your account cannot read inference services."

- [ ] Step 1: tests: rows and labels; available rows; a marker on its row with the count; a service whose replicas run two commits appears on two rows (fixture); the at-commit suffix; the null-permission line; failure shows the message and a retry that refetches; the page test: the tab renders while the profile read fails, and the overview renders while the revisions read fails.
- [ ] Step 2: `npm run test -- DeployProfileRevisions`; expected: fail. Step 3: implement. Step 4: `npm run test`, `npm run lint`, `bash vtsc-gate.sh`. Step 5: commit `feat(frontend): a Revisions tab on the deploy profile page`.

### Task 7: Deploying a revision from the deploy page

**Files:**
- Modify: `planes/control/frontend/src/pages/DeployPage.vue`, `src/components/DeployProfileEditDialog.vue`, `src/utils/inferenceServiceCommands.ts`, `src/utils/deployProfileFileCommands.ts`
- Test: the existing tests of these files

- `revision` from the query is sent as `model_catalog_revision_id` with `propose-replica-placement`, `propose-gpu-memory-edit`, `list-files`, `read-file` and `deploy`.
- With `revision`: no existing service is preselected; a line under the title "Revision <short> of <date>: <text>" (from `fetchDeployProfileRevisions`), and "not the catalog's current revision" when it is not the newest applied row.
- Above the form, per running service of the profile not on this revision: "Move to this revision", a confirm dialog with the redeploy dialog's wording plus the revision, then `redeployInferenceService({ inference_service_id, model_catalog_revision_id })`; disabled with `redeploy_unavailable_reason` when set.
- A 422 from placement replaces the form with the reason.

- [ ] Step 1: tests for each bullet. Step 2: run; expected: fail. Step 3: implement. Step 4: the three frontend gates. Step 5: commit `feat(frontend): deploy a revision or move a running service to it`.

### Task 8: The revision on the Deployments page

**Files:** Modify `planes/control/frontend/src/pages/DeploymentsPage.vue`, `src/utils/deployments.ts`; their tests.

- Under the deploy profile's name: each distinct short `model_catalog_revision_id` of the service's replicas, linking to `/models/<catalog>/tree/<path>?tab=revisions`.

- [ ] Steps 1-5 as above; commit `feat(frontend): show each deployment's catalog revision`.

### Task 9: Documentation, cold reads, gates, a live check

**Files:** Modify `planes/control/backend/docs_content/guides/catalogs.md`, `planes/control/backend/agent-skills/deploy-model/SKILL.md`, `docs/proposals/catalogs.md`, `docs/proposals/deploy-profile-revisions.md` ("The cold reads").

- [ ] Step 1: the guide's paragraph on changed profiles names the Revisions tab and deploying a revision; the skill names redeploy with `model_catalog_revision_id`.
- [ ] Step 2: cold reads (the `cold-read` skill) of `revisions/list` with its response and of `deploy` / `redeploy` with the field; record the table; reshape and read again where a reading fails.
- [ ] Step 3: every gate on the development server: `dev/gates.sh backend-pyright backend-pytest` and the three frontend gates; expected: all pass.
- [ ] Step 4: on the development stack: the tab for one profile shows the same rows as `git log` on the catalog; deploy dry run at an older revision answers that revision.
- [ ] Step 5: commit, push, open a draft pull request.
