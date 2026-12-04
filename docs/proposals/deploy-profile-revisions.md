# Deploy profile revisions

Status: proposed.

A deploy profile's page gets a third tab, **Revisions**: the commits of the catalog that
changed this profile, newest first. The tab shows which revision each running
deployment of the profile was deployed from, and any revision can be deployed.

## Why

- An operator sees what changed in a profile and when, without leaving the control
  plane (the public website shows the same list per model; the control plane shows
  nothing).
- A deployment says "the profile changed since this was deployed" today, and nothing
  more. The operator cannot see from which revision it runs, or what changed since.
- After a catalog update breaks a model, the only way back is to wait for a fix in the
  catalog. Deploying the revision that worked is the missing way back. Running an older
  revision beside the current one, to compare them, is the same capability.

## Goals

- G1. The Revisions tab on the deploy profile page, with its own read route and its own
  loading state. Overview and Files do not wait for it, and it does not wait for them.
- G2. Each running deployment of the profile is shown on the revision it runs from.
  The Deployments page shows each deployment's short revision, linking to the tab.
- G3. Deploy on any row: the deploy page opens for that revision. There the operator
  starts a new service from it, or moves a running service of the profile to it.
- G4. Everything is possible through the API (and so MCP): list the revisions, deploy a
  named revision, redeploy a service at a named revision.

## Non-goals

- No history of the whole catalog, only per profile.
- No diff view between two revisions (the Files tab and the upstream link cover
  reading; a diff can follow).
- No change to which revisions a catalog import stores or retains.
- No pin syntax `@catalog/path#<revision>` in references (`catalogs.md` reserves it).

## Anti-goals

- A profile page that loads slower because of the history.
- A new table, object storage prefix or live channel for the history.
- A deployment of an old revision that skips any check a deployment of the current
  revision passes (checker, rendering, GPU booking, file replacements).
- Tags or pull request numbers guessed where the commit subject does not state them.

## What exists

- The catalog's repository with its full history is on the control plane's own catalog
  git server (`catalogs/<model_catalog_id>`). The backend only ever fetches one commit
  with `--depth 1` (`catalog_repository_files._Scratch.fetch`, the import). Nothing
  lists commits.
- Measured on the development stack (89 profiles, 177 commits): a fetch of the branch
  without file contents (`--filter=blob:none`) from the backend container took 0.02 s
  and 400 KB; `git log --no-merges -- <profile directory>` on it is immediate.
- A service row (`desired_inference_services`) already records
  `model_catalog_revision_id` (the commit the profile was read at),
  `deploy_profile_digest` and `deployed_profile_snapshot_digest`. Only
  `get-running-deploy-profile` answers the revision; the list
  (`InferenceServiceView`), the overview and the `inference_service_inventory` channel
  (`InferenceServiceReplicaView`, per node) do not.
- The deploy page reads the profile through `inference-services/propose-replica-placement`
  (GPU count, memory, display name), and its edit dialog through
  `deploy-profiles/list-files`, `read-file` and `inference-services/propose-gpu-memory-edit`.
  All four read the catalog's current revision. With an existing service of the profile
  selected, the page submits `set-replicas`, which reads the service's own snapshot.
- `redeploy` takes only `inference_service_id`: it keeps the running replicas' nodes,
  GPUs and environment files, takes no file replacements and has no dry run.
- Deploy and redeploy read the profile at the catalog's current revision only
  (`load_ai_deploy_profile`, `require_current_revision=True`), from the stored revision
  in object storage. Neither request names a revision.
- `loaded_profile_from_files` builds a checked profile from a mapping of file path to
  bytes; a running service is loaded that way from its snapshot.
- Stored revisions are pruned to the current one plus `retained_revisions` (3). A
  running service reads its own snapshot, never a stored revision.
- The website's list (`fetch-catalog.mjs`, `parseChange`): `git log --no-merges` on the
  profile's directory, the type from the Conventional Commits prefix, the pull request
  from a trailing `(#N)`.

## Approaches

**Where the history comes from**

- A. On demand from the catalog git server (chosen by the human, 2026-12-04): the
  backend fetches the history without file contents and runs `git log` on the profile's
  directory; the answer is cached in memory. No new storage, same for a followed and a
  pushed catalog.
- B. Computed at import into the built state file: fast reads, but every import pays
  for every profile and the built state grows, for a list that is read rarely.
- C. A commits table: a new data structure and a backfill for a derived value.

**How another revision is deployed**

- 1\. Read that one profile at that commit from the git server (my call; the human
  agreed to "A with 1" as recommended, check it): the deploy reads the profile
  directory's files at the commit and continues exactly as today from
  `loaded_profile_from_files`. Nothing else is imported; retention is untouched.
- 2\. Import the whole revision first: reuses the stored-revision read, but imports
  every profile to deploy one, and pruning would have to become aware of references.

## Design

### Names

- **Revision of a profile**: a commit of the catalog that changed a file under the
  profile's directory. Its id is the commit, the same `model_catalog_revision_id`
  vocabulary as everywhere else; no new id.
- A service's `model_catalog_revision_id` is the commit the catalog was at when it was
  deployed. That commit often did not change this profile. The service is **shown on**
  the newest revision of the profile that is that commit or an ancestor of it.

### Reading the history (backend)

A new module beside `catalog_repository_files.py`, using the same git runner and the
same access to the catalog git server.

- Fetch: the head of the catalog's branch on the catalog git server (it follows the
  upstream every 60 s, so the head is ahead of the catalog's current revision while an
  update waits to be applied) with `--filter=blob:none --no-tags`, full depth, into a
  scratch directory that is deleted afterwards. The current revision is an ancestor of
  the head; where it is not (a rewritten upstream), the current revision is fetched
  too and the history is read from it alone.
- List: `git log --no-merges --format=<date, commit, subject> <branch head> --
  <profile directory>`. A row is **applied** when its commit is the catalog's current
  revision or an ancestor of it, and **available** otherwise: the upstream has it, the
  catalog has not been updated to it. A catalog at a tag or a commit, and one without
  an upstream, has no available rows. Merge commits are left out and renames are not followed, as on
  the website. The date is the commit date with its time.
- Placement of services: for each distinct `model_catalog_revision_id` of the
  profile's services, `git log -1 --no-merges <that commit> -- <profile directory>`
  gives the revision it is shown on. A commit the repository does not hold (a rewritten
  upstream, a removed catalog source) gives none.
- Cache: in memory per instance, keyed by (model catalog id, branch head, current
  revision id); the head is one `ls-remote` to the control plane's own git server per
  read; one
  entry holds the parsed log of the whole catalog by profile directory, so the second
  profile's tab does not fetch again. One build at a time per key (the promise-cache
  shape the built state uses). A new head or current revision replaces the entry. The cache is
  an optimization only: an instance without the entry builds it.
- The catalog has `git_subdirectory`: the profile directory is the path from the
  repository root, as `deploy_profile_path` already is.

Parsing a subject (one pure function, tested with the website's cases):

- `change_type`: the Conventional Commits type, lower case (`feat`, `fix`, `docs`,
  `perf`, `chore`, `refactor`, `style`, `build`, `ci`, `journal`, or whatever the
  commit states); null when the subject has no such prefix.
- `scope`: the part in parentheses; null when absent, when it is `catalog`, or when it
  equals the profile's directory name.
- `breaking`: true for `!` before the colon.
- `text`: the subject without the prefix, without a leading `<profile name>: `, without
  the trailing `(#N)`, first letter in upper case.
- `pull_request_number`: from a trailing `(#N)`; null otherwise.
- `subject`: the commit's subject as written, always present.

### The read route

`GET /api/v1/model-catalog/deploy-profiles/revisions/list`, permission
`model-catalog:read`, query `model_catalog_id`, `deploy_profile_path`, `limit`,
`cursor` (the shape of `deploy-profiles/list`). Read-only; writes nothing.

Response `DeployProfileRevisionListResponse`:

- `revisions`: rows, newest first. A row:
  - `model_catalog_revision_id` (the commit)
  - `committed_at`
  - `subject`, `change_type`, `scope`, `breaking`, `text`, `pull_request_number`
  - `commit_url`, `pull_request_url`: for a catalog whose upstream is on github.com;
    null otherwise
  - `applied`: false for a row the catalog has not been updated to yet
- `read_at_model_catalog_revision_id`: the branch head the history was read from
- `catalog_current_model_catalog_revision_id`: the catalog's current revision
- `current_revision_id`: the newest applied revision of the profile. Never null: a
  profile that exists only in available commits is not in the catalog yet (404)
- `services`: one entry per service of this profile:
  `inference_service_id`, `model_catalog_revision_id` (as deployed),
  `shown_on_revision_id` (null when the repository no longer holds the commit).
  The whole field is null for a caller without `inference-services:read`: the history
  needs only `model-catalog:read`, the services are not the catalog's to show. Null
  means "not yours to read", an empty list means "none".
- `history_url`: the upstream's history page for the profile directory; null without a
  github.com upstream
- `next_cursor`

Errors: 404 for a catalog or a profile the catalog does not hold at its current
revision; 503 with the reason when the catalog git server does not answer. A profile
that does not read (its check fails) still has a history: the route answers it.

A service's name, replicas and state are not in this answer: the tab subscribes to
the `inference_service_inventory` channel (the profile page does not today; the channel
needs `inference-services:read`) and joins by `inference_service_id`. Without that
permission the tab shows the history without markers and says so in one line.

### The service's revision in the list and the channel

`InferenceServiceView` (the list), `InferenceServiceOverview` and
`InferenceServiceReplicaView` (the `inference_service_inventory` channel, where
service facts are repeated per replica, as `deploy_profile_changed_since_deploy` is)
gain `model_catalog_revision_id`, the column that exists. No new column.

### Deploying a revision

`DeployInferenceServiceRequest` and `RedeployInferenceServiceRequest` gain an optional
`model_catalog_revision_id`. Absent: today's behaviour, the catalog's current revision.
Present:

- The commit must be the catalog's current revision or an ancestor of it (checked on
  the fetched history). Refused with 422 otherwise, naming the revisions route. An
  available revision is refused the same way, naming the catalog update to apply
  first (`catalogs/fetch-updates`): the update is what builds and checks the catalog's
  content, and a service newer than its catalog would be reported as changed against
  older content.
- The profile directory's files are read at that commit from the catalog git server
  (one fetch of that commit, as `read_repository_file` does; the same size limit as
  `read_catalog_profile_directory`), then `loaded_profile_from_files`, then everything
  a deploy does today: checks, file replacements, rendering, the snapshot, the row with
  this `model_catalog_revision_id` and the digests of what was read.
- A revision whose profile does not load (an older format, a missing file) is refused
  with the loader's complete reason, like any profile that does not load.
- `dry_run` of `deploy` works the same way.
- Redeploy at a revision keeps its shape and its refusals: the running replicas' nodes,
  GPUs and environment files, no file replacements, 409 for an edited profile. A
  revision that needs another GPU count than the service runs with is refused as a
  redeploy of the current revision would be. No dry run for redeploy in this change.
- A service that runs an older revision keeps showing
  `deploy_profile_changed_since_deploy`: the catalog's current content differs from
  what it runs. That is true and wanted.

One function loads a profile at a revision (the catalog's current one from the stored
revision as today, another one from the catalog git server), and every read the deploy
page makes goes through it, so the form, the edit dialog and the deploy agree on the
content. These gain the same optional `model_catalog_revision_id`:

- `POST inference-services/propose-replica-placement`: its 422 for a profile that does
  not load is how the deploy page learns that a revision cannot be deployed, before
  any GPU is picked.
- `POST inference-services/propose-gpu-memory-edit`
- `GET deploy-profiles/list-files` and `read-file`

`deploy-profiles/get` and `document/get` stay as they are: the deploy page does not
call them, and a record of an older revision is not needed for this.

### Frontend

Profile page (`DeployProfileManifestPage.vue`):

- A third tab `Revisions` after `Files`, a new component `DeployProfileRevisions.vue`.
  It fetches `revisions/list` itself when the page opens, in parallel with the page's
  other reads, with its own skeleton, its own `ApiFailureMessage` and its own retry. A
  failure of the history leaves Overview and Files untouched, and the reverse.
- It fetches again when the profile's `built_from_revision_id` changes (the page
  already reloads on that), when the catalog's `update_available` changes, and when the set of the profile's services or one's
  revision changes in the `inference_service_inventory` channel.
- The tab is addressable (`?tab=revisions`), so the Deployments page can link to it.

The list (`ui/table`), one row per revision:

```
2026-12-03  Fix      Drop shm_size from ten more profiles…        #79  5418bca  Catalog's current         [Deploy]
2026-12-01  Docs     Story descriptions for all catalog models…        b5feb6c                            [Deploy]
2026-11-29  Feature  Inkling 2 on h200: the picture as the logo        fd8460f  Deployed: inkling-2-mini  [Deploy]
```

- Date; a badge with the type's label (Feature, Fix, Performance, Docs, Journal,
  Maintenance for chore/refactor/style/build/ci; the raw type for any other; no badge
  without a type; "breaking" beside it when set); the text; the pull request number and
  the short commit, as links when the row has URLs.
- Available rows come first, under one line "N changes available, not applied yet"
  with the catalog's existing update action beside it (for who may update the
  catalog); they are shown dimmed, with "Available" in place of the Deploy button.
- "Catalog's current" on the newest applied row. One "Deployed" marker per service on the row
  it is shown on, with the service's name linking to it on the Deployments page, and
  the existing "Edited" pill when its profile was edited at deploy. When the service's
  own commit differs from the row's (the catalog was at a later commit that did not
  change this profile), the marker names it: "Deployed: inference-a (at 19cfa0b)", so
  it matches what the Deployments page shows. Services whose
  commit the repository no longer holds are listed under the table with their short
  revision.
- Deploy per row: `/deploy?catalog=<id>&profile=<path>&revision=<commit>`. The first
  row's button is the page's existing Deploy.
- "Full history" button when `history_url` is set.
- Empty history (a profile with no commit of its own under its directory cannot
  happen; an unreadable history is the failure state).

Deploy page (`DeployPage.vue`), with `revision` in the query:

- A line under the title: "Revision <short commit> of <date>: <text>", and "not the
  catalog's current revision" when it is older.
- The form is for a new service: no existing service is preselected, and every read
  (placement, the edit dialog's files, the memory edit) and the `deploy` carry the
  revision.
- Above the form, each running service of the profile that is not on this revision has
  "Move to this revision": a confirm dialog like the Deployments page's redeploy, then
  `redeploy` with the revision. For a service with an edited profile the action is
  disabled with the reason redeploy would give.
- A revision that does not load shows the refusal's reason in place of the form.

Deployments page: the service's short `model_catalog_revision_id` (the commit as
deployed) under the deploy profile's name, linking to the profile's Revisions tab. The amber Redeploy hint stays as it is.

### Documentation

`docs_content/guides/catalogs.md` (the paragraph on changed profiles), the
`deploy-model` agent skill (redeploy at a revision), `docs/proposals/catalogs.md`
where it says a deploy reads the current revision only.

## Decisions

By the human (2026-12-04):

- The view is a tab named Revisions on the model detail page, as sketched.
- Deployments are marked on their revision; Deploy on a row opens the deploy page for
  that revision, which offers a new service or moving a running one.
- Approach A for the history.
- The history also shows the revisions available from the upstream that the catalog
  has not been updated to yet.
- The history is its own API call; the tab loads independently of the rest of the page.

Mine, to be checked:

- Approach 1 for deploying a revision.
- An available revision is shown but not deployable until the catalog update is
  applied.
- Parsing happens in the backend, so the API and the UI use the same words.
- `services` with `shown_on_revision_id` is part of the revisions answer, computed from
  git, instead of a new column on the service row.
- Links only for github.com upstreams.
- The deploy page's reads take the optional revision (placement, memory edit, the
  profile's files); `deploy-profiles/get` and `document/get` do not.
- With a revision, the deploy form starts a new service; moving a running service is
  its own confirm action, and redeploy gets no dry run here.
- The Deployments page shows the commit as deployed; the tab's marker names it when it
  differs from the row.
- `services` is null without `inference-services:read`.
- An edited deployment is shown on its base revision with the "Edited" pill.

## Left to the builder

- The module and function names, the cache's exact shape and its size bound.
- Whether the history fetch and the single-commit fetch share one scratch helper.
- How `deploy_profile_reference` (display name, subtitle, logo) is made for an older
  revision's files.
- The paging default; the lists are short (tens of rows).
- Drafts (`drafts/<name>` branches): the route reads the history of the catalog it is
  asked for; a draft is asked for as it is for `deploy-profiles/list`.

## Tests

- The subject parser, with the website's cases and subjects without a type.
- The history against a real git repository built in the test: a profile directory
  with several commits, a merge commit, a commit outside the directory, a catalog with
  `git_subdirectory`.
- Available rows: a branch head ahead of the current revision, a pinned catalog, a
  rewritten upstream; deploy of an available revision is refused naming the update.
- Placement: a service at a commit that did not touch the profile, at one that did, and
  at one the repository does not hold.
- Deploy and redeploy with a revision: the current one, an ancestor, a commit that is
  not an ancestor (refused), a revision whose profile does not load (refused with the
  reason), a dry run.
- Placement, the memory edit and the profile's files at a revision answer that
  revision's content, not the current one's.
- `services` for a caller with and without `inference-services:read`.
- The route's permission (`test_permissions.py` covers a new route) and its refusal
  texts.
- Frontend: the tab loads while the overview fails and the reverse; markers; the
  deploy link; the Deployments page link.

## The cold reads

To run with the `cold-read` skill before the routes are final: `revisions/list` with
its response, `deploy` and `redeploy` with `model_catalog_revision_id`. The reading to
watch for: that a deploy with a revision moves the catalog itself to that revision (it
does not).
