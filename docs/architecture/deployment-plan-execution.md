# Deployment plan execution on the inference node

## Scope

How the control plane renders a replica's deployment plan and delivers it with the
replica's env files, how an inference node turns the plan (`compose.yaml` and its
container files) into running containers, why it translates the plan instead of running
Docker Compose, the rule that keeps the translation faithful to the plan, and the open
question of revisiting that choice. Where plans and env files are stored is in
[`data-architecture.md`](data-architecture.md); what a deploy writes into the plan's
compose file is in [`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md).

## The plan: rendered once, run as written

A deploy profile is the template, from a catalog or sent whole with the deploy; each
inference service runs its own copy.
The deploy copies the profile into the service's deployed profile snapshot
(content-addressed, in object storage), optionally with whole files replaced for that one
service (`deploy_profile_file_replacements`); a replacement never writes the catalog. A service whose profile was sent (`files`,
`files_base64`) names no catalog: its `model_catalog_id` is NULL until the profile is saved
into one.
Every replica's plan, replicas added later included, is rendered from that snapshot.

For each replica the control plane renders one deployment plan: the snapshot's files with
every placement fact written in (the chosen GPUs' UUIDs, the weights directories, the
attached variables env files' names). A plan is a directory in object storage,
`deployment-plans/<deployment_plan_digest>/`, named by the SHA-256 tree digest over its
files (`control_plane/deployment_plans.py`). It is written once, before any record names
it, and never changed; two replicas of one service have different plans because their
GPUs differ, and a redeploy or a restart with new placement renders a new plan. Nothing is
re-rendered later, and nothing about a plan's contents is reconstructed from database
columns: a stored document is never parsed on the way to the node, so a contract change
cannot make the control plane drop a running replica from the desired state.

The replica's spec in the desired state names the plan by digest and format version and
lists every file with its size and SHA-256, never the bytes. The bytes travel over the file
transfer (`contracts/file-transfer.md`): the control plane sends one `FileTransferRequest`
per file the node does not hold, and the node fetches
`inference-nodes/<inference_node_id>/deployment-plans/<deployment_plan_digest>/<relative_path>`
with `ByteStream.Read` (`control_plane/deployment_plan_transfers.py`). The node reports the
plans it holds in its snapshot (`held_deployment_plan_digests`), and the control-plane
backend instance that serves its management stream requests the files of every desired plan
it does not hold, so a node that was offline at the deploy, or whose transfer failed, gets
the plan on its next connection, and a plan it holds is never sent twice. Nothing about
this is durable on the control plane: a plan's bytes are in object storage and its file
index in PostgreSQL, so any instance can serve it.

On the node (`internal/deploymentplans`), the reference is checked before any byte is
fetched: the tree digest is recomputed from the listed paths and SHA-256 values. Each file
lands in `.staging/<deployment_plan_digest>/` and is kept only when its size and SHA-256
match; once every file is there, the staging directory is renamed to the plan's own
directory in one step, so a plan directory holds the whole plan or does not exist. Every
file is verified again whenever a held plan is opened to run. A replica waits for its plan
in the dependency phase, beside its model weights and images, and its status names why a
file is missing.

## Env files

Secrets never enter a profile or a plan. They reach a replica through env files: named,
encrypted, versioned files an operator manages on the Configuration page's Env files tab
(`control_plane/env_files.py`).

- **Name.** The filename the replica sees, extension included (`engine.env`,
  `hf-token.txt`), from `A-Za-z0-9._-`, never `.` or `..`. Renaming changes what future
  deploys render; a running replica keeps the filename its plan names.
- **Usage**, fixed when the env file is made. `variables`: `KEY=value` lines, checked line
  by line on every save, named in the plan's `env_file:` lists and read into the
  containers' environment the way Compose reads an `env_file`. `mounted`: any text, bound
  read-only into every container of the replica at a container path chosen when it is
  attached; no `env_file:` list names it.
- **Versions.** Every save is a new version, and a version never changes. Only its number,
  SHA-256, size and variable names are shown; its text is returned only by `reveal`, which
  needs the privileged `env-files:reveal` permission and is recorded in the audit log. A
  version can be hard-deleted (the way out for a leaked secret): its text and names go,
  its number and SHA-256 stay, so a replica pinned to it shows it as removed.
- **Attachments.** The operator attaches env files to a service or to a replica, in any
  order; a replica's own come after the service's. There is no precedence of the platform's
  own: the list order is the order, and Compose's rule applies (a later file overrides an
  earlier one for the same key).
- **Pins.** Each replica's record pins, per attachment, the position, the env file, the
  version, the name as rendered and a mounted file's container path. A new version reaches
  a replica only when it is restarted or redeployed; until then the replica shows as
  behind.
- **Delivery.** The desired state carries the pinned versions' bytes inline, marked secret,
  each with its SHA-256, which the node verifies before writing the file into the replica's
  own directory ([`data-architecture.md`](data-architecture.md), "Secrets"). The desired
  state's fingerprint covers the bytes, so a changed value is a changed desired state.

The plan and the pinned env file versions together describe everything a replica runs.

## Running the plan

The inference node does not render anything. It:

1. **parses** `compose.yaml` with `compose-go`, the Compose Specification's own Go
   loader, so interpolation and `env_file` resolve as they do in Compose;
2. **validates** it against the AI Deploy Compose subset
   (`internal/reconciliation/deployment_plan.go`), refusing any other key by name;
3. **translates** it into Docker create calls through the Docker Engine API
   (`internal/containers/materialization.go`, `executor.go`), adding what the node owns:
   container and network names, ownership labels, loopback-only port bindings, log
   rotation, the shared memory size when the plan sets no `shm_size`, and the replica's mounted env files, each a read-only
   bind of the file the node wrote at its container path.

The node never runs the `docker compose` CLI.

## Why the node translates instead of running Compose

- **The Docker access boundary.** The lifecycle manager reaches Docker only through the
  Container admission control (`planes/inference/container-admission-control`), which forwards an allowlist of
  operations. The Compose CLI needs the full Docker socket, and giving it that would undo
  the boundary.
- **No second tool on every node.** A translating node needs only the Docker API. A
  Compose-running node needs the Compose plugin at a pinned version on every customer
  machine.
- **Only the subset runs.** The translation can express only what the subset allows.
  Compose would run anything it supports, so the node would have to re-check every plan
  before every run.
- **Direct feedback.** Per-container phases, engine log matching, and error reports work
  on API calls and their answers rather than on a CLI's output.

Things Compose does just as well, and so are no reason to translate: predictable names
and labels (`docker compose -p <project>`), finding a replica's running containers again
after a node restart (project labels and `docker compose ps`), and leaving an unchanged
project alone on `up`.

## The cost, and the rule that pays it

Every value the plan sets must be carried into the Docker request by hand, so a field
the translation drops or replaces is silently not what the plan says. This happened: the
plan's GPU `device_ids` were checked against the replica's placement and then not used,
and every replica container received every GPU on the node. With two replicas on one node,
both engines used the same GPU, and the second failed to start for lack of memory.

The rule: **the plan is the only source of every value it sets.** Where the translation
reads a value from the plan, the Docker request carries exactly that value; nothing the
node knows independently (its full GPU inventory, a default) may stand in for it. Tests
compare the plan with the resulting create request, field by field, for every field of
the subset.

## Open question: run Compose on the node

Revisit when one of these holds:

- the translation keeps drifting from the plan despite the rule above;
- the subset grows toward most of Compose, so the translation becomes a reimplementation;
- the Docker access boundary can admit Compose, for example a proxy allowlist covering
  exactly the calls Compose makes for the subset, or Compose run as a library
  (`compose-go` with the Compose service API) against the proxy.

What a switch would have to keep: the proxy boundary, the subset check before every run,
node-owned names, labels, loopback-only ports, and the node's phase tracking and error
reports.
