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

Two fields of a service give its container more than a replica container normally has,
and only the service that states them gets it (deployment plan format 8):

- `ulimits.memlock` becomes the container's locked-memory limit, soft and hard alike. It
  is the one resource limit of the subset.
- `security_opt` with one entry, `seccomp=./container-files/<file>`, names the seccomp
  filter the container runs under: a file among the plan's container files, written as
  Compose writes it, so the same profile runs under plain Docker Compose. The node reads
  the file from the held plan and runs the container under it only when it is, byte for
  byte, one of the filters it admits (`container-admission-control/iouringseccomp/filters`):
  a release of Docker's default filter with one rule appended that allows
  `io_uring_setup`, `io_uring_enter` and `io_uring_register`. Container engines removed
  these calls from their default filters in 2023, because kernel defects in io_uring had
  been used to leave a container; an engine that reads large tables from disk with
  io_uring cannot start without them.

`security_opt` is Compose's switch for all of a container's confinement, and a filter
file is one a profile's author could change, so the key is read at three places and
none trusts another:

- The compose subset holds one form of one entry. `seccomp=unconfined`, an apparmor or
  label option, a second entry and a file from outside the container files are refused
  by the control plane and by the node's plan translator, with the same shared cases
  (`contracts/deployment-plans/compose-subset-conformance.yaml`).
- The file's bytes decide. The control plane refuses a deploy whose file is not an
  admitted filter (`seccomp_filter_problems`, by SHA-256), the checker reports it as an
  error of `compose.container-permissions`, and the node refuses the plan
  (`readSeccompFilters`) before it builds a container.
- The container admission control forwards a `HostConfig.SecurityOpt` only when it is
  one entry carrying an admitted filter, compared as text.

An admitted filter is added as a new file beside the others when Docker's default filter
changes; the older files stay, so a profile written against one keeps deploying. The
control plane's digests, the node's files and the profile format's specification
(`spec/seccomp` of the deployment catalog) name the same files, which a test of each
side holds together.

The node sends the filter's text in the create request, which is the form the Docker
Engine API reads. Podman's Docker-compatible API reads that form in Podman 6.2.1; Podman
6.1.4, 6.1.3, 5.8.2 and 5.4.0 take the value for a file path and refuse the container
("opening seccomp profile failed"). A file path is read by every Podman measured. So on
Podman the container admission control gives the engine the filter as a file
(`seccompfilterfiles.go`): it writes its own copy of the admitted filter to
`seccomp-filters/` beside its socket (`/run/onprem-ai/seccomp-filters/<file>`, root's,
looked at again at every creation) and replaces the text in the request with that path.
The node's request and the admission rule are the same on both engines, and no file the
service account can change is ever read as a filter. A development node that talks to
Podman before 6.2.1 without the admission control is not covered: its replica fails at
the container's creation with the engine's message. Under Podman the filter replaces
Podman's own default, which differs from Docker's in a few calls (Podman's lets `keyctl`
through, Docker's refuses it): the container is confined as under Docker.

Where the engine confines containers with SELinux (Podman on a Red Hat family system,
Docker with `selinux-enabled`), the container policy refuses io_uring to a container
whatever its seccomp filter: inside, `io_uring_setup` answers "Permission denied", and
the audit log has a denied `anon_inode { create }` on `io_uring_t` for `container_t`
(measured with Podman 6.1.4, container-selinux 2.250.0, SELinux enforcing). The policy
has no switch for it; only unconfined domains may create that anonymous inode.

So before it starts a replica whose filter allows io_uring on an engine whose info
answer names `name=selinux`, the node asks the kernel what the loaded policy says
(`internal/hardware/selinux_io_uring.go`). It reads the context the engines give a
container's processes (`process` in the policy's `lxc_contexts`), asks
`/sys/fs/selinux/create` which context an io_uring of that process gets, and asks
`/sys/fs/selinux/access` whether the process may `create`, `read`, `write`, `getattr` and
`map` it: what an engine does with its ring (with `create` alone the ring exists and its
mapping is refused). Every process may ask these files; nothing needs root. Where the
policy refuses one of them, the start fails with the permissions, the one policy rule
that allows them, written with the machine's own types, and the command that loads it
(`semodule -i`). The node never loads a rule itself: the machine's SELinux policy is its
administrator's. A permissive SELinux, a permissive container type and an engine without
SELinux labels are asked nothing, and a policy that cannot be asked stops nothing. The
rule holds for every confined container of the machine; the engine's default seccomp
filter still refuses the calls to every container that ships no filter.

Before it starts a replica whose filter allows io_uring, the node reads the machine's
`kernel.io_uring_disabled` (`internal/hardware/io_uring.go`). Where the kernel refuses
io_uring to containers for certain (2, or 1 with no group allowed), the start fails with
the setting, its value and the line that changes it, and Docker is not called: the engine
would otherwise start, get "Operation not permitted" from the kernel, and leave the cause
in its own log. The node does not change the setting, which is the machine
administrator's (`inference-node-operations-requirements.md`, O6).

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
