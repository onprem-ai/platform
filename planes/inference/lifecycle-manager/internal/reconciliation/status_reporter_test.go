package reconciliation

import (
	"context"
	"errors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"google.golang.org/protobuf/types/known/durationpb"
)

// scriptedProbe builds the fakeHealthProbe with a fixed answer, plus a
// helper to flip it and to count calls.
func scriptedProbe(healthy bool, detail string) *fakeHealthProbe {
	return &fakeHealthProbe{answer: func(probeCall) (bool, string) {
		return healthy, detail
	}}
}

func flipProbe(probe *fakeHealthProbe, healthy bool, detail string) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.answer = func(probeCall) (bool, string) { return healthy, detail }
}

func probeCount(probe *fakeHealthProbe) int {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return len(probe.calls)
}

func durationpbSeconds(seconds float64) *durationpb.Duration {
	return durationpb.New(time.Duration(seconds * float64(time.Second)))
}

func TestObserveDetailedCarriesRevisionStatusesAndRefusedSpecResults(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	spec := gpuSpec()
	desired := &platformv1.DesiredState{
		DesiredStateRevision: 4,
		ModelWeights:         []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:          []*platformv1.ModelImageSpec{containerTestImage()},
		// A second, refused spec: an image the revision does not list.
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{
			spec,
			refusedSpec(),
		},
	}
	if err := reconciler.Reconcile(context.Background(), desired); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 &&
			observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	observation := reconciler.ObserveDetailed()
	if observation.DesiredStateRevision != 4 {
		t.Fatalf("revision = %d, want 4", observation.DesiredStateRevision)
	}
	if len(observation.Replicas) != 1 {
		t.Fatalf("replicas = %d, want the tracked one only", len(observation.Replicas))
	}
	status := observation.Replicas[0]
	if len(status.GPUAllocations) != 1 ||
		status.GPUAllocations[0].GPUUUID != "GPU-abc" {
		t.Fatalf("gpu allocations = %+v", status.GPUAllocations)
	}
	// The READY replica is probed every observation.
	if probeCount(probe) == 0 {
		t.Fatal("a READY replica was never probed")
	}
	if len(status.Containers) != 1 || status.Containers[0].Health != "CONTAINER_HEALTH_HEALTHY" {
		t.Fatalf("containers = %+v, want the probed health", status.Containers)
	}

	// The refused spec carries one FAILED resource result naming it.
	var refused *resourceResultObservation
	for index := range observation.ResourceResults {
		if observation.ResourceResults[index].ResourceID == "refused-replica" {
			refused = &observation.ResourceResults[index]
		}
	}
	if refused == nil {
		t.Fatalf("resource results = %+v, want the refused spec's FAILED result", observation.ResourceResults)
	}
	if refused.Phase != "RESOURCE_PHASE_FAILED" || refused.Error == nil {
		t.Fatalf("refused result = %+v", refused)
	}
	// The tracked replica's own result is READY.
	var trackedResult *resourceResultObservation
	for index := range observation.ResourceResults {
		if observation.ResourceResults[index].ResourceID == "container-replica" {
			trackedResult = &observation.ResourceResults[index]
		}
	}
	if trackedResult == nil || trackedResult.Phase != "RESOURCE_PHASE_READY" {
		t.Fatalf("tracked result = %+v, want READY", trackedResult)
	}
}

func TestReadyReplicaIsDemotedAfterConsecutiveProbeFailures(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The probe starts failing: the observed container names no start time, so
	// no start period applies and the plan's 6 retries do.
	flipProbe(probe, false, "connection refused")
	for round := 0; round < planHealthCheckRetries; round++ {
		_ = reconciler.ObserveDetailed()
	}
	// The demotion is applied outside the observer's lock: wait for the
	// failure to land on the replica, not only the optimistic phase.
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 &&
			observation.Replicas[0].Phase == phaseFailed &&
			observation.Replicas[0].Error != nil
	}, "the FAILED demotion after six failed checks")
	statuses := reconciler.ObserveDetailed().Replicas
	if statuses[0].Error.Code != observationHealthCheckTimeoutCode {
		t.Fatalf("code = %q, want the health-check-timeout code", statuses[0].Error.Code)
	}
	// The streak count at demotion time is at least the retries (more
	// observations may land while the async demotion is applied), and the
	// last probe detail rides along.
	if !strings.Contains(statuses[0].Error.Message, "checks in a row") ||
		!strings.Contains(statuses[0].Error.Message, "connection refused") {
		t.Fatalf("message = %q, want the streak and the last probe detail", statuses[0].Error.Message)
	}
}

// TestARestartedContainersReboundPortIsProbedAndRouted pins the defect
// this change fixes: every declared port is published ephemeral and the
// container path's default restart policy restarts containers under
// Docker's own control, so a restart rebinds a NEW host port while the old
// one returns to the ephemeral pool every other replica and listener
// allocates from. The port map was read once (or invalidated by nothing),
// so the health probe kept connecting to the FREED port — a different
// replica's engine could answer there and be reported healthy forever —
// while routing sent the same replica's traffic to the wrong engine. The
// ports now ride with the state on every poll: the probe targets the port
// the container is actually listening on, and the routing-facing
// allocation is the rebound one.
func TestARestartedContainersReboundPortIsProbedAndRouted(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The probe answered on the port the container published at start.
	probe.mu.Lock()
	firstPort := probe.calls[len(probe.calls)-1].hostPort
	probe.mu.Unlock()
	if firstPort != 40000+8080 {
		t.Fatalf("the first probe targeted host port %d, want the start-time published port %d", firstPort, 40000+8080)
	}

	// Docker restarts the container under its own policy: the container
	// comes back on a NEW ephemeral host port, and the old one returns to
	// the pool. The daemon model is rebound exactly as the daemon does it.
	executor.mu.Lock()
	containerID := ""
	for id := range executor.portsByContainerID {
		containerID = id
	}
	executor.mu.Unlock()
	if containerID == "" {
		t.Fatal("the fake published no ports to rebind")
	}
	executor.rebindHostPort(containerID, 43210)

	// The next observation probes the REBOUND port and routes to it: both
	// surfaces refresh with the state, and neither keeps the freed one.
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		if len(observation.Replicas) != 1 || len(observation.Replicas[0].PortAllocations) != 1 {
			return false
		}
		return observation.Replicas[0].PortAllocations[0].HostPort == 43210
	}, "the routing-facing allocation to carry the rebound port")
	probe.mu.Lock()
	lastPort := probe.calls[len(probe.calls)-1].hostPort
	probe.mu.Unlock()
	if lastPort != 43210 {
		t.Fatalf("the probe after the rebind targeted host port %d, want the rebound port 43210: the freed port can belong to another replica", lastPort)
	}

	// The observation's allocation keeps the declared exposure and
	// protocol attached to the fresh port.
	observation := reconciler.ObserveDetailed()
	allocation := observation.Replicas[0].PortAllocations[0]
	if allocation.ContainerPort != 8080 || allocation.Exposure != "INGRESS_EXPOSURE_GATEWAY" ||
		allocation.Protocol != "TRANSPORT_PROTOCOL_TCP" || allocation.HostAddress != "127.0.0.1" {
		t.Fatalf("the rebound allocation = %+v, want the fresh host port with the declared exposure and protocol", allocation)
	}
}

// Every published port names the container publishing it, and every
// container names the model image the held plan runs in it: the two facts
// that put a port and an image on their container's line.
func TestObservationNamesEachPortsContainerAndEachContainersImage(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             &fakeContainerExecutor{},
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})
	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady &&
			len(observation.Replicas[0].Containers) == 1 && len(observation.Replicas[0].PortAllocations) == 1
	}, "the replica to reach READY with its container and port observed")

	replica := reconciler.ObserveDetailed().Replicas[0]
	container := replica.Containers[0]
	if container.Name != "engine" || container.ModelImageID != containerTestModelImageID {
		t.Fatalf("container = %q running %q, want engine running %q", container.Name, container.ModelImageID, containerTestModelImageID)
	}
	if port := replica.PortAllocations[0]; port.ContainerName != "engine" {
		t.Fatalf("port %d names container %q, want engine", port.ContainerPort, port.ContainerName)
	}
}

func TestRestartingContainerIsUnhealthyWithoutAProbe(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// Docker reports the container restarting: UNHEALTHY with the restart
	// policy line, and not probed (it is not listening).
	executor.setContainerState("CONTAINER_STATE_RESTARTING")
	observation := reconciler.ObserveDetailed()
	status := observation.Replicas[0]
	if len(status.Containers) != 1 || status.Containers[0].Health != "CONTAINER_HEALTH_UNHEALTHY" {
		t.Fatalf("containers = %+v, want UNHEALTHY", status.Containers)
	}
	if !strings.Contains(status.Containers[0].StatusMessage, "is restarting under its restart policy") {
		t.Fatalf("message = %q, want the restart-policy line", status.Containers[0].StatusMessage)
	}
}

// TestAttributedVRAMIsReusedWhenOneReadFails: the status's used VRAM is
// this replica's attributed share — its container's host process tree
// joined against the per-PID GPU table — and a failing per-PID read reuses
// the last sample rather than zeroing the share, exactly the way the
// whole-GPU sample is reused.
func TestAttributedVRAMIsReusedWhenOneReadFails(t *testing.T) {
	executor := &fakeContainerExecutor{}
	used := uint64(100) // under the 512 drain threshold during the transition
	sampleErr := error(nil)
	hardwareSample := func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		if sampleErr != nil {
			return nil, nil, sampleErr
		}
		kind := domain.ComputeDeviceKindGPU
		vendor := "nvidia"
		providerDeviceID := "GPU-abc"
		return []domain.ComputeDevice{{
			ComputeDeviceID:  "GPU-abc",
			Kind:             &kind,
			Vendor:           &vendor,
			ProviderDeviceID: &providerDeviceID,
		}}, []domain.ComputeDeviceTelemetry{{
			ComputeDeviceID: "GPU-abc",
			MemoryUsedBytes: &used,
		}}, nil
	}
	// The per-PID table: the replica's container process tree (the fake
	// executor's first container, pid 1001, with a child it spawned) holds
	// the attributed share between them, beside a foreign process the
	// whole-GPU sample also counts.
	attributed := uint64(3072)
	childAttributed := uint64(1024)
	executor.setHostProcessTree("container-1", []int{executor.pidOfContainerIndex(1), 1400})
	processErr := error(nil)
	gpuProcessSampler := func(ctx context.Context) (map[string][]GPUProcessUsage, error) {
		if processErr != nil {
			return nil, processErr
		}
		return map[string][]GPUProcessUsage{
			"GPU-abc": {
				{ProcessID: executor.pidOfContainerIndex(1), UsedMemoryBytes: &attributed},
				{ProcessID: 1400, UsedMemoryBytes: &childAttributed},
				{ProcessID: 4242, UsedMemoryBytes: &used},
			},
		}, nil
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, ""),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                hardwareSample,
		GPUProcessSampler:             gpuProcessSampler,
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The replica's process tree now holds 4096 bytes between its root and
	// the child: the observation carries the attributed share, and the
	// residual names the foreign process's bytes beside it.
	used = 8192
	attributed = 3072
	childAttributed = 1024
	observation := reconciler.ObserveDetailed()
	allocation := observation.Replicas[0].GPUAllocations[0]
	if allocation.VRAMUsedBytes != 4096 {
		t.Fatalf("attributed used VRAM = %d, want 4096", allocation.VRAMUsedBytes)
	}
	if allocation.VRAMUsedByOtherProcessesBytes != 4096 {
		t.Fatalf("other-processes VRAM = %d, want the foreign 4096", allocation.VRAMUsedByOtherProcessesBytes)
	}

	// The next per-PID read fails: the observation reuses the last sample
	// rather than zeroing the share.
	processErr = errSampleFailed
	observation = reconciler.ObserveDetailed()
	if got := observation.Replicas[0].GPUAllocations[0].VRAMUsedBytes; got != 4096 {
		t.Fatalf("attributed used VRAM after a failed read = %d, want the reused 4096", got)
	}
}

// readyHardwareSample is a hardware sample whose one GPU carries the given
// used memory; the drain threshold in gpuSpec is 512, so a value at or
// below it passes.
func readyHardwareSample(used uint64) func(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	providerDeviceID := "GPU-abc"
	return func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return []domain.ComputeDevice{{
			ComputeDeviceID:  "GPU-abc",
			Kind:             &kind,
			Vendor:           &vendor,
			ProviderDeviceID: &providerDeviceID,
		}}, []domain.ComputeDeviceTelemetry{{
			ComputeDeviceID: "GPU-abc",
			MemoryUsedBytes: &used,
		}}, nil
	}
}

// refusedSpec is a spec the validation refuses: an image the revision does
// not list.
func refusedSpec() *platformv1.InferenceServiceReplicaSpec {
	spec := gpuSpec()
	spec.InferenceServiceReplicaId = "refused-replica"
	spec.Execution = heldTestPlan(gpuPlanCompose("registry.example/not-desired:v1@"+containerTestImageDigest), nil)
	return spec
}

var errSampleFailed = errors.New("the hardware sample failed")

func TestReadyReplicaIsDemotedWhenALivenessCouplingStaysFailed(t *testing.T) {
	executor := &fakeContainerExecutor{}
	// The scripted probe answers per (address, port): both containers healthy
	// until the flip, then the coupling's target port fails.
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return true, "200 OK"
	}}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage(), helperTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{livenessCouplingSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the coupled replica to reach READY")

	// The target stops answering: the coupling allows 3 consecutive
	// failures, so the third failing observation demotes the replica.
	probe.mu.Lock()
	probe.answer = func(call probeCall) (bool, string) {
		if call.hostPort == 48090 { //nolint:gosec // the fake publishes container port 8090 at host port 48090
			return false, "connection refused"
		}
		return true, "200 OK"
	}
	probe.mu.Unlock()
	for round := 0; round < 3; round++ {
		_ = reconciler.ObserveDetailed()
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 &&
			observation.Replicas[0].Phase == phaseFailed &&
			observation.Replicas[0].Error != nil
	}, "the FAILED demotion after the coupling stays failed")
	statuses := reconciler.ObserveDetailed().Replicas
	if statuses[0].Error.Code != livenessCouplingFailedCode {
		t.Fatalf("code = %q, want the liveness-coupling-failed code", statuses[0].Error.Code)
	}
	if !strings.Contains(statuses[0].Error.Message, "liveness coupling") ||
		!strings.Contains(statuses[0].Error.Message, "connection refused") {
		t.Fatalf("message = %q, want the coupling and the last probe detail", statuses[0].Error.Message)
	}
}

func TestALivenessCouplingBlipDoesNotDemoteTheReplica(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := &fakeHealthProbe{answer: func(call probeCall) (bool, string) {
		return true, "200 OK"
	}}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})
	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage(), helperTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{livenessCouplingSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the coupled replica to reach READY")

	// One failing observation, then healthy again: the streak resets and the
	// replica stays READY.
	probe.mu.Lock()
	probe.answer = func(call probeCall) (bool, string) {
		if call.hostPort == 48090 { //nolint:gosec // the fake publishes container port 8090 at host port 48090
			return false, "connection refused"
		}
		return true, "200 OK"
	}
	probe.mu.Unlock()
	_ = reconciler.ObserveDetailed()
	probe.mu.Lock()
	probe.answer = func(call probeCall) (bool, string) {
		return true, "200 OK"
	}
	probe.mu.Unlock()
	_ = reconciler.ObserveDetailed()
	observation := reconciler.ObserveDetailed()
	if len(observation.Replicas) != 1 || observation.Replicas[0].Phase != PhaseReady {
		t.Fatalf("phase = %q, want READY after a single coupling blip", observation.Replicas[0].Phase)
	}
}

// TestWaitForDemotionsAwaitsTheFailedRowLanding pins the join: the
// demotion's application (the FAILED row, the error report, the event)
// once ran fire-and-forget, so a caller that needed the row landed polled
// the observation for it. WaitForDemotions receives from the drained
// channel instead — the completion the reconciler owns, no clock between.
func TestWaitForDemotionsAwaitsTheFailedRowLanding(t *testing.T) {
	executor := &fakeContainerExecutor{}
	probe := scriptedProbe(true, "200 OK")
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   probe,
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                readyHardwareSample(100),
	})

	if err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{gpuSpec()},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		observation := reconciler.ObserveDetailed()
		return len(observation.Replicas) == 1 && observation.Replicas[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The probe fails six checks in a row: the last observation queues the
	// demotion, and the join awaits its application.
	flipProbe(probe, false, "connection refused")
	for round := 0; round < planHealthCheckRetries; round++ {
		_ = reconciler.ObserveDetailed()
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelWait()
	if err := reconciler.WaitForDemotions(waitCtx); err != nil {
		t.Fatalf("WaitForDemotions() = %v, want the queued demotions awaited", err)
	}
	// The application has landed: the tracked replica carries the FAILED
	// phase now, with no polling between the join and the assertion.
	statuses := reconciler.ObserveDetailed().Replicas
	if len(statuses) != 1 || statuses[0].Phase != phaseFailed || statuses[0].Error == nil {
		t.Fatalf("statuses = %+v, want the FAILED demotion landed after the join", statuses)
	}
}
