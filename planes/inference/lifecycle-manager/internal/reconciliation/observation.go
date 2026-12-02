// The replica observation tables and builders: the phase→ResourcePhase
// mapping, the phase→progress-percent table, the status line rule, and the
// builders that assemble the status and resource-result observations.

package reconciliation

import "time"

// resourcePhaseByReplicaPhase is the exact table, pinned by tests.
var resourcePhaseByReplicaPhase = map[string]string{
	PhaseUnspecified: "RESOURCE_PHASE_PENDING",
	phasePending:     "RESOURCE_PHASE_PENDING",
	// Nothing has been done to the replica itself yet; the artifact loops
	// carry the work. BLOCKED is the same "not started on the replica" --
	// the wait it holds is on the artifacts, not the replica.
	phaseDependenciesLoading: "RESOURCE_PHASE_PENDING",
	phaseDependenciesBlocked: "RESOURCE_PHASE_PENDING",
	phaseImagePulling:        "RESOURCE_PHASE_IN_PROGRESS",
	// The replica is ready to start and waits its turn on its GPUs: nothing
	// on the node works for it yet, the same "not started on the replica"
	// the dependency waits report.
	phaseWaitingForGPUs:      "RESOURCE_PHASE_PENDING",
	phaseStoppingPredecessor: "RESOURCE_PHASE_IN_PROGRESS",
	phaseDrainingVRAM:        "RESOURCE_PHASE_IN_PROGRESS",
	phaseContainerStarting:   "RESOURCE_PHASE_IN_PROGRESS",
	phaseModelLoading:        "RESOURCE_PHASE_IN_PROGRESS",
	phaseModelStarting:       "RESOURCE_PHASE_IN_PROGRESS",
	PhaseReady:               "RESOURCE_PHASE_READY",
	phaseStopping:            "RESOURCE_PHASE_REMOVING",
	phaseStopped:             "RESOURCE_PHASE_REMOVING",
	phaseFailed:              "RESOURCE_PHASE_FAILED",
}

// progressPercentByReplicaPhase is the exact table, pinned by tests. It
// measures a deploy's way to READY and nothing else: a replica that is not on
// that way -- queued, running, stopping, stopped, failed -- reports 0, which
// the contract reads as "no progress to show", so the panel draws no bar for a
// running model.
var progressPercentByReplicaPhase = map[string]int{
	PhaseUnspecified:         0,
	phasePending:             0,
	phaseDependenciesLoading: 5,
	phaseDependenciesBlocked: 5,
	phaseImagePulling:        25,
	phaseWaitingForGPUs:      28,
	phaseStoppingPredecessor: 30,
	phaseDrainingVRAM:        40,
	phaseContainerStarting:   50,
	phaseModelLoading:        60,
	phaseModelStarting:       80,
	PhaseReady:               0,
	phaseStopping:            0,
	phaseStopped:             0,
	phaseFailed:              0,
}

// statusMessageFor returns the status line for one replica: the detail the
// replica's own work reported (the dependency wait with every missing
// artifact, an elapsed time, a container's restart), or, for a FAILED replica,
// the complete sanitized reason. A phase with no detail reports no line: the
// phase itself is the status, and every surface that shows the line shows the
// phase beside it, so a line that only named the phase again ("Running" under
// a Running pill) told the operator nothing.
func statusMessageFor(phase, override string, err *replicaError) string {
	if phase == phaseFailed && err != nil {
		return "Failed: " + err.Message
	}
	return override
}

// progressPercentFor returns the progress percent for one phase.
func progressPercentFor(phase string) int {
	if percent, ok := progressPercentByReplicaPhase[phase]; ok {
		return percent
	}
	return 0
}

// resourcePhaseFor returns the resource phase for one replica phase.
func resourcePhaseFor(phase string) string {
	if resource, ok := resourcePhaseByReplicaPhase[phase]; ok {
		return resource
	}
	return "RESOURCE_PHASE_PENDING"
}

// Container state names, mirroring Docker's `State.Status` through the
// contract's ContainerState enum; the proto spelling is the source of truth.
const (
	ContainerStateUnspecified = "CONTAINER_STATE_UNSPECIFIED"
	ContainerStateCreated     = "CONTAINER_STATE_CREATED"
	ContainerStateRunning     = "CONTAINER_STATE_RUNNING"
	ContainerStateRestarting  = "CONTAINER_STATE_RESTARTING"
	containerStateExited      = "CONTAINER_STATE_EXITED"
	containerStateDead        = "CONTAINER_STATE_DEAD"
)

// Container health names: the lifecycle manager's own host-side probe
// result, not Docker HEALTHCHECK (the contract's ContainerHealth enum).
const (
	containerHealthUnspecified = "CONTAINER_HEALTH_UNSPECIFIED"
	ContainerHealthStarting    = "CONTAINER_HEALTH_STARTING"
	ContainerHealthHealthy     = "CONTAINER_HEALTH_HEALTHY"
	ContainerHealthUnhealthy   = "CONTAINER_HEALTH_UNHEALTHY"
)

// gpuAllocationObservation is one GPU a replica holds whole: the used VRAM
// attributed to this replica's own processes,
// the per-GPU residual held by other processes, and the utilization samples
// attributed to its processes. Used VRAM and utilization are 0 when the
// node could not attribute per-process memory for this sample.
type gpuAllocationObservation struct {
	GPUUUID                           string
	VRAMUsedBytes                     uint64
	VRAMUsedByOtherProcessesBytes     uint64
	SMUtilizationPercent              float64
	MemoryBandwidthUtilizationPercent float64
	EncoderUtilizationPercent         float64
	DecoderUtilizationPercent         float64
}

// portAllocationObservation is one published container port: the container
// port, the host port Docker chose, the host address it was published on,
// the transport protocol, and the exposure copied from the desired
// container port so a consumer can tell a gateway target from a
// host-local diagnostics port.
type portAllocationObservation struct {
	ContainerPort uint32
	HostPort      uint32
	HostAddress   string
	Protocol      string // TransportProtocol name (TRANSPORT_PROTOCOL_*)
	Exposure      string // IngressExposure name (INGRESS_EXPOSURE_*)
	// ContainerName is the container publishing the port, the join key onto
	// Containers; empty when no container can be named: a direct-process
	// engine's port, or an adopted container replica on a node without a
	// container executor to inspect it.
	ContainerName string
}

// ContainerStatusObservation is one container's observed status, the way
// `kubectl get pods` shows containers: Docker's state, the lifecycle
// manager's own health probe result, the exit code (meaningful when the
// state is EXITED or DEAD), the restart count, the start time, and the
// status line. Pid is the container's own process as the runtime sees it —
// the root of HostProcessTree; 0 when the runtime named none — and
// HostProcessTree is that process's full host process tree, the
// per-replica GPU attribution's join-key list. It is node-internal: the
// contract's container status carries no process id. The direct-process
// path carries no tree here; its join keys come from its engine's own
// tree (directProcessIDsOf).
type ContainerStatusObservation struct {
	Name         string
	State        string // ContainerState name (CONTAINER_STATE_*)
	Health       string // ContainerHealth name (CONTAINER_HEALTH_*)
	ExitCode     int32
	RestartCount uint32
	Pid          int
	// HostProcessTree is the container's full host process tree (Pid plus
	// every descendant it spawned), nil when the runtime named no tree.
	HostProcessTree []int
	StartedAt       *time.Time
	// PortAllocations are the ports this container publishes right now,
	// read back with the state on every poll: a container Docker restarts
	// rebinds its ephemeral host ports, so the ports that arrive with the
	// state are the ones the health probe and the routing must use.
	PortAllocations []PortAllocationBoundary
	StatusMessage   string
	// ModelImageID is the model image the container runs, from the held
	// deployment plan's container of the same name; empty when the plan
	// names no such container.
	ModelImageID string
	// What the container runtime calls the container, its full id, and the
	// image id it was created from; empty for a direct-process workload.
	RuntimeContainerName string
	RuntimeContainerID   string
	RuntimeImageID       string
	// When the container last stopped; nil while it has not.
	FinishedAt *time.Time
	OOMKilled  bool
	// StateError is Docker's own error text for the container, empty when
	// Docker reported none.
	StateError string
}

// StatusObservation is one replica's reported status.
type StatusObservation struct {
	InferenceServiceReplicaID string
	InferenceServiceID        string
	// RoutingModelID is echoed so the inference API tunnel can advertise it
	// with the replica's route; empty when the inference service has no
	// model name.
	RoutingModelID string
	// GatewayPathPrefixes and APIFamilyUpstreams are echoed with it, for the
	// replica's route.
	GatewayPathPrefixes []GatewayPathPrefix
	APIFamilyUpstreams  []APIFamilyUpstream
	Phase               string
	// PreviousRuntimeServing: the replica replaces itself, and the runtime
	// of the READY record it replaces still serves while the new one
	// prepares (see trackedReplica.previousRuntimeServing). The inference
	// API tunnel keeps routing to it; Phase still says what the replacement
	// is doing.
	PreviousRuntimeServing bool
	ProgressPercent        int
	StatusMessage          string
	// Port is the direct-process path's engine port. The container path
	// stops using it — Docker picks the host ports — and reports
	// PortAllocations instead.
	Port            uint32
	GPUAllocations  []gpuAllocationObservation
	PortAllocations []portAllocationObservation
	Containers      []ContainerStatusObservation
	Error           *replicaError
	// The console log stream of the current or most recent deploy: the live
	// stream's id while the deploy runs, the finished one's after it ended —
	// a failed deploy's output stays reachable — and empty only when this
	// process never ran one (a direct-process replica, an adopted one, a
	// node without the seams wired). A restart drops it; the next deploy
	// mints a fresh one.
	ConsoleLogStreamID string
}

// resourceResultObservation is one replica's resource result.
type resourceResultObservation struct {
	ResourceID   string
	ResourceKind string
	Phase        string
	Error        *replicaError
}

// ReplicaObservation is everything the replica reconciler reports for one
// desired-state revision: every tracked replica's status and the resource
// results the revision's DesiredStateResult aggregates.
type ReplicaObservation struct {
	DesiredStateRevision uint64
	Replicas             []StatusObservation
	ResourceResults      []resourceResultObservation
}

// resourceResultFrom builds the resource result from one status.
func resourceResultFrom(status StatusObservation) resourceResultObservation {
	return resourceResultObservation{
		ResourceID:   status.InferenceServiceReplicaID,
		ResourceKind: replicaResourceKind,
		Phase:        resourcePhaseFor(status.Phase),
		Error:        status.Error,
	}
}
