//go:build gpuhost && linux

// The real-hardware GPU attribution test, manually triggered like the rest
// of this tier (ONPREMAI_RUN_GPU_HOST_TESTS=1): the busybox GPU replica
// from the reconciler loop, observed through the real Docker inspect and
// the real NVML per-PID tables, so the attribution join is proven on live
// hardware — the container's own process id from the daemon, the join
// against the driver's tables, and the per-card residual beside whatever
// this machine's other processes hold. busybox opens no CUDA context, so
// the honest attributed share of that replica is zero and the whole-GPU
// used falls to the residual: exactly what the assertions pin.
package gpuhost

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// gpuhostProcessSampler adapts the real NVIDIA provider's per-PID scan to
// the reconciler's attribution seam — the test-tier twin of the
// composition root's adapter in cmd/onprem-ai-node, wired over this test's own
// provider instance and detection.
func gpuhostProcessSampler(
	provider *nvidia.Provider,
	detection hardware.ProviderDetection,
) reconciliation.GPUProcessSampler {
	return func(ctx context.Context) (map[string][]reconciliation.GPUProcessUsage, error) {
		scan, err := provider.InspectDeviceProcesses(ctx, detection)
		if err != nil {
			return nil, err
		}
		processes := map[string][]reconciliation.GPUProcessUsage{}
		for _, observation := range scan.Processes {
			processes[observation.ComputeDeviceID] = append(processes[observation.ComputeDeviceID],
				reconciliation.GPUProcessUsage{
					ProcessID:                         observation.ProcessID,
					UsedMemoryBytes:                   observation.UsedDeviceMemoryBytes,
					SMUtilizationPercent:              observation.SMUtilizationPercent,
					MemoryBandwidthUtilizationPercent: observation.MemoryBandwidthUtilizationPercent,
					EncoderUtilizationPercent:         observation.EncoderUtilizationPercent,
					DecoderUtilizationPercent:         observation.DecoderUtilizationPercent,
				})
		}
		return processes, nil
	}
}

// TestGPUAttributionJoinsTheRealDockerAndNVMLTables is the manual
// real-hardware attribution test: one busybox GPU replica through the real
// stack, its status observed with the per-PID seam wired, asserting the
// join's three facts on live hardware — the container's process id comes
// from the daemon's own inspect and is alive on this machine, the
// replica's attributed share is what the driver's tables say its process
// holds (zero for busybox, an honest zero), and the residual names the
// memory this machine's other processes hold.
func TestGPUAttributionJoinsTheRealDockerAndNVMLTables(t *testing.T) {
	requireGPUHost(t)
	nvidiaProvider := nvidia.NewProvider(nil, nil)
	detection := nvidiaProvider.Probe(context.Background())
	if !detection.Usable() {
		t.Skipf("the NVIDIA provider is not usable on this opted-in GPU host: %s",
			hardware.DetectionHeadline(detection))
	}
	defer func() { _ = nvidiaProvider.Close(context.Background()) }()
	observations, err := nvidiaProvider.Discover(context.Background(), detection)
	if err != nil || len(observations) == 0 {
		t.Skipf("the NVIDIA provider discovered no GPUs (err %v); nothing to attribute on", err)
	}
	devices := make([]domain.ComputeDevice, 0, len(observations))
	for _, observation := range observations {
		computeDeviceID := ""
		if observation.ComputeDeviceID != nil {
			computeDeviceID = *observation.ComputeDeviceID
		}
		devices = append(devices, observation.ToComputeDevice(computeDeviceID))
	}
	gpuUUID := firstGPUUUID(devices)

	// The hardware registry over the same provider: the whole-GPU sample
	// the residual is measured from.
	registry := hardware.NewRegistry(nil, nil, nvidiaProvider)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("hardware discovery failed on this opted-in host: %v", err)
	}
	defer func() { _ = registry.Close(context.Background()) }()

	docker := dialDocker(t)
	sweepGPUHostLeftovers(t, docker)
	t.Cleanup(func() { sweepGPUHostLeftovers(t, docker) })

	// The pinned busybox image and the served weight directory, the loop
	// test's pair.
	busyboxPinned := busyboxReference + "@" + busyboxDigest
	ctx := context.Background()
	if _, err := docker.InspectImage(ctx, busyboxPinned); err != nil {
		if _, pullErr := docker.PullImage(ctx, busyboxPinned); pullErr != nil {
			t.Fatalf("could not ensure the pinned busybox image: %v", pullErr)
		}
	}
	weightsRoot := filepath.Join(t.TempDir(), "model-weights")
	weights := filepath.Join(weightsRoot, "onprem-ai", "org--model")
	if err := os.MkdirAll(weights, 0o755); err != nil {
		t.Fatalf("could not create the model-weight directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(weights, "index.html"),
		[]byte("<html><body>ready</body></html>\n"), 0o644); err != nil {
		t.Fatalf("could not write the model-weight index: %v", err)
	}

	// This test's own node identity, so its leftovers are swept by its own
	// backstop below and never confused with the suite's other objects.
	const attributionNodeID = "gpuhost-attribution-node"
	executor := newE2EContainerExecutor(t, docker, devices, weightsRoot,
		attributionNodeID, func() map[string]string {
			return map[string]string{busyboxReference: busyboxPinned}
		})
	t.Cleanup(func() {
		owned, listErr := executor.ListOwnedContainers(ctx)
		if listErr != nil {
			t.Fatalf("could not list this test's leftover containers: %v", listErr)
		}
		for _, leftover := range owned {
			containerID := leftover.ContainerID
			if containerID == "" {
				continue
			}
			if err := docker.RemoveContainer(ctx, containerID, true); err != nil {
				t.Fatalf("could not remove this test's leftover container %s: %v", containerID, err)
			}
		}
		ownedNetworks, listErr := executor.ListOwnedNetworks(ctx)
		if listErr != nil {
			t.Fatalf("could not list this test's leftover networks: %v", listErr)
		}
		for _, leftover := range ownedNetworks {
			networkID := leftover.NetworkID
			if networkID == "" {
				continue
			}
			if err := docker.RemoveNetwork(ctx, networkID); err != nil {
				t.Fatalf("could not remove this test's leftover network %s: %v", networkID, err)
			}
		}
	})

	deploymentPlans := deploymentplans.NewStore(t.TempDir())
	reconciler := reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
		DeploymentPlans:               deploymentPlans,
		ModelWeightsRoot:              func() string { return weightsRoot },
		ContainerExecutor:             executor,
		HealthProbe:                   reconciliation.NewHostHealthProbe(),
		HardwareSample:                e2eHardwareSample(registry),
		GPUProcessSampler:             gpuhostProcessSampler(nvidiaProvider, detection),
		TransitionPollIntervalSeconds: 0.05,
		ArtifactReadiness: func(ctx context.Context) (reconciliation.ArtifactReadiness, error) {
			return reconciliation.ArtifactReadiness{
				ModelWeightDirectories: map[string]string{loopWeightDirectory: "RESOURCE_PHASE_READY"},
				ModelWeightMessages:    map[string]string{loopWeightDirectory: ""},
				ModelImages:            map[string]string{busyboxReference: "RESOURCE_PHASE_READY"},
				ModelImageMessages:     map[string]string{busyboxReference: ""},
			}, nil
		},
	})

	spec := loopReplicaSpec(heldBusyboxPlan(t, deploymentPlans, gpuUUID, loopWeightDirectory), gpuUUID, timestamppb.New(time.Unix(1_800_000_000, 0)))
	if err := reconciler.Reconcile(ctx, loopDesiredState(1, attributionNodeID, spec)); err != nil {
		t.Fatalf("the deploy reconcile failed: %v", err)
	}
	waitUntil(t, "the replica to reach READY", 180*time.Second, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == reconciliation.PhaseReady
	})

	statuses := reconciler.Observe()
	if len(statuses) != 1 || len(statuses[0].Containers) != 1 {
		t.Fatalf("the statuses = %+v, want one replica with one container", statuses)
	}
	// The join's first fact: the container's process id came from the
	// daemon's own inspect — a live pid on this machine.
	containerPID := statuses[0].Containers[0].Pid
	if containerPID <= 0 {
		t.Fatalf("the container status = %+v, want the daemon's own process id for it", statuses[0].Containers)
	}
	if err := syscall.Kill(containerPID, 0); err != nil {
		t.Fatalf("the container's process %d is not alive on this host: %v", containerPID, err)
	}
	// The join's first fact, treewise: the inspect also carries the
	// container's full host process tree, walked from that root through
	// the real kernel children files — the root itself is in it, beside
	// whatever the container's init spawned (busybox spawns nothing beyond
	// its init, so the root alone is the honest live shape here — the same
	// walk a vLLM container would return a multi-process tree for).
	hostProcessTree := statuses[0].Containers[0].HostProcessTree
	treeCarriesRoot := false
	for _, processID := range hostProcessTree {
		if processID == containerPID {
			treeCarriesRoot = true
		}
	}
	if !treeCarriesRoot {
		t.Fatalf("the container's host process tree = %v, want the daemon's own process %d in it",
			hostProcessTree, containerPID)
	}

	// The join's second and third facts, read against the live card: the
	// replica's attributed share (busybox holds no CUDA context, so the
	// driver's tables name none of its process — an honest zero) and the
	// residual, which then carries the whole-GPU used sample's memory.
	observation := reconciler.ObserveDetailed()
	if len(observation.Replicas) != 1 || len(observation.Replicas[0].GPUAllocations) != 1 {
		t.Fatalf("the observation = %+v, want one replica with one GPU allocation", observation)
	}
	allocation := observation.Replicas[0].GPUAllocations[0]
	if allocation.GPUUUID != gpuUUID {
		t.Fatalf("the allocation's GPU = %q, want %q", allocation.GPUUUID, gpuUUID)
	}
	if allocation.VRAMUsedBytes != 0 {
		t.Fatalf("the attributed used = %d, want the honest zero of a process holding no CUDA context", allocation.VRAMUsedBytes)
	}
	wholeUsed := foreignGPUMemoryInUse(t, registry, gpuUUID)
	if wholeUsed < 0 {
		t.Fatalf("the whole-GPU used sample = %d", wholeUsed)
	}
	if uint64(wholeUsed) < allocation.VRAMUsedByOtherProcessesBytes {
		t.Fatalf("the residual %d exceeds the whole-GPU used %d", allocation.VRAMUsedByOtherProcessesBytes, wholeUsed)
	}
	t.Logf("gpu attribution on %s: container pid %d (host process tree %v), attributed 0 (no CUDA context), residual %d of %d whole-GPU used",
		gpuUUID, containerPID, hostProcessTree, allocation.VRAMUsedByOtherProcessesBytes, wholeUsed)
}
