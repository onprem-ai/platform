# Kubernetes as a second way to run an inference node's containers

Status: proposed, 2026-10-17, for discussion; not scheduled. Nothing in it is decided
yet; the questions to decide are at the end. Builds on the replica lifecycle
([`inference-service-lifecycle.md`](../architecture/inference-service-lifecycle.md)), the
plan translation ([`deployment-plan-execution.md`](../architecture/deployment-plan-execution.md)),
the Docker probe ([`docker-runtime-detection.md`](../../planes/inference/docker-runtime-detection.md))
and the Container admission control
([`planes/inference/container-admission-control`](../../planes/inference/container-admission-control/README.md)).

## The idea in one paragraph

An inference node starts its model containers either with Docker, as it does today, or
in a Kubernetes cluster: a k3s or k0s the node's machine runs, or a customer's own
cluster. The lifecycle manager stays the one controller of its replicas, the way GitLab
Runner and Airflow use Kubernetes (familiar patterns, below): it creates single Pods, labels them as its own, reads
their state and logs, and deletes them. Kubernetes is a way to start containers, not a
second reconciliation design. Nothing in the control plane, the deploy profile format,
or the deployment plan changes; the node reports which way it runs containers.

## Problem

- Customers who run Kubernetes on their GPU machines want the inference plane to live
  there, under their own cluster's operations, policies and monitoring, rather than
  beside it on a Docker daemon the cluster cannot see.
- A GPU machine shared between a Docker daemon and a cluster's kubelet has two
  allocators for the same GPUs; neither sees the other's containers.

## What exists today

The reconciler drives every workload through one interface,
`ContainerRuntimeExecutor` (`internal/reconciliation/replicas.go`): Start, Stop, Remove,
Inspect, MissingImages, PullMissingImage, InspectPortAllocations, ReadContainerLogs,
ListOwnedContainers. Two implementations exist: Docker (`container_adapter.go`) and the
direct-process engines (`direct_process_adapter.go`). The transition engine, the
host-side health probe, the log-phase markers, the GPU memory booking and the status
report sit above it and stay as they are.

Below that interface the node is Docker-shaped in about 20 packages:

- `containers.DockerClient` returns Docker's own JSON (`map[string]any`), and its
  consumers read Docker's field names directly: recovery (`State`, `Id`), error report
  collection (inspect output, daemon events), `computedeviceprocesses`,
  `containerinspect` (`top`, mounts), `consolelogfollow`, the model image loop (pull
  progress, `RepoDigests`), the GPU metrics container (`dcgm`), `doctor` and `uninstall`.
- The execution-class probe, the installer and the Container admission control know Docker
  only.
- About 107 operator-facing messages name Docker.

The compose subset the node accepts (`deployment_plan.go`: image, command, environment,
env_file, bind volumes for weights and the read-only `./container-files`, expose, healthcheck, shm_size, deploy
resources and devices) translates to a Pod without loss.

## Familiar patterns for Kubernetes users

A Kubernetes user meeting the inference node asks two questions: why a program outside
the cluster creates Pods in it, and what that program may do there. Both answers are
patterns they already run. The table is the reference for a pitch and for the
documentation an operator reads; each row names the pattern, not a product we depend on.

| Pattern | Where Kubernetes users know it | What the inference node does the same way |
|---|---|---|
| A host program outside the cluster manages containers on its machine | the kubelet and containerd themselves: services on every machine (k3s runs as one systemd service), not Pods | the lifecycle manager is a systemd service on its machine and manages only that machine's containers |
| One program, a Docker way and a Kubernetes way of starting work | GitLab Runner (Docker executor and [Kubernetes executor](https://docs.gitlab.com/runner/executors/kubernetes/)), Jenkins (Docker plugin and [Kubernetes plugin](https://plugins.jenkins.io/kubernetes)), Airflow (DockerOperator and KubernetesPodOperator), [dstack](https://dstack.ai/docs/concepts/backends/) (SSH fleets of plain GPU machines, or a Kubernetes backend) | one lifecycle manager, the same reconciler, Docker or Kubernetes below it |
| A controller outside the cluster creates single Pods and keeps their lifecycle | GitLab Runner's Kubernetes executor, which may run outside the cluster (`host` or a kubeconfig `context`) and creates one Pod per job, the build, helper and service containers in it; the Jenkins Kubernetes plugin ("it is not required to run the Jenkins controller inside Kubernetes"); [`spark-submit`](https://spark.apache.org/docs/latest/running-on-kubernetes.html) creating the driver Pod; Airflow's [KubernetesPodOperator](https://airflow.apache.org/docs/apache-airflow-providers-cncf-kubernetes/stable/operators.html), whose Pods run with `restartPolicy: Never` | one Pod per replica, every container of the replica in it, `restartPolicy: Never`, deleted when the replica is |
| Own objects are found again by a mark, and only marked objects are touched | Airflow's KubernetesExecutor adopting the Pods of a scheduler that died, by the `airflow-worker` label, and the KubernetesPodOperator reattaching to its running Pod by label after a worker restart; Jenkins' `jenkins/label` on agent Pods; Argo CD's [resource tracking](https://argo-cd.readthedocs.io/en/stable/user-guide/resource_tracking/) (`argocd.argoproj.io/tracking-id`), which prunes only what carries its mark | the ownership labels (`ai.onprem.inference-node-id`, the replica id, the spec fingerprint) and recovery by label, as with Docker today |
| An admin credential is used once to create a narrower one, which the program keeps | [`argocd cluster add`](https://argo-cd.readthedocs.io/en/stable/user-guide/commands/argocd_cluster_add/): uses a kubeconfig context once to create the `argocd-manager` service account and its role binding in the target cluster, and Argo CD [keeps only that account's bearer token](https://argo-cd.readthedocs.io/en/latest/operator-manual/security/). By default the account is cluster-wide (the command warns before it creates it); `--namespace` restricts it to named namespaces | the installer uses the cluster-admin credential once to create the node's namespace, service account and policy, and keeps only the service account's credential, which is never cluster-wide |
| The managed side connects out; the central side never dials in | [`argocd-agent`](https://argocd-agent.readthedocs.io/latest/concepts/architecture/): the agent opens the only connection, a bidirectional gRPC stream over HTTP/2 or a WebSocket, and its cluster keeps reconciling while the principal is unreachable; Rancher's [`cattle-cluster-agent`](https://ranchermanager.docs.rancher.com/reference-guides/rancher-manager-architecture/communicating-with-downstream-user-clusters) opening a tunnel to the Rancher server; Open Cluster Management's [klusterlet](https://open-cluster-management.io/docs/concepts/work-distribution/manifestwork/), which registers with the hub and pulls the work meant for its cluster; Jenkins agents in an external cluster connecting to the controller over a WebSocket | the management stream: the inference node connects out, and keeps serving while the control plane is unreachable |
| The same program runs inside the cluster when the cluster is the customer's | GitLab Runner's [Helm chart](https://docs.gitlab.com/runner/install/kubernetes/) (the runner as a Deployment, the same Kubernetes executor); Rancher's cluster agent and the klusterlet, both inside the cluster they manage; the NVIDIA GPU Operator's per-machine components as DaemonSets | on a customer's cluster, the lifecycle manager runs as a DaemonSet on the GPU machines, installed by a Helm chart; a DaemonSet rather than a Deployment because each node manages its own machine |

The sentence for a pitch: the inference node uses Kubernetes the way GitLab Runner and
Airflow do, installs into it the way `argocd cluster add` does, and talks to the control
plane the way `argocd-agent` does.

We do not hand replicas to a Kubernetes controller (a Deployment, or a GitOps tool
applying one), because its rollout starts the new Pod while the old one still holds the
GPU memory; the replica's lifecycle (booking per GPU UUID, draining before a replacement,
phase time limits, error reports) stays the lifecycle manager's.

## Decisions proposed

1. **The lifecycle manager is the controller; Pods are single and unmanaged by any
   Kubernetes controller.** One Pod per replica, every container of the replica in it,
   `restartPolicy: Never`, pinned to the machine the lifecycle manager runs on
   (`nodeName`). The node reads `/proc`, cgroups and the GPUs and mounts weights from its
   own disk, so a Pod on another machine would be a Pod it cannot serve. Whether the
   cluster is one per machine or one for many machines makes no difference with this
   rule.
2. **Ownership as today:** the existing labels on the Pod, one namespace per inference
   node (`onprem-ai-node-<inference node id>`), and recovery adopting or removing Pods by
   label after a restart. An evicted Pod, or one someone else deleted, is a replica
   failure with that reason in operator words ("the cluster evicted the model's
   containers because the machine ran low on memory"), and our Pods get a PriorityClass
   so other workloads are evicted first.
3. **The compose subset translates to the Pod:**
   - services are containers of one Pod; a service name resolves through `hostAliases`
     to 127.0.0.1, since containers of one Pod share the network namespace;
   - weights and container files are read-only `hostPath` volumes; `shm_size` is a memory-backed
     `emptyDir` at `/dev/shm`; resources map to requests and limits;
   - each published port is a `hostPort` bound to `hostIP: 127.0.0.1`, picked by the
     node's own port allocator, the one direct-process replicas already use. Kubernetes
     never picks a host port, so the node does; the health probe and the inference API
     tunnel keep dialling a loopback port, as they do with Docker. Two containers of one
     Pod cannot listen on the same port, which the subset's per-service `expose` makes a
     refusal at translation, with the clashing services named.
4. **GPUs are pinned by UUID** (the spike's result, below). On a cluster the node owns:
   the `nvidia` RuntimeClass and `NVIDIA_VISIBLE_DEVICES` set on every container, the
   GPU UUIDs for those given GPUs and `void` for the others, because the runtime class
   applies to the whole Pod and engine images set `=all` themselves. On a shared cluster:
   Dynamic Resource Allocation, one ResourceClaim per replica with one request per UUID,
   so the scheduler and the cluster's other workloads see the GPUs as taken. One function
   produces either form, beside `GPUDeviceHostConfig`; the booking above it does not change.
5. **Images go through the cluster's containerd**, over the CRI image service: pulled
   before a replica needs them, held by digest, and pinned so the kubelet's image
   garbage collection keeps them. The model image loop reports progress in bytes per
   image instead of per layer where CRI gives no layer events.
6. **Logs are read from the kubelet's log files on the machine**
   (`/var/log/pods/<namespace>_<pod>_<uid>/<container>/`), which keep stdout and stderr
   apart and carry nanosecond timestamps; the Kubernetes log API offers neither in a
   stable form, and the log-phase markers need both.
7. **The boundary is the cluster's own, and as strict as the Container admission control.**
   The node holds a service account bound to its namespace only (Pods, Pod logs, events,
   and nothing cluster-wide), and a `ValidatingAdmissionPolicy` refuses every Pod in the
   namespace that does not have the node's shape: no privileged mode, capabilities or
   host namespaces; `hostPath` only under the node's weights and deployment plan directories;
   ports only on 127.0.0.1; the GPU runtime class only with `NVIDIA_VISIBLE_DEVICES` set
   on every container; `nodeName` the node's own machine. The policy's test data is the
   node's own Pods, written by the lifecycle manager's tests, as the Docker admission
   control's is today. The node never uses a cluster-admin credential. The Docker
   admission control is not installed on such a node: there is no engine socket for it
   to guard, and a root service that guards nothing is one more thing that can fail or
   be taken for the real protection. The installer leaves it out, and the node does not
   look for it.
8. **Installation:**
   - on a machine whose cluster the node owns, the node stays a systemd service outside
     the cluster, as today; the installer uses the cluster-admin credential once to
     create the namespace, the service account, the RBAC objects and the policy, and
     writes the service account's credential for the node;
   - on a customer's cluster, the same program runs inside it as a DaemonSet on the GPU
     machines, the way the NVIDIA GPU Operator and monitoring agents run, with host
     access to `/proc`, the GPUs and its data directory, and its in-cluster service
     account token. A Helm chart ships it.
9. **One program, one reconciler.** The refactor in phase 1 puts every Docker-reading
   package behind typed, runtime-neutral observations; the Kubernetes implementation is
   then a third executor beside Docker and direct processes.

## The GPU spike (2026-10-17)

From the vendors' source, documentation and release notes, and this machine's
configuration; not yet run on a cluster. The script that proves the env-var path on a
k3s machine (one UUID visible, `void` gives none, an unset variable gives all) is kept
with the proposal's working notes.

| Approach | Pins a UUID | The scheduler sees it | Needs | Risk |
|---|---|---|---|---|
| NVIDIA device plugin (`nvidia.com/gpu: N`) | no, the kubelet chooses | yes | - | ruled out |
| RuntimeClass `nvidia` + `NVIDIA_VISIBLE_DEVICES` | yes | no | NVIDIA Container Toolkit 1.17 or later (1.18 turns the variable into a CDI request) | a device plugin on the same machine hands out the same GPUs again |
| Pod annotation `cdi.k8s.io/...` | only with a non-standard containerd setting | no | containerd 2.x | unusual setup |
| DRA, ResourceClaim selecting the `uuid` attribute | yes | yes | Kubernetes 1.34.2 or later, NVIDIA DRA driver 25.12 / 0.4 or later | cannot share a machine with the classic device plugin |
| AMD | env var: by index only; AMD DRA driver: by PCI bus id | DRA only | AMD DRA driver 1.0 | the node maps UUID to PCI bus id |

Sources: [Container Toolkit 1.18 release notes](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/1.18.0/release-notes.html),
[k3s advanced options](https://docs.k3s.io/advanced),
[Kubernetes 1.34 DRA](https://kubernetes.io/blog/2025/09/01/kubernetes-v1-34-dra-updates/),
[NVIDIA DRA driver attributes](https://dra-driver-nvidia-gpu.sigs.k8s.io/docs/reference/resourceslice-attributes/),
[AMD DRA driver attributes](https://raw.githubusercontent.com/ROCm/k8s-gpu-dra-driver/main/docs/driver-attributes.md).

k3s is the easier first target: it creates the `nvidia` RuntimeClass itself and ships
containerd 2.x (CDI on). k0s 1.34 ships containerd 1.7 with CDI off and creates no
RuntimeClass.

## Contract and control plane

- The node reports which way it runs containers in `NodeCapabilities.container_runtime`,
  which already carries `"docker"`, and its version in `container_runtime_version`. The
  cold read below fails both names for Kubernetes; the shape is an open question.
- `ContainerStatus.runtime_container_name` and `runtime_container_id` carry what the
  runtime calls the container. For a Pod an operator needs the namespace, the Pod and the
  container separately (they are three arguments to `kubectl`), which is new fields on
  `ContainerStatus` (an addition, a minor release), not a composite string.
- The reason code `docker-call-failed` and the operator texts that name Docker get a
  runtime-neutral or a Kubernetes counterpart; the error classification rules apply
  unchanged.
- The control plane shows the runtime on the node's card; placement does not change.

## Phases

1. **Runtime-neutral seams, Docker only (2 to 3 weeks).** Typed observations instead of
   Docker JSON; recovery, error report collection, process inspection, log follow, the
   model image loop, the GPU metrics container and uninstall behind interfaces. Valuable
   on its own; no behaviour changes.
2. **Kubernetes executor on a k3s the node owns (4 to 6 weeks).** The Pod translation,
   GPUs by RuntimeClass and env var, ports, kubelet log files, recovery, the probe that
   declares the execution class, the end-to-end GPU test on k3s.
3. **Images through containerd (2 to 3 weeks).** Pull, pin, inventory, removal.
4. **Boundary and operations (3 to 4 weeks).** Service account, RBAC and policy with the
   node's own Pods as test data, installer, `doctor`, `uninstall`, error report evidence
   (Pod, events), the GPU metrics container, operator texts and the current-state
   documents.
5. **Customer clusters (2 to 3 weeks, when asked for).** DRA by UUID, the DaemonSet and
   its Helm chart, k0s.

## The cold read

Run on 2026-10-17 with a fresh agent and the excerpts alone.

| Excerpt | Reading | Verdict |
|---|---|---|
| `CONTAINER_RUNTIME=kubernetes` and `CONTAINER_RUNTIME_KUBECONFIG=...` in the node's configuration | Understood the choice; could not tell which cluster or namespace, what happens to running Docker containers when the value changes, or whether the kubeconfig is an admin credential. Noted that in Kubernetes terms the container runtime is containerd, not Kubernetes. | **Fails.** "Container runtime" names the wrong layer; the setting must say what switching does. |
| `install --container-runtime kubernetes --kubeconfig <path>` | Understood that it creates a namespace, service account and policy in a cluster; feared a cluster-wide policy, unclear re-runs and uninstall, and confused the installer's admin kubeconfig with the node's own. | **Fails.** One word for two credentials; `install` does not say it changes a cluster. |
| `NodeCapabilities.container_runtime` / `container_runtime_version` | Read-only report, understood; free strings admit `k8s` or `Docker`; the version's subject (API server, kubelet, containerd) is unknown. | **Fails for Kubernetes.** Needs a closed vocabulary and a named version subject. |
| `ContainerStatus.runtime_container_name` / `_id` holding `<namespace>/<pod>/<container>` and the containerd id | Understood as identifiers; the composite cannot be pasted into `kubectl`, the id's `containerd://` prefix is unclear, it changes on restart. | **Fails.** Separate fields, as decided above. |

The interfaces are reshaped and read again before phase 2.

## Costs and risks

- **Two runtimes to test.** Every container feature is built and tested twice, and the
  GPU end-to-end tests need a k3s machine in CI beside the Docker one.
- **The node shares its machine with a scheduler.** Eviction, `kubectl drain`, and the
  kubelet's image garbage collection act on our Pods and images; each becomes a named
  failure reason, never a silent loss.
- **The env-var GPU path is invisible to the scheduler.** It is safe only on a cluster
  the node owns with no device plugin; the probe refuses it where a device plugin
  advertises GPUs on the machine, and names DRA as the way.
- **Customer clusters vary.** Managed clusters may forbid host access, Pod security
  admission may forbid `hostPath`, and the DRA driver may be absent; the probe reports
  each as a reason, as the Docker probe does today.

## Open questions

- The name for "which way this node runs containers" (the cold read failed "container
  runtime" for Kubernetes): GitLab Runner's word is executor ("docker executor",
  "kubernetes executor"), and the code already has executors; the candidate is a closed
  vocabulary `container_executor: docker | kubernetes`, renamed everywhere in one change
  and read cold again.
- The two credentials' names: the installer's one-time cluster-admin credential and the
  node's own service-account credential.
- What `container_runtime_version` reports on Kubernetes (the kubelet's version, with
  containerd's in the probe evidence, is the candidate).
- Whether a node may switch between Docker and Kubernetes without reinstalling, and
  what happens to running replicas when it does (the candidate: no; a switch is a
  reinstall that drains the node first).
- Whether customer clusters (phase 5) are in scope at all, or only machines whose k3s
  the node owns.
- AMD on Kubernetes: the AMD Container Toolkit's RuntimeClass path is documented for
  Docker only.
- Who installs and updates k3s on a machine whose cluster the node owns: the node's
  installer (then we own its upgrades and security fixes), or the operator beforehand
  (then the probe states the versions it needs).
- Docker and a kubelet on the same machine: both would hand out the same GPUs without
  seeing each other's containers. The candidate: the node uses exactly one, and its
  probe refuses to start when GPU containers of the other one are running.
- The node's software update when it runs as a DaemonSet: today the node updates
  itself from the control plane, which the operator surface requires; in a customer's
  cluster Helm owns the DaemonSet's image, and a node that replaces itself would fight
  Helm. Either the control plane starts the update through Kubernetes, or customer
  clusters update through Helm only, which leaves the control plane without the update
  path. This decides whether customer clusters can follow the operator surface rule.
- The node's own other containers on Kubernetes: the GPU metrics container and the
  throwaway container of the full GPU verification run through Docker today and need
  a Pod form.
- Image disk usage and removal under containerd: the model image loop's disk
  accounting and removal stay correct while the kubelet's image garbage collection
  also acts on the same images.
- The end-to-end GPU tests: a k3s machine with GPUs in CI beside the Docker one, where
  it runs and who provides it.
