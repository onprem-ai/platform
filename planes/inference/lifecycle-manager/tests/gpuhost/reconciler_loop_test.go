//go:build gpuhost && linux

// The plane-level reconciler-integration loop: one busybox httpd replica
// with a GPU device request driven through the real ReplicaReconciler
// against this machine's real Docker Engine and real NVIDIA GPU — PENDING
// to READY, a replacement through stop and drain (a fresh container, the
// predecessor gone from the daemon), adoption by a fresh lifecycle manager
// over the same local state, and a clean undeploy that leaves no container,
// network, or row behind. The management stream is deliberately not wired
// here: the loop this pins is the reconciler's own, and the stream-driven
// deploy is e2e_test.go's.
package gpuhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// loopReplicaID and loopServiceID name the one replica this loop drives.
const (
	loopReplicaID = "gpuhost-loop-replica"
	loopServiceID = "gpuhost-loop-service"
)

// loopWeightDirectory is the model-weight directory the replica mounts and
// serves, and loopDrainThreshold is the drain policy's foreign-memory
// ceiling — the e2e's pair, with the same skip-when-occupied guard in front
// of it.
const (
	loopWeightDirectory = "onprem-ai/org--model"
	loopDrainThreshold  = 8 << 30
)

// loopReplicaSpec builds the replica the whole loop runs on: busybox httpd
// serving the mounted weight directory on a gateway-published port, with a
// full-GPU request and a health probe, run as the held deployment plan
// execution names. A non-nil restartedAt marks the spec as a replacement
// of itself.
func loopReplicaSpec(
	execution *platformv1.InferenceServiceReplicaSpec_DeploymentPlan,
	gpuUUID string,
	restartedAt *timestamppb.Timestamp,
) *platformv1.InferenceServiceReplicaSpec {
	return &platformv1.InferenceServiceReplicaSpec{
		InferenceServiceReplicaId: loopReplicaID,
		InferenceServiceId:        loopServiceID,
		ModelWeightDirectories:    []string{loopWeightDirectory},
		Gpu: &platformv1.GpuRequest{
			Mode:      platformv1.GpuMode_GPU_MODE_FULL,
			DeviceIds: []string{gpuUUID},
		},
		Transition: &platformv1.ReplicaTransitionPolicy{
			GpuDrain: &platformv1.GpuDrainPolicy{
				MaximumUsedVramBytes: loopDrainThreshold,
				StableFor:            durationpb.New(time.Second),
				Timeout:              durationpb.New(60 * time.Second),
				PollInterval:         durationpb.New(100 * time.Millisecond),
			},
		},
		RestartedAt: restartedAt,
		Execution:   execution,
	}
}

// loopDesiredState builds one revision of the loop: the weight directory
// and the pinned image the replica resolves against, plus the replica
// itself — nil for the undeploy revision that drops it.
func loopDesiredState(revision uint64, inferenceNodeID string, replica *platformv1.InferenceServiceReplicaSpec) *platformv1.DesiredState {
	desired := &platformv1.DesiredState{
		DesiredStateRevision: revision,
		InferenceNodeId:      inferenceNodeID,
		ModelWeights: []*platformv1.ModelWeightSpec{{
			ModelWeightsCacheKey: "org--model",
			Source: &platformv1.CachedFileSetSource{
				Provider: &platformv1.CachedFileSetSource_OnpremAi{
					OnpremAi: &platformv1.OnpremAiModelSource{Repository: "org--model"},
				},
			},
		}},
		ModelImages: []*platformv1.ModelImageSpec{{
			ModelImageId:   busyboxReference,
			ImageReference: busyboxReference,
			ExpectedDigest: busyboxDigest,
			Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
		}},
	}
	if replica != nil {
		desired.InferenceServiceReplicas = []*platformv1.InferenceServiceReplicaSpec{replica}
	}
	return desired
}

// loopContainerID reads the one container the replica's row records,
// failing with the rows it found when there is not exactly one.
func loopContainerID(t *testing.T, store *state.Store) string {
	t.Helper()
	rows, err := store.ListInferenceServiceReplicaContainers(context.Background(), loopReplicaID)
	if err != nil {
		t.Fatalf("could not list the replica's container rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the replica's container rows = %+v, want exactly one", rows)
	}
	return rows[0].ContainerID
}

// TestAReplicaStartsIsReplacedAndSurvivesALifecycleManagerRestart is the
// deploy / replace / restart / undeploy loop the retirement plan's Stage 2
// names: every step against the real daemon and the real GPU, the local
// state carried across the restart exactly the way a machine reboot of the
// lifecycle manager carries it.
func TestAReplicaStartsIsReplacedAndSurvivesALifecycleManagerRestart(t *testing.T) {
	requireGPUHost(t)
	devices := discoverNvidiaDevices(t)
	docker := dialDocker(t)
	sweepGPUHostLeftovers(t, docker)
	t.Cleanup(func() { sweepGPUHostLeftovers(t, docker) })

	gpuUUID := firstGPUUUID(devices)
	ctx := context.Background()

	// The pinned busybox image the replica launches with.
	busyboxPinned := busyboxReference + "@" + busyboxDigest
	if _, err := docker.InspectImage(ctx, busyboxPinned); err != nil {
		if _, pullErr := docker.PullImage(ctx, busyboxPinned); pullErr != nil {
			t.Fatalf("could not ensure the pinned busybox image: %v", pullErr)
		}
	}

	// The model-weight directory the replica mounts and serves.
	weightsRoot := filepath.Join(t.TempDir(), "model-weights")
	weights := filepath.Join(weightsRoot, "onprem-ai", "org--model")
	if err := os.MkdirAll(weights, 0o755); err != nil {
		t.Fatalf("could not create the model-weight directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(weights, "index.html"),
		[]byte("<html><body>ready</body></html>\n"), 0o644); err != nil {
		t.Fatalf("could not write the model-weight index: %v", err)
	}

	// One data directory and one database shared by both lifecycle
	// managers: the restart must adopt what the first manager left
	// running, not start over.
	dataDirectory := t.TempDir()
	// The plan store both lifecycle managers read, in the shared data
	// directory as the composition places it.
	deploymentPlans := deploymentplans.NewStore(dataDirectory)
	execution := heldBusyboxPlan(t, deploymentPlans, gpuUUID, loopWeightDirectory)
	stateStore, err := state.Open(filepath.Join(dataDirectory, "inference-node.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer stateStore.Close()
	inferenceNodeID, err := stateStore.Initialize(ctx, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// The hardware registry: the real NVML sample for the drain and the
	// GPU resolution.
	registry := hardware.NewRegistry(stateStore.ResolveComputeDeviceIdentities, nil, nvidia.NewProvider(nil, nil))
	if _, err := registry.Initialize(ctx); err != nil {
		t.Fatalf("hardware discovery failed on this opted-in host: %v", err)
	}
	defer func() { _ = registry.Close(ctx) }()

	// The environmental precondition, the e2e's guard: the drain refuses a
	// GPU another process occupies, and a busy GPU is a resource fact of
	// this machine, not a defect.
	if used := foreignGPUMemoryInUse(t, registry, gpuUUID); used > loopDrainThreshold {
		t.Skipf("this machine's GPU %s currently has %.1f GiB of its memory in use by processes this inference node did not start; the drain policy correctly refuses to take it, so the replace/restart loop needs the GPU free (the deploy e2e, the executor, image, and verification tests still exercise the GPU as it is)",
			gpuUUID, float64(used)/(1<<30))
	}

	// The executor over the real daemon, reading the pinned references the
	// way the composition root does. Kept for the leftover backstop below.
	pinnedReferences := func() map[string]string {
		return map[string]string{busyboxReference: busyboxPinned}
	}
	executor := newE2EContainerExecutor(t, docker, devices, weightsRoot,
		inferenceNodeID, pinnedReferences)

	// Never leave a container or network on the operator's machine: the
	// undeploy below is the graceful path, and this is the backstop for a
	// failure (or a skip) that never reaches it. The containers carry this
	// run's own node identity, so the sweep can only touch this test's.
	t.Cleanup(func() {
		owned, err := executor.ListOwnedContainers(ctx)
		if err != nil {
			t.Fatalf("could not list this test's leftover containers: %v", err)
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
		ownedNetworks, err := executor.ListOwnedNetworks(ctx)
		if err != nil {
			t.Fatalf("could not list this test's leftover networks: %v", err)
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

	// The build closure: one lifecycle manager over the shared state,
	// with the full seam set — the readiness fixture states the weight
	// directory directly (no license key in a test), the hardware sample
	// is the registry's, and the health probe probes the published port.
	build := func() *reconciliation.ReplicaReconciler {
		reconciler := reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
			DeploymentPlans:               deploymentPlans,
			ModelWeightsRoot:              func() string { return weightsRoot },
			Store:                         stateStore,
			ContainerExecutor:             executor,
			HealthProbe:                   reconciliation.NewHostHealthProbe(),
			HardwareSample:                e2eHardwareSample(registry),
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
		return reconciler
	}

	// Deploy: revision 1 starts the replica and drives it to READY.
	first := build()
	if err := first.Reconcile(ctx, loopDesiredState(1, inferenceNodeID, loopReplicaSpec(execution, gpuUUID, nil))); err != nil {
		t.Fatalf("the deploy reconcile failed: %v", err)
	}
	waitUntil(t, "the replica to reach READY", 180*time.Second, func() bool {
		statuses := first.Observe()
		return len(statuses) == 1 && statuses[0].Phase == reconciliation.PhaseReady
	})
	statuses := first.Observe()
	if len(statuses[0].GPUAllocations) != 1 ||
		statuses[0].GPUAllocations[0].GPUUUID != gpuUUID {
		t.Fatalf("the GPU allocations = %+v, want the requested GPU", statuses[0].GPUAllocations)
	}
	if len(statuses[0].PortAllocations) != 1 || statuses[0].PortAllocations[0].HostAddress != "127.0.0.1" {
		t.Fatalf("the port allocations = %+v, want one published on the loopback", statuses[0].PortAllocations)
	}
	if len(statuses[0].Containers) != 1 ||
		statuses[0].Containers[0].State != reconciliation.ContainerStateRunning ||
		statuses[0].Containers[0].Health != reconciliation.ContainerHealthHealthy {
		t.Fatalf("the containers = %+v, want one running and healthy", statuses[0].Containers)
	}
	firstContainerID := loopContainerID(t, stateStore)

	// Replace: revision 2 carries restarted_at, so the same replica is
	// replaced by itself — the predecessor is stopped and removed, the GPU
	// drained, a fresh container started, READY reached again.
	restartedAt := timestamppb.New(time.Unix(1_800_000_000, 0))
	if err := first.Reconcile(ctx, loopDesiredState(2, inferenceNodeID, loopReplicaSpec(execution, gpuUUID, restartedAt))); err != nil {
		t.Fatalf("the replacement reconcile failed: %v", err)
	}
	waitUntil(t, "the replacement to reach READY", 180*time.Second, func() bool {
		statuses := first.Observe()
		return len(statuses) == 1 && statuses[0].Phase == reconciliation.PhaseReady
	})
	secondContainerID := loopContainerID(t, stateStore)
	if secondContainerID == firstContainerID {
		t.Fatalf("the replacement kept container %s, want a fresh container", secondContainerID)
	}
	if _, err := docker.InspectContainer(ctx, firstContainerID); err == nil {
		t.Fatalf("the predecessor container %s is still on this host's Docker", firstContainerID)
	} else if _, notFound := err.(*containers.DockerNotFoundError); !notFound {
		t.Fatalf("inspecting the predecessor container failed unexpectedly: %v", err)
	}

	// Restart: a fresh lifecycle manager over the same local state adopts
	// what is running — the survivor keeps its container, and replaying
	// the same revision starts nothing.
	second := build()
	if err := second.Initialize(ctx); err != nil {
		t.Fatalf("the adoption sweep failed: %v", err)
	}
	adopted := second.Observe()
	if len(adopted) != 1 || adopted[0].Phase != reconciliation.PhaseReady {
		t.Fatalf("the statuses after adoption = %+v, want the survivor READY", adopted)
	}
	if len(adopted[0].Containers) != 1 || adopted[0].Containers[0].State != reconciliation.ContainerStateRunning {
		t.Fatalf("the containers after adoption = %+v, want the survivor running", adopted[0].Containers)
	}
	if err := second.Reconcile(ctx, loopDesiredState(2, inferenceNodeID, loopReplicaSpec(execution, gpuUUID, restartedAt))); err != nil {
		t.Fatalf("the replayed reconcile failed: %v", err)
	}
	waitUntil(t, "the replayed revision to settle READY", 60*time.Second, func() bool {
		statuses := second.Observe()
		return len(statuses) == 1 && statuses[0].Phase == reconciliation.PhaseReady
	})
	if id := loopContainerID(t, stateStore); id != secondContainerID {
		t.Fatalf("the replay restarted the replica: container %s, want the survivor %s", id, secondContainerID)
	}

	// Undeploy: revision 3 drops the replica; the container and network
	// leave the daemon, and no row survives.
	if err := second.Reconcile(ctx, loopDesiredState(3, inferenceNodeID, nil)); err != nil {
		t.Fatalf("the undeploy reconcile failed: %v", err)
	}
	waitUntil(t, "the replica to leave the node", 60*time.Second, func() bool {
		return len(second.Observe()) == 0
	})
	rows, err := stateStore.ListInferenceServiceReplicas(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("the persisted replica rows after the undeploy = %+v (err %v), want none", rows, err)
	}
	waitUntil(t, "the daemon to hold no container of this replica", 60*time.Second, func() bool {
		owned, err := executor.ListOwnedContainers(ctx)
		return err == nil && len(owned) == 0
	})
	ownedNetworks, err := executor.ListOwnedNetworks(ctx)
	if err != nil || len(ownedNetworks) != 0 {
		t.Fatalf("leftover networks after the undeploy: %v (%v)", ownedNetworks, err)
	}
}
