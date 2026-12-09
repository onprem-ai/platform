# Catalogs: sources, revisions, updates, and references

Status: accepted (2026-10-12). Implemented: phase 1 (revision-addressable
storage), phase 2 (public git catalogs over HTTPS, the update check and apply), phase 3 (push, and pull, its counterpart) and phase 4 (updates across
instances). Phases 5 to 7 wait for review. This document owns everything about catalogs as containers of
content: where a catalog comes from, how its content is stored and pinned, how it is
updated, and how one document references an entry of a catalog. What a deploy profile
contains and how it is checked stays in
[`deploy-profile-checker.md`](../architecture/deploy-profile-checker.md); how a profile becomes a
deployment plan stays in
[`deployment-plan-execution.md`](../architecture/deployment-plan-execution.md).

## Why

- **Git catalogs are refused.** The registry accepts the source type `git` and refuses
  every registration with "not implemented yet". A publisher who keeps a catalog in a
  repository, the way every catalog in this repository is kept, cannot hand it to a
  control plane.
- **Developing a profile has no short path.** A developer who wants to try a profile
  must copy files into the control plane's object storage by hand, with its storage
  keys, or open a pull request against the built-in catalog.
- **Content is not revision-addressable.** A catalog's content lives once per catalog
  (`model-catalogs/<id>/<path>`) and is replaced wholesale by every import, while
  services, download requests and revision rows record a revision id. The files of any
  revision but the current one are gone the moment the next import lands, so the pin
  points at nothing.
- **Updates do not span control-plane backend instances.** "Import in progress" is held
  in the memory of the instance that started it; another instance answers "not
  running" and may start a second one. There is no "update available" at all.
- **Names come from a path, without the rules that make that safe.** A deploy profile is
  named by its deploy profile path, its directory's path from the repository's root
  (`rtx6k/gemma-4-e4b-it-nvfp4`); renaming the directory silently retires the name. A
  hardware product's id is a free-standing string, and the hardware catalog cannot be
  anything but the one directory in the image.

## Decisions

1. **Every reference resolves through a registered catalog.** A catalog is registered in
   the control plane with an id, a source and a pinned revision. Documents and API
   requests name an entry as `@<catalog_id>/<path>`; the source a catalog comes from is
   the registry's business, never the reference's. This is the pattern of `.npmrc`
   scopes and of Claude Code's plugin marketplaces: the name is the identity, the
   location is configuration.
2. **One catalog, any kind of content.** A catalog holds deploy profiles and hardware
   products, each kind under its own top-level directory. One registration
   covers a repository, and a pull request can add a profile together with the hardware
   product it needs, pinned to the same revision.
3. **Content is stored per revision and never replaced.** A revision is written once
   under its own prefix and kept while anything references it.
4. **Sources: built-in, git, object storage directory, pushed.** All four feed one
   import; a catalog's source can change without its id or any reference changing.
5. **Git is fetched by the `git` program**, hardened, as a child process with a timeout
   and a memory cap, never by a library inside the control plane.
6. **Changing a catalog is privileged.** Adding, pushing, updating and removing a
   catalog need `model-catalog:write`, which a control plane API key reaches only when its
   scopes name it.
7. **Updates are checked automatically and applied by an operator**, from the UI, the
   API or MCP; a deployed service keeps the revision it was deployed from until it is
   redeployed.
8. **A published path is never reused.** An entry that disappears from a catalog is
   retired, and its path can never name a different thing again.
9. **Direct references are kept open, not built.** A reference that names a repository
   inline is described below as future work.

## Vocabulary

| Concept | Name |
|---|---|
| A registered collection of documents with its own revisions | catalog |
| Its id in the registry and in references, kebab-case, no `/` | catalog id |
| Where the content comes from | catalog source (`builtin`, `git`, `pushed`) |
| One immutable snapshot of a catalog's whole content | catalog revision |
| The revision the index is built from | current revision |
| The newest revision the source offers, not yet applied | available revision |
| A name of one entry: `@<catalog_id>/<path>` | catalog reference |
| The catalog that ships in the image | built-in catalog `@onprem-ai` |
| Upload a local directory as a catalog's next revision | push |

"Catalog" replaces "model catalog" wherever the thing meant is the container, because
a catalog holds more than models. "Deploy profile" and "hardware product" keep their
names; they are kinds of entry.

## The catalog layout

```text
<catalog root>/
  README.md
  models/                       deploy profiles
    rtx6k/gemma-4-e4b-it-nvfp4/
      ai-deploy.yaml            the marker: this directory is one deploy profile
      compose.yaml
      ...
  hardware/                     hardware products
    nvidia/h200/
      hardware-product.yaml     the marker: this directory is one hardware product
      README.md                 facts in prose, each with its source link
      images/nvidia-h200.jpg
```

A marker file makes its directory an entry; every other file is the entry's own content,
published byte for byte. A directory with two markers, or a marker inside another
entry's directory, is refused naming both paths. A catalog may hold any subset of the
three kinds.

There is no built-in catalog in the image. The control plane reads profiles only from
git catalogs, the official one being https://github.com/onprem-ai/deployment-catalog.
`planes/control/backend/tests/fixtures/deploy-profiles/` is a test-fixture snapshot the
backend tests read, not a catalog.

## References

```text
reference   = "@" catalog-id "/" path
catalog-id  = lowercase letters, digits, single hyphens; at most 64; no "/"
path        = segment *( "/" segment )    ; below the kind's directory
segment     = lowercase letters, digits, ".", "_", single hyphens
```

- `@onprem-ai/nvidia/h200` is the hardware product in `hardware/nvidia/h200/` of the
  built-in catalog; `@onprem-ai/rtx6k/gemma-4-e4b-it-nvfp4` is the deploy profile in
  `models/rtx6k/gemma-4-e4b-it-nvfp4/`. The kind is the field's, never the
  reference's: `hardware.gpu.product` names a hardware product, the deploy request names
  a deploy profile.
- The scope is always written. There is no short form for the built-in catalog: one
  thing has one spelling, in profiles, in the API and in stored records.
- YAML reserves `@` at the start of a plain value, so a reference in YAML is quoted:
  `product: "@onprem-ai/nvidia/h200"`. The parser's own error does not say so; the
  profile import catches it and answers with the quoted spelling.
- A pin, if one is ever needed in a reference, uses `#`
  (`@onprem-ai/nvidia/h200#<revision>`), never a second `@`.
- Records store the reference whole, as one string column, and every lookup is by that
  string. A page address keeps the shape git hosting sites use, with the catalog in
  place of owner/repo and the path's slashes kept: `/models/<catalog>/tree/<path>` for
  a deploy profile, `/models/<catalog>/blob/<path of a file>` for one of its files.

### Paths are promises: the never-reuse gate

npm, Docker and Hugging Face can take an identity from a path because a published name
is never silently given a new meaning. The same rule here:

- Every catalog carries `catalog.yaml` at its root listing its retired paths per kind:
  paths that once named an entry and must never name another.
- A gate (`dev/gates.sh catalog-paths`) compares the built-in catalog's entries with the
  last release's and fails when a path disappeared without being listed as retired, or
  when a retired path names an entry again.
- The import enforces the same rule for every catalog against the revisions it already
  imported: a revision that drops a path without retiring it, or revives a retired one,
  is refused with both paths named.
- A record pointing at a retired path stays readable (the revision it was pinned to
  still holds the files); a new deploy of it is refused with "this deploy profile was
  retired from @catalog; pick its successor".

We do not redirect a retired path to a new one. A redirect makes two names for one
thing, and a hardware product redirect would silently make a profile mean a different
GPU.

## Sources

| Source type | Content comes from | Written by | "Available revision" means |
|---|---|---|---|
| `builtin` | the image's `BUILT_IN_CATALOG_DIR` | the control plane, at startup | the image's own content, when it differs from the current revision |
| `git` | a repository and a branch, tag or commit | the control plane, by fetching | the commit the branch or tag points at now |
| `pushed` | a directory uploaded with `push` | the person or job that pushes | always the current revision: a push applies itself |

A source can be changed on a registered catalog (for example `pushed` to `git` once a
developer's catalog moves into a repository); the id, every reference and every revision
already imported stay.

### The registry

The registry is today's `model_catalogs` table, renamed `catalogs` with its columns
renamed to match (`model_catalog_id` to `catalog_id`, and so on). Its new columns,
reshaped by the cold read below:

| Column | Meaning |
|---|---|
| `git_repository_url` | the repository, for `git` (today's `source_location`, renamed: the cold read asked where other sources live, and a column named for every source answered nothing) |
| `git_ref` | branch, tag or commit, for `git` |
| `git_subdirectory` | the directory inside the repository that is the catalog's root, for `git`; NULL for the whole repository. Profile ids are paths relative to it, so one repository is registered once per ref and subdirectory. Set at registration and never changed: a revision is a commit, and another subdirectory would store other content under the same revision id |
| `current_catalog_revision_id` | the revision the index is built from |
| `available_catalog_revision_id` | the newest revision the source offers; equal to the current one when there is nothing to apply |
| `available_checked_at` | when the source was last asked |
| `last_check_status`, `last_check_reason` | the outcome of the last check, with the complete sanitized reason when it failed |
| `import_started_at`, `import_lease_expires_at` | the import in progress, if any, and when another instance may take it over |

A check constraint ties the git columns to `source_type = 'git'`, and another names the
three source types. Today's `last_fetch_*` columns stay, renamed `last_import_*`, and
carry the last import's outcome.

There is no source that reads a directory synced into object storage. It needed object
storage keys outside the control plane's permissions and audit, a storage endpoint
reachable from the developer's machine, and it checked nothing before the content
landed; a push does all of that through the control plane's API. Migration 0088 turned
every such catalog into a `pushed` one (its stored revisions were already its content).

## Storage: one prefix per revision

```text
model-catalogs/<catalog_id>/revisions/<catalog_revision_id>/<path>
model-catalogs/<catalog_id>/revisions/<catalog_revision_id>/SHA256SUMS
```

The layout extends the existing `model-catalogs/` prefix; the prefix is renamed
`catalogs/` with the tables in phase 6.

- An import writes the revision's files under its own prefix, then the revision row,
  then moves the current pointer, in that order: a row never names a revision whose
  files are incomplete, and a reader never waits on a lock while a revision is written.
  The advisory content lock and its wholesale delete-and-rewrite go away.
- A revision id is a git commit SHA for `git` and `tree-<sha256>` over the files
  (`control_plane.tree_digest`) for every other source, as today.
- Retention keeps every revision any record references (an inference service, a model
  artifact request, a deployment plan's provenance), plus the newest
  `retained_revisions`. A referenced revision is never pruned; pruning deletes the
  revision's prefix and then its row.
- Every reader reads the revision it was given. A deploy and a redeploy read the
  current revision, or the applied commit the request names as
  `model_catalog_revision_id` (`docs/proposals/deploy-profile-revisions.md`), and record
  it. `set-replicas` of a running service reads the service's own deployed profile
  snapshot, so adding a replica runs exactly what the others run.

## Git

### How a fetch runs

1. `git ls-remote -- <url> <ref>` resolves the branch or tag to a commit. This is also
   the update check, and it transfers a few hundred bytes.
2. If the commit is already a revision, nothing more happens.
3. `git fetch --depth 1 -- <url> <commit>` into a fresh temporary directory, then
   `git checkout` of that commit.
4. The files are read, checked against the import's bounds, parsed and written to the
   revision's prefix. The commit SHA is the revision id.
5. The temporary directory is deleted, success or failure. Nothing durable stays on the
   control-plane backend instance.

### Why the `git` program

| | `git` program | dulwich (pure Python) | pygit2 (libgit2) |
|---|---|---|---|
| Server compatibility | the reference implementation | common paths only | most, with auth gaps |
| Fetch one commit, no history | yes | limited | limited |
| Our async contract | `asyncio.create_subprocess_exec` | synchronous: network I/O in a thread, which the rules forbid | same |
| A hung or hostile fetch | the child is killed; nothing remains in the control plane | a thread that cannot be stopped | a native crash inside the control plane |
| Memory | capped in the child | the control plane's | the control plane's |

The runtime image gains the `git` package (and, with authentication, `openssh-client`)
at an exact version from a dated snapshot of the base image's Debian release, recorded
in `SECURITY.md`'s supply-chain section. A server whose certificate comes from a private
certificate authority is trusted through `CATALOG_GIT_CA_BUNDLE_FILE`, as
`OIDC_CA_BUNDLE_FILE` does for single sign-on.

### Hardening, on every call

- Arguments: `--` before every URL and ref; a URL or ref starting with `-` is refused.
- Transports: `https` only (and `ssh` with authentication):
  `-c protocol.allow=never -c protocol.https.allow=always`. `ext::`, `file://` and
  plain `http://` are refused.
- Configuration: the environment holds only `PATH`, `HOME` (the temporary directory),
  `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_TERMINAL_PROMPT=0`,
  `GIT_ASKPASS=/bin/false` and `GIT_LFS_SKIP_SMUDGE=1`; `-c core.hooksPath=/dev/null`,
  no submodules, `-c http.followRedirects=false` so a redirect cannot leave the allowed
  host.
- Resources: a timeout per call (`CATALOG_GIT_TIMEOUT_SECONDS`, default 300), the
  address-space cap the error report collector already applies, and the existing
  bounds on files and bytes, checked before anything is read into memory.
- Errors: git's standard error is kept, credentials removed (`redact_text`), and placed
  in the import's reason, so an operator sees "Repository not found" or "Could not
  resolve host" in git's own words.

### Authentication: a later phase

The first phase fetches public repositories over HTTPS. A repository that asks for
credentials fails at once, because prompts are switched off, with: "This repository
requires sign-in, which catalogs do not support yet. Make it readable without sign-in,
or push the catalog from a local directory with `onprem-ai-ctl catalog push`." The
registry's `credential_secret_file` column stays, so authentication arrives as an
addition: an HTTPS token through a credential helper that reads that file, and SSH with
a key and per-catalog pinned host keys (`StrictHostKeyChecking=yes`). Credentials never
enter a URL, a log line or an error.

## Who may change a catalog

A catalog's compose files decide which containers run on the inference nodes, so every
change to a catalog's source or content is privileged: adding a catalog, changing its
repository, ref or subdirectory, pushing a revision, applying an update, checking for
one, and removing it, all under `model-catalog:write`.

- In the browser only Administrators hold it. A control plane API key reaches it only
  when its scopes name it (`PRIVILEGED_PERMISSIONS`, `docs/architecture/authentication.md`):
  a key that leaks with the default scope reads catalogs but cannot make an inference node
  run a container of the key holder's choosing.
- Any `https://` host may be added. We do not keep a list of allowed git hosts in the
  deployment's configuration, because it made the administrator enter each repository's
  host twice, could only be changed on the machine, and did not cover a pushed catalog,
  which carries the same power. The person who adds a catalog approves its source; where
  the control plane may connect to is the network's firewall to decide.
- The fetch stays hardened whatever the host: HTTPS only, no redirects, no credentials in
  the address, no configuration from outside, a timeout and a memory cap (**Git**).

## Pushing and pulling: git

Every catalog is a git repository on the control plane, served by the catalog git server
(`planes/control/catalog-git`; storage in `docs/architecture/data-architecture.md`). A
catalog is pulled with `git clone` and changed with `git push`: the catalog's page shows
the clone command, and the password is a control plane API key that may change catalogs
(`model-catalog:write`). A draft is the branch `drafts/<draft name>` of its catalog's
repository, cloned and pushed there. The control plane reads the refs of a push before
it forwards it: a push to the catalog's branch or to a draft's branch is imported
before git's answer ends, with the outcome in git's output, and a push to any other ref
is refused in git's own answer (`control_plane/catalog_git_server.py`). The operator steps are in the guide
`docs/guides/models-and-deployments/catalogs.md`. `onprem-ai-ctl` has no catalog
command: `onprem-ai-ctl catalog` names the git steps and changes nothing.

## Updates across control-plane backend instances

- **The import in progress is a row, not memory.** Starting an import sets
  `import_started_at` and `import_lease_expires_at` on the catalog's row with
  `UPDATE ... WHERE import_lease_expires_at IS NULL OR import_lease_expires_at < now()`;
  the instance whose update matched runs the import and renews the lease while it
  runs. Every instance answers "importing since ..." from the row, and an import whose
  instance died is taken over when its lease expires.
- **One checker for every instance.** A periodic task on every instance takes a
  transaction-level try-lock in PostgreSQL (`pg_try_advisory_xact_lock`) and, if it got
  it, asks every enabled catalog's source for its newest revision and writes
  `available_model_catalog_revision_id`, `available_checked_at` and the check's outcome.
  The others skip that round. Interval: `CATALOG_UPDATE_CHECK_INTERVAL_SECONDS`, default
  3600 (implemented in phase 2).
- **Applying is explicit.** `POST /api/v1/model-catalog/catalogs/check-updates` asks
  the source and imports nothing; `POST /api/v1/model-catalog/catalogs/fetch-updates`
  applies, and for a git catalog it imports exactly the commit the last check found.
  It answers 200 when the import is done, with the outcome and the new revision's
  counts; an import still running after 240 seconds (below the edge's 300-second read
  timeout) is answered 202 with `import_finished: false` and how to wait for it.
  The view carries `available_model_catalog_revision_id`, `available_checked_at`,
  `update_available` and the check's outcome; the UI shows "update available" with the
  revision and when it was found, and an **Update** action. Built-in content is the exception: it is the image's, and is
  applied at startup.
- **A rolling software update never moves the built-in catalog backwards.** The
  built-in import records the release it came from on the revision row
  (`model_catalog_revisions.imported_by_release`, NULL for every other source and for a
  development checkout, which runs no release); an instance of an older release that
  restarts after a newer one finds a newer release's built-in revision current and
  leaves it. Only startup seeding is held back: an operator's own update is theirs.
- **Lease timing:** a claim lasts `IMPORT_LEASE_SECONDS` (120) without renewal and is
  renewed every 30 seconds while the import runs; the release frees only its own claim,
  so an import taken over after a stall is never ended by the instance that stalled.
  The catalog's view carries `import_started_at` while an import runs anywhere.

Every catalog change reaches every browser through the existing notification bus and
Socket.IO, as imports do today.

## Hardware products in folders

The hardware catalog becomes the `hardware/` kind of a catalog: one directory per
product, `hardware-product.yaml` as the marker, with the entry format of
[`docs/architecture/hardware-catalog.md`](../architecture/hardware-catalog.md) minus
`hardware_product_id`, which is the reference. A product may carry a README with its
facts and their sources, and an image (`image:` names a file in its directory). The
index `hardware_products` keys by the reference and gains `image_path`; the frontend's
own image table and the node's model alias table give way to the image the control
plane resolves, as a follow-up.

## Engines are not a kind

What each inference engine can do lives in the code of the deploy profile checker, not
in a catalog kind of its own: for a handful of engines, a format with its schema and
import costs more than the tables it would replace
([`deploy-profile-checker.md`](../architecture/deploy-profile-checker.md), "Engine knowledge lives in the
code"). A profile names its engine as `runtime.engine: vllm`.

## Direct references: kept open, not built

A reference could some day name a repository inline, for quick experiments, the way
Terraform module sources and Claude Code plugin sources do:

```text
git+https://10.0.4.12/acme/catalog.git//models/rtx6k/my-profile#3f9c2e1
```

`//` would separate the repository from the path, `#` the ref, and the leading `git+`
would never collide with `@`. Using one would register an unnamed catalog, resolve the
ref to a commit, and pin it, under the same permission and with no credentials in the
reference. It is not built, because every case it serves is served by pushing a
local directory, and because it brings repository fetching into every place a reference
is read. The reference grammar leaves room for it: only references starting with `@`
are valid today.

## The cold reads

Run per [`CLAUDE.md`](../../CLAUDE.md) ("the cold-read test for every interface"), each
by a fresh agent shown only the excerpt. The excerpts are quoted as they were read; the
commands are now `onprem-ai-ctl catalog push` and `pull`, and their flags and parameters
are named in [`cli-names.md`](cli-names.md).

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `onprem-ai catalog check ./my-catalog` | A lint step; unsure whether it is offline or contacts a server; suggested `publish --dry-run` itself | Fails. Replaced by `push --dry-run`. |
| `onprem-ai-ctl catalog push ./my-catalog --catalog @dev-alice --dry-run` | Correct (uploads, `--dry-run` writes nothing, `@` a scope); asked whether it adds or replaces, whether it creates a missing catalog, what a dry run needs, which control plane | Passes with four gaps, all answered in the help text above. |
| `push --help` with `--create` | Correct on create, replace and pinning; asked which control plane, what "no longer listed" means, and about concurrent pushes | Passes; the help now names the control plane (the one `control-plane login` signed in to), says "not in the new revision", and the precondition refuses a concurrent push. |
| `CREATE TABLE catalogs (...)` | Correct on rows, sources, current and available, and the lease; asked where each source's content lives, what ties git columns to the source, what "available" means for `pushed`, where a failed import's reason is | Passes with gaps; the registry section answers each (git columns, check constraints, per-source meaning, `last_import_*` and `last_check_*`). |

| `plan-push` and `push-revision` (request and answer) | Correct on the order, the tar's content, the precondition and the list as the whole catalog; asked how plan-push and dry_run differ, whether invalid profiles go live, whether create overwrites, whether the planned id is reserved | Passes with gaps, each closed: plan-push takes no precondition and answers the current revision, the planned id is `resulting_...` and documented as computed, unreadable profiles refuse the push unless `allow_unreadable_profiles`, create applies only to a catalog that does not exist. |
| `onprem-ai-ctl catalog push --help`, first version | Correct on the push; found no confirmation, no word on `.git`, unclear what a dry run sends, "run again" inviting a blind re-push, whether `@` is typed | Fails on safety. A push that removes files or creates the catalog asks (`--yes` for scripts), `.git` is skipped and said, the dry run's upload is said, the re-push advice says to read the removed list. |
| `onprem-ai-ctl catalog push --help`, final | Correct on every point; asked whether `.gitignore`d files and hidden files are sent, and whether a dry run's upload stays | Passes; the help now says hidden files are sent, `.gitignore` is not read, and a dry run's files are discarded. |
| `onprem-ai-ctl catalog pull --help`, first version | Correct on downloading, verifying, keeping extras and the push guard; asked which revision "differs" compares against, whether a "no" skips or aborts and what gets recorded, what happens after a partial failure, and noted that `--yes` would overwrite edits silently | Fails on safety. Pull now tells your edits from the catalog's changes by the recorded `SHA256SUMS` and names each edit it replaces; the record is written only when every file landed. |
| `onprem-ai-ctl catalog pull --help`, second version | Correct on every case; asked about a directory never pulled, false conflicts after a partial pull, how "a person" is detected, deleted files, and whether push sends added files, and noted `--delete --yes` | Passes; the help now answers each (every difference is replaced without a record; a file matching the revision is never replaced; a terminal; deleted files come back; added files are pushed; `--delete-local-extras --yes` deletes added files). |

The renamed setting and the registry are read again cold before the phase that ships
each; the readings go into that change's description.

## Phases

Each phase is one change with its gates green.

1. **Revision-addressable storage.** Content under `model-catalogs/<id>/revisions/<rev>/`,
   imports that write before they point, reference-aware retention, every reader on a
   given revision; the content lock removed.
2. **Git, public HTTPS.** `git` in the image, the hardened fetch, the update check,
   apply.
3. **Push.** `SHA256SUMS` per revision, plan-push and push-revision with their
   precondition, the text-file push for MCP, the CLI. The UI upload is a follow-up.
4. **Updates across instances.** The import lease, the single checker, the built-in
   release guard.
5. **Git authentication.** HTTPS tokens and SSH with pinned host keys.
6. **References.** `@catalog/path` everywhere, the registry and table renames, the
   built-in catalog's new layout, hardware products in folders, the never-reuse gate.
   No data migration: nobody runs the platform yet, and existing records are rebuilt.

## Decisions for review

1. **Rename `model_catalogs` to `catalogs`** and its revision and index tables to match,
   in phase 6 (an extension of the existing structures, not a new one).
2. **The prefix rename** `model-catalogs/` to `catalogs/` in phase 6, with the tables.
   Phase 1 only extends the existing prefix with `revisions/`.
3. **`git` in the control plane's runtime image**.
4. **`catalog.yaml`** at a catalog's root, holding its retired paths.
