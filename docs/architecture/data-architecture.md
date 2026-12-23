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
| Each deploy profile that requested a cached file set or a model image on an inference node, with the catalog revision it was read at and its name then (`desired_inference_node_cached_file_set_profile_requests`, `desired_inference_node_model_image_requests`) | PostgreSQL | yes |
| Smoke test checks (pass or fail, latency, status code, request target, failure reason), which the Status page, the events timeline, the replica deploy stage, and the `ModelTestRequestsFailing` rule read | VictoriaMetrics, the `onprem_ai_control_plane_smoke_test_*` series | yes |
| The error message of each distinct smoke test failure, coalesced, within the operator's retention (days, message length, total count, count per model) | PostgreSQL, `smoke_test_failures` | yes |
| Where each machine is (`docs/proposals/locations.md`): its public address, the license server's IP location of it, and a location set by hand, on the machine's own row (`inference_nodes`, `control_plane_nodes`) | PostgreSQL | yes |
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
error report packages; the error transparency rules in `CLAUDE.md` require redaction.
