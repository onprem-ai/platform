// The direct-process workload executor: the adapter that lets one replica's
// engine process run on the same workload seam the Docker executor serves
// (ContainerRuntimeExecutor), so the one transition engine drives container
// replicas and direct-process replicas through one interface. There are not
// two reconciliation designs — only one, with two ways of starting a
// workload. One adapter owns one engine process for one replica (one
// engines.Executor owns one process), so unlike the Docker adapter it is
// built per replica, with the port the transition allocated for the engine.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/discovery"
)

// directProcessExecutorAdapter implements the workload runtime executor seam
// over one replica's engine executor: Start launches the supervised engine
// process (occupying CONTAINER_STARTING, the contract's fixed name for "the
// workload is starting") and returns a runtime carrying the assigned port;
// Inspect maps the process's alive/exited state onto the contract's
// container-state names; Stop and Remove terminate the process, which owns
// no network, images, or rows beyond its own handle.
type directProcessExecutorAdapter struct {
	executor engineExecutor
	// replicaID names the replica in every failure reason.
	replicaID string
	// engineName is the contract engine name the spec carried; empty when
	// the adapter was built from a persisted row alone (restart adoption).
	engineName       string
	port             uint32
	modelWeightsRoot func() string
	logger           *slog.Logger
}

// newDirectProcessExecutorAdapter creates the adapter for one replica. The
// port is the loopback port the transition allocated (or the one recovered
// from the persisted row at adoption); modelWeightsRoot is where the spec's
// model weight directories resolve.
func newDirectProcessExecutorAdapter(
	executor engineExecutor,
	replicaID string,
	engineName string,
	port uint32,
	modelWeightsRoot func() string,
	logger *slog.Logger,
) *directProcessExecutorAdapter {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &directProcessExecutorAdapter{
		executor:         executor,
		replicaID:        replicaID,
		engineName:       engineName,
		port:             port,
		modelWeightsRoot: modelWeightsRoot,
		logger:           logger,
	}
}

// EnginePID returns the engine's process id, 0 while it is not running. It
// is what persistence records for restart adoption.
func (a *directProcessExecutorAdapter) EnginePID() int {
	return a.executor.PID()
}

// EngineStartTicks returns the engine process's start identity, 0 when
// unknown: persisted beside the pid.
func (a *directProcessExecutorAdapter) EngineStartTicks() int64 {
	return a.executor.StartTicks()
}

// stderr returns the engine's own last stderr, the actionable reason a dead
// process died (empty while nothing has been collected).
func (a *directProcessExecutorAdapter) stderr() string {
	return a.executor.Stderr()
}

// Start launches the engine process: the spec's args, the assigned port, the
// first model weight directory resolved under the root, the spec's
// environment, and the GPU visibility — the same launch the direct-process
// path always performed, now occupying CONTAINER_STARTING. The returned
// runtime carries the one port allocation (the health check's declared port
// as the container port, the assigned port as the host port on the node's
// loopback), which is what persistence records and what a restart recovers
// the port from.
func (a *directProcessExecutorAdapter) Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error) {
	if spec.DirectProcess == nil {
		return nil, &replicaReconciliationError{
			Code: reconcilerErrorCode,
			Message: fmt.Sprintf(
				"Inference service replica %q was started through the direct-process workload executor but its spec carries no direct_process execution",
				spec.InferenceServiceReplicaID),
			Context: map[string]string{"inference_service_replica_id": spec.InferenceServiceReplicaID},
		}
	}
	modelWeightPath := ""
	if len(spec.ModelWeightDirectories) > 0 {
		modelWeightPath = a.modelWeightsRoot() + "/" + spec.ModelWeightDirectories[0]
	}
	if err := a.executor.Launch(
		ctx,
		spec.DirectProcess.Args,
		a.port,
		modelWeightPath,
		spec.DirectProcess.Environment,
		spec.GPU.GPUUUIDs,
	); err != nil {
		failureContext := map[string]string{
			"inference_service_replica_id": spec.InferenceServiceReplicaID,
			"engine":                       spec.DirectProcess.Engine,
			"port":                         fmt.Sprintf("%d", a.port),
		}
		// The discovery's evidence rides a failed launch into the failure's
		// context: what the node probed to find the engine and what came
		// back is what an operator reads beside the refusal, never dropped
		// at the launch boundary.
		var refused *discovery.RefusedError
		if errors.As(err, &refused) {
			maps.Copy(failureContext, refused.ContextEntries())
		}
		return nil, &replicaReconciliationError{
			Code: engineLaunchFailedCode,
			Message: redactSensitiveText(fmt.Sprintf(
				"Could not launch the %s engine for replica %q: %s",
				spec.DirectProcess.Engine, spec.InferenceServiceReplicaID, err.Error())),
			Context: failureContext,
		}
	}
	a.logger.Info("launched the engine process",
		"replica_id", a.replicaID, "engine", spec.DirectProcess.Engine,
		"port", a.port, "pid", a.executor.PID())
	containerPort := uint32(0)
	if spec.DirectProcess.healthCheck != nil {
		containerPort = spec.DirectProcess.healthCheck.Port
	}
	return &ContainerRuntime{
		PortAllocations: []PortAllocationBoundary{{
			ContainerPort: int(containerPort),
			HostPort:      int(a.port),
			HostAddress:   "127.0.0.1",
			Protocol:      "TRANSPORT_PROTOCOL_TCP",
			Exposure:      "INGRESS_EXPOSURE_GATEWAY",
		}},
	}, nil
}

// Stop terminates the engine process. The timeout parameter is the seam's
// Docker-shaped stop grace period; the engine executor applies its own
// bounded SIGTERM→SIGKILL escalation over the process group, which is the
// process counterpart of the same rule and the bound this stop actually
// obeys.
func (a *directProcessExecutorAdapter) Stop(ctx context.Context, runtime *ContainerRuntime, timeoutSeconds float64) error {
	if err := a.executor.Stop(ctx, timeoutSeconds); err != nil {
		// A cancellation is a rollback, not a stop failure: it passes
		// through unwrapped so the removal's cancelled-context guard
		// classifies it (the row and handle stay for the retry) instead
		// of terminally failing a replica whose stop was merely
		// withdrawn — the same rule the transition's own interruption
		// classification applies.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return &replicaReconciliationError{
			Code: engineStopFailedCode,
			Message: redactSensitiveText(fmt.Sprintf(
				"Could not stop the engine process of inference service replica %q: %s",
				a.replicaID, err.Error())),
			Context: map[string]string{"inference_service_replica_id": a.replicaID},
		}
	}
	return nil
}

// Remove tears down what Stop left. A process owns no network, volumes, or
// image layers beyond its own handle: after Stop the process is gone and
// Remove is a no-op; if a process is somehow still alive it is terminated,
// never leaked.
func (a *directProcessExecutorAdapter) Remove(ctx context.Context, runtime *ContainerRuntime) error {
	if !a.executor.Running() {
		return nil
	}
	if err := a.executor.Stop(ctx, 0); err != nil {
		return &replicaReconciliationError{
			Code: engineStopFailedCode,
			Message: redactSensitiveText(fmt.Sprintf(
				"Could not remove the still-running engine process of inference service replica %q: %s",
				a.replicaID, err.Error())),
			Context: map[string]string{"inference_service_replica_id": a.replicaID},
		}
	}
	return nil
}

// Inspect maps the engine process's state onto the contract's container-state
// names: RUNNING while the process is alive, EXITED with its exit code once
// it has ended. The engine process is this workload's one process; the
// observation names it with the engine the spec named, or "engine" when the
// adapter was built from a persisted row alone, and carries its process id —
// the join key the per-replica GPU attribution reads.
func (a *directProcessExecutorAdapter) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	name := a.engineName
	if name == "" {
		name = "engine"
	}
	state := containerStateExited
	exitCode := int32(-1)
	statusMessage := "the engine process is not running"
	pid := 0
	if a.executor.Running() {
		state = ContainerStateRunning
		exitCode = 0
		statusMessage = "the engine process is running"
		pid = a.executor.PID()
	} else if code := a.executor.ExitCode(); code != nil {
		exitCode = int32(*code) //nolint:gosec // an engine process exit code is small; well inside int32
	}
	return []ContainerStatusObservation{{
		Name:          name,
		State:         state,
		Health:        containerHealthUnspecified,
		ExitCode:      exitCode,
		Pid:           pid,
		StatusMessage: statusMessage,
	}}, nil
}

// MissingImages returns nothing: a direct-process workload has no images, so
// no image is ever missing — this is why the path never enters IMAGE_PULLING
// and its launch step occupies CONTAINER_STARTING instead.
func (a *directProcessExecutorAdapter) MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error) {
	return nil, nil
}

// PullMissingImage is unreachable (MissingImages is always empty) and refuses
// with the complete reason rather than pretending a process workload pulls
// images.
func (a *directProcessExecutorAdapter) PullMissingImage(ctx context.Context, pinnedReference string, reportStatus func(string)) error {
	return &replicaReconciliationError{
		Code: reconcilerErrorCode,
		Message: fmt.Sprintf(
			"Inference service replica %q was asked to pull image %q, but a direct-process workload has no images; its engine process is launched from the node's own model-weight directories",
			a.replicaID, pinnedReference),
		Context: map[string]string{
			"inference_service_replica_id": a.replicaID,
			"image_reference":              pinnedReference,
		},
	}
}

// InspectPortAllocations returns the runtime's port allocation under the
// engine process's name: the one port the engine listens on.
func (a *directProcessExecutorAdapter) InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	name := a.engineName
	if name == "" {
		name = "engine"
	}
	if runtime == nil || len(runtime.PortAllocations) == 0 {
		return map[string][]PortAllocationBoundary{}, nil
	}
	return map[string][]PortAllocationBoundary{name: runtime.PortAllocations}, nil
}

// ReadContainerLogs refuses with the complete reason: a direct-process
// engine has no container logs, and this path matches no log-phase markers.
// The engine's own stderr is carried by the engine executor.
func (a *directProcessExecutorAdapter) ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error) {
	return nil, &replicaReconciliationError{
		Code: reconcilerErrorCode,
		Message: fmt.Sprintf(
			"Inference service replica %q was asked for the logs of container %q, but a direct-process workload has no containers; the engine's stderr is carried by its executor",
			a.replicaID, containerID),
		Context: map[string]string{
			"inference_service_replica_id": a.replicaID,
			"container_id":                 containerID,
		},
	}
}

// ReadContainerLogTail refuses like ReadContainerLogs: a direct-process
// workload has no containers.
func (a *directProcessExecutorAdapter) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	return a.ReadContainerLogs(ctx, containerID, 0)
}

// ContainerEvents returns nothing: a direct-process workload has no
// containers.
func (a *directProcessExecutorAdapter) ContainerEvents(ctx context.Context, containerID string, since, until time.Time) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

// ListOwnedContainers returns nothing: a direct-process workload owns no
// containers.
func (a *directProcessExecutorAdapter) ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error) {
	return nil, nil
}

// ListOwnedNetworks returns nothing: a direct-process workload owns no
// networks.
func (a *directProcessExecutorAdapter) ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error) {
	return nil, nil
}
