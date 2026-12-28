# Model catalogs and deployed profiles

A catalog names a collection of files. An update can change which revision
the catalog shows. A deploy records exactly which files the replica ran.
The [catalog guide](../guides/models-and-deployments/catalogs.md) describes
the operator's choices.

## Storage: one prefix per revision

The backend stores a revision's files together under
`model-catalogs/<catalog-id>/revisions/<revision-id>/` in object storage.
PostgreSQL holds the pointers to the current and available revisions. A
reader following one revision cannot mix its files with the next import.
`SHA256SUMS` lists the checksums sorted by path. The revision of a Git
source is its commit. For a tree digest, the paths and content hashes
determine the identity.

### Why the `git` program

`control_plane/catalog_git.py` resolves a ref to a commit before fetching
its files. Running Git in a child process lets the backend cancel a stalled
fetch and remove the temporary directory. It restricts protocols, isolates
Git configuration and credentials, and keeps user input out of the command
options. The repository can contain several catalogs with distinct roots.

### Pushing a local directory

A local checkout can be pushed to the control plane's Git server. The
repository belongs to the catalog. A catalog that follows an upstream
receives changes from that upstream. For local revisions a checksum list
lets a sender distinguish changed files from files already present.

## Updates across control-plane backend instances

A check records the revision available at the source and the outcome of
the check. Applying an update advances the current revision. A failed check
leaves the last applied revision readable.

Each backend instance builds the profile records and check results once
per catalog, current revision, digest of the backend code and schemas, and
hardware catalog digest. Concurrent readers share the build task. A list
returns immediately with the last good result and the build status. A
single-profile read waits if the instance has no result for that catalog.
Losing the in-memory state only costs a rebuild.

## The reads

The list answers which profiles are available. An individual profile read
returns its record and checks. Benchmark files are read separately by kind.
The web app shares the list through `useDeployProfiles`, refreshes it on
inventory changes and polls every three seconds while a build is pending.

### The read route

`GET /api/v1/model-catalog/deploy-profiles/revisions/list` takes the catalog
and profile path. The backend queries its own Git server, fetches the
branch history without file contents and uses `git log --no-merges` to find
changes to that directory. A backend can reuse the result while the repository,
branch head and current revision are unchanged.

The current commit and its ancestors are applied. The operator must apply an
available revision before deploying from it. The commit that last changed a
profile at or before a deployment can be older than the deployed catalog
revision. Only the profile directory is needed to deploy a selected version.

## Deployed profiles

The deployed snapshot includes deployment-time edits. The backend retains
the original for comparison when a file changes. A snapshot digest identifies
the files independently of the catalog. The audit log relates deployments to
those digests even after a service is removed.

`POST /api/v1/inference-services/deployed-profiles/get` accepts a digest,
service or replica. The diff goes from the catalog file (`-`) to the deployed
file (`+`). With `compare_with`, the other deployed profile supplies the
starting point. The web UI uses `list-files` and `read-file` under the same
prefix to browse the snapshot and read a complete diff.

## Drafts

A draft starts from a committed revision in a catalog without an upstream.
It has its own catalog ID and a `draft_of_model_catalog_id` pointing at the
parent. Its files live on `drafts/<name>` in the parent's repository. The
usual import, check and deploy paths therefore work for draft content.

Publishing fast-forwards the parent only while its head is unchanged. If
another writer moved it, start a new draft and carry the changes over.
Publishing or discarding a draft leaves deployed snapshots intact.
