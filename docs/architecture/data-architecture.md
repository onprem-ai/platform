# Data architecture

## Scope

This document states where every kind of data lives, and the rule that decides where a
new kind goes. It covers the control plane and the inference node.

## Documents and records

A **document** is a file with its own format that a person can inspect, and a program can
run or validate as a whole: a deploy profile's `ai-deploy.yaml`, `compose.yaml` and
container files, a deployment plan, an error report package. A **record** is a fact the control
plane keeps: an id, a revision, a digest, a placement, a status, who did what and when.

Documents stay documents; records stay records.

- Documents live in object storage as files, byte for byte. They are never stored in,
  mirrored into, or reconstructed from database columns, as JSON or as columns.
- Records live in PostgreSQL as typed columns that evolve through migrations. A record may
  point at a document (by digest, path, or revision), never copy its structure.

A document copied into a column is a second copy the migration framework cannot see
into: it drifts from the file, and later code acts on a shape nobody migrated.

A value derived from another is derived where it is read, never stored as a copy: a copy
goes stale the day its source changes. We do not store a name for an inference node
beside its hostname, because an inference node first seen as `localhost.localdomain`
kept that name on the deploy page and in alerts long after the machine was renamed.
`inference_nodes.hostname` is what the node reports on every connection;
`inference_nodes.nickname` is the name an operator gives it, NULL until one does; the
name every surface shows (`InferenceNodeRow.display_name`) is the nickname, or the
hostname when there is none, computed in Python and in SQL alike.

## Where each kind of data lives

How an operator backs these up and restores them (PostgreSQL, the object storage and the secrets together; the metrics optional) is in the operator guide `docs/guides/machine-administration/backup-and-restore.md`, tested by a restore onto a wiped machine.

| Data | Where | Authoritative |
|---|---|---|
| Records: inference nodes, catalogs, services, replicas, users, audit | PostgreSQL | yes |
| Deploy profile files, one directory per catalog revision with its `SHA256SUMS`, written once and kept while a record reads it | object storage, `model-catalogs/<model_catalog_id>/revisions/<model_catalog_revision_id>/` | yes |
| Deployment plans | object storage, `deployment-plans/<deployment_plan_digest>/` | yes |
| Hardware catalog files (`hardware-catalog.md`) | object storage, `hardware-catalog/`; its index in PostgreSQL | yes (the files) |
| Deployment plan file index (path, size, SHA-256) and each replica's plan digest, GPUs, and the VRAM it booked on each (`gpu-memory-allocation.md`) | PostgreSQL | yes |
| Env file versions (encrypted bytes, SHA-256, variable names), attachments, and each replica's pinned env file versions | PostgreSQL | yes |
| The cached file sets each inference node should hold (model weights and benchmark files, told apart by `content_kind`) and those it reports it holds (`desired_inference_node_cached_file_sets`, `observed_inference_node_cached_file_sets`) | PostgreSQL | yes |
| What each inference node last reported its disk holds per type: container images, containers, volumes, build cache, console logs, its own data directory (`observed_inference_node_disk_use`); the machine's `/etc/machine-id` of each control plane node (`control_plane_nodes.machine_id`) | PostgreSQL | no: the node's report, replaced with every snapshot |
| Each deploy profile that requested a cached file set or a model image on an inference node, with the catalog revision it was read at and its name then (`desired_inference_node_cached_file_set_profile_requests`, `desired_inference_node_model_image_requests`) | PostgreSQL | yes |
| Smoke test checks (pass or fail, latency, status code, request target, failure reason), which the Status page, the events timeline, the replica deploy stage, and the `ModelTestRequestsFailing` rule read | VictoriaMetrics, the `onprem_ai_control_plane_smoke_test_*` series | yes |
| The error message of each distinct smoke test failure, coalesced, within the operator's retention (days, message length, total count, count per model) | PostgreSQL, `smoke_test_failures` | yes |
| Machine location from the public address and the license server's IP lookup, with fields for an optional override on the machine's own row (`inference_nodes`, `control_plane_nodes`) | PostgreSQL | yes |
| Where the person or client calling the Locations read is: never stored | the control-plane backend instance's memory, one hour per address | no |
| Error report packages | object storage | yes |
| Each catalog's git repository (`/git/catalogs/<model_catalog_id>.git`, served by the catalog git server, walgit, `planes/control/catalog-git`) | object storage, its own bucket `onprem-ai-catalog-git`; the server's cache volume `catalog-git-cache` is disposable | yes (the bucket) |
| The alert notification configuration and templates (`control_plane_settings`), and their secrets (`control_plane_secrets`, row `alertmanager_dotenv`, encrypted) | PostgreSQL | yes |
| The final Alertmanager configuration, secrets filled in | the `alertmanager-config` volume on the machine that runs Alertmanager, mode 0600 | no: rebuilt from PostgreSQL at every start and every change |
| The shared trust bundle every control-plane container trusts: the image's public roots, the machine's own trust store (its folder mounted read-only) and the operator's own certificate authorities (`ca-bundle.pem`), and the SHA-256 fingerprints of the operator's certificates in it (`ca-bundle.ready`) | the `trusted-certificate-authorities-bundle` volume, written by `trusted-certificate-authorities-bundle-writer` | no: rebuilt from the install directory's `trusted-certificate-authorities/` folder at every start |
| Metric history and alert history | VictoriaMetrics | yes |
| Live telemetry, observed progress, the API gateway's traffic window (one stream per gateway instance, one entry per 2-second bucket) | Redis, with a TTL | no |
| Notifications between control-plane backend instances | Redis Pub/Sub | no |
| Cached file sets (model weights, benchmark files), model images, held deployment plans, the node's own database | the inference node's data directory | yes, for that node |
| A replica's pinned env files, as written for its containers | the inference node's data directory, in a directory of the replica's own (mode 0700): a variables env file mode 0600, a mounted env file mode 0644 (below) | no: the pinned versions in PostgreSQL are |

A deployment plan is written once, before any record names it, and never changed: its
name is the tree digest over its files. A replica that runs another plan points at
another digest.

A cached file set or model image is one row per inference node however many deploy
profiles need it; each profile that requested it, by a download request or a deploy, is one
request row beside it. A request row names its profile by `(model_catalog_id,
deploy_profile_path)` and pins the catalog content by `model_catalog_revision_id` (a git
commit, or a built-in or pushed catalog's tree digest), the same pin an inference service
records. It stays when an inference service deployed from the profile is undeployed and
goes when the artifact is removed. An artifact with no request row, for example a model
image requested before these rows existed whose catalog could not be determined, is shown
as not linked to a deploy profile; no catalog is guessed for it. The artifacts of a profile
that was sent with its deploy and is in no catalog have no request row either; the inference
service that uses them is shown.

The model artifact inventory the control plane sends derives everything the pages show
from these records and the node's reports: every artifact once by kind (the list the
pages show), the same artifacts grouped by deploy profile, each download's
display state (`model_artifact_states.py`), and whether each deploy profile is downloaded,
downloading, or failed on each inference node, which needs the profile's current catalog
listing of its weights and images. The pages render these verdicts; only the retry
countdown ticks in the browser.

## Every store is bounded

A machine runs for years without anyone watching its disk. Whatever grows with time or
with use (records, files, images, logs) therefore has a limit, enforced by the program
that writes it. A store without a limit is a defect, even when each item is small:
storage creep is noticed only when the disk is full, and then everything on it stops.

A limit is generous: it stops growth without end, it does not save disk. It is sized so
that normal operation never reaches it, and when in doubt the larger value is chosen. A
limit that is too tight removes what a person still needs (evidence of a failure, the log
of a start, a version to roll back to) and costs more than the disk it frees.

A limit is one of four kinds. A new store names its kind, and reuses the mechanism of a
store of the same kind below, so the platform has one way to do each:

| Kind | Rule | For |
|---|---|---|
| Referenced | keep what something still needs: the desired state, a running or rollback version, another item that shares it; the rest is reclaimable | what an inference node caches, software versions |
| Newest N | keep the newest N, remove the oldest when a new one is written | one item per event: an update, a dump, a run |
| Age | remove what is older than a period | history read by time |
| Size | remove the oldest when the total passes a size | items of very different size |

Which items a limit may remove and in which order they go are two questions: a referenced
store removes only what nothing needs. The order is not chosen yet: the node removes
unused images and filesets in no defined order; least recently used first is planned
([#35](https://github.com/onprem-ai/platform/issues/35)).

Permanent evidence is the exception: audit records cannot be deleted. They are never
deleted silently; today they are kept without a limit, and an export the operator chooses
is planned ([#290](https://github.com/onprem-ai/platform/issues/290)).

The limit preferably runs where the item is written, as part of writing the next one, or
in the loop that already owns the store. Such a store grows only when written, so an idle
one may sit past its age limit, which costs nothing more. A store whose writer may never
run again gets a sweep of its own (file transfer staging has one).

What fills each machine is one read, `disk-usage/list` and `disk-usage/get` (MCP
`disk_usage_read`): one machine per `/etc/machine-id`, so an inference node and a control
plane node on one machine answer as one, each filesystem once, with every type of data on
it (cached filesets, container images, containers, volumes, build cache, console logs, the
inference node's own data directory, and the control plane's database, object storage and metrics), its owner, its size and the
part nothing uses now, and `other_bytes`, what anything else uses. An inference node
measures its own types (the container engine's `GET /system/df`, its console log folder
and the rest of its data directory) every 10 minutes and reports them in its snapshot
(`observed_inference_node_disk_use`); a control plane node measures its machine when asked,
through the same engine read. One container engine serves a machine, so its types are
answered once, under the control plane node when one runs there. What is missing says why:
a type nobody measured is in `unmeasured_types`, and a type whose filesystem is not known
carries `untraced_reason` (an inference node before 5.10.11 reports neither).

Getting space back is one write, `disk-usage/prune` (MCP `disk_usage_change`): on one
machine, it removes the cached filesets and model images no replica uses and nobody used or
requested in the last 7 days, least recently used first, until a target (`free_bytes` or
`until_used_percent`) is reached; without a target, all of them. `dry_run` answers the list
and removes nothing; it also asks each model image's registry whether it still has the
image (`source_check`), because a removed image that is gone there cannot come back. The
sources of cached filesets are not asked. `keep_artifact_ids` leaves named items in place;
an id the machine does not have refuses the call, so a misspelled one removes nothing. The
control plane decides what goes; the items leave the node's desired
state, and the node deletes their files when it applies it, as for the remove routes. The
directories in the cached fileset directory the node does not track (copied in by hand,
kept from an earlier installation; the disk usage read answers them as the type
`untracked-cached-fileset-directories`) are never pruned; `prune` lists them as kept. One
goes by name (`inference-nodes/cached-file-sets/remove` with `untracked_directory_name`),
deleted by the node during the call: nothing downloads it again, so an agent asks the
operator before removing a large one. When an administrator switches on
the automatic disk cleanup (`PUT /api/config/automatic-disk-cleanup`, off by default), the
control plane prunes a node whose filesystem of cached filesets reached its start (90% by
default) down to its stop (80%), after the node's snapshot, and waits for the node to show
the result of one cleanup before the next; untracked directories only when that setting
says so, off by default. What the platform did not download (other images, stopped
containers, anonymous volumes, build cache) is never pruned
([#310](https://github.com/onprem-ai/platform/issues/310)), nor anything on a machine that
runs only a control plane ([#311](https://github.com/onprem-ai/platform/issues/311)).

| Store | Where | Kind and limit |
|---|---|---|
| Cached filesets, model images | inference node | referenced: unused ones are pruned by the operator, least recently used first, or at 90% full down to 80% (settings) when the automatic disk cleanup is on; what was used in the last 7 days stays. Directories the node does not track go only by name, or with the cleanup's own switch |
| Model images of replica jobs | inference node | none yet ([#35](https://github.com/onprem-ai/platform/issues/35)) |
| Partial downloads, the download queue's database | inference node | referenced: a partial download goes when its request is removed; after a cancel that timed out, the partial download and its queue entry stay ([#35](https://github.com/onprem-ai/platform/issues/35)); the download job history has no limit ([#290](https://github.com/onprem-ai/platform/issues/290)) |
| Deployment plans, the node's copies | inference node | none yet ([#291](https://github.com/onprem-ai/platform/issues/291)) |
| Anonymous volumes of containers | inference node | referenced: removed with their container |
| Node software versions | inference node | referenced: the running version and one to roll back to, after a healthy switch; a failed switch can leave more: none yet ([#35](https://github.com/onprem-ai/platform/issues/35)) |
| Container logs: replicas and jobs | inference node | size: 100 MB each: Docker `local` driver, 5 files of 20 MB; Podman `k8s-file`, one file of 100 MB |
| Container logs: control plane services and update jobs | control plane | size: 150 MB each: `json-file`, 3 files of 50 MB on Docker; one file of 150 MB on Podman |
| Replica start console logs | inference node | newest 20 per replica, and age: 90 days |
| Console log archives | control plane, object storage | newest 1000 |
| Error report packages | inference node, control plane | size: a setting on each side, 2 GiB by default; the report records stay: none yet ([#290](https://github.com/onprem-ai/platform/issues/290)) |
| Database backups before a migration | inference node | newest 1 per database |
| Database dumps before an update | control plane | newest 3 |
| Failed start records of an update | control plane | newest 5 |
| Update records | control plane | none yet ([#291](https://github.com/onprem-ai/platform/issues/291)) |
| The previous object storage after an update (`garage-data`) | control plane | none yet ([#291](https://github.com/onprem-ai/platform/issues/291)) |
| Catalog revisions | control plane | newest N, a setting per catalog (1 to 100), and the current one |
| Deployment plans, deployed profile snapshots, catalog git history | control plane, object storage | none yet ([#291](https://github.com/onprem-ai/platform/issues/291)) |
| Catalog git cache (`catalog-git-cache`) | control plane | size: walgit's 20 GiB per repository; none for the volume yet ([#291](https://github.com/onprem-ai/platform/issues/291)) |
| Alert silences and notification log (`vmalertmanager-data`) | control plane | age: Alertmanager's own |
| Metric history and alert history | VictoriaMetrics | age: 30 days |
| Metrics waiting to be sent | inference node | size: 1 GiB per destination |
| Events to send to the control plane | inference node | newest 10,000 acknowledged per stream; unacknowledged ones none yet ([#290](https://github.com/onprem-ai/platform/issues/290)) |
| Smoke test failures | PostgreSQL | age, total and per model: operator settings |
| Console follows | PostgreSQL | age: one hour after they end |
| Audit records and other growing tables, each named in [#290](https://github.com/onprem-ai/platform/issues/290) | PostgreSQL | none yet ([#290](https://github.com/onprem-ai/platform/issues/290)) |
| Live telemetry | Redis | the newest sample, with a TTL |
| Traffic window of the API gateway | Redis | age: about 900 seconds, with a TTL |

Crash dumps of the operating system are the machine administrator's, not the platform's.

## JSON columns

JSON columns remain only where no later code acts on the value as a structured record
the control plane owns. The boundary test for a column is: **does later code re-read
this and act on it?** If it does, the value is a record and gets typed columns, or a
document and goes to object storage.

The accepted classes:

- **audit**: who did what, written once and never acted on again;
- **error context**: a failure's reason and context, shown as written;
- **report echo**: an inference node's latest report of a fact it owns, replaced
  wholesale by its next report and parsed by a strict model on read;
- **derived index**: a projection of a document, rebuilt from the document at every
  import.

Every JSON column is listed with its class and reason in
`planes/control/backend/tests/control_plane/test_json_column_allowlist.py`, and that test
fails on a column that is not listed. A listed column that is still re-read and acted on is marked "to be typed" there, as the
next to become typed columns.

## Secrets

On the inference node, a replica's pinned env files live in a directory of the replica's
own, mode 0700, readable only by the node's service account. A variables env file in it
is mode 0600: the node reads it and passes its variables to the containers. A mounted
env file is mode 0644, because Docker binds the host file into the container with its
host mode and owner, and the container's process may run as any user: a 0600 file owned
by the service account would be unreadable to it. The directory, not the file, keeps
the file from every other user on the host. The container sees the file read-only.

A secret the control plane must be able to show again (an API key an administrator
opted to keep, an env file version) is stored as AES-GCM ciphertext under the
configuration encryption secret; otherwise only its SHA-256 digest is stored. An env file
version's ciphertext is bound to its `env_file_version_id`, so it cannot be moved to
another row. The version's bytes are small enough for a column and are a record's secret
value, not a document: its SHA-256 and variable names are typed columns beside it, and a
hard delete drops the ciphertext and names while keeping the version's number and SHA-256
so a replica pinned to it shows it as removed. The desired state carries the pinned
versions' bytes inline, and the inference node verifies them against their SHA-256
before writing them. Secrets never appear in error text, logs, or
error report packages; the error transparency rules in `AGENTS.md` require redaction.
