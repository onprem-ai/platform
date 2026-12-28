// The status reporter: the observation half of the replica loop, walking
// the one tracked map for both execution paths. This is the only progress
// path the three
// reconciliation loops share, so it never raises for one replica — a Docker
// call the executor refused, a health check on a port Docker published
// nowhere — it fails that replica with the complete reason and reports the
// rest. It is also where a READY replica stops being READY: the evidence is
// level-triggered, the same way every transition is, and deciding the
// demotion here (not in a transition) is what makes runtime drift after
// APPLIED visible at all. A container replica is demoted when Docker
// reports a container exited or dead, or when its host-side probe keeps
// failing; a direct-process replica when its engine process exited (the
// exit code rides the reason) or its probe keeps failing on the assigned
// port — the same two demotions, the evidence each workload can actually
// offer.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// healthCheckTimeoutCode and the container-exit code, at the observation
// boundary (the probes package owns the probe-time spellings).
const (
	observationHealthCheckTimeoutCode = "inference-service-replica-health-check-timeout"
	containerExitedCode               = "inference-service-replica-container-exited"
	// hostOutOfMemoryCode is an engine killed for lack of host memory,
	// stoppedFromOutsideCode one that something else outside it ended.
	stoppedFromOutsideCode     = "inference-service-replica-stopped-from-outside"
	hostOutOfMemoryCode        = "inference-service-replica-host-out-of-memory"
	livenessCouplingFailedCode = "inference-service-replica-liveness-coupling-failed"
)

// directProcessProbeKey is the one probe target a direct-process replica
// has, keyed in the tracked replica's consecutive-failure map the same way
// a container's name keys its streak.
const directProcessProbeKey = "engine"

// ObserveDetailed is what the composition root's workload observer
// consumes: every tracked replica's status, the revision's resource
// results (one per replica, plus one FAILED result per replica this
// revision refused before it was ever tracked), and the revision they
// belong to.
func (r *ReplicaReconciler) ObserveDetailed() ReplicaObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.observeDetailedLocked(context.Background())
}

// observeDetailedLocked assembles the observation over the one tracked map;
// the caller holds the reconciler mutex (the same scope Observe uses). The
// GPU attribution join runs once per observation: the whole-GPU sample and
// the per-PID table are read a single time, every replica's process ids are
// joined against the table, and each replica's allocations are assembled
// afterwards with the per-card residual — the whole-GPU used minus the sum
// attributed to this node's replicas, the memory other processes hold.
func (r *ReplicaReconciler) observeDetailedLocked(ctx context.Context) ReplicaObservation {
	revision := r.revision
	result := ReplicaObservation{DesiredStateRevision: revision}

	ids := make([]string, 0, len(r.trackedReplicas))
	for replicaID := range r.trackedReplicas {
		ids = append(ids, replicaID)
	}
	sort.Strings(ids)

	gpuMemory := r.sampledGPUMemoryLocked(ctx)
	gpuProcesses := r.sampledGPUProcessesLocked(ctx)

	// observedReplica is one replica's first pass: where its status landed
	// in the observation. The index, not a pointer: later appends may move
	// the slice's backing array, and the second pass writes through the
	// index.
	type observedReplica struct {
		statusIndex int
		tracked     *trackedReplica
	}
	observed := make([]observedReplica, 0, len(ids))
	// The process ids each replica's attribution joins on, from this
	// observation's own inspect.
	processIDsByReplica := make(map[string]map[int]bool, len(ids))

	var demotions []*replicaDemotion
	for _, replicaID := range ids {
		tracked := r.trackedReplicas[replicaID]
		var status StatusObservation
		var demotion *replicaDemotion
		var processIDs map[int]bool
		if isDirectProcessReplica(tracked) {
			status, demotion = r.observeTrackedDirectProcess(ctx, tracked)
			processIDs = r.directProcessIDsOf(tracked)
		} else {
			status, demotion, processIDs = r.observeTrackedContainer(ctx, tracked)
		}
		// The deployment's console log stream id, whichever path the workload
		// runs on: empty for a direct-process replica by the field's own
		// definition, carried for a container replica from CONTAINER_STARTING
		// on.
		status.ConsoleLogStreamID = consoleLogStreamIDOf(tracked)
		// The join keys are kept on the replica too: the telemetry sample
		// joins on them between observations instead of inspecting the
		// containers again.
		tracked.gpuAttributionProcessIDs = processIDs
		processIDsByReplica[replicaID] = processIDs
		result.Replicas = append(result.Replicas, status)
		result.ResourceResults = append(result.ResourceResults, resourceResultOf(status))
		if demotion != nil {
			r.queueDemotion(&demotions, tracked, demotion)
		}
		observed = append(observed, observedReplica{statusIndex: len(result.Replicas) - 1, tracked: tracked})
	}

	// The second pass assembles the GPU allocations from one join over
	// every replica: each replica's share beside the card's residual, which
	// needs every replica's share first.
	join := joinGPUAttribution(r.trackedReplicas, processIDsByReplica, gpuMemory, gpuProcesses)
	for index := range observed {
		result.Replicas[observed[index].statusIndex].GPUAllocations = join.allocationsOf(observed[index].tracked)
	}
	// The metrics exposition and the telemetry sample read these while the
	// next observation holds the mutex (readTelemetry).
	r.publishTelemetryReadsLocked(join)

	// The desired replicas the node's maintenance keeps off the node: each
	// is STOPPED with the maintenance as its status, and stays desired.
	heldIDs := make([]string, 0, len(r.heldReplicaIDs))
	for replicaID := range r.heldReplicaIDs {
		if _, tracked := r.trackedReplicas[replicaID]; tracked {
			continue
		}
		heldIDs = append(heldIDs, replicaID)
	}
	sort.Strings(heldIDs)
	for _, replicaID := range heldIDs {
		status := StatusObservation{
			InferenceServiceReplicaID: replicaID,
			InferenceServiceID:        r.inferenceServiceIDOfDesiredLocked(replicaID),
			Phase:                     phaseStopped,
			StatusMessage:             maintenanceStatusMessage,
		}
		result.Replicas = append(result.Replicas, status)
		result.ResourceResults = append(result.ResourceResults, resourceResultObservation{
			ResourceID:   replicaID,
			ResourceKind: replicaResourceKind,
			Phase:        "RESOURCE_PHASE_PENDING",
		})
	}

	// One FAILED result per replica this revision refused before it was
	// ever tracked; a replica that became tracked anyway is not reported
	// twice.
	refusedIDs := make([]string, 0, len(r.specErrors))
	for replicaID := range r.specErrors {
		if _, tracked := r.trackedReplicas[replicaID]; tracked {
			continue
		}
		refusedIDs = append(refusedIDs, replicaID)
	}
	sort.Strings(refusedIDs)
	for _, replicaID := range refusedIDs {
		err := r.specErrors[replicaID]
		result.ResourceResults = append(result.ResourceResults, resourceResultObservation{
			ResourceID:   replicaID,
			ResourceKind: replicaResourceKind,
			Phase:        "RESOURCE_PHASE_FAILED",
			Error:        err,
		})
	}

	// The demotions run outside the lock: failing a replica writes the
	// store, writes an error report, and records an event, none of which
	// may run under the observer's lock. The statuses above already carry
	// the demoted phase, so the caller sees the failure immediately — and
	// the application is awaitable: WaitForDemotions receives from the
	// drained channel this goroutine closes, so a caller that needs the
	// row landed joins instead of polling the observation for it.
	if len(demotions) > 0 {
		// The caller holds the reconciler mutex (observeDetailedLocked's
		// contract): arming needs no further lock, and taking one here
		// would deadlock against it.
		for range demotions {
			r.armDemotion()
		}
		go func() {
			for _, demotion := range demotions {
				r.failAfterReady(demotion)
				// The queueing flag clears once the application lands, so
				// a later, distinct demotion still queues.
				r.mu.Lock()
				demotion.tracked.demotionQueued = false
				r.mu.Unlock()
				r.completeDemotion()
			}
		}()
	}
	return result
}

// directProcessIDsOf is a direct-process replica's join keys: its engine's
// own host process tree — the engine process plus every descendant it
// spawned (an ollama runner, a worker subprocess), the same unit the
// engine's stop signals as one process group — mirroring the container
// path's tree, because a direct-process engine's device-memory holder can
// equally be a child rather than the engine process itself. nil while no
// engine is running.
func (r *ReplicaReconciler) directProcessIDsOf(tracked *trackedReplica) map[int]bool {
	if tracked.directProcess == nil || tracked.directProcess.EnginePID() <= 0 {
		return nil
	}
	processIDs := map[int]bool{}
	for _, processID := range containers.HostProcessTree(tracked.directProcess.EnginePID(), r.logger) {
		if processID > 0 {
			processIDs[processID] = true
		}
	}
	return processIDs
}

// attributedGPUAllocations builds one replica's GPU allocation lines: the
// spec's allocation, the used bytes and utilization attributed to the
// replica's own processes, and the per-GPU residual the whole-GPU sample
// carries beyond everything attributed to this node's replicas. The
// residual is reported only for a GPU the per-PID table sampled — a GPU it
// said nothing about reports 0, the field's unknown convention, rather
// than attributing this node's own replicas to other processes.
func attributedGPUAllocations(
	tracked *trackedReplica,
	attributions map[string]attributedGPUMemory,
	gpuMemory map[string]int64,
	gpuProcesses map[string][]GPUProcessUsage,
	attributedTotalsByGPU map[string]uint64,
) []gpuAllocationObservation {
	allocations := make([]gpuAllocationObservation, 0, len(tracked.spec.GPU.GPUUUIDs))
	for _, gpuUUID := range tracked.spec.GPU.GPUUUIDs {
		attributed := attributions[gpuUUID]
		allocation := gpuAllocationObservation{
			GPUUUID:                           gpuUUID,
			VRAMUsedBytes:                     attributed.UsedBytes,
			SMUtilizationPercent:              attributed.SMUtilizationPercent,
			MemoryBandwidthUtilizationPercent: attributed.MemoryBandwidthUtilizationPercent,
			EncoderUtilizationPercent:         attributed.EncoderUtilizationPercent,
			DecoderUtilizationPercent:         attributed.DecoderUtilizationPercent,
		}
		if _, sampled := gpuProcesses[gpuUUID]; sampled {
			allocation.VRAMUsedByOtherProcessesBytes =
				residualOtherProcessesBytes(measuredBytes(gpuMemory, gpuUUID), attributedTotalsByGPU[gpuUUID])
		}
		allocations = append(allocations, allocation)
	}
	return allocations
}

// isDirectProcessReplica reports whether the tracked replica's workload is
// an engine process: the spec says so, or the workload handle exists (a
// replica adopted from its row alone carries the handle before the diff
// refreshes the real spec).
func isDirectProcessReplica(tracked *trackedReplica) bool {
	return tracked.directProcess != nil || tracked.spec.DirectProcess != nil
}

// observeTrackedDirectProcess is the direct-process path's observation: the
// phase comes from the transition (or the READY demotions below) — Observe
// never second-guesses a running transition — enriched with the engine's
// assigned port, which is what the inference API tunnel routes to. The GPU
// allocations are assembled after every replica's process ids are known,
// joined from the engine's own host process tree. A READY replica whose
// engine process is no longer running, or whose health probe keeps failing
// on the assigned port, is demoted here.
func (r *ReplicaReconciler) observeTrackedDirectProcess(ctx context.Context, tracked *trackedReplica) (StatusObservation, *replicaDemotion) {
	status := StatusObservation{
		InferenceServiceReplicaID: tracked.spec.InferenceServiceReplicaID,
		InferenceServiceID:        tracked.spec.InferenceServiceID,
		RoutingModelID:            tracked.spec.RoutingModelID,
		GatewayPathPrefixes:       tracked.spec.GatewayPathPrefixes,
		APIFamilyUpstreams:        tracked.spec.APIFamilyUpstreams,
		Phase:                     tracked.phase,
		PreviousRuntimeServing:    tracked.previousRuntimeServing,
		StatusMessage:             tracked.statusMessage,
		Error:                     tracked.err,
		Port:                      tracked.port,
	}
	status.ProgressPercent = progressPercentFor(status.Phase)
	if status.StatusMessage == "" {
		status.StatusMessage = statusMessageFor(status.Phase, "", status.Error)
	}
	// The port allocations the runtime reported at launch — the engine's
	// loopback gateway port — in the same shape the container path reports
	// them, so the inference API tunnel reads one shape whichever way the
	// replica runs.
	if tracked.runtime != nil {
		for _, allocation := range tracked.runtime.PortAllocations {
			status.PortAllocations = append(status.PortAllocations, portAllocationObservation{
				ContainerPort: uint32(allocation.ContainerPort), //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
				HostPort:      uint32(allocation.HostPort),      //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
				HostAddress:   allocation.HostAddress,
				Protocol:      allocation.Protocol,
				Exposure:      allocation.Exposure,
			})
		}
	}
	// The replaced engine of a self-replacement is routed only while it
	// runs: an engine that exited during the replacement's preparation
	// answers nothing, and its route goes at once.
	if status.PreviousRuntimeServing && (tracked.directProcess == nil || !tracked.directProcess.executor.Running()) {
		status.PreviousRuntimeServing = false
	}
	var demotion *replicaDemotion
	if tracked.phase == PhaseReady && transitionFinished(tracked) {
		demotion = r.failWhenEngineNotServing(ctx, tracked)
	}
	if demotion != nil {
		status.Phase = phaseFailed
		status.StatusMessage = "Failed: " + demotion.message
		status.ProgressPercent = progressPercentFor(status.Phase)
	}
	return status, demotion
}

// failWhenEngineNotServing fails a READY direct-process replica that stopped
// serving, mirroring the container path's failWhenNoLongerServing: an engine
// process that is no longer running fails at once — nothing is going to
// answer on its port — with the exit code in the reason (the engine-exited
// demotion, the counterpart of the container-exit demotion), and one whose
// health probe keeps failing on the assigned port fails after as many
// consecutive observations as the health check allows retries, so one blip
// is not a failure and a crash loop does not sit at READY for ever. A
// healthy observation starts the count over. A replica whose spec carries no
// health check (adopted from its row alone, before the diff refreshes the
// real spec) is judged on liveness only.
func (r *ReplicaReconciler) failWhenEngineNotServing(ctx context.Context, tracked *trackedReplica) *replicaDemotion {
	if tracked.directProcess == nil {
		return nil
	}
	replicaID := tracked.spec.InferenceServiceReplicaID
	observations, err := tracked.directProcess.Inspect(ctx, tracked.runtime)
	if err != nil {
		// The engine-process adapter reports the executor's own state and
		// cannot fail; if it ever does, the reason is logged in full and the
		// replica is left to its next observation rather than guessed at.
		r.logger.Error("could not inspect the replica's engine process",
			"replica_id", replicaID, "error", err.Error())
		return nil
	}
	for _, observed := range observations {
		if observed.State == containerStateExited || observed.State == containerStateDead {
			// The engine's own stderr is the actionable reason it died;
			// it is carried whole, sanitized, after the exit code.
			message := fmt.Sprintf("the engine exited with code %d", observed.ExitCode)
			if tracked.directProcess.stderr() != "" {
				message += "; engine stderr: " + tracked.directProcess.stderr()
			}
			return &replicaDemotion{
				tracked:        tracked,
				code:           engineExitedCode,
				message:        redactSensitiveText(message),
				failureContext: map[string]string{"exit_code": fmt.Sprintf("%d", observed.ExitCode)},
			}
		}
	}
	var health *healthCheck
	if tracked.spec.DirectProcess != nil {
		health = tracked.spec.DirectProcess.healthCheck
	}
	if health == nil || tracked.port == 0 {
		return nil
	}
	probe := r.healthProbeLocked()
	healthy, detail := probe.check(
		ctx,
		health.Kind,
		"127.0.0.1",
		int(tracked.port),
		health.Path,
		secondsDuration(effectiveTimeoutSeconds(health)),
	)
	if healthy {
		delete(tracked.consecutiveProbeFailures, directProcessProbeKey)
		return nil
	}
	failures := tracked.consecutiveProbeFailures[directProcessProbeKey] + 1
	tracked.consecutiveProbeFailures[directProcessProbeKey] = failures
	if failures < effectiveHealthCheckRetries(health) {
		return nil
	}
	return &replicaDemotion{
		tracked: tracked,
		code:    observationHealthCheckTimeoutCode,
		message: fmt.Sprintf(
			"Inference service replica %q was running and has now failed %d health checks in a row.\n"+
				"Cause: last check: %s",
			replicaID, failures, detail),
		failureContext: nil,
	}
}

// observeTrackedContainer is the container path's observation: the phase
// comes from the transition (or the FAILED demotion below) — Observe never
// second-guesses a running transition — enriched with the published ports
// and the per-container statuses. The GPU allocations are assembled after
// every replica's process ids are known, joined from the containers' full
// host process trees. A READY replica whose containers say it stopped
// serving is demoted here: the evidence is level-triggered, the same way
// every transition is. The third return value is the replica's process ids
// — the attribution join's keys.
// containerPortKey is one container's declaration of one port: the
// exposure and protocol maps key by both, because two containers may
// publish the same port with different exposures.
type containerPortKey struct {
	container string
	port      uint32
}

func (r *ReplicaReconciler) observeTrackedContainer(ctx context.Context, tracked *trackedReplica) (StatusObservation, *replicaDemotion, map[int]bool) {
	status := StatusObservation{
		InferenceServiceReplicaID: tracked.spec.InferenceServiceReplicaID,
		InferenceServiceID:        tracked.spec.InferenceServiceID,
		RoutingModelID:            tracked.spec.RoutingModelID,
		GatewayPathPrefixes:       tracked.spec.GatewayPathPrefixes,
		APIFamilyUpstreams:        tracked.spec.APIFamilyUpstreams,
		Phase:                     tracked.phase,
		PreviousRuntimeServing:    tracked.previousRuntimeServing,
		StatusMessage:             tracked.statusMessage,
		Error:                     tracked.err,
	}
	status.ProgressPercent = progressPercentFor(status.Phase)
	if status.StatusMessage == "" {
		status.StatusMessage = statusMessageFor(status.Phase, "", status.Error)
	}
	if tracked.runtime == nil {
		status.PreviousRuntimeServing = false
		return status, nil, nil
	}
	// The declared exposure and protocol key by the CONTAINER and its
	// port: two containers may publish the same port with different
	// exposures, and a port-only key once let whichever container the loop
	// met last decide for both — a gateway target reported as a sidecar
	// port, and routing sent to the wrong door.
	exposureOfPort := map[containerPortKey]string{}
	protocolOfPort := map[containerPortKey]string{}
	if tracked.spec.Containers != nil {
		for _, container := range tracked.spec.Containers.Containers {
			for _, port := range container.Ports {
				key := containerPortKey{container: container.Name, port: port.containerPort}
				exposureOfPort[key] = port.Exposure
				protocolOfPort[key] = port.Protocol
			}
		}
	}
	// buildPortAllocations assembles the routing-facing allocations from
	// one container's allocations, resolving each port's protocol and
	// exposure from THAT container's declaration: the container path
	// declares them per container port, the direct-process path declares
	// the engine port's gateway exposure on the allocation itself — the
	// spec's declaration wins when both exist, the allocation's own fills
	// the rest.
	buildPortAllocations := func(containerName string, source []PortAllocationBoundary) {
		for _, allocation := range source {
			key := containerPortKey{container: containerName, port: uint32(allocation.ContainerPort)} //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
			protocol := protocolOfPort[key]
			if protocol == "" {
				protocol = "TRANSPORT_PROTOCOL_TCP"
			}
			exposure := exposureOfPort[key]
			if exposure == "" {
				exposure = allocation.Exposure
			}
			status.PortAllocations = append(status.PortAllocations, portAllocationObservation{
				ContainerPort: uint32(allocation.ContainerPort), //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
				HostPort:      uint32(allocation.HostPort),      //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
				HostAddress:   allocation.HostAddress,
				Protocol:      protocol,
				Exposure:      exposure,
				ContainerName: containerName,
			})
		}
	}
	var demotion *replicaDemotion
	if r.containerExecutor != nil {
		containerStatuses, err := r.containerExecutor.Inspect(ctx, tracked.runtime)
		if err != nil {
			r.logger.Error("could not inspect the replica's containers",
				"replica_id", tracked.spec.InferenceServiceReplicaID, "error", err.Error())
			// An inspect that failed cannot say the replaced containers
			// still run, so they are not routed this poll.
			status.PreviousRuntimeServing = false
			// A failed inspect carries no ports, and the routing-facing
			// allocations come from the LAST successful poll's cache —
			// never the start-time map, which a Docker restart rebinds
			// away from under it.
			for containerName, allocations := range tracked.portAllocationsByContainer {
				buildPortAllocations(containerName, allocations)
			}
		} else {
			// The published ports arrive with the state, read back from
			// the same inspect, and the per-container cache is refreshed
			// on every poll. Every declared port is published ephemeral
			// and the container path's default restart policy restarts
			// containers under Docker's own control, so a restart rebinds
			// a NEW host port while the old one returns to the ephemeral
			// pool every other replica and listener allocates from — a
			// cache read once (or invalidated by nothing) once let the
			// health probe connect to a different replica's engine through
			// the freed port and report it healthy forever, while routing
			// sent the same replica's traffic to the wrong engine.
			fresh := make(map[string][]PortAllocationBoundary, len(containerStatuses))
			for _, observation := range containerStatuses {
				fresh[observation.Name] = observation.PortAllocations
			}
			tracked.portAllocationsByContainer = fresh
			processIDs := make(map[string]int, len(containerStatuses))
			for _, observation := range containerStatuses {
				processIDs[observation.Name] = observation.Pid
			}
			tracked.containerProcessIDs = processIDs
			for _, observation := range containerStatuses {
				buildPortAllocations(observation.Name, observation.PortAllocations)
				// The replaced runtime of a self-replacement is routed
				// only while every one of its containers runs.
				if observation.State != ContainerStateRunning {
					status.PreviousRuntimeServing = false
				}
			}
			// The health overlay and the READY demotion run only when no
			// transition is running: the transition owns the phase and the
			// probe until it ends.
			overlaid, overlayDemotion := r.overlayContainerHealth(ctx, tracked, containerStatuses)
			status.Containers = withModelImageIDs(tracked.spec, overlaid)
			demotion = overlayDemotion
		}
	} else {
		// No container executor on this node: nothing can say the
		// replaced containers still run, so they are not routed.
		status.PreviousRuntimeServing = false
		// No container executor on this node (a direct-process-only
		// deployment holding an adopted container replica): the start-time
		// allocations are the only source that exists, and there is one
		// container's worth of declaration to resolve against.
		buildPortAllocations("", tracked.runtime.PortAllocations)
	}
	if demotion != nil {
		status.Phase = phaseFailed
		status.StatusMessage = "Failed: " + demotion.message
		status.ProgressPercent = progressPercentFor(status.Phase)
	}
	// The replica's process ids — its containers' full host process trees
	// (the daemon's State.Pid root plus every descendant it spawned: the
	// engine core, workers, grandchildren) — are the attribution join's
	// keys; a poll whose inspect failed carries none, and nothing is
	// attributed that poll.
	processIDs := map[int]bool{}
	for _, container := range status.Containers {
		if container.Pid > 0 {
			processIDs[container.Pid] = true
		}
		for _, processID := range container.HostProcessTree {
			if processID > 0 {
				processIDs[processID] = true
			}
		}
	}
	return status, demotion, processIDs
}

// withModelImageIDs sets each observed container's model image from the
// held deployment plan's container of the same name. The image is the
// plan's, not Docker's: the plan pinned it by digest and the node ran it as
// written, so the plan names what runs without another inspect. A container
// the plan does not name keeps an empty id.
func withModelImageIDs(spec *ReplicaSpec, statuses []ContainerStatusObservation) []ContainerStatusObservation {
	if spec == nil || spec.Containers == nil {
		return statuses
	}
	modelImageIDs := make(map[string]string, len(spec.Containers.Containers))
	for _, container := range spec.Containers.Containers {
		modelImageIDs[container.Name] = container.ModelImageID
	}
	for index := range statuses {
		statuses[index].ModelImageID = modelImageIDs[statuses[index].Name]
	}
	return statuses
}

// sampledGPUProcessesLocked samples every GPU's per-PID table once per
// observation, reusing the last sample when one read fails so a single
// hiccup does not zero every replica's attributed share. A nil seam
// attributes nothing: the statuses carry 0 — the fields' unknown
// convention. The caller holds the mutex, so the seam field is read
// directly.
func (r *ReplicaReconciler) sampledGPUProcessesLocked(ctx context.Context) map[string][]GPUProcessUsage {
	if r.gpuProcessSample == nil {
		return nil
	}
	sample, err := r.gpuProcessSample(ctx)
	if err != nil {
		r.logger.Error("sampling the per-PID GPU memory table failed; reusing the last sample",
			"error", err.Error())
		return r.lastGPUProcessSample
	}
	r.lastGPUProcessSample = sample
	return sample
}

// resourceResultOf builds one replica's resource result.
func resourceResultOf(status StatusObservation) resourceResultObservation {
	return resourceResultFrom(status)
}

// sampledGPUMemoryLocked samples every GPU's used memory once per
// observation, reusing the last sample when one read fails so a single
// hiccup does not empty a snapshot. The caller holds the mutex, so the
// seam fields are read directly — the locking accessors would deadlock.
func (r *ReplicaReconciler) sampledGPUMemoryLocked(ctx context.Context) map[string]int64 {
	sample, err := r.gpuMemorySamplerLocked()(ctx)
	if err != nil {
		r.logger.Error("sampling GPU memory for the replica status failed; reusing the last sample",
			"error", err.Error())
		return r.lastGPUMemorySample
	}
	r.lastGPUMemorySample = sample
	return sample
}

// gpuMemorySamplerLocked is gpuMemorySampler for callers holding the
// mutex.
func (r *ReplicaReconciler) gpuMemorySamplerLocked() gpuMemorySampler {
	if r.hardwareSample != nil {
		return gpuMemorySamplerFromSample(r.hardwareSample)
	}
	return func(ctx context.Context) (map[string]int64, error) {
		return nil, &replicaReconciliationError{
			Code:    "inference-service-replica-gpu-memory-sample-failed",
			Message: "no hardware sample source is wired on this node, so the node cannot sample GPU memory",
		}
	}
}

// healthProbeLocked is healthProbeSeam for callers holding the mutex.
func (r *ReplicaReconciler) healthProbeLocked() HealthProbe {
	if r.healthProbe == nil {
		return NewHostHealthProbe()
	}
	return r.healthProbe
}

// overlayContainerHealth lays this poll's health value over Docker's
// per-container statuses. Only a READY replica is probed: before that, the
// transition owns the probe and the tracked map carries what it last saw.
// A container Docker is restarting is not probed — it is not listening —
// and must not keep the health value it had before the restart, which says
// nothing about the container Docker is bringing up now. Returns the
// observed statuses and the demotion when the replica stopped serving.
func (r *ReplicaReconciler) overlayContainerHealth(
	ctx context.Context,
	tracked *trackedReplica,
	statuses []ContainerStatusObservation,
) ([]ContainerStatusObservation, *replicaDemotion) {
	if tracked.spec.Containers == nil {
		return statuses, nil
	}
	containersByName := map[string]ContainerSpec{}
	for _, container := range tracked.spec.Containers.Containers {
		containersByName[container.Name] = container
	}
	allocations := tracked.portAllocationsByContainer
	if allocations == nil {
		allocations = map[string][]PortAllocationBoundary{}
	}
	probe := r.healthProbeLocked()
	probing := tracked.phase == PhaseReady && transitionFinished(tracked)

	var demotion *replicaDemotion
	observed := make([]ContainerStatusObservation, 0, len(statuses))
	for index := range statuses {
		status := statuses[index]
		container, known := containersByName[status.Name]
		health := tracked.containerHealth[status.Name]
		if health == "" {
			health = "CONTAINER_HEALTH_UNSPECIFIED"
		}
		detail := status.StatusMessage
		if probing && known {
			switch status.State {
			case "CONTAINER_STATE_RUNNING":
				probeStarted := time.Now()
				probedHealth, probeDetail, probeErr := probeContainer(ctx, container,
					allocations[status.Name], probe, tracked.spec.InferenceServiceReplicaID)
				if tracked.lastProbeDuration == nil {
					tracked.lastProbeDuration = map[string]time.Duration{}
				}
				tracked.lastProbeDuration[status.Name] = time.Since(probeStarted)
				if probeErr != nil {
					// A health check on a port Docker published nowhere is
					// an executor bug, not a slow start: fail the replica
					// with the complete reason.
					var reconciliationErr *replicaReconciliationError
					if asReconciliation := asReplicaReconciliationError(probeErr, &reconciliationErr); asReconciliation {
						demotion = &replicaDemotion{
							tracked:        tracked,
							code:           reconciliationErr.Code,
							message:        reconciliationErr.Message,
							failureContext: reconciliationErr.Context,
						}
					} else {
						demotion = &replicaDemotion{
							tracked:        tracked,
							code:           observationHealthCheckTimeoutCode,
							message:        probeErr.Error(),
							failureContext: nil,
						}
					}
					health, detail = "CONTAINER_HEALTH_UNHEALTHY", probeErr.Error()
				} else {
					health, detail = probedHealth, probeDetail
				}
			case "CONTAINER_STATE_RESTARTING":
				health = "CONTAINER_HEALTH_UNHEALTHY"
				detail = fmt.Sprintf(
					"Container %q is restarting under its restart policy (restart count %d, last exit code %d)",
					status.Name, status.RestartCount, status.ExitCode)
			}
			tracked.containerHealth[status.Name] = health
		}
		status.Health = health
		status.StatusMessage = detail
		observed = append(observed, status)
	}
	if demotion != nil {
		return observed, demotion
	}
	if probing {
		if demotion := r.demoteWhenLivenessCouplingFails(ctx, tracked, allocations, probe); demotion != nil {
			return observed, demotion
		}
		return observed, r.failWhenNoLongerServing(tracked, observed)
	}
	return observed, nil
}

// demoteWhenLivenessCouplingFails probes every declared cross-service liveness
// coupling of a READY replica and demotes the replica when one stays failed.
// The coupling says the declaring container must not outlive the target's
// health; a sustained failure means the replica is broken in the way the
// coupling exists to catch (typically the target dead while the declarer still
// holds the GPU memory the target needs to come back), and the demotion's
// restart — stop all, drain, start all in order — is exactly what resolves it.
// One failed observation is not a demotion: the threshold matches the health
// checks' consecutive-failure allowance, so a blip is ridden out and a real
// outage restarts the replica.
func (r *ReplicaReconciler) demoteWhenLivenessCouplingFails(
	ctx context.Context,
	tracked *trackedReplica,
	allocations map[string][]PortAllocationBoundary,
	probe HealthProbe,
) *replicaDemotion {
	if tracked.spec.Containers == nil {
		return nil
	}
	replicaID := tracked.spec.InferenceServiceReplicaID
	for _, container := range tracked.spec.Containers.Containers {
		coupling := container.Liveness
		if coupling == nil {
			continue
		}
		key := "liveness:" + container.Name + "->" + coupling.TargetContainer
		boundary := portAllocationBoundaryOf(allocations[coupling.TargetContainer], coupling.Port)
		if boundary == nil {
			// Every declared container port is published on loopback by the
			// materialization; a coupling to a port Docker published nowhere
			// is an executor bug, not a health state.
			return &replicaDemotion{
				tracked: tracked,
				code:    portNotPublishedCode,
				message: fmt.Sprintf(
					"Inference service replica %q declares a liveness coupling from container %q to container %q on port %d, but the container is not reachable on that port from this node: Docker did not expose it, so the node cannot probe it. This is a defect in the node's own container setup, not a slow start and not a configuration problem on your side; no operator action can fix it. An error report was generated for this failure; contact support with the error report id if it repeats",
					replicaID, container.Name, coupling.TargetContainer, coupling.Port),
				failureContext: map[string]string{
					"inference_service_replica_id": replicaID,
					"container_name":               container.Name,
					"target_container":             coupling.TargetContainer,
				},
			}
		}
		healthy, detail := probe.check(
			ctx, "http", boundary.HostAddress, boundary.HostPort, coupling.Path,
			livenessProbeTimeout)
		if healthy {
			delete(tracked.consecutiveProbeFailures, key)
			continue
		}
		failures := tracked.consecutiveProbeFailures[key] + 1
		tracked.consecutiveProbeFailures[key] = failures
		if failures < livenessCouplingRetries {
			continue
		}
		return &replicaDemotion{
			tracked: tracked,
			code:    livenessCouplingFailedCode,
			message: fmt.Sprintf(
				"Inference service replica %q: container %q declares a liveness coupling to container %q, whose health check %q has now failed %d times in a row (last: %s). The replica is restarted so the coupling's deadlock cannot hold: both containers stop, the GPU memory drains, and the start order re-establishes the target's allocation before the declarer proceeds",
				replicaID, container.Name, coupling.TargetContainer, coupling.Path, failures, detail),
			failureContext: map[string]string{
				"inference_service_replica_id": replicaID,
				"container_name":               container.Name,
				"target_container":             coupling.TargetContainer,
			},
		}
	}
	return nil
}

// portAllocationBoundaryOf finds the published host allocation of one
// container port, nil when Docker published none.
func portAllocationBoundaryOf(boundaries []PortAllocationBoundary, containerPort uint32) *PortAllocationBoundary {
	for index := range boundaries {
		if uint32(boundaries[index].ContainerPort) == containerPort { //nolint:gosec // port numbers are bounded to 16 bits by the socket APIs that produced them
			return &boundaries[index]
		}
	}
	return nil
}

// failWhenNoLongerServing fails a READY replica whose containers say it
// stopped serving: a container Docker reports exited or dead fails it at
// once — nothing is going to answer on that port — and one that keeps
// failing its host probe, or that Docker keeps restarting, fails it after
// as many consecutive observations as the container's health check allows
// retries (more of them inside its start period, readyHealthCheckRetries), so
// one blip is not a failure and a crash loop does not sit at
// READY and HEALTHY for ever. A healthy observation starts the count over.
func (r *ReplicaReconciler) failWhenNoLongerServing(
	tracked *trackedReplica,
	observed []ContainerStatusObservation,
) *replicaDemotion {
	for _, status := range observed {
		if status.State == "CONTAINER_STATE_EXITED" || status.State == "CONTAINER_STATE_DEAD" {
			// The cause is concluded later, from the evidence of the
			// engine's end (classifyFailure).
			message := fmt.Sprintf("The engine's container %q exited with exit code %d after it was running.",
				status.Name, status.ExitCode)
			return &replicaDemotion{
				tracked: tracked,
				code:    containerExitedCode,
				message: message,
				failureContext: map[string]string{
					"container_name":           status.Name,
					"container_id":             status.RuntimeContainerID,
					"exit_code":                fmt.Sprintf("%d", status.ExitCode),
					knownerrors.ContainerState: containerStateEvidence(status),
				},
			}
		}
	}
	if tracked.spec.Containers == nil {
		return nil
	}
	containersByName := map[string]ContainerSpec{}
	for _, container := range tracked.spec.Containers.Containers {
		containersByName[container.Name] = container
	}
	for _, status := range observed {
		container, known := containersByName[status.Name]
		if !known {
			continue
		}
		if status.Health == "CONTAINER_HEALTH_HEALTHY" {
			delete(tracked.consecutiveProbeFailures, status.Name)
			continue
		}
		if status.Health != "CONTAINER_HEALTH_UNHEALTHY" {
			continue
		}
		failures := tracked.consecutiveProbeFailures[status.Name] + 1
		tracked.consecutiveProbeFailures[status.Name] = failures
		if failures < readyHealthCheckRetries(container.healthCheck, status, r.clock().Now()) {
			continue
		}
		return &replicaDemotion{
			tracked: tracked,
			code:    observationHealthCheckTimeoutCode,
			message: fmt.Sprintf(
				"Inference service replica %q container %q was running and has now failed %d checks in a row. Last check: %s",
				tracked.spec.InferenceServiceReplicaID, status.Name, failures, status.StatusMessage),
			failureContext: map[string]string{"container_name": status.Name, "container_id": status.RuntimeContainerID},
		}
	}
	return nil
}

// asReplicaReconciliationError is a tiny errors.As helper for the probe
// failure path.
func asReplicaReconciliationError(err error, target **replicaReconciliationError) bool {
	return errors.As(err, target)
}

// inferenceServiceIDOfDesiredLocked is the inference service of a replica the
// last desired state lists, or empty. The caller holds the mutex.
func (r *ReplicaReconciler) inferenceServiceIDOfDesiredLocked(inferenceServiceReplicaID string) string {
	if r.desiredState == nil {
		return ""
	}
	for _, spec := range r.desiredState.GetInferenceServiceReplicas() {
		if spec.GetInferenceServiceReplicaId() == inferenceServiceReplicaID {
			return spec.GetInferenceServiceId()
		}
	}
	return ""
}
