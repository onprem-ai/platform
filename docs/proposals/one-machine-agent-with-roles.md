# One agent per machine, with roles: the control plane as a workload

Status: proposed, for discussion; not scheduled. Builds on
[`installation.md`](../architecture/installation.md#two-programs-one-per-plane)
(the two programs `onprem-ai-node` and `onprem-ai-ctl`), whose control
plane install and update this proposal moves under the agent.

## The idea in one paragraph

Every machine of the platform runs one program, the agent, and the machine's roles say
what the agent runs there: `inference-node`, `control-plane`, or both. The agent already
is what every machine needs anyway: a self-updating program that installs and updates
software, supervises it, checks its health and rolls it back. The control plane becomes
one of the workloads it runs, beside the model replicas, each role in a service process
and under a service account of its own (Least privilege, below). One update mechanism
remains for the program itself, the agent's own, and the control plane's update becomes
a workload update the control plane role's process carries out. A person on one machine
installs one program and switches on two roles.

## What is the same and what is not

The likeness of the two workloads is conceptual. Both are containers the agent pulls,
starts, checks and stops, and both share the low-level libraries for that. Their
orchestration is different, and stays so:

| | A model replica | The control plane |
|---|---|---|
| Who decides it runs | the control plane, in the node's desired state, any time | the machine's own role and version, set at install or by an explicit command |
| How many, how often | many per node, created and removed continuously | one per machine with the role, changed at an update |
| Its definition | a deployment plan (the AI Deploy Compose subset), rendered by the control plane | the release's `compose.yaml`, published with the release |
| What a change does | place GPUs, download weights, start, match engine logs, drain | migrate the database before the switch, swap the compose file, keep the previous one for a rollback |
| Health | the engine's readiness, phases, GPU memory | every service's health check; the stack is healthy or it is rolled back |
| State it owns | none beyond the weights it uses | PostgreSQL, object storage, metrics: the platform's records |
| Failure handling | restart, report, drain, reschedule elsewhere | roll back to the previous release, report; never moved |

So the agent's program holds two orchestrators, the replica reconciler it has and a
control plane supervisor, over shared parts; each runs in its own role's process, never
both in one:

- the Docker client behind the container-admission-control, with its allowlist;
- the Compose model: `compose-go` to load and interpolate a compose file;
- image pulls with progress, by digest;
- container health, logs and the error report collection that reads them;
- the release record's verification, the download cache, the version vocabulary.

Each orchestrator keeps its own state machine, its own failure rules and its own tests.
The shared parts are a library; the orchestration is not.

One difference in the low level is real and must be decided, not glossed over: the node
never runs the `docker compose` CLI. It translates a deployment plan into Docker API
calls through the proxy, for the reasons in
[`deployment-plan-execution.md`](../architecture/deployment-plan-execution.md) (the
proxy's allowlist, no Compose plugin on every node, only the subset runs). The control
plane's install and update run `docker compose` today, with the full socket, inside the
update job. Under the agent, the control plane supervisor needs one of:

1. **Translate, as replicas do.** The release's compose file is loaded with `compose-go`
   and applied through the same Docker API client. No Compose plugin, one access
   boundary. The translation must cover what the control plane's compose file uses
   (volumes, networks, secrets, health checks, dependencies), which is more than the
   AI Deploy subset: this is a second, larger translation, under the same rule that the
   file is the only source of every value it sets.
2. **Run Compose for the control plane only.** The supervisor runs the Compose plugin
   (or Compose as a library) against a proxy configuration that admits it, as the
   control-plane configuration of the container-admission-control admits the update job today.
   Smaller to build; two ways of starting containers in one program.

Recommendation: 2 first, with the proxy boundary unchanged in spirit (one named
privileged path, the control plane's stack and nothing else); 1 only if the open
question of `deployment-plan-execution.md` resolves towards one engine for both.

## Roles

- A role is configuration of the machine, written by `install` or by an explicit
  command, and recorded in the audit log: `onprem-ai install --role inference-node`,
  `--role control-plane`, or both; later `onprem-ai role enable control-plane` and
  `role disable`.
- **An update replaces the program and never the roles.** After an update the agent
  starts exactly the roles that were switched on before. A machine that ran an
  inference node only never starts a control plane because of an update: no port opens,
  no stack appears, no second control plane shows up in the network.
- Switching on the control plane role on a machine is a deliberate, local, root act
  (it opens the two ports and creates the platform's records). It is never done from a
  control plane's pages: a control plane does not create another one.
- Switching off a role keeps its data, as the uninstall does today; removing the data is
  its own explicit act (`--remove-data`).

## Desired state: local for the machine's own roles, remote for models

The control plane cannot be told its own version by itself: a control plane that is
down cannot tell its machine to bring it back. So:

- **Local system desired state:** the roles and the control plane's release, kept on
  the machine (root-owned, as the configuration file is today). The agent reconciles it
  at every start, independent of any connection.
- **Remote desired state:** model replicas, as today, from the control plane the node
  role is joined to, which may be the one on the same machine.
- A control plane update from its own pages becomes: the control plane asks the agent
  on its machine to change the local system desired state's release. That request
  travels the way the update job's start does today (a narrow, authenticated local
  path), and the agent carries out the update outside the stack it replaces. The
  update-sidecar and the update job are no longer needed; the request path takes their
  place.

## What collapses, what stays

| Today | With the agent |
|---|---|
| `onprem-ai-node` and `onprem-ai-ctl` installed per plane | one program, `onprem-ai`, on every machine; the admin commands (`login`, `catalog`) a group of it |
| The node's updater, and the control plane's update-sidecar, container-admission-control update job and `onprem-ai-ctl update` | the agent's own update for the program; the control plane supervisor's workload update for the stack |
| `install.sh all` running two programs and passing a join token | `install --role control-plane --role inference-node`; the node role joins the local control plane without a token handover |
| Two programs' folders, links and versions on one machine | one |

What stays as it is:

- The control plane's code: Python in containers, its own API, its own release of
  images. Only its supervision moves.
- The node's model reconciliation, engines, GPU logic and native engines (Macs, MLX,
  llama.cpp, Ollama).
- The transport: inference nodes dial out to the control plane; nothing dials in.
- Plain IP addresses everywhere, no Kubernetes, no specific operating system.

## Least privilege: hard requirements

Least privilege is a property of processes, not of program files: which process runs as
which user with which access. One program can start several processes with different
rights (OpenSSH and Postfix do). The claim made to customers today holds under one
program only if all three requirements below hold; any design that breaks one is not
built.

> No privileged containers. This is enforced: the node's own service cannot create a
> container with privileges, added capabilities, host namespaces or host mounts, even if
> it is compromised. The only root components are four small programs with one job
> each.

1. **One service process and one service account per role; no process holds both
   roles' rights.** The inference node role runs as the node's unprivileged account, as
   today. The control plane role runs as a process of its own, under its own account,
   with its own narrow path to Docker. Neither can use the other's Docker access, and
   the node's account cannot read the control plane's secrets, settings or certificate
   files. "One agent" means one program and one update, never one process holding
   both: a compromised inference node service must not reach the control plane's data.
2. **The root programs stay separate, small programs.** The Container admission control, the
   machine identity collection and the root programs' updater stay their own files,
   each with its one job. They never become subcommands of the agent's program: root
   would then run a large file holding all of the agent's code, and "small programs
   with one job each" would no longer be true.
3. **The Container admission control checks every request of both roles.** For the inference node
   role it enforces the shape of every container it creates. For the control
   plane role it admits only the control plane's own containers, from its own release,
   by digest, the way it admits only the update job today, and forwards no container
   description a caller wrote.

What does not change the answer: how many program files are installed, or whether the
command line is one name or two. What becomes slightly larger, and is said so: one
update replaces code that runs in both roles, so a defective update reaches both on a
machine that has both; the update's automatic rollback contains it.

## Comparable systems

One program per machine with roles held in configuration is the common shape: k3s and
RKE2 (`server`, `agent`), k0s (`controller`, `worker`, `--single`), Nomad and Consul
(server and client blocks), Teleport (`*_service.enabled`), Docker Swarm (manager,
worker, changed only by `promote` and `demote`). In each, an update never changes a role.
Where those embed their control plane in the program, ours stays a container stack the
agent supervises, closer to how Harvester and KubeSolo ship an orchestrator inside an
appliance.

## Costs and risks

- **Blast radius.** A defect in the agent touches both roles on a machine. The agent's
  self-update with automatic rollback (side-by-side versions, health gate) is what
  contains it, and becomes the single most important mechanism to keep tested.
- **Privilege.** The control plane role needs a path to Docker wide enough for the
  control plane's stack. It is one named, narrow path in the container-admission-control, used by
  the control plane role's own process only (Least privilege, requirement 1 and 3).
- **Vocabulary.** "Inference node" becomes a role, and a new word names the machine the
  agent runs on. Every contract, column, UI string and document follows in one change
  (CLAUDE.md, naming consistency); the cold read decides the word.
- **Version compatibility.** The agent and the control plane on one machine come from
  one release; the major version rule
  ([`inference-mesh-connectivity.md`](../architecture/inference-mesh-connectivity.md))
  applies between the agent's node role and any control plane, unchanged.
- **Installed machines.** Like the split before it, a change of program is a reinstall
  rule of the release server's update API (`docs/architecture/updates.md`), or an update that the previous release cannot
  carry out by itself; decided when there are customers to count.
- **Work.** The control plane supervisor reuses the logic `onprem-ai-ctl` already has
  in Go (`planes/control/ctl/internal/controlplane`: install, update with rollback,
  uninstall, doctor), tested against the same scenarios.

## Open questions

- The word for the machine the agent runs on, and the program's name (`onprem-ai`).
- Option 1 or 2 above for how the control plane's stack is started.
- Whether several control plane machines (high availability) are in scope: roles make
  them possible, the control plane's state components decide whether they are useful.
- Where the admin commands live for a person on a machine with no role (a fresh
  machine): the same program with no role switched on, or a separate small build.

## The cold reads

To run before this is proposed for building: the install command with its roles,
`role enable` and `role disable`, and the update's help, each read for what starts,
what opens, and what an update changes.
