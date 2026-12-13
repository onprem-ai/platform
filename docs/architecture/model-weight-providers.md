# Model weight providers

## Scope

A model weight provider is a party and protocol that an inference node downloads model
weights from. This document describes the providers the platform has, how one weights
entry travels from a deploy profile to a directory on an inference node, and how to add a
provider. The deploy profile format of a weights entry is in
[`examples/model.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/model.md); the
wire contract is `CachedFileSetSource` in
`contracts/proto/onprem_ai/platform/v1/inference_management.proto` and
[`contracts/management.md`](../../contracts/management.md).

## The providers

| Provider | Value of `provider` | Downloads from | Credential | Verification |
|---|---|---|---|---|
| OnPrem AI model storage | `onprem-ai` | a published repository (`repository`) | none for public repositories; the license key when one is configured | the repository's `SHA256SUMS`, signed with a Sigstore bundle (`SHA256SUMS.sigstore.json`) |
| Hugging Face | `huggingface` | one repository at one pinned commit (`repository`, `revision`) | none for public repositories; the access token when one is stored, which gated and private repositories need | the SHA-256 the hub publishes for every file |
| OCI | `oci` | a digest-pinned OCI artifact (`reference`) | none | defined by the format; this control plane cannot download it yet, and the deploy profile checker reports it (`model.weights-downloadable`) |

Every provider selects files the same way, with exactly two options:

- `files` left out (or `null`): the inference node downloads every file of the
  repository.
- `files` present: the inference node downloads exactly those paths; an empty list
  downloads none.

There is no other way to select files: no patterns, no subdirectory, no exclusions. The
deploy profile checker warns about a left-out list (`model.weights-file-list`), because
a list names exactly the files that reach the inference node, and nothing else (pickle
weights that run code when loaded, custom Python modules, scripts) arrives unreviewed.
It also warns about an empty list, which leaves the engine nothing to load, and about a
list that names files that run code (`model.weights-executable-files`: Python modules,
native libraries, scripts, pickle files). The
contract carries the difference: an unset `FileSelection` is every file, a set one with
no `files` is none.

## From a deploy profile to a directory

1. **The deploy profile** names one weights entry per role under `model.weights`
   (`ai-deploy.yaml`). Its schema (`ai-deploy.schema.json`) and its reading model
   (`AiDeploy*Weights` in `control_plane/ai_deploy_profiles.py`) define each provider's
   fields.
2. **The control plane** turns the entry into its provider's source model and derives
   the model weights cache key from it (`model_weights_cache_key_for` in
   `control_plane/model_weight_providers`). The key is the model weight's name in the
   desired state, unique together with the provider, and the directory name of its
   cached files on every inference node.
3. **The desired state** carries the key and the source to the inference node
   (`ModelWeightSpec`, with exactly one provider set in `CachedFileSetSource`).
4. **The inference node** validates the source (`SpecFromProtobuf` in
   `internal/modelweights/domain.go`, through `internal/modelweights/providers`),
   checks that the key is the one its rule derives, and queues one download job.
5. **The download** takes an immutable snapshot of the files with their sizes and
   checksums, downloads them into a staging directory, verifies them, writes
   `SHA256SUMS` beside them, and renames the staging directory to
   `<cached file set directory>/<provider>/<model_weights_cache_key>` in one step.

### Cached file sets and their content kind

Model weights are one kind of cached file set: a pinned set of files from one source that
the control plane wants on one inference node, downloaded once into the node's cache,
checked, kept or removed by its retention policy, and mounted read-only by whoever names
it. What the files are used for is the set's `content_kind`: `model-weights` (an engine
loads them; a replica mounts them) and `benchmarks` (a benchmark load generator reads
them; a replica job mounts them). It names the use, never the shape or the source: the
download, the cache and the directory on disk are the same for every content kind, any
provider serves any kind, and the kind decides how an operator sees the set on the node's
Downloads ("Model weights" or "Benchmark files") and the retry hint the control plane gives.
A replica job's mounts may name a set of any kind; what a job uses its files for is the
control plane's business. Container images are not cached file sets: the container
runtime pulls and stores them.

We keep one structure for every kind, because a structure per kind repeats the same
download, check, retention and mount pattern once per kind, and the next kind would add
another copy.

The desired state carries the sets twice within this major version, from one list of
rows so the two cannot disagree (`control_plane/desired_state.py`):
`DesiredState.cached_file_sets` holds every set of every kind, and `model_weights` holds
the sets of kind `model-weights` for an inference node of an earlier release. Which list
a node acts on is decided by the message's presence, never by a flag: a node that reads
`cached_file_sets` acts on it alone, and a control plane of an earlier release, which
leaves it unset, makes the node act on `model_weights` and keep every set of another
kind (`internal/modelweights/cached_file_sets.go`). Either way, the node never deletes a
set that a replica or a job of the same revision names. A replica's mounts travel the
same way: `cached_file_set_mounts`, and the same names in `model_weight_directories` for
a node of an earlier release. The older fields go in the next major release.

### The model weights cache key

The model weights cache key is the name computed from a model weight's source. Nobody
chooses it; it is the same on every inference node, and it is the directory name of the
cached files. The files behind it are a cache: a directory deleted by hand is downloaded
again. A model weight whose download completed and whose directory holds no `SHA256SUMS`
(every finished download writes it after its files) is not ready, so no replica mounts
it, and the next desired state the node receives pulls it again, at the latest the first
one after the node starts; the pull reuses every file still there that verifies. A
complete directory another inference node wrote (one cached file set directory used by
an installed release and a development stack on one machine, one at a time) is verified
and kept without downloading.

Because they are a cache, one desired cached file set or model image never costs a node
more than itself. An entry whose stored row the control plane cannot read (a name an
earlier release stored that a rule now refuses, a row changed by hand) is left out of
that node's desired state, which is built and sent with everything else; the entry gets
an error report (`desired-entry-unreadable`, operation `desired state: build`) whose
message names it, the reason and the fix: remove it under the node's Downloads, and
request it again. The node's list shows it by the name it was stored under, with that
error. Strict validation belongs where a request writes the row, never where a stored
row is read back. Each provider owns its rule, in one place on each plane
(`control_plane/model_weight_providers` and `internal/modelweights/providers`); both
test against the shared cases in `contracts/model-weights/cache-keys.yaml`, and the
node refuses a desired model weight whose key differs from its own derivation.

| Provider | Model weights cache key |
|---|---|
| `onprem-ai` | the repository's name `[--sel-<7 hex>]` |
| `huggingface` | `<org>--<repo>--commit-<7 hex>[--sel-<7 hex>]` |

- `commit-<7 hex>` is the first seven characters of the pinned commit, so two commits of
  one repository never share a directory.
- `sel-<7 hex>` is present when the source lists `files` (an empty list too): the first
  seven hexadecimal characters of the SHA-256 of the sorted, newline-joined paths. The
  order of the list does not change the key. It covers the list of paths only, never
  their content: a publisher's correction of a file keeps the key, and the node updates
  its copy in place.
- A key longer than 255 bytes, the limit of a directory name, is refused with the
  repository that caused it.

People see a model weight by its display, also computed by the provider
(`model_weight_display`) and sent in the API: `org`, a short `title`, and labeled
`details` (repository, commit, file selection, the cache key itself). Lists show the
title; the details sit in the model weight's details dialog. For OnPrem AI, a
repository name's `org` is the part before the first `--`, and the title is the rest
with a trailing `--model` left out; nothing else reads any meaning into a repository
name.

### One flat directory per model weight

Every model weight is one directory directly under its provider directory,
`<cached file set directory>/<provider>/<model_weights_cache_key>`. The key never contains `/`:
the parts that keep two model weights apart (the source, a Hugging Face commit, a file
selection) are joined with `--` in one name, never nested as directories (such as
`Qwen/Qwen3-8B/commit-.../`).

We do not nest, because a nested layout creates parent directories that several model
weights share and none owns. The node would have to remove a parent like `Qwen/` when
its last model weight goes, and that removal races with a new download that creates a
directory inside it: one side removes the empty directory just as the other writes into
it, and the download fails or its directory disappears. With one flat level, every
directory belongs to exactly one model weight, and creating or removing one never
touches another's.

### A renamed Hugging Face repository

When its owner renames a Hugging Face repository, the hub answers the old name with a
redirect to the same request under the new name, on the same host and at the same
commit. The inference node follows exactly that redirect, once per request, for the
file list and for each file (`internal/modelweights/huggingface/client.go`). The
download goes on from the new name, and the deploy profile, the job and the model
weights cache key keep the old name: the bytes at the pinned commit are the same, and
the snapshot is checked against the pinned commit as always. The inference node logs
the rename with the next step: change the repository in the deploy profile to the new
name.

The node refuses every other redirect of these requests: to another host, to another
commit, or a second redirect after a rename. The refusal names the repository the
location names, when it names one, and the next step: change the repository in the
deploy profile, push the catalog, remove the download under Downloads, and request it
again. It never carries the location itself, which can be a signed URL.

### Verification

- **OnPrem AI** verifies the Sigstore bundle over the directory's published
  `SHA256SUMS` before any file is downloaded, then each file against its line in that
  file. With `files`, every listed path must be one the published `SHA256SUMS` names,
  and the inference node keeps the published `SHA256SUMS` and its signature unchanged
  on disk, so the signature still verifies; that file then names more files than the
  directory holds.
- **Hugging Face** verifies each file against the SHA-256 the hub publishes for it (or,
  for a small file kept in git, the git blob id), and writes the `SHA256SUMS` it built
  from the snapshot. It has no signature.

### A changed snapshot: the update

The published snapshot behind one OnPrem AI model weights cache key can change: a
publisher adds a `README.md`, renames a file, or corrects one, and the key stays the same
(`sel-` covers the list of paths, never their content). The inference node treats that
as an update, the way a package manager or `rsync` does: it builds the new snapshot
beside the current one, reusing every file it already holds and downloading only the
rest, verifies it completely, and swaps it into place. A small change costs a small
download, and a model that never changes costs nothing. The layout it uses (the staging,
replaced and content store entries) is in
[`inference-node-file-layout.md`](inference-node-file-layout.md) ("Inside the cached
file set directory"); the implementation is `internal/modelweights` (`pull_job.go`,
`blob_store.go`, `cleanup.go`) and its scenarios are the tests in
`internal/modelweights/snapshot_update_test.go`.

The invariant: the model weight directory is complete and verified at every moment, and
is replaced only by a complete, verified new one. The node repairs every state it can
reach on its own disk, and stops only where a repair would mean trusting data that
failed verification:

- **Local damage repairs itself.** A file on disk that does not match its expected
  SHA-256 (a hand edit, bit rot, a crash residue) is never trusted and never a reason to
  stop: it is downloaded again, and the download's history records the repair.
- **Failed verification of the source stops, and nothing breaks.** When the source
  serves bytes that do not match its published checksums, or a signature that does not
  verify, the new snapshot is not used, the current directory keeps serving, and the
  pull retries on its own with one error report for its streak of failures.
- **No dead end.** Every state the node leaves behind is one the next pull or the next
  start resolves on its own.

| The node holds | Outcome of the pull |
|---|---|
| exactly the snapshot (same `SHA256SUMS` digest, every file verifies, the signature verifies) | completed at once, nothing downloaded |
| another snapshot of the same key | **update**: files the node holds are linked, the rest downloaded, all verified, swapped |
| files that do not match (damaged, edited, incomplete, a signature bundle that no longer verifies) | **repair** through the update path: only the files that do not match are downloaded again; a bundle is fetched again |
| a directory placed by hand without `SHA256SUMS` | **taken over** by the update path: matching files reused, the rest downloaded, extra files left in the replaced directory, never deleted |

The update runs through the same staging and verification as a fresh download:

1. A first pass places every file the node already holds into the staging directory:
   a staged file already complete stays; otherwise the content store's blob of the
   file's SHA-256, then the same path in the current directory, then any file of the
   current directory of the same size (a rename). Every candidate is hashed before it is
   used, once per pull; one that does not match is never used (a damaged blob is removed
   from the store), and its file is downloaded. Two files of one content in one snapshot
   become one file.
2. The space check counts only the bytes still to download. Short of space, the node
   first removes what no model uses any more (replaced directories no replica uses,
   unused blobs) and checks again; still short, the download waits with the amount
   missing and retries on its own.
3. The second pass downloads the rest, chunk by chunk and resumable.
4. Every staged file this pull has not hashed yet (a copy, a resumed download) is
   hashed, and the verified files join the content store.
5. `SHA256SUMS` is written last; then the signature is fetched and verified.
6. The swap: while no replica start holds the directories, the current directory is
   renamed to `.<key>.replaced.<job id>` and the staging directory to `<key>`.

The download job's file rows carry `expected_sha256` and `completed_bytes`, so a reused
file counts as completed at once and the job's totals show what the update costs.

**Checking an unchanged snapshot is cheap.** `SHA256SUMS` is written after every file is
in place and verified, so a file whose status change time (ctime) is not later than
`SHA256SUMS`'s is the file the pull verified: any later write, truncate or new name moves
its ctime past it, and no ordinary tool sets it back. The check hashes only the files
that changed since, the way git and rsync skip unchanged files.

**When the node checks.** A newer desired state revision checks every OnPrem AI model
weight whose last download completed more than an hour ago: the node queues a new
download job, which resolves the source's current snapshot and completes at once when it
is the one on disk. A resent revision never checks. A Hugging Face key names a pinned
commit, so its snapshot cannot change and it is never checked.

**Running replicas.**

- A replica start takes a shared hold on the model weight directories while it resolves
  their paths; the swap takes the exclusive side, so a start never meets the moment
  between the two renames.
- A running container keeps its directory: a bind mount holds the directory, not the
  path, so after the swap it reads the replaced directory, complete and unchanged. A
  container started after the swap mounts the new one.
- An engine process on the host (not in a container) reads its files by path and could
  open files of two snapshots, so the verified update stays staged and the swap waits
  until the engine stops; the transfer says so, and the current files serve.
- The cleanup removes a replaced directory once no running replica resolved its
  directories before the swap (the replaced directory's modification time is the moment
  of the swap). A replica the node adopted after a restart cannot be dated, so every
  replaced directory it may use is kept until it stops. The cleanup then removes every
  blob with no other name (link count 1). It runs in the background at most once a
  minute, after a removal, and before the space check gives up; the CLI, which runs no
  replicas, removes nothing.
- A model weight whose directory holds a verified snapshot stays READY while an update
  downloads, waits to retry, or fails: replicas start from the current files. The
  transfer's message says that running replicas keep the current files and replicas
  started after the update use the new ones; a failed update says the current files are
  unchanged and still in use.

**Interruption.** A stop during the downloads resumes from the completed chunks and the
files already staged. A crash between the two renames leaves the replaced directory and
nothing at the path; at start, before any replica starts, the node puts the staged
directory in place (a swap starts only once staging is complete and verified) or,
without one, puts the replaced directory back. An update cancelled because the model
weight left the desired state removes its staging.

**Removing model weights** removes the directory; the cleanup that follows removes the
blobs no other model uses and, once no replica runs from them, the replaced directories.

**Without hard links** (some network mounts, FAT, exFAT, object storage mounts), a reused
file is copied through a temporary name and nothing joins the content store; updates
behave the same and cost a copy of the reused files.

We do not delete and download the whole snapshot again, because a 4 KB change would cost
the whole model and the model could not run meanwhile. We do not edit the directory in
place, because a running replica could read a half-updated directory and a failure would
leave files that match neither snapshot. We do not put a symbolic link at the model path,
because a release that predates it would see an empty directory, a restart in place
would silently move a running replica to the new snapshot, and the cleanup could not
tell which snapshot a replica uses. The model weight directory stays an ordinary
directory of ordinary files, so an earlier release reads it as it always did and ignores
the hidden entries.

## Credentials

A provider's credential (a license key, an access token, a cloud access key) follows
one pattern in how it is stored and set. How it is used depends on who can exchange it.

- **Stored by the control plane, encrypted.** It is one more row in the
  `control_plane_secrets` table, encrypted with the configuration encryption key
  (`control_plane/config_encryption.py`), with its own associated data. No new table.
- **Set from the control plane only.** Configuration shows it as configured or not
  configured, and never shows the value again. The API route that sets it asks for a
  privileged permission of its own (`PRIVILEGED_PERMISSIONS` in
  `control_plane/permissions.py`), because it hands out a credential.
- **The OnPrem AI license key stays on the control plane.** The inference node does not
  hold it. The node asks the control plane over the management stream, and the control
  plane calls the license server with the key and returns the answer or a short-lived
  download URL (`ModelStorageRequest`, `control_plane/model_storage.py`).
- **The Hugging Face access token is sent to the inference nodes.** An administrator
  stores it under Configuration → Providers (`set-access-token` and `clear-access-token`
  under `/api/v1/settings/model-weight-providers`, permission
  `model-weight-provider-access-tokens:write`;
  `control_plane/model_weight_provider_access_tokens.py`). Every node receives it in its
  desired state (`DesiredState.huggingface_access_token`, marked SECRET like a pinned
  env file's bytes, and kept with the accepted desired state in the node's state
  database) and sends it as `Authorization: Bearer` on its requests to the
  Hugging Face hub, and to no other host: a redirect to a storage host carries no
  token. A set, replaced or cleared token is a new desired state revision, so a node
  uses the current one at its next request. We send it, and do not resolve every file
  on the control plane, because the node already talks to the hub for the whole
  download: the plain path is the token in that request.
- **Optional where the provider allows it.** A public source downloads without a
  credential. A configured credential that the provider refuses fails the download
  with a message that names where to fix it, and the inference node never retries
  without it.
- **Never in text.** The credential never appears in logs, error reports, audit
  context, results or events; the redaction on both planes covers it, and tests
  assert it.

## Storage on the inference node

The inference node keeps one row per download job in the `download_jobs` table of its
SQLite database (`internal/downloadqueue/store.go`). A job resumed after a restart
reads its source from that row, so every source field is a typed column:

- `provider` names the provider.
- A field that several providers share has one column without a prefix: `repository`,
  `revision` (empty for a provider without commits), and the file selection as
  `has_selection` with `files`.
- A field only one provider has gets a nullable column named `<provider>_<field>`. The
  store sets it only for its own provider, and refuses to read a row of that provider
  without it.
- When a second provider needs a field one provider already has, the field becomes one
  shared column, and every reader moves to it in the same change.

The control plane keeps the same facts in typed columns of
`desired_inference_node_cached_file_sets`: `provider`, `cache_key`, `repository`,
`revision` (NULL for a provider without commits) and `files` (a text array: NULL for
every file, an empty array for none). A provider serves cached file sets of every content
kind (`content_kind`: model weights, benchmark files) the same way.

We do not store a source as one serialized value (JSON, a Protobuf message, a
`custom_props` column), because the node reads the source back to resume a download, and
a field nobody can see in the schema is one nobody migrates.

## Adding a provider

A provider is a new value in contract and format vocabulary. A new Protobuf message is a
new data structure, and it needs the human's approval before it is written
(`extend-before-adding`). Check first whether an existing provider covers the source.

1. **Contract.** Add a message for the provider's fields and one more entry in the
   `CachedFileSetSource` `oneof`. Use `files` with the meaning above. Regenerate the
   bindings (`contracts/gen/generate.sh`). Adding a field or an entry is allowed in a
   minor release.
2. **Format.** Add the provider's weights entry to `ai-deploy.schema.json` (with
   `files`) in the deployment catalog's spec and in the control plane's copy
   ([`ai-deploy-profiles/README.md`](ai-deploy-profiles/README.md)), its reading model in
   `control_plane/ai_deploy_profiles.py`, and an example in the spec's
   [`examples/model.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/model.md).
3. **Control plane.** Add one module to `control_plane/model_weight_providers` with the
   source model and its rules (the cache key, the display, the Protobuf mapping), and
   one entry in its `PROVIDERS`. A key must keep apart what downloads different files:
   a commit, a version id, a generation, or a digest, and the file selection.
4. **Credential.** If the provider needs one, follow the credential pattern above: a
   `control_plane_secrets` row, a privileged permission, a Configuration field, and
   brokering over the management stream.
5. **Inference node.** Add one file to `internal/modelweights/providers` with the
   provider's source validation and key rule, and one entry in its registry; add cases
   to `contracts/model-weights/cache-keys.yaml`. Add the provider's columns to
   `download_jobs` by the storage rule above, and add a snapshot
   and access client beside `internal/modelweights/opaimodels` and
   `internal/modelweights/huggingface`. The snapshot must give every file its size
   and a checksum, because the download verifies every file.
6. **Checker.** Make `model.weights-file-list`, `model.weights-executable-files` and
   `model.weights-downloadable` cover the provider.
7. **Tests.** The key rule on both planes (the shared cases), a download end to end against a fake
   provider, a refused credential, and redaction of the credential.
