// The container materialization: pure functions that turn a validated
// replica spec into Docker create payloads — names, labels, resources,
// port bindings, mounts, restart policies. No Docker calls, no clock, no
// disk; everything the control plane sent stays logical, everything
// node-owned is decided here.

package containers

import (
	"fmt"
	"math"
	"sort"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
)

// The replica naming prefix, the shared-memory derivation, and the loopback
// publish address.
const (
	replicaNamePrefix    = "onprem-ai-replica-"
	sharedMemoryDivisor  = 4
	sharedMemoryCapBytes = int64(32 << 30)
	loopbackAddress      = "127.0.0.1"
)

// The ownership labels.
const (
	LabelInferenceNodeID           = "ai.onprem.inference-node-id"
	LabelInferenceServiceID        = "ai.onprem.inference-service-id"
	LabelInferenceServiceReplicaID = "ai.onprem.inference-service-replica-id"
	LabelContainerName             = "ai.onprem.container-name"
	LabelSpecFingerprint           = "ai.onprem.spec-fingerprint"
)

// ReplicaOOMScoreAdjustment is the OOM score adjustment of every replica
// container: the highest the kernel takes, so when the machine runs out of
// memory the kernel's OOM killer stops a replica's process before any of the
// machine's own processes (the lifecycle manager, the container engine, a
// control plane on the same machine), which keep the default 0 or lower. Among
// several replicas the one holding the most memory goes first. Raising the
// score needs no privilege, and the node's container admission check refuses
// a lower value (planes/inference/container-admission-control/admission.go).
// With vm.panic_on_oom = 1 the kernel panics instead and the score is moot
// (docs/architecture/host-ram-allocation.md).
const ReplicaOOMScoreAdjustment = 1000

// restartPolicyName is Docker's restart policy for every container: never.
// A container that exits is the replica's failure, which the reconciler
// observes and reports; Docker restarting it behind the reconciler's back
// would hide the failure and hold the GPU.
const restartPolicyName = "no"

// protocolSuffixes maps the contract protocols to Docker's.
var protocolSuffixes = map[string]string{
	"TRANSPORT_PROTOCOL_TCP":         "tcp",
	"TRANSPORT_PROTOCOL_UDP":         "udp",
	"TRANSPORT_PROTOCOL_UNSPECIFIED": "tcp",
}

// ContainerPlanInput is what the materialization needs for one container.
type ContainerPlanInput struct {
	ContainerName string
	ModelImageID  string
	// Entrypoint replaces the image's own entrypoint; empty keeps it.
	Entrypoint []string
	// Command is the arguments to the entrypoint, Docker's Cmd.
	Command              []string
	Environment          map[string]string
	ModelWeightMounts    []ModelWeightMountInput
	ContainerFilesMounts []ContainerFilesMountInput
	EnvFileMounts        []EnvFileMountInput
	Ports                []ContainerPortInput
	Resources            *ContainerResourcesInput
	// The GPU device mapping for exactly the GPUs this container's plan
	// names, already prepared; the zero value gives it no GPU.
	GPUs GPUDeviceMapping
	// SharedMemoryBytes is the plan's shm_size: the size of the container's /dev/shm.
	// Zero means the plan sets none and the node's default applies (sharedMemorySize).
	SharedMemoryBytes uint64
	// LockedMemoryLimitBytes is the plan's ulimits.memlock: how much memory the
	// container may lock, UnlimitedLockedMemory for no limit. Zero means the
	// plan sets none and the container engine's default applies.
	LockedMemoryLimitBytes int64
	// SeccompFilter is the seccomp filter file the plan's security_opt names,
	// already found to be one a replica may run under (iouringseccomp): the
	// engine's default with the io_uring system calls allowed beside it. Empty
	// when the plan names none, and then the engine's default applies.
	SeccompFilter string
}

// UnlimitedLockedMemory is a locked-memory limit of "no limit", as Compose and
// the Docker Engine API both write it.
const UnlimitedLockedMemory int64 = -1

// lockedMemoryUlimitName is the Docker Engine API's name of the locked-memory
// resource limit.
const lockedMemoryUlimitName = "memlock"

// ModelWeightMountInput is one model-weight directory mount request at the
// materialization boundary.
type ModelWeightMountInput struct {
	ModelWeightDirectory string
	ContainerPath        string
	ReadOnly             bool
}

// ContainerFilesMountInput is one container files mount request at the
// materialization boundary: the held plan's container-files directory,
// read-only, at a container path.
type ContainerFilesMountInput struct {
	ContainerPath string
}

// EnvFileMountInput is one mounted env file at the materialization
// boundary: the file of that name in the replica's env files directory,
// read-only, at a container path.
type EnvFileMountInput struct {
	EnvFileNameAsRendered string
	ContainerPath         string
}

// ContainerPortInput is one published-port request at the materialization
// boundary.
type ContainerPortInput struct {
	ContainerPort uint32
	Protocol      string
}

// ContainerResourcesInput is one container's resource limits and
// reservations at the materialization boundary.
type ContainerResourcesInput struct {
	CPULimitMillicores       uint32
	MemoryLimitBytes         uint64
	CPUReservationMillicores uint32
	MemoryReservationBytes   uint64
}

// MaterializationInput is everything the plan needs.
type MaterializationInput struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	InferenceNodeID           string
	SpecFingerprint           string
	Containers                []ContainerPlanInput
	// The pinned image references: model_image_id → <reference>@<digest>.
	PinnedImageReferences map[string]string
	// The model weights root: mount sources are resolved under it.
	CachedFileSetDirectory string
	// The held plan's container-files directory: container files mounts
	// bind it, read-only.
	ContainerFilesDirectory string
	// The replica's env files directory: env file mounts bind files in it,
	// read-only.
	EnvFilesDirectory string
	// The host's total memory: the default shared-memory size derives from it.
	HostMemoryBytes int64
	// LogDriver is the daemon's log driver for the containers' output, from
	// its DaemonFacts; empty is Docker's "local".
	LogDriver string
	// ReaderGroupID is the reader group's id on this machine, as a decimal
	// string: every container gets it as its one supplementary group, so it
	// reads the cached file sets and container files mounted into it whatever
	// user its image runs as. Empty on a machine without the group (a
	// development node), where the containers get none.
	ReaderGroupID string
}

// containerPlan is one container's create payload plus both its names:
// the spec's container name (records, port allocations, ordering) and the
// Docker name the replica's containers are named with.
type containerPlan struct {
	containerName string
	DockerName    string
	Request       ContainerCreateRequest
}

// materializationPlan is the network payload plus the ordered containers.
type materializationPlan struct {
	networkName    string
	NetworkRequest NetworkCreateRequest
	Containers     []containerPlan
}

// replicaLabels builds the three ownership labels.
func replicaLabels(input MaterializationInput) map[string]string {
	return map[string]string{
		LabelInferenceNodeID:           input.InferenceNodeID,
		LabelInferenceServiceID:        input.InferenceServiceID,
		LabelInferenceServiceReplicaID: input.InferenceServiceReplicaID,
	}
}

// ReplicaNetworkName is the replica's Docker network name. A job plan joins
// it as an external network by this name.
func ReplicaNetworkName(replicaID string) string { return networkName(replicaID) }

// networkName is the replica's Docker network name.
func networkName(replicaID string) string {
	return replicaNamePrefix + replicaID
}

// containerName is one container's Docker name, built from the replica
// prefix, the replica id, and the container name.
func containerName(replicaID, containerName string) string {
	return replicaNamePrefix + replicaID + "-" + containerName
}

// containerStartOrder is the containers by name: a deployment plan
// declares no start dependencies, so the order is only deterministic.
func containerStartOrder(containers []ContainerPlanInput) []string {
	order := make([]string, 0, len(containers))
	for _, container := range containers {
		order = append(order, container.ContainerName)
	}
	sort.Strings(order)
	return order
}

// containerSharedMemory is the plan's shm_size when it sets one, as written,
// and the node's default otherwise.
func containerSharedMemory(container ContainerPlanInput, hostMemoryBytes int64) int64 {
	// The plan translation refuses a size past int64 (planMaximumMemoryBytes), so
	// the bound here only keeps the conversion provably safe.
	if size := container.SharedMemoryBytes; size > 0 && size <= math.MaxInt64 {
		return int64(size)
	}
	return sharedMemorySize(hostMemoryBytes)
}

// sharedMemorySize is the container's default shm, used only when its plan
// sets no shm_size: the host memory // 4, capped at 32 GiB.
func sharedMemorySize(hostMemoryBytes int64) int64 {
	size := hostMemoryBytes / sharedMemoryDivisor
	if size > sharedMemoryCapBytes {
		return sharedMemoryCapBytes
	}
	if size < 0 {
		return 0
	}
	return size
}

// materializeReplica builds the network payload and the ordered container
// payloads.
func materializeReplica(input MaterializationInput) (*materializationPlan, error) {
	labels := replicaLabels(input)
	networkName := networkName(input.InferenceServiceReplicaID)

	// The ordered containers.
	byName := map[string]ContainerPlanInput{}
	for _, container := range input.Containers {
		byName[container.ContainerName] = container
	}
	order := containerStartOrder(input.Containers)

	var plans []containerPlan
	for index, name := range order {
		container := byName[name]

		// The pinned image reference.
		pinned, ok := input.PinnedImageReferences[container.ModelImageID]
		if !ok {
			return nil, fmt.Errorf("no verified copy of model image %q is recorded on this node yet; wait for the model image to finish downloading; the replica starts again with the next deployment", container.ModelImageID)
		}

		// The environment: sorted name=value pairs.
		var env []string
		for _, variableName := range sortedKeys(container.Environment) {
			env = append(env, variableName+"="+container.Environment[variableName])
		}

		// The exposed ports and bindings: every declared port is published
		// on loopback with an ephemeral host port (the node never picks).
		exposedPorts := map[string]any{}
		portBindings := map[string]any{}
		for _, port := range container.Ports {
			suffix := protocolSuffixes[port.Protocol]
			key := fmt.Sprintf("%d/%s", port.ContainerPort, suffix)
			exposedPorts[key] = map[string]any{}
			portBindings[key] = []any{map[string]any{
				"HostIp":   loopbackAddress,
				"HostPort": "",
			}}
		}

		// The mounts: one bind per model weight mount, and one read-only bind
		// per container files mount.
		var mounts []any
		for _, mount := range container.ModelWeightMounts {
			source := input.CachedFileSetDirectory + "/" + mount.ModelWeightDirectory
			mounts = append(mounts, map[string]any{
				"Type":     "bind",
				"Source":   source,
				"Target":   mount.ContainerPath,
				"ReadOnly": mount.ReadOnly,
			})
		}
		for _, mount := range container.ContainerFilesMounts {
			mounts = append(mounts, map[string]any{
				"Type":     "bind",
				"Source":   input.ContainerFilesDirectory,
				"Target":   mount.ContainerPath,
				"ReadOnly": true,
			})
		}
		for _, mount := range container.EnvFileMounts {
			mounts = append(mounts, map[string]any{
				"Type":     "bind",
				"Source":   input.EnvFilesDirectory + "/" + mount.EnvFileNameAsRendered,
				"Target":   mount.ContainerPath,
				"ReadOnly": true,
			})
		}

		// The host config.
		hostConfig := map[string]any{
			"PortBindings":  portBindings,
			"Mounts":        mounts,
			"RestartPolicy": map[string]any{"Name": restartPolicyName},
			"ShmSize":       containerSharedMemory(container, input.HostMemoryBytes),
			"LogConfig":     logConfigOf(logDriverOf(input)),
			"NetworkMode":   networkName,
			"OomScoreAdj":   ReplicaOOMScoreAdjustment,
		}
		if input.ReaderGroupID != "" {
			hostConfig["GroupAdd"] = []string{input.ReaderGroupID}
		}
		// This container's own GPU host config, from the GPUs its plan
		// names; a container whose plan names none gets no GPU.
		for key, value := range container.GPUs.requests {
			hostConfig[key] = value
		}
		// Resources: zero means unset.
		if container.Resources != nil {
			if container.Resources.CPULimitMillicores > 0 {
				hostConfig["NanoCpus"] = int64(container.Resources.CPULimitMillicores) * 1_000_000
			}
			if container.Resources.MemoryLimitBytes > 0 {
				hostConfig["Memory"] = container.Resources.MemoryLimitBytes
			}
			if container.Resources.CPUReservationMillicores > 0 {
				hostConfig["CpuShares"] = container.Resources.CPUReservationMillicores
			}
			if container.Resources.MemoryReservationBytes > 0 {
				hostConfig["MemoryReservation"] = container.Resources.MemoryReservationBytes
			}
		}

		// What a plan asks for beyond a replica container's usual permissions:
		// absent unless the plan states it.
		if container.LockedMemoryLimitBytes != 0 {
			hostConfig["Ulimits"] = []map[string]any{{
				"Name": lockedMemoryUlimitName,
				"Soft": container.LockedMemoryLimitBytes,
				"Hard": container.LockedMemoryLimitBytes,
			}}
		}
		if container.SeccompFilter != "" {
			hostConfig["SecurityOpt"] = []string{iouringseccomp.SecurityOption([]byte(container.SeccompFilter))}
		}

		// The labels: the three replica labels + container name + fingerprint.
		containerLabels := map[string]string{}
		for key, value := range labels {
			containerLabels[key] = value
		}
		containerLabels[LabelContainerName] = container.ContainerName
		containerLabels[LabelSpecFingerprint] = input.SpecFingerprint

		// The deterministic Docker name, computed once for the payload's
		// Name and the plan's record.
		dockerName := containerName(input.InferenceServiceReplicaID, container.ContainerName)
		// The command: compose's own semantics, forwarded verbatim — it
		// replaces the image's CMD and runs under the image's ENTRYPOINT,
		// exactly as `docker compose up` runs it; an empty command keeps
		// the image's CMD.
		payload := map[string]any{
			"Image":        pinned,
			"Env":          env,
			"Labels":       containerLabels,
			"ExposedPorts": exposedPorts,
			"HostConfig":   hostConfig,
			// The service-name alias on the replica's own network: Docker's
			// embedded DNS resolves container names and aliases, so the
			// sibling-reachability the rendered compose files rely on
			// (http://<service-name>:<port>) resolves. Without the alias the
			// name never resolves and a dependent container's wait loop
			// spins forever.
			"NetworkingConfig": map[string]any{
				"EndpointsConfig": map[string]any{
					networkName: map[string]any{
						"Aliases": []string{container.ContainerName},
					},
				},
			},
		}
		// Compose semantics: an entrypoint replaces the image's own, and
		// the command is its arguments. Without either key Docker keeps
		// the image's own.
		if len(container.Entrypoint) > 0 {
			payload["Entrypoint"] = container.Entrypoint
		}
		if len(container.Command) > 0 {
			payload["Cmd"] = container.Command
		}

		plans = append(plans, containerPlan{
			containerName: container.ContainerName,
			// The Docker name: the replica prefix, the replica id, the
			// container name. The executor creates from the payload and
			// identifies by labels — the name is the plan's record of what
			// this container is called on the daemon.
			DockerName: dockerName,
			// The deterministic Docker name (the engine client sends it as
			// the create query): the daemon names the container instead of
			// inventing a random one.
			Request: ContainerCreateRequest{containerName: dockerName, body: payload},
		})
		_ = index
	}

	return &materializationPlan{
		networkName: networkName,
		NetworkRequest: NetworkCreateRequest{body: map[string]any{
			"Name":   networkName,
			"Driver": "bridge",
			"Labels": labels,
		}},
		Containers: plans,
	}, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// logDriverOf is the log driver the containers' output is kept by: the
// daemon's, Docker's "local" when the input names none.
func logDriverOf(input MaterializationInput) string {
	if input.LogDriver != "" {
		return input.LogDriver
	}
	return "local"
}

// logConfigOf is a container's log driver with its rotation, the same total
// on every engine: 100 MB a container. Docker's "local" keeps five files of
// 20 MB; Podman's "k8s-file" keeps one file whatever max-file says, so it
// gets the whole 100 MB as one file, and a replica that logs a lot keeps as
// much of its output, the evidence of a failure among it, on both.
func logConfigOf(driver string) map[string]any {
	if driver == "k8s-file" {
		return map[string]any{"Type": driver, "Config": map[string]any{"max-size": "100m"}}
	}
	return map[string]any{"Type": driver, "Config": map[string]any{"max-size": "20m", "max-file": "5"}}
}
