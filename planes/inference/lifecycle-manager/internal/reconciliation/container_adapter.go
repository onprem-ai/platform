// The adapter that connects the replica reconciler's container seam
// (ContainerRuntimeExecutor) to the Docker executor: it prepares the GPU
// device mapping from the daemon's own facts, materializes the
// validated spec, and runs the Docker lifecycle. Health is probed through
// the host-side HealthProbe seam (probes.go), never through this adapter:
// the Docker executor knows nothing about phases or health probes, and
// Inspect leaves health UNSPECIFIED because the host-side probe belongs to
// the reconciler.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/enginesetup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
)

// ContainerExecutorAdapter implements ContainerRuntimeExecutor over the
// Docker executor.
type ContainerExecutorAdapter struct {
	executor               *containers.Executor
	devices                []domain.ComputeDevice
	inferenceNodeID        string
	cachedFileSetDirectory func() string
	hostMemoryBytes        int64
	// readerGroupID is the reader group's id, a decimal string, that every
	// container gets as its one supplementary group; empty gives none.
	readerGroupID      string
	stopTimeoutSeconds float64
	logger             *slog.Logger
	// pinnedReferences is read at every start, so a replica always launches
	// with the image references the model-image reconciler last verified.
	pinnedReferences func() map[string]string
	// ioUringSetting reads the machine's io_uring setting, at every start of a
	// replica whose seccomp filter allows io_uring: an administrator may change it between
	// two starts.
	ioUringSetting func() (hardware.IOUringSetting, error)
	// selinuxIOUring asks the machine's SELinux policy whether a confined
	// container may have an io_uring, at every start of such a replica on an
	// engine that confines its containers: an administrator may load a
	// policy module between two starts.
	selinuxIOUring func() (hardware.SELinuxIOUring, error)
}

// NewContainerExecutorAdapter creates the adapter. A nil pinnedReferences
// function means no pinned references are known (container specs then fail
// materialization with the complete reason, never launching unpinned).
func NewContainerExecutorAdapter(
	executor *containers.Executor,
	devices []domain.ComputeDevice,
	inferenceNodeID string,
	cachedFileSetDirectory func() string,
	hostMemoryBytes int64,
	readerGroupID string,
	pinnedReferences func() map[string]string,
	logger *slog.Logger,
) *ContainerExecutorAdapter {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &ContainerExecutorAdapter{
		executor:               executor,
		devices:                devices,
		inferenceNodeID:        inferenceNodeID,
		cachedFileSetDirectory: cachedFileSetDirectory,
		hostMemoryBytes:        hostMemoryBytes,
		readerGroupID:          readerGroupID,
		stopTimeoutSeconds:     10.0,
		logger:                 logger,
		pinnedReferences:       pinnedReferences,
		ioUringSetting:         func() (hardware.IOUringSetting, error) { return hardware.ReadIOUringSetting("/") },
		selinuxIOUring:         func() (hardware.SELinuxIOUring, error) { return hardware.ReadSELinuxIOUring("/") },
	}
}

// Start creates the network and containers and returns the runtime.
func (a *ContainerExecutorAdapter) Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error) {
	if spec.Containers == nil {
		return nil, fmt.Errorf("inference service replica %q has no containers to start", spec.InferenceServiceReplicaID)
	}
	if err := a.checkIOUring(spec); err != nil {
		return nil, err
	}
	daemonFacts, err := a.executor.DaemonFacts(ctx)
	if err != nil {
		// Docker could not say which GPU runtime it offers: a Docker
		// failure, with Docker's own words as the cause.
		return nil, &containers.ExecutorError{
			Code:    containers.DockerCallFailedCode,
			Message: "Docker could not describe its GPU runtime, so the containers were not created.\nCause: " + redactSensitiveText(err.Error()),
		}
	}
	if err := a.checkSELinuxIOUring(spec, daemonFacts); err != nil {
		return nil, err
	}
	gpuMappings, err := containerGPUMappings(spec, a.devices, daemonFacts)
	if err != nil {
		// The replica's GPUs cannot be handed to Docker: a GPU this node does
		// not have, or no GPU runtime in Docker for them.
		return nil, &containers.ExecutorError{
			Code:    containers.ContainerStartFailedCode,
			Message: "The containers could not be given their GPUs.\nCause: " + redactSensitiveText(err.Error()),
		}
	}

	pinned := map[string]string{}
	if a.pinnedReferences != nil {
		pinned = a.pinnedReferences()
	}
	// The container files are the held plan's own directory, mounted as they are.
	input := materializationInputFromSpec(spec, a.inferenceNodeID, a.cachedFileSetDirectory(), spec.ContainerFilesDirectory, a.hostMemoryBytes, gpuMappings, pinned)
	input.LogDriver = daemonFacts.LogDriver
	input.ReaderGroupID = a.readerGroupID
	startTimeoutSeconds := containers.ContainerStartTimeoutSeconds
	if limit := phaseTimeLimitSecondsFor(enginePhaseTimeLimits(enginePhaseTimeLimitSeconds, specEngine(spec)), phaseContainerStarting); limit != nil {
		startTimeoutSeconds = *limit
	}
	runtime, err := a.executor.Start(ctx, input, startTimeoutSeconds)
	if err != nil {
		return nil, err
	}
	return containerRuntimeFrom(runtime, spec), nil
}

// checkIOUring fails the start of a replica whose seccomp filter allows
// io_uring on a machine whose kernel refuses it to containers, with the setting and what
// the administrator does about it. Without this the engine would start, get
// "Operation not permitted" from the kernel, and leave the operator to find
// the cause in its log. A setting that cannot be read stops nothing: the
// kernel decides then.
func (a *ContainerExecutorAdapter) checkIOUring(spec *ReplicaSpec) error {
	if !shipsSeccompFilter(spec) {
		return nil
	}
	setting, err := a.ioUringSetting()
	if err != nil {
		a.logger.Warn("the machine's io_uring setting could not be read; the replica is started and the kernel decides",
			"inference_service_replica_id", spec.InferenceServiceReplicaID, "error", err.Error())
		return nil
	}
	if !setting.RefusesReplicas() {
		return nil
	}
	return &containers.ExecutorError{Code: containers.ContainerStartFailedCode, Message: setting.Refusal()}
}

// shipsSeccompFilter says whether a container of the replica runs under a
// seccomp filter of its deploy profile: the filters a profile may ship allow
// io_uring and nothing else beside the engine's default.
func shipsSeccompFilter(spec *ReplicaSpec) bool {
	return slices.ContainsFunc(spec.Containers.Containers, func(container ContainerSpec) bool { return container.SeccompFilter != "" })
}

// checkSELinuxIOUring fails the start of a replica whose seccomp filter
// allows io_uring on an engine that confines its containers with SELinux,
// where the machine's policy refuses a confined container its io_uring: with
// the policy rule that is missing and how the administrator loads it.
// Without this the engine would start, get "Permission denied" from the
// kernel, and leave the operator to find the cause in the machine's audit
// log. An engine that does not confine its containers is asked nothing, and
// a policy that cannot be asked stops nothing: the kernel decides then.
func (a *ContainerExecutorAdapter) checkSELinuxIOUring(spec *ReplicaSpec, daemonFacts containers.DaemonFacts) error {
	if !shipsSeccompFilter(spec) || !slices.Contains(daemonFacts.SecurityOptions, hardware.SELinuxLabelsContainers) {
		return nil
	}
	decision, err := a.selinuxIOUring()
	if err != nil {
		a.logger.Warn("the machine's SELinux policy could not be asked about io_uring; the replica is started and the kernel decides",
			"inference_service_replica_id", spec.InferenceServiceReplicaID, "error", err.Error())
		return nil
	}
	if !decision.RefusesReplicas() {
		return nil
	}
	return &containers.ExecutorError{Code: containers.ContainerStartFailedCode, Message: decision.Refusal()}
}

// Stop stops the containers in reverse start order with the given grace
// period before Docker kills them.
func (a *ContainerExecutorAdapter) Stop(ctx context.Context, runtime *ContainerRuntime, timeoutSeconds float64) error {
	return a.executor.Stop(ctx, containersRuntimeFrom(runtime), timeoutSeconds)
}

// Remove tears down the containers and the network.
func (a *ContainerExecutorAdapter) Remove(ctx context.Context, runtime *ContainerRuntime) error {
	return a.executor.Remove(ctx, containersRuntimeFrom(runtime))
}

// Inspect returns every container's status, each carrying its own process
// id and the full host process tree walked from it — the join keys the
// per-replica GPU attribution reads.
func (a *ContainerExecutorAdapter) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	statuses, err := a.executor.Inspect(ctx, containersRuntimeFrom(runtime))
	if err != nil {
		return nil, err
	}
	result := make([]ContainerStatusObservation, 0, len(statuses))
	for _, status := range statuses {
		ports := make([]PortAllocationBoundary, 0, len(status.PortAllocations))
		for _, allocation := range status.PortAllocations {
			ports = append(ports, PortAllocationBoundary{
				ContainerPort: allocation.ContainerPort,
				HostPort:      allocation.HostPort,
				HostAddress:   allocation.HostAddress,
				Protocol:      allocation.Protocol,
			})
		}
		result = append(result, ContainerStatusObservation{
			Name:            status.Name,
			State:           status.State,
			Health:          "CONTAINER_HEALTH_UNSPECIFIED",
			ExitCode:        int32(status.ExitCode),      //nolint:gosec // a container exit code is 0-255 in practice; well inside int32
			RestartCount:    uint32(status.RestartCount), //nolint:gosec // a container restart count is small and non-negative
			Pid:             status.Pid,
			HostProcessTree: status.HostProcessTree,
			StartedAt:       status.StartedAt,
			PortAllocations: ports,
			StatusMessage:   status.StatusMessage,

			RuntimeContainerName: status.RuntimeContainerName,
			RuntimeContainerID:   status.RuntimeContainerID,
			RuntimeImageID:       status.RuntimeImageID,
			FinishedAt:           status.FinishedAt,
			OOMKilled:            status.OOMKilled,
			StateError:           status.StateError,
		})
	}
	return result, nil
}

// MissingImages returns the pinned references the daemon does not hold. An
// image the revision names by its tag only is checked by the digest this
// node resolved it to (the model images loop's record), the reference the
// container starts with; one not resolved yet is not ready, so the replica
// never reaches this check for it.
func (a *ContainerExecutorAdapter) MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error) {
	if a.pinnedReferences != nil {
		resolved := a.pinnedReferences()
		effective := make(map[string]string, len(pinnedReferences))
		for modelImageID, reference := range pinnedReferences {
			if !strings.Contains(reference, "@") {
				if pinned, ok := resolved[modelImageID]; ok {
					reference = pinned
				}
			}
			effective[modelImageID] = reference
		}
		pinnedReferences = effective
	}
	return a.executor.MissingImages(ctx, pinnedReferences)
}

// PullMissingImage is the IMAGE_PULLING fallback: pull one pinned reference
// the daemon has lost, using the same progress folding the model image loop
// uses so an operator sees the same layer progress here as there, and
// confirming the daemon holds the image afterwards.
func (a *ContainerExecutorAdapter) PullMissingImage(ctx context.Context, pinnedReference string, reportStatus func(string)) error {
	tracker := modelimages.NewProgressTracker()
	lastReportedMessage := ""
	report := func() {
		progress := tracker.Progress()
		stageMessage, err := modelimages.PullStageStatusMessage(
			progress.Stage, progress.TotalLayers, progress.CompletedLayers, progress.ExtractingLayers)
		if err != nil {
			// The tracker only produces stages the message table knows.
			a.logger.Warn("could not render the image pull progress message",
				"image_reference", pinnedReference, "error", err.Error())
			return
		}
		message := fmt.Sprintf("Image missing from Docker, pulling %s, %s", pinnedReference, stageMessage)
		// Docker streams one event per layer per progress tick; the message
		// changes far less often than that, so only report when it does.
		if message != lastReportedMessage {
			reportStatus(message)
			lastReportedMessage = message
		}
	}
	err := a.executor.PullImageEvents(ctx, pinnedReference, func(event containers.ImagePullEvent) error {
		tracker.Observe(event.Status, event.LayerID, event.Current, event.Total)
		report()
		return nil
	})
	if err != nil {
		// The model image loop's reading of a failed pull: the same words
		// for the same failure, wherever the pull ran.
		message := modelimages.PullFailureMessage(pinnedReference, err, enginesetup.TrustStoreDockerHasNotRead("/"))
		return a.pullFailure(ctx, pinnedReference, tracker.Progress(), message, err)
	}
	held, err := a.executor.ImageHeld(ctx, pinnedReference)
	if err != nil {
		return a.pullFailure(ctx, pinnedReference, tracker.Progress(), fmt.Sprintf(
			"Image pull failed: %s.\nCause: Docker could not inspect the image after the pull: %s",
			pinnedReference, containers.DockerErrorText(err)), err)
	}
	if !held {
		message := fmt.Sprintf("Image pull failed: %s.\nCause: Docker holds no such image although its pull "+
			"stream completed without an error", pinnedReference)
		return a.pullFailure(ctx, pinnedReference, tracker.Progress(), message, errors.New(message))
	}
	return nil
}

// pullFailure is the IMAGE_PULLING fallback's failed pull: the operator
// message, and the pull's evidence in the context (the image, how far the
// pull got, the Docker daemon's proxy, the free space on Docker's data root,
// how the pull signed in to the registry) with the complete error text, so
// the error report the replica's failure writes answers support.
func (a *ContainerExecutorAdapter) pullFailure(
	ctx context.Context, pinnedReference string, progress modelimages.PullProgress, message string, err error,
) *containers.ExecutorError {
	failureContext := modelimages.PullFailureEvidence(ctx, a.executor, pinnedReference, progress)
	failureContext["error_text"] = redactSensitiveText(err.Error())
	return &containers.ExecutorError{
		Code:    containers.ImagePullFailedCode,
		Message: redactSensitiveText(message),
		Context: failureContext,
	}
}

// InspectPortAllocations returns the published ports per container name.
func (a *ContainerExecutorAdapter) InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	allocations, err := a.executor.InspectPortAllocations(ctx, containersRuntimeFrom(runtime))
	if err != nil {
		return nil, err
	}
	result := make(map[string][]PortAllocationBoundary, len(allocations))
	for containerName, containerAllocations := range allocations {
		converted := make([]PortAllocationBoundary, 0, len(containerAllocations))
		for _, allocation := range containerAllocations {
			converted = append(converted, PortAllocationBoundary{
				ContainerPort: allocation.ContainerPort,
				HostPort:      allocation.HostPort,
				HostAddress:   allocation.HostAddress,
				Protocol:      allocation.Protocol,
			})
		}
		result[containerName] = converted
	}
	return result, nil
}

// ReadContainerLogs returns one container's windowed log lines, each
// tagged with the stream it arrived on.
func (a *ContainerExecutorAdapter) ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error) {
	return a.executor.ReadContainerLogs(ctx, containerID, sinceUnixNanoseconds)
}

// ReadContainerLogTail returns one container's newest windowed log lines,
// each tagged with the stream it arrived on.
func (a *ContainerExecutorAdapter) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	return a.executor.ReadContainerLogTail(ctx, containerID, lineCount)
}

// ContainerEvents returns Docker's own events for one container.
func (a *ContainerExecutorAdapter) ContainerEvents(ctx context.Context, containerID string, since, until time.Time) ([]containers.RuntimeEvent, error) {
	return a.executor.ContainerEvents(ctx, containerID, since, until)
}

// ListOwnedContainers returns every container carrying this node's label.
func (a *ContainerExecutorAdapter) ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error) {
	return a.executor.ListOwnedContainers(ctx, a.inferenceNodeID)
}

// ListOwnedNetworks returns every network carrying this node's label.
func (a *ContainerExecutorAdapter) ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error) {
	return a.executor.ListOwnedNetworks(ctx, a.inferenceNodeID)
}

// containerGPUMappings builds each container's GPU device mapping from
// exactly the GPUs its deployment plan names, keyed by container name; a
// container whose plan names none is absent and gets no GPU. The node's own
// inventory only resolves the named UUIDs to devices, it never adds one: the
// plan is the only source of the GPUs a container receives
// (docs/architecture/deployment-plan-execution.md). Building the device
// request from the whole inventory once gave every replica every GPU, and two
// replicas on one node started on the same GPU.
func containerGPUMappings(
	spec *ReplicaSpec,
	nodeDevices []domain.ComputeDevice,
	daemonFacts containers.DaemonFacts,
) (map[string]containers.GPUDeviceMapping, error) {
	mappings := map[string]containers.GPUDeviceMapping{}
	if spec.Containers == nil {
		return mappings, nil
	}
	for _, container := range spec.Containers.Containers {
		if container.Resources == nil || len(container.Resources.GPUUUIDs) == 0 {
			continue
		}
		devices, err := containers.GPUDevicesByUUID(nodeDevices, container.Resources.GPUUUIDs)
		if err != nil {
			return nil, fmt.Errorf("could not prepare the GPU device request of container %q: %w", container.Name, err)
		}
		mapping, err := containers.GPUDeviceMappingFor(devices, daemonFacts)
		if err != nil {
			return nil, fmt.Errorf("could not prepare the GPU device request of container %q: %w", container.Name, err)
		}
		mappings[container.Name] = mapping
	}
	return mappings, nil
}

// materializationInputFromSpec converts a validated replica spec into the
// Docker executor's materialization input.
func materializationInputFromSpec(
	spec *ReplicaSpec,
	inferenceNodeID string,
	cachedFileSetDirectory string,
	containerFilesDirectory string,
	hostMemoryBytes int64,
	gpuMappings map[string]containers.GPUDeviceMapping,
	pinnedImageReferences map[string]string,
) containers.MaterializationInput {
	input := containers.MaterializationInput{
		InferenceServiceReplicaID: spec.InferenceServiceReplicaID,
		InferenceServiceID:        spec.InferenceServiceID,
		InferenceNodeID:           inferenceNodeID,
		SpecFingerprint:           spec.SpecFingerprint,
		CachedFileSetDirectory:    cachedFileSetDirectory,
		ContainerFilesDirectory:   containerFilesDirectory,
		EnvFilesDirectory:         spec.EnvFilesDirectory,
		HostMemoryBytes:           hostMemoryBytes,
		PinnedImageReferences:     pinnedImageReferences,
	}
	if spec.Containers == nil {
		return input
	}
	for _, container := range spec.Containers.Containers {
		plan := containers.ContainerPlanInput{
			ContainerName:          container.Name,
			ModelImageID:           container.ModelImageID,
			Entrypoint:             container.Entrypoint,
			Command:                container.Command,
			Environment:            container.Environment,
			GPUs:                   gpuMappings[container.Name],
			SharedMemoryBytes:      container.SharedMemoryBytes,
			LockedMemoryLimitBytes: container.LockedMemoryLimitBytes,
			SeccompFilter:          container.SeccompFilter,
		}
		for _, mount := range container.ModelWeightMounts {
			plan.ModelWeightMounts = append(plan.ModelWeightMounts, containers.ModelWeightMountInput{
				ModelWeightDirectory: mount.ModelWeightDirectory,
				ContainerPath:        mount.ContainerPath,
				ReadOnly:             mount.ReadOnly,
			})
		}
		for _, mount := range container.ContainerFilesMounts {
			plan.ContainerFilesMounts = append(plan.ContainerFilesMounts, containers.ContainerFilesMountInput{
				ContainerPath: mount.ContainerPath,
			})
		}
		for _, mount := range container.EnvFileMounts {
			plan.EnvFileMounts = append(plan.EnvFileMounts, containers.EnvFileMountInput{
				EnvFileNameAsRendered: mount.EnvFileNameAsRendered,
				ContainerPath:         mount.ContainerPath,
			})
		}
		for _, port := range container.Ports {
			plan.Ports = append(plan.Ports, containers.ContainerPortInput{
				ContainerPort: port.containerPort,
				Protocol:      port.Protocol,
			})
		}
		if container.Resources != nil {
			plan.Resources = &containers.ContainerResourcesInput{
				CPULimitMillicores:       container.Resources.CPULimitMillicores,
				MemoryLimitBytes:         container.Resources.MemoryLimitBytes,
				CPUReservationMillicores: container.Resources.CPUReservationMillicores,
				MemoryReservationBytes:   container.Resources.MemoryReservationBytes,
			}
		}
		input.Containers = append(input.Containers, plan)
	}
	return input
}

// containerRuntimeFrom converts the executor's runtime to the reconciler's
// boundary, carrying the spec's port exposure back onto each allocation.
func containerRuntimeFrom(runtime *containers.ReplicaRuntime, spec *ReplicaSpec) *ContainerRuntime {
	exposureByPort := map[uint32]string{}
	protocolByPort := map[uint32]string{}
	if spec.Containers != nil {
		for _, container := range spec.Containers.Containers {
			for _, port := range container.Ports {
				exposureByPort[port.containerPort] = port.Exposure
				protocolByPort[port.containerPort] = port.Protocol
			}
		}
	}
	result := &ContainerRuntime{NetworkID: runtime.NetworkID}
	for _, record := range runtime.Containers {
		result.Containers = append(result.Containers, containerRecordBoundary{
			ContainerName: record.ContainerName,
			ContainerID:   record.ContainerID,
			StartOrder:    record.StartOrder,
		})
	}
	for _, allocation := range runtime.PortAllocations {
		protocol := protocolByPort[uint32(allocation.ContainerPort)] //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
		if protocol == "" {
			protocol = "TRANSPORT_PROTOCOL_TCP"
		}
		result.PortAllocations = append(result.PortAllocations, PortAllocationBoundary{
			ContainerPort: allocation.ContainerPort,
			HostPort:      allocation.HostPort,
			HostAddress:   allocation.HostAddress,
			Protocol:      protocol,
			Exposure:      exposureByPort[uint32(allocation.ContainerPort)], //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
		})
	}
	return result
}

// containersRuntimeFrom converts the reconciler's boundary back to the
// executor's runtime (the lifecycle operations need the identifiers only).
func containersRuntimeFrom(runtime *ContainerRuntime) *containers.ReplicaRuntime {
	result := &containers.ReplicaRuntime{NetworkID: runtime.NetworkID}
	for _, record := range runtime.Containers {
		result.Containers = append(result.Containers, containers.ContainerRecord{
			ContainerName: record.ContainerName,
			ContainerID:   record.ContainerID,
			StartOrder:    record.StartOrder,
		})
	}
	return result
}
