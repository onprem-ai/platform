# The container engine seam

Both planes start and watch containers: the inference node its model replicas, the
control plane its own stack (`onprem-ai-ctl` install, update, rollback, doctor,
uninstall, join token, recovery, and the update job). Each plane talks to the container
engine through one seam: an interface in the plane's own words, one adapter package
that alone knows the engine's commands, API paths and JSON, and a test that fails when
an engine word appears outside that package. A new engine (Podman, Kubernetes) is a new
adapter behind the same interface; nothing above the seam changes.

This document is the rule for both planes, and both follow it.

## Why

On 2026-11-05, the update of a Podman control plane from the Configuration page failed
twice in a row, once for each of two faults, and both came from a missing seam:

- `onprem-ai-ctl` had one interface, `Docker.Run(arguments ...string)`, and 29 calls in
  8 files each built their own `docker` and compose command line. The interface hid
  only which program ran, not what a call meant.
- To run on Podman, the program name changed in that one place, from `docker` to
  `podman`. That changed the meaning of all 29 calls at once, and it assumed the
  `podman` command exists wherever `onprem-ai-ctl` runs. It exists on the host. It
  does not exist in the update job's container, which runs the same `onprem-ai-ctl`
  with the same `.env`. Nothing in the code named the two places, so nothing made
  anyone check the second one.

The inference node had the same need and did not fail: the Podman support there
changed only its adapter (CDI for GPUs, the `k8s-file` log driver, the socket), read
from the daemon's own facts, and no reconciler code changed.

## The rules

1. **An interface in the plane's own words.** The methods say what the plane needs,
   never how a tool does it: `StartAndWaitHealthy`, `RunOnce`, `ListServices`, not
   `Run("compose", "up", "--wait")`. A method that a second engine could not implement
   with the same meaning is shaped wrong.
2. **One adapter package per plane holds every engine word.** Command names, flags,
   API paths, JSON field names, Go templates, label keys the engine defines: all of
   them live in the adapter and nowhere else. Callers get typed values, never the
   engine's raw output (no `map[string]any`, no text to parse).
3. **A seam test enforces it.** A test parses the plane's Go source and fails when an
   engine word appears outside the adapter. The rule cannot erode by accident: a
   reviewer does not have to notice it.
4. **The adapter says what it needs where it runs.** Each adapter checks its own tools
   at its start (the engine's socket answers, a program it calls is there) and stops
   with the reason and the next step before it changes anything. A step never finds a
   missing tool halfway through.
5. **Every place a plane runs is named and tested.** The same code runs on the host and
   inside containers (the update job). Each operation is tested in each place, against
   each adapter.
6. **The choice of engine is a fact the plane records once.** It is chosen at the first
   install and recorded (the control plane's `.env`, the inference node's
   configuration); the adapter is picked from the record, never detected again.

## The inference node (in place)

- **Interface:** `ContainerRuntimeExecutor` (`internal/reconciliation/replicas.go`):
  `Start`, `Stop`, `Remove`, `Inspect`, `MissingImages`, `PullMissingImage`,
  `InspectPortAllocations`, `ReadContainerLogs`, `ListOwnedContainers`, `ListOwnedNetworks`. Two
  implementations: containers (`container_adapter.go`) and direct-process engines
  (`direct_process_adapter.go`).
- **Adapter:** `internal/containers`, the one package that speaks the Docker Engine
  API, on Docker and on Podman's Docker-compatible socket alike. Its values for other
  packages are in `observations.go` (`DaemonFacts`, `ContainerInspection`, ...). Other
  packages (logs, inspect, error reports, image pulls) depend on small interfaces that
  the adapter's `EngineClient` implements.
- **Seam test:** `internal/containers/seam_test.go`: no Docker JSON field name as a map
  key outside the package, and no `map[string]any` on its exported surface.
- **Engine differences** are read from the daemon's facts inside the adapter: a
  registered `nvidia` runtime or CDI names for GPUs, the log driver, the socket.
- **Kubernetes** is a third implementation of the same executor:
  `docs/proposals/kubernetes-container-executor.md`.

## The control plane

The control plane's stack is a compose project on Docker and Podman. The interface,
`engine.Stack` (`planes/control/ctl/internal/engine/engine.go`), is named for what
`onprem-ai-ctl` does with its stack, so a Kubernetes adapter (manifests and `kubectl`,
or the Kubernetes API) can implement it later:

| Method | What it does | The adapter runs |
|---|---|---|
| `Check` | The engine answers here and every tool the adapter needs is present (rule 4); on Podman it starts the socket first | `version`, `info`, `compose version` |
| `Validate` | The release's stack definition fits this machine | `compose config --quiet` |
| `PullImages` | Downloads every image of the release | `compose pull --quiet` |
| `EngineProxy` | The engine's own proxy setting (HTTPProxy, HTTPSProxy, NoProxy), each empty when unset, read only to diagnose a failed image download | `info --format {{json .}}` |
| `RunOnce` | Runs one service's command to its end in a removed container: database preparation, the certificate check | `compose run --rm --no-deps` |
| `StopRunOnce` | Stops and removes the one-off containers of a service that `RunOnce` started and left running, when ending its context ended only the client | `ps --all --filter label=com.docker.compose.{project,service,oneoff}`, `rm --force` |
| `StartAndWaitHealthy` | Brings the stack, or the named services and their dependencies, to the release and waits until each is healthy; never pulls; names the services that are not healthy | `compose up --detach --pull never --wait [--remove-orphans]` |
| `StartService` | Creates or starts one service alone, without pulling, and waits until it is healthy | `compose up --detach --no-deps --pull never --wait` |
| `RestartService` | Restarts one service's existing container (the same container) and waits until it is healthy, at most its timeout, also when the container disappears meanwhile | `compose restart`, then `ps` every 2 seconds |
| `StopStack` | Stops every container in reverse dependency order and removes none | `compose stop` |
| `ListServices` | Each service with its state, health, exit code and labels, as typed values | `compose ps --all --format json` |
| `Exec`, `ExecAttached` | Runs a command in a running service: join token, recovery, `api-key` | `compose exec -T` |
| `Remove` | Removes the stack, with its volumes and images when asked | `compose down --remove-orphans [--volumes --rmi all]` |
| `RemoveFinishedUpdateJobs` | Removes update jobs that have ended | `ps --filter label=ai.onprem.update-job`, `rm` |
| `ControlPlaneImages`, `RemoveImage` | The control plane's images on the machine, and one removed | `image ls --digests`, `image rm` |
| `RunOnceContainersHint`, `ExecHint` | The command an operator runs as root to remove a service's one-off containers, or to run a command in a service, for messages | |
| `ServiceLogHint` | The command an operator runs as root to read one service's log, for messages: `sudo DOCKER_HOST=unix://<socket> docker compose --project-name onprem-ai-control-plane logs <service>` | |
| `AfterFirewallReload` | Puts Podman's firewall entries back after a firewalld reload; nothing on Docker | `podman network reload --all` (host only) |
| `Words` | The engine's name for an operator: Docker or Podman | |

- **Adapter:** `engine.Command`, the one implementation for Docker and Podman. Both
  are driven by the `docker` command line and Docker's compose program against the
  engine's socket (`DOCKER_HOST`); on a Podman machine both are installed as clients
  only (`docker-ce-cli`, `docker-compose-plugin`). Podman is a different socket and two
  facts: its socket is started by systemd (`podman.socket`), and a firewalld reload
  needs `AfterFirewallReload`, the one place that runs `podman`, on the host only.
  The update job's container has the engine's socket at Docker's path and needs
  nothing Podman-specific.
- **Fields:** `Name` (the recorded engine), `Socket` (empty is the engine's
  default; the update job's container has Docker's path), `Directory` (the install
  directory, the compose project's directory), `ConfigDirectory` (the docker command
  line's `DOCKER_CONFIG`; empty keeps the caller's. The keeper's systemd unit makes
  root's home read-only, so it points this into the install directory), and `Run` /
  `RunAttached`, which the tests replace.
- **The recorded engine** stays `controlplane.ContainerEngine`, read from `.env`;
  `ContainerEngine.Stack(directory, inJob)` builds the adapter for the host or the
  update job's container.
- **Seam test:** `internal/engine/seam_test.go` runs one checker, `findViolations`,
  over every Go file of the module outside the adapter, and its self-test runs the
  same checker on sources that must be found. Refused: a string literal that is
  exactly `docker` or `podman` (so a constant, `exec.LookPath` or `syscall.Exec`
  with it is caught too), an engine flag alone or with `=value` (`--project-name`,
  `--file`, `--wait`, `--rm`, `-T`, ...), a Go template, `DOCKER_HOST` and
  `DOCKER_CONFIG`. Three files may name `docker` or `podman` as a word, never as a
  command: the recorded engine's names (`controlplane/engine.go`), and the names of
  the network interfaces the engines create (`addresses.go`, `firewall.go`); the
  list holds each file's reason. Plain words that are also subcommands (`up`,
  `logs`) are not refused: the flags catch every command line built. The messages
  an operator reads get commands from the adapter (`ServiceLogHint`).
- **Tests above the seam** use `engine.Fake`, which records operations in the control
  plane's words and behaves like the engine where callers depend on it: a start or
  restart that succeeded leaves its services running and healthy, and its
  `ServiceLogHint` is the adapter's text. The adapter's own tests replace `Run`, and
  the waits run on virtual time (`testing/synctest`). `TestAgainstARealEngine` runs
  the adapter against a real engine when `ONPREMAI_ENGINE_TEST_SOCKET` names its
  socket (`ONPREMAI_ENGINE_TEST_NAME` is `docker` or `podman`, `podman` when empty):
  a late-healthy dependency, a restart that keeps the container, a stop, a container
  removed by hand and started alone.
- **Places:** the host (install, update, rollback, doctor, uninstall, join token,
  recovery) and the update job's container (update, rollback).
- **The keeper** (`onprem-ai-ctl run`, the unit that keeps the control plane running)
  uses only this interface: `StartService`, `RestartService`, `StopStack` and
  `ListServices` exist for it ([keep-running.md](keep-running.md)).

## What a new engine needs

1. An adapter that implements the plane's interface, with its own `Check`.
2. The seam test's word list extended with the new engine's words.
3. The recorded choice (rule 6) and the install's detection for a first install.
4. Every operation tested in every place against the new adapter, on a machine that
   runs the engine as customers run it (Podman: SELinux enforcing, firewalld on).

Nothing above the interface changes. If a step above the seam has to change for a new
engine, the interface is shaped wrong: fix the interface, not the step.

## Not here

- The Container admission control (`planes/inference/container-admission-control`) is
  an allowlist in front of the engine's API, not a seam: it decides which requests may
  reach the engine at all.
- The deploy profile format and the deployment plan are not engine-specific: they name
  what a replica needs, and each adapter translates that.
