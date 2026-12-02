package reconciliation

import (
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// The observation tables, pinned exactly. Every
// phase has a resource phase, a progress percent, and a default message.
func TestObservationTablesAreComplete(t *testing.T) {
	// Every one of the 15 phases appears in all three tables.
	phases := []string{
		PhaseUnspecified, phasePending, phaseDependenciesLoading,
		phaseDependenciesBlocked, phaseImagePulling, phaseWaitingForGPUs, phaseStoppingPredecessor,
		phaseDrainingVRAM, phaseContainerStarting, phaseModelLoading,
		phaseModelStarting, PhaseReady, phaseStopping, phaseStopped,
		phaseFailed,
	}
	for _, phase := range phases {
		if _, ok := resourcePhaseByReplicaPhase[phase]; !ok {
			t.Errorf("resourcePhaseByReplicaPhase is missing %q", phase)
		}
		if _, ok := progressPercentByReplicaPhase[phase]; !ok {
			t.Errorf("progressPercentByReplicaPhase is missing %q", phase)
		}
	}
	if len(resourcePhaseByReplicaPhase) != 15 {
		t.Errorf("resource table has %d entries, want 15", len(resourcePhaseByReplicaPhase))
	}
	if len(progressPercentByReplicaPhase) != 15 {
		t.Errorf("progress table has %d entries, want 15", len(progressPercentByReplicaPhase))
	}
}

func TestResourcePhaseMapping(t *testing.T) {
	cases := map[string]string{
		PhaseUnspecified:         "RESOURCE_PHASE_PENDING",
		phasePending:             "RESOURCE_PHASE_PENDING",
		phaseDependenciesLoading: "RESOURCE_PHASE_PENDING", // NOT in-progress
		phaseDependenciesBlocked: "RESOURCE_PHASE_PENDING", // NOT in-progress: the wait is stuck, not working
		phaseImagePulling:        "RESOURCE_PHASE_IN_PROGRESS",
		phaseWaitingForGPUs:      "RESOURCE_PHASE_PENDING", // NOT in-progress: nothing works for it until the GPUs are free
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
	for phase, want := range cases {
		if got := resourcePhaseFor(phase); got != want {
			t.Errorf("resourcePhaseFor(%q) = %q, want %q", phase, got, want)
		}
	}
}

func TestProgressPercentMapping(t *testing.T) {
	cases := map[string]int{
		PhaseUnspecified: 0, phasePending: 0,
		phaseDependenciesLoading: 5, phaseDependenciesBlocked: 5,
		phaseImagePulling:        25,
		phaseWaitingForGPUs:      28,
		phaseStoppingPredecessor: 30, phaseDrainingVRAM: 40,
		phaseContainerStarting: 50, phaseModelLoading: 60,
		phaseModelStarting: 80, PhaseReady: 0,
		phaseStopping: 0, phaseStopped: 0, phaseFailed: 0,
	}
	for phase, want := range cases {
		if got := progressPercentFor(phase); got != want {
			t.Errorf("progressPercentFor(%q) = %d, want %d", phase, got, want)
		}
	}
}

// A phase with no detail reports no status line: the phase is the status, and
// a line that only named it again ("Running" under a Running pill) is noise.
func TestAPhaseWithoutDetailReportsNoStatusLine(t *testing.T) {
	for _, phase := range []string{
		PhaseUnspecified, phasePending, phaseDependenciesLoading,
		phaseDependenciesBlocked, phaseImagePulling, phaseWaitingForGPUs, phaseStoppingPredecessor,
		phaseDrainingVRAM, phaseContainerStarting, phaseModelLoading,
		phaseModelStarting, PhaseReady, phaseStopping, phaseStopped,
		phaseFailed,
	} {
		if got := statusMessageFor(phase, "", nil); got != "" {
			t.Errorf("statusMessageFor(%q) = %q, want no line for a phase without detail", phase, got)
		}
	}
}

// A running model is not on its way anywhere: it reports no progress, so no
// bar is drawn for it; every phase of a deploy's way to READY does.
func TestOnlyADeployOnItsWayToReadyReportsProgress(t *testing.T) {
	for _, phase := range []string{PhaseReady, phaseStopped, phaseFailed, phasePending} {
		if got := progressPercentFor(phase); got != 0 {
			t.Errorf("progressPercentFor(%q) = %d, want 0", phase, got)
		}
	}
	for _, phase := range []string{phaseDependenciesLoading, phaseModelLoading, phaseModelStarting} {
		if got := progressPercentFor(phase); got == 0 {
			t.Errorf("progressPercentFor(%q) = 0, want the deploy's progress", phase)
		}
	}
}

func TestStatusMessageForFailedAlwaysRepeatsTheReason(t *testing.T) {
	err := &replicaError{Code: "test", Message: "the engine crashed"}
	message := statusMessageFor(phaseFailed, "some override", err)
	if message != "Failed: the engine crashed" {
		t.Fatalf("message = %q, want 'Failed: the engine crashed' (FAILED always repeats the reason)", message)
	}
	// An override is ignored for FAILED when an error is present.
	message = statusMessageFor(phaseFailed, "override ignored", err)
	if message != "Failed: the engine crashed" {
		t.Fatalf("message = %q, want the error message to win over the override", message)
	}
	// Without an error, the override or default applies.
	message = statusMessageFor(phaseFailed, "override", nil)
	if message != "override" {
		t.Fatalf("message = %q, want the override", message)
	}
	message = statusMessageFor(phaseFailed, "", nil)
	if message != "" {
		t.Fatalf("message = %q, want no line (the phase says Failed)", message)
	}
}

func TestStatusMessageForNonFailedUsesOverrideOrDefault(t *testing.T) {
	if got := statusMessageFor(PhaseReady, "custom", nil); got != "custom" {
		t.Fatalf("message = %q, want the override", got)
	}
	if got := statusMessageFor(PhaseReady, "", nil); got != "" {
		t.Fatalf("message = %q, want no line", got)
	}
	// An error on a non-FAILED phase doesn't change the message.
	if got := statusMessageFor(phaseModelStarting, "", &replicaError{Message: "err"}); got != "" {
		t.Fatalf("message = %q, want no line (errors only override FAILED)", got)
	}
}

func TestResourceResultFromCarriesTheReplicaKind(t *testing.T) {
	status := StatusObservation{
		InferenceServiceReplicaID: "replica-1",
		Phase:                     PhaseReady,
	}
	result := resourceResultFrom(status)
	if result.ResourceID != "replica-1" {
		t.Fatalf("resource_id = %q", result.ResourceID)
	}
	if result.ResourceKind != replicaResourceKind {
		t.Fatalf("resource_kind = %q, want %q", result.ResourceKind, replicaResourceKind)
	}
	if result.Phase != "RESOURCE_PHASE_READY" {
		t.Fatalf("phase = %q", result.Phase)
	}
}

// The phase, container state, and container health constants are the
// contract's enum names: the protobuf mapping maps them by name, so a
// misspelled constant must fail a test here rather than map to zero on the
// wire.
func TestObservationNameConstantsAreContractEnumNames(t *testing.T) {
	for _, phase := range []string{
		PhaseUnspecified, phasePending, phaseDependenciesLoading,
		phaseDependenciesBlocked, phaseImagePulling, phaseWaitingForGPUs, phaseStoppingPredecessor,
		phaseDrainingVRAM, phaseContainerStarting, phaseModelLoading,
		phaseModelStarting, PhaseReady, phaseStopping, phaseStopped,
		phaseFailed,
	} {
		if _, ok := platformv1.InferenceServiceReplicaPhase_value[phase]; !ok {
			t.Errorf("InferenceServiceReplicaPhase_value is missing %q", phase)
		}
	}
	for _, state := range []string{
		ContainerStateUnspecified, ContainerStateCreated, ContainerStateRunning,
		ContainerStateRestarting, containerStateExited, containerStateDead,
	} {
		if _, ok := platformv1.ContainerState_value[state]; !ok {
			t.Errorf("ContainerState_value is missing %q", state)
		}
	}
	for _, health := range []string{
		containerHealthUnspecified, ContainerHealthStarting,
		ContainerHealthHealthy, ContainerHealthUnhealthy,
	} {
		if _, ok := platformv1.ContainerHealth_value[health]; !ok {
			t.Errorf("ContainerHealth_value is missing %q", health)
		}
	}
}

func TestStatusObservationCarriesAllocationsAndContainers(t *testing.T) {
	started := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	status := StatusObservation{
		InferenceServiceReplicaID: "replica-1",
		Phase:                     PhaseReady,
		// The direct-process path keeps Port; the container path reports
		// PortAllocations instead.
		Port: 8080,
		GPUAllocations: []gpuAllocationObservation{{
			GPUUUID: "GPU-88b4db3b-1a3d", VRAMUsedBytes: 4 << 30,
		}},
		PortAllocations: []portAllocationObservation{{
			ContainerPort: 80, HostPort: 32768, HostAddress: "127.0.0.1",
			Protocol: "TRANSPORT_PROTOCOL_TCP", Exposure: "INGRESS_EXPOSURE_GATEWAY",
		}},
		Containers: []ContainerStatusObservation{{
			Name: "engine", State: ContainerStateRunning, Health: ContainerHealthHealthy,
			ExitCode: 0, RestartCount: 1, StartedAt: &started, StatusMessage: "Docker state running",
		}},
	}
	if status.GPUAllocations[0].GPUUUID != "GPU-88b4db3b-1a3d" || status.GPUAllocations[0].VRAMUsedBytes != 4<<30 {
		t.Fatalf("gpu allocation = %+v", status.GPUAllocations[0])
	}
	if status.PortAllocations[0].ContainerPort != 80 || status.PortAllocations[0].HostPort != 32768 {
		t.Fatalf("port allocation = %+v", status.PortAllocations[0])
	}
	container := status.Containers[0]
	if container.State != ContainerStateRunning || container.Health != ContainerHealthHealthy || container.RestartCount != 1 {
		t.Fatalf("container = %+v", container)
	}
	if container.StartedAt == nil || !container.StartedAt.Equal(started) {
		t.Fatalf("started_at = %v", container.StartedAt)
	}
	// The resource result still derives from the phase, allocations or not.
	if result := resourceResultFrom(status); result.Phase != "RESOURCE_PHASE_READY" {
		t.Fatalf("resource result phase = %q", result.Phase)
	}
}

func TestReplicaObservationAggregatesStatusesAndResults(t *testing.T) {
	status := StatusObservation{InferenceServiceReplicaID: "replica-1", Phase: PhaseReady}
	observation := ReplicaObservation{
		DesiredStateRevision: 7,
		Replicas:             []StatusObservation{status},
		ResourceResults:      []resourceResultObservation{resourceResultFrom(status)},
	}
	if observation.DesiredStateRevision != 7 {
		t.Fatalf("desired_state_revision = %d", observation.DesiredStateRevision)
	}
	if len(observation.Replicas) != 1 || observation.Replicas[0].InferenceServiceReplicaID != "replica-1" {
		t.Fatalf("replicas = %+v", observation.Replicas)
	}
	if len(observation.ResourceResults) != 1 || observation.ResourceResults[0].Phase != "RESOURCE_PHASE_READY" {
		t.Fatalf("resource_results = %+v", observation.ResourceResults)
	}
}
