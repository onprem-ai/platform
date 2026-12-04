# Model catalog reads: built once per revision, answered from memory

Status: accepted (2026-12-03); cold reads run (see the end). Phases in progress. It changes how the control plane turns a
catalog revision into what the Models page, the deploy profile page and API clients
read, and the shape of those reads. How a catalog is fetched, stored and updated stays
in [`catalogs.md`](catalogs.md); what a profile contains and how it is checked stays in
[`deploy-profile-checker.md`](../architecture/deploy-profile-checker.md).

## Why

Operators wait on the Models page and on a deploy profile's page, and both get slower
with every benchmark file a catalog adds. Measured on a development control plane with
the official catalog (89 profiles, 1,016 files, 6 MB) and one control-plane backend
instance:

| What | Time |
|---|---|
| `deploy-profiles/list`, first call after the backend instance starts | 54 s |
| the same, every later call | 0.04 s |
| `deploy-profiles/check` for one profile with agentic benchmark files, on every page load | 5.1 s |
| list the revision's files in object storage | 0.17 s |
| read all 1,016 files, 32 at once | 0.50 s |
| read only the profile, compose and benchmark files (259) | 0.12 s |
| parse and summarize the 89 profiles | 18 s |
| check the 89 profiles | 51 s |

- The list's error and warning counts are kept only in the memory of the instance that
  computed them. An instance that starts, a new revision or a hardware catalog change
  reads every file of every profile again, one after another, and runs every rule.
- About 95 % of that time is YAML parsing. To learn a benchmark file's kind, the reader
  parses the whole file once per kind it tries; summarizing one profile with five
  benchmark files parsed them 42 times, checking it 115 times. Every parse uses the
  pure-Python YAML loader, although the C loader (libyaml) is in the image: 1.72 s
  against 0.29 s for one pass over the 80 benchmark files.
- Every list call validates every stored benchmark file again and recomputes every
  figure, so that a summary stored by an older release answers the current figures.
- `deploy-profiles/list` answers every profile with every benchmark file in full: 1.85
  MB, 65 % of it agentic task lines that no list view shows. The Models page, the
  Infrastructure page (every 30 seconds), the APIs page and the playground read it for
  names and logos; the deploy profile page reads it to find its own entry.

## Decisions

1. **The catalog state is built once per key and kept in memory.** The key is the
   catalog, its revision, the code version and the hardware catalog's digest. Requests
   read the built state; nothing is computed per request.
2. **No database table holds the built state.** It is a cache of an idempotent build:
   each control-plane backend instance holds it in memory, and one file per key in
   object storage lets an instance that starts load it in milliseconds instead of
   building it. `model_catalog_deploy_profiles` is removed. `model_catalogs` and
   `model_catalog_revisions` stay: they are records.
3. **Each file is read once.** One task per file reads, parses and validates it; every
   caller awaits that task. The file's kind comes from its `$schema`, once. Only the
   files a summary or a rule needs by content are read; every other file is known by
   name and size from the revision's listing.
4. **YAML is parsed with libyaml** (`yaml.CSafeLoader`), refusing duplicate keys as
   today. Features beyond what the deploy profile format uses need not be supported.
5. **Every list answers whether its data is current.** Per catalog: the revision the
   rows come from, and whether an update is being built, with its progress or its
   failure. A list never waits for a build.
6. **A list is short rows; one record and its details are separate reads.** This
   corrects the API rule in [`CLAUDE.md`](../../CLAUDE.md): `list` answers short rows,
   `get` answers one record, and the parts too long for a record are read by their own
   routes. The `overview` method goes away where `list` takes its place.
7. **One route per benchmark kind** answers a profile's benchmark file in full.
8. **The browser keeps one copy of the catalog's short rows** for every page, and
   refreshes it in the background when the catalog's live event says it changed.

## The built catalog state

What one build holds, per catalog and key:

- per profile: the row the list answers (the card's fields, every value the card shows
  computed: modalities, display names, the license tag, the figures and their
  tooltips), the record `get` answers, the check result, and the parsed benchmark
  files, each as its typed model with its computed figures;
- the profiles that do not read, each with its complete reason, as `errors` today;
- the filter options that depend only on the catalog.

What depends on the inference nodes (which GPU counts and hardware products fit a
registered node) is not part of the build; the list adds it from the nodes as today.

### The key

| Part | Why it is in the key |
|---|---|
| `model_catalog_id`, `model_catalog_revision_id` | the content; a revision is a git commit for a git catalog |
| code version | a release, or a development edit, that changes how summaries, figures or checks are computed rebuilds without a new revision |
| hardware catalog digest | the check's GPU rules read the hardware catalog |

The code version is a digest over the source of the code the build runs and the
schemas it validates against, computed once when the instance starts, the way
`checker_version()` covers the check rules today. An edit to the build in a development
checkout changes it; an edit elsewhere does not. A digest of the release number would
miss development edits; a digest of the platform's git commit would rebuild on every
unrelated commit and miss uncommitted edits.

### How a build runs

1. List the revision's files with their sizes (one object storage listing).
2. Read, 32 at once, the files the build needs by content: every profile's marker and
   compose file, every file under `benchmarks/`, and the files the marker names whose
   content a rule inspects (the logo, the OCR prompt and answer converter, smoke test
   files). A rule that only asks whether a file exists or how large it is gets the
   size from the listing. A rule that asks for the content of a file the build did not
   read is a defect that the rule's tests catch.
3. Each file has one task that reads, parses and validates it. The first caller starts
   it, every later caller awaits the same task, also while it runs; the tasks live for
   one build and are dropped with it. A failed task is the same failure for every
   caller of that build. Parsing runs in a thread (`asyncio.to_thread`).
4. Summarize, compute every figure and run every rule on the typed models.
5. Write the result as one file to object storage and replace the instance's built
   state in one step.

Target: a few seconds for the official catalog. The build is measured again on the
development server before this proposal is accepted.

### The file in object storage

```text
model-catalogs/<catalog_id>/built/<catalog_revision_id>/<code_version>-<hardware_catalog_digest>.json
```

- It sits beside the revision's content (`model-catalogs/<catalog_id>/revisions/...`),
  never inside it, so a catalog that has a `built/` directory of its own cannot collide
  with it. Pruning a revision deletes its `built/` prefix with its content.
- A build that writes its file deletes the other files under its revision's `built/`
  prefix (an older code version or hardware catalog digest), so a revision keeps one
  file. Removing a catalog deletes `model-catalogs/<catalog_id>/` whole, `built/`
  included; the cleanup at start deletes what a removal could not.
- Two instances that build the same key at once write the same bytes; the second write
  changes nothing. No lock is needed.
- A file that does not parse, or was written by another code version, is not used; the
  instance builds and writes the file again.

### When a build runs, and what a request sees

- **An instance starts:** for every enabled catalog's current revision it loads the
  file of its key, or builds it.
- **An import on this instance** (a fetch, a push, an update) builds the new key and
  waits for it before it answers, so its answer means its profiles are listed here.
- **Any other instance**, or a hardware catalog change, finds the newer key at its next
  list and builds it in the background; the pages ask again every three seconds while
  a catalog says `updating`, and a finished build sends the catalog's live event.
- **A list** answers the newest state the instance holds at once, with its status. On
  an instance that holds nothing yet, it answers no rows and the status `updating`.
- **A read of one profile** (`get`, a benchmark route, a deploy) awaits the running
  build when the instance holds nothing for that catalog yet: a few seconds once, never
  a guess and never an empty answer.

## The status in every list

Per catalog, in every `deploy-profiles/list` answer (names to be confirmed by the cold
reads):

```json
{
  "model_catalog_id": "…",
  "status": "updating",
  "rows_from_revision_id": "19cfa0bb…",
  "updating_to_revision_id": "4e2a91c0…",
  "updating_since": "2026-12-03T00:02:36Z",
  "updating_progress": {"profiles_built": 41, "profiles_total": 89},
  "failure": null
}
```

- `rows_from_revision_id` is null when the instance holds no rows for the catalog yet;
  then the catalog has no rows in the answer, and an empty list means "not built yet",
  never "no profiles".
- The rows are replaced in one step when a build finishes: they are never half from one
  revision and half from another. `updating_progress` counts profiles built in the
  background, not rows in the answer.
- `failure`, when set, is the operator message (what failed, `Cause:`, `Fix:`) and its
  `error_report_id`.
- Reading the list never waits and changes no catalog. When it finds the instance's
  state older than the key PostgreSQL gives (a revision, a code version or a hardware
  catalog this instance has not built), it starts that build in the background: the
  instance converges on PostgreSQL even when it missed a notice.
- `errors` are profiles that do not read (no row); a row's `check_errors` and
  `check_warnings` are the stored check result of a profile that reads.

| Status | Meaning |
|---|---|
| `current` | the rows are built from the catalog's current revision with the current code and hardware catalog |
| `updating` | a newer revision is being imported or built; the rows are the previous state's, or none yet |
| `failed` | the last import or build failed; the rows are the last good state's, and `failure` carries the operator message and the error report id |

The import already in progress is the catalog row's lease ("Updates across
control-plane backend instances" in [`catalogs.md`](catalogs.md)); the list reports it
as `updating` as well, so an operator sees one state from fetch to finished build. A
profile that does not read never fails its catalog: it stays in `errors`, as today.

The pages refresh on the catalog's live event over Socket.IO (`model_catalog_inventory`).
A script or an agent reads the status and asks again; the answer is fast in every
state.

## The reads

| Route | Answers |
|---|---|
| `GET deploy-profiles/list` | one short row per profile (what a card, a table line, the filters and the sort read, and the file each kind's card figures come from), the per-catalog status, `errors`, `filter_options`; paged when `limit` is given |
| `GET deploy-profiles/get` | one profile: `built_from_revision_id`, the row's fields, the weights and images a download fetches (`sources`, `images`), each benchmark kind's headline figures with the file and GPUs they come from, one short entry per benchmark file (path, kind, measured on, GPUs), and `stored_check_result` with `checked_at`: part of the build, so it matches `built_from_revision_id`, the running checker and the hardware catalog, and is never null for a profile that reads. The headline is the newest performance file on the profile's qualified GPUs |
| `GET deploy-profiles/performance-benchmarks/get` | one performance benchmark file in full: every workload and level, and its computed figures |
| `GET deploy-profiles/embedding-benchmarks/get` | one embeddings benchmark file in full |
| `GET deploy-profiles/ocr-benchmarks/get` | one OCR benchmark file in full |
| `GET deploy-profiles/decision-benchmarks/get` | one decision benchmark file in full |
| `GET deploy-profiles/agentic-benchmarks/get` | one agentic benchmark file in full, with every task line |
| `GET deploy-profiles/document/get` | the profile's own `ai-deploy.yaml` as written, its journal and its license names (today `deploy-profiles/detail`, renamed: a cold reader could not tell `detail` from `get`) |
| `POST deploy-profiles/check` | runs every rule now for "Check again"; writes nothing and does not replace `stored_check_result`, and its description says so |

- Every benchmark route takes `model_catalog_id`, `deploy_profile_path` and the file's
  `path` relative to the profile, exactly as `get`'s `benchmark_files` names it; it
  answers exactly that file, never "the newest". The file's own content and the
  `computed_figures` the control plane derived from it are separate fields.
- A list row measures 1.6 to 2.3 KB (64 checked-in profiles, about 119 KB together),
  most of it the card's description; a test holds it to a budget. The weights and
  images only the download dialog reads are in `get`, not in the row. `get` carries
  the whole stored check result, so it is longer than a row; a benchmark file's
  content is only in its own route.
- `deploy-profiles/overview` is removed; `list` is the short read.

## The pages

**Every page that names profiles** (Models, Infrastructure, APIs, playground, the
deploy profile page) reads one shared copy of the list in the browser. It loads once
per sign-in, refreshes in the background on the catalog's live event, and never blanks
a page that already shows rows. The Infrastructure page's 30-second reload and the
APIs page's and playground's double read on first visit go.

**The Models page**
- Draws from the shared copy at once; a first visit shows the spinner only until the
  first answer, and the catalog's status beside the catalog filter.
- Stays mounted when the operator leaves it: today the `KeepAlive` sits inside the
  error boundary, whose key changes with every page, so the page is destroyed on every
  navigation and loads again.
- Searches and filters in the browser over the short rows (decided for now); every
  value it filters on comes from the backend.
- Identifies a card by catalog and path, not by path alone (a catalog and its draft
  share paths).
- Redraws one card when its download or deployment status changes, not the whole grid
  every one to two seconds.

**The deploy profile page**
- Reads `get` and `document/get`; a benchmark kind's full file only when its details open.
- Shows the stored check result; "Check again" runs `deploy-profiles/check`.
- Reads README.md only in the files view.
- Reloads after a save, drops an answer that arrives for a profile it no longer shows,
  gives every region its own spinner, and says what failed: never "the catalog no
  longer lists" for a slow answer or a profile that does not read.
- Draws charts, GPU memory and capacity figures the backend computed.

## Phases

1. **Read once, parse fast.** Decisions 3 and 4 in the import and the check. Measured
   again on the development server.
2. **Built state.** Decisions 1, 2 and 5: the build, its key, the file in object
   storage, the status in the list; `model_catalog_deploy_profiles` and the per-request
   recomputation removed.
3. **Reads.** Decisions 6 and 7, and the API rule in `CLAUDE.md`.
4. **Pages.** Decision 8, the Models page and the deploy profile page.

## Decided at review

- The deploy profile page shows the stored check result; "Check again" runs a fresh
  check.
- The file in object storage stays: it makes a starting instance answer at once.

## The cold reads

Run per [`CLAUDE.md`](../../CLAUDE.md), each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `deploy-profiles/list` answer with the per-catalog status (`current`, `updating`, `failed`) | Correct on all three states, including the first start (empty rows with `updating` is "not built yet"). Asked: does reading start a build; are rows ever mixed across revisions; does `profiles_done` count visible rows; what `failure` holds; how `errors` relates to `check_errors` | Passes with gaps, each closed in the answer's description: reading never builds; rows swap in one step; `profiles_built` counts the background build; `failure` is the operator message and `error_report_id`; `errors` are profiles that do not read. |
| `deploy-profiles/get` with `check`, `detail`, `check` POST and the benchmark routes | Correct on `get` and on the benchmark route for a chart. Could not tell whether the `check` block is stored or fresh, what `detail` adds, whether POST `check` writes, or which file the headline performance comes from | Passes with gaps. `check` became `stored_check_result` with `checked_at`; `detail` became `document/get`; POST `check` says it writes nothing; `performance_headline` names its file and GPUs. The reshaped excerpt was read again (next row). |
| `deploy-profiles/get` reshaped (`built_from_revision_id`, `performance_headline` with its file, `stored_check_result` with `checked_at`, `document/get`) | Correct on all five tasks: one profile's built record, the author's file from `document/get`, fresh problems from POST `check`, the chart from the performance route, staleness from `checked_at`. Asked whether POST `check` updates the stored result, what triggers a re-check, which file is the headline, whether the stored result can be null | Passes with gaps, closed in the descriptions: POST `check` stores nothing; the stored result is part of the build, so it always matches `built_from_revision_id`, the running checker and the hardware catalog, and is never null for a profile that reads; the headline is the newest performance file on the profile's qualified GPUs. |
| `deploy-profiles/agentic-benchmarks/get` | Correct: read-only, one stored file, runs nothing; guessed `figures` is computed. Asked whether figures are stored or computed, whether `path` is relative to the profile, whether it answers that file or the newest, how to find paths | Passes with gaps: `figures` became `computed_figures`; the description says `path` is relative to the profile, as `get`'s `benchmark_files` names it, and that exactly that file is answered. |
