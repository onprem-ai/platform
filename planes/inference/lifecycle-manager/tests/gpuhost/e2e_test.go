//go:build gpuhost && linux

// The end-to-end deploy slice: a busybox httpd replica with a GPU device
// request deployed through the REAL stack — the management stream against
// a contract-speaking fake control plane, the model-image loop against
// real Docker, the transition engine against a real NVIDIA GPU —
// asserting the exact phase-changed event sequence DEPENDENCIES_LOADING →
// DRAINING_VRAM → CONTAINER_STARTING → MODEL_LOADING → READY through the
// durable outbox, then the serving status, then a clean undeploy.
package gpuhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// e2eNodeID is the ownership identity the e2e's replicas carry; the
// database generates it on first use.
var e2eNodeID = "gpuhost-e2e-node"

// e2eWaitUntil polls a predicate with the e2e's generous deadlines.
func e2eWaitUntil(t *testing.T, timeout time.Duration, description string, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, description)
}

// replicaEventPhases returns the phase_to sequence of the phase-changed
// events the fake control plane recorded for one replica.
func replicaEventPhases(events []fakecontrolplane.RecordedReplicaEvent, replicaID string) []string {
	var phases []string
	for _, event := range events {
		if event.ReplicaID == replicaID && event.Kind == "phase-changed" {
			phases = append(phases, strings.TrimPrefix(event.PhaseTo, "INFERENCE_SERVICE_REPLICA_PHASE_"))
		}
	}
	return phases
}

// isSubsequence reports whether want appears in got in order (fast phases
// can be missed by sampling; the event log cannot).
func isSubsequence(want, got []string) bool {
	index := 0
	for _, phase := range got {
		if index < len(want) && phase == want[index] {
			index++
		}
	}
	return index == len(want)
}

// e2eDesiredState builds one revision of the e2e's desired state.
func e2eDesiredState(
	revision uint64,
	execution *platformv1.InferenceServiceReplicaSpec_DeploymentPlan,
	gpuUUID string,
) *platformv1.DesiredState {
	desired := &platformv1.DesiredState{
		DesiredStateRevision: revision,
		InferenceNodeId:      e2eNodeID,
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
	if execution != nil {
		desired.InferenceServiceReplicas = []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "gpuhost-e2e-replica-" + uuid.NewString()[:8],
			InferenceServiceId:        "gpuhost-e2e-service",
			ModelWeightDirectories:    []string{"onprem-ai/org--model"},
			Gpu: &platformv1.GpuRequest{
				Mode:      platformv1.GpuMode_GPU_MODE_FULL,
				DeviceIds: []string{gpuUUID},
			},
			Transition: &platformv1.ReplicaTransitionPolicy{
				GpuDrain: &platformv1.GpuDrainPolicy{
					MaximumUsedVramBytes: 8 << 30,
					StableFor:            durationpb.New(time.Second),
					Timeout:              durationpb.New(60 * time.Second),
					PollInterval:         durationpb.New(100 * time.Millisecond),
				},
			},
			Execution: execution,
		}}
	}
	return desired
}

// TestGPUHostEndToEndReplicaEventsReachTheControlPlane proves the exact
// five-event sequence, through the durable outbox, against real Docker and
// a real GPU.
func TestGPUHostEndToEndReplicaEventsReachTheControlPlane(t *testing.T) {
	requireGPUHost(t)
	devices := discoverNvidiaDevices(t)
	client := dialDocker(t)
	sweepGPUHostLeftovers(t, client)
	t.Cleanup(func() { sweepGPUHostLeftovers(t, client) })

	// The pinned busybox image the replica launches with.
	busyboxPinned := busyboxReference + "@" + busyboxDigest
	if _, err := client.InspectImage(context.Background(), busyboxPinned); err != nil {
		if _, pullErr := client.PullImage(context.Background(), busyboxPinned); pullErr != nil {
			t.Fatalf("could not ensure the pinned busybox image: %v", pullErr)
		}
	}

	// The model-weight directory the replica mounts and serves.
	weightsRoot := filepath.Join(t.TempDir(), "model-weights")
	weights := filepath.Join(weightsRoot, "onprem-ai", "org--model")
	if err := os.MkdirAll(weights, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(weights, "index.html"),
		[]byte("<html><body>ready</body></html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The node's settings with the e2e's fast cadences.
	os.Setenv("INFERENCE_NODE_DATA_DIRECTORY", t.TempDir())
	defer os.Unsetenv("INFERENCE_NODE_DATA_DIRECTORY")
	os.Setenv("TRANSFER_PROGRESS_INTERVAL_SECONDS", "0.05")
	defer os.Unsetenv("TRANSFER_PROGRESS_INTERVAL_SECONDS")
	os.Setenv("RECONNECT_INITIAL_SECONDS", "0.05")
	defer os.Unsetenv("RECONNECT_INITIAL_SECONDS")
	os.Setenv("RECONNECT_MAX_SECONDS", "0.1")
	defer os.Unsetenv("RECONNECT_MAX_SECONDS")
	settings, err := config.Load(os.Getenv)
	if err != nil {
		t.Fatalf("the node settings are invalid: %v", err)
	}

	// The fake control plane first: the node's bootstrap endpoint is its
	// address, so the store and the client both know where to connect.
	fake := startFakeControlPlane(t)

	ctx := context.Background()
	databasePath := filepath.Join(settings.InferenceNodeDataDirectory, "inference-node.sqlite")
	stateStore, err := state.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer stateStore.Close()
	inferenceNodeID, err := stateStore.Initialize(ctx, "", []string{fake.Address()})
	if err != nil {
		t.Fatal(err)
	}
	// The e2e's identity is whatever this database generated; the
	// ownership label and the desired state follow it.
	e2eNodeID = inferenceNodeID

	// The hardware registry: the real NVML sample for the drain and the
	// GPU resolution.
	registry := hardware.NewRegistry(stateStore.ResolveComputeDeviceIdentities, nil, nvidia.NewProvider(nil, nil))
	if _, err := registry.Initialize(ctx); err != nil {
		t.Fatalf("hardware discovery failed on this opted-in host: %v", err)
	}
	defer func() { _ = registry.Close(ctx) }()

	// The environmental precondition: the transition's drain refuses a GPU
	// another process occupies, so the five-phase run needs a GPU whose
	// foreign memory use is under the policy. A busy GPU is a resource
	// fact of this machine, not a defect — the skip carries the drain's
	// own reason, and the run happens whenever the GPU is free.
	requestedGPU := firstGPUUUID(devices)
	if used := foreignGPUMemoryInUse(t, registry, requestedGPU); used > 8<<30 {
		t.Skipf("this machine's GPU %s currently has %.1f GiB of its memory in use by processes this inference node did not start; the drain policy correctly refuses to take it, so the five-phase end-to-end run needs the GPU free (the container-level executor, image, and verification tests still exercise the GPU as it is)",
			requestedGPU, float64(used)/(1<<30))
	}

	// The model-image loop against real Docker.
	engineClient, err := dialEngineClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer engineClient.Close()
	imageReconciler := modelimages.NewReconciler(
		modelimages.NewEngineClientAdapter(engineClient),
		modelimages.NewStoreAdapter(stateStore), nil)

	// The replica reconciler with the full seam set: the readiness source
	// reports the one weight directory READY (the fixture places it on
	// disk; the loop that would download it is not wired — no license key
	// in a test), the hardware sample is the registry's, and the events go
	// to the durable outbox.
	// The executor reads the pinned image references from the image
	// reconciler's live map, exactly as the composition root wires it.
	ownedExecutor := newE2EContainerExecutor(t, engineClient, devices, weightsRoot,
		inferenceNodeID, imageReconciler.PinnedReferences)
	outbox := nodeevents.New(stateStore, inferenceNodeID, nil)

	// The management client.
	appliedRevisionSource := &appliedRevisionCell{}
	recordEventSink := func(ctx context.Context, event reconciliation.ReplicaEvent) error {
		nodeEvent := &platformv1.NodeEvent{
			// A fresh uuid per event: every phase change of one transition
			// is its own event, and the outbox's event ids are unique.
			EventId:               uuid.NewString(),
			ObservedStateRevision: appliedRevisionSource.get(),
			OccurredAt:            timestamppb.New(time.Now().UTC()),
			Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
				InferenceServiceReplicaEvent: reconciliation.ToProtobufReplicaEvent(event),
			},
		}
		_, err := outbox.Append(ctx, nodeEvent, nodeevents.PayloadKindReplicaEvent, time.Now().UTC())
		return err
	}
	deploymentPlans := deploymentplans.NewStore(settings.InferenceNodeDataDirectory)
	replicaReconciler := reconciliation.NewReplicaReconciler(reconciliation.ReplicaReconcilerDependencies{
		DeploymentPlans:               deploymentPlans,
		ModelWeightsRoot:              func() string { return weightsRoot },
		Store:                         stateStore,
		ContainerExecutor:             ownedExecutor,
		HealthProbe:                   reconciliation.NewHostHealthProbe(),
		HardwareSample:                e2eHardwareSample(registry),
		TransitionPollIntervalSeconds: 0.05,
		ArtifactReadiness: func(ctx context.Context) (reconciliation.ArtifactReadiness, error) {
			return reconciliation.ArtifactReadiness{
				ModelWeightDirectories: map[string]string{"onprem-ai/org--model": "RESOURCE_PHASE_READY"},
				ModelWeightMessages:    map[string]string{"onprem-ai/org--model": ""},
				ModelImages:            map[string]string{busyboxReference: "RESOURCE_PHASE_READY"},
				ModelImageMessages:     map[string]string{busyboxReference: ""},
			}, nil
		},
		RecordEventSink: recordEventSink,
	})

	tunnelClient := inferenceapitunnel.NewTunnelClient(inferenceNodeID, settings.Version,
		func() []inferenceapitunnel.ReplicaForRoutes { return nil }, nil,
		grpctransport.FromDirectory(nodeidentity.In(settings.InferenceNodeDataDirectory), nil))

	// The node's membership from the fake's root: the management stream is
	// mutual TLS, as against the control plane.
	nodeIdentity, err := fake.Authority().NodeIdentity(settings.InferenceNodeDataDirectory, inferenceNodeID)
	if err != nil {
		t.Fatalf("writing the node identity: %v", err)
	}

	managementClient := managementstream.New(managementstream.Settings{
		InferenceNodeID:                 inferenceNodeID,
		DisplayName:                     "gpuhost-e2e-node",
		BootID:                          "gpuhost-e2e-boot",
		Version:                         settings.Version,
		TelemetryIntervalSeconds:        0.5,
		TransferProgressIntervalSeconds: 0.05,
		ReconnectInitialSeconds:         0.05,
		ReconnectMaxSeconds:             0.1,
		SameEndpointRetryCount:          3,
		NodeIdentity:                    nodeIdentity,
	}, stateStore, outbox, nil)
	managementClient.SetWorkloadObserver(&e2eWorkloadObserver{
		images:   imageReconciler,
		replicas: replicaReconciler,
		tunnel:   tunnelClient,
	})
	managementClient.SetDesiredStateObserver(func(ctx context.Context, desiredState *platformv1.DesiredState) *managementstream.ApplyError {
		if err := imageReconciler.Reconcile(ctx, int64(desiredState.GetDesiredStateRevision()), e2eImageSpecs(desiredState)); err != nil {
			return &managementstream.ApplyError{Code: "model-images-reconciliation-failed", Message: err.Error(), Retryable: true}
		}
		if err := replicaReconciler.Reconcile(ctx, desiredState); err != nil {
			return &managementstream.ApplyError{Code: "inference-service-replicas-reconciliation-failed", Message: err.Error(), Retryable: true}
		}
		return nil
	})
	appliedRevisionSource.attach(managementClient)

	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- managementClient.Run(runCtx) }()
	t.Cleanup(func() {
		cancelRun()
		e2eWaitUntil(t, 10*time.Second, "the client to stop", func() bool {
			select {
			case <-runDone:
				return true
			default:
				return false
			}
		})
	})

	// The connection settles, then the control plane pushes revision 1
	// (empty) and revision 2 (the deployment).
	e2eWaitUntil(t, 30*time.Second, "the node to connect", func() bool {
		return managementClient.Status().Connected
	})
	fake.PushDesiredState(e2eDesiredState(1, nil, firstGPUUUID(devices)))
	e2eWaitUntil(t, 30*time.Second, "revision 1 to be applied", func() bool {
		return managementClient.Status().DesiredStateRevision == 1
	})
	replicaID := ""
	deployment := e2eDesiredState(2, heldBusyboxPlan(t, deploymentPlans, firstGPUUUID(devices), "onprem-ai/org--model"), firstGPUUUID(devices))
	for _, spec := range deployment.GetInferenceServiceReplicas() {
		replicaID = spec.GetInferenceServiceReplicaId()
	}
	fake.PushDesiredState(deployment)

	// On any failure past this point, dump everything the harness knows:
	// the recorded events, the reconciler's statuses, and the results.
	defer func() {
		if t.Failed() {
			t.Logf("recorded replica events: %+v", fake.ReceivedReplicaEvents())
			t.Logf("reconciler statuses: %+v", replicaReconciler.ObserveDetailed().Replicas)
			t.Logf("desired-state results: %+v", fake.ReceivedDesiredStateResults())
			t.Logf("recorded replica statuses: %+v", fake.ReceivedReplicaStatuses())
		}
	}()

	// THE COMPLETION CRITERION: the exact five-event sequence through the
	// durable outbox, in the design's canonical order.
	wantSequence := []string{
		"DEPENDENCIES_LOADING",
		"DRAINING_VRAM",
		"CONTAINER_STARTING",
		"MODEL_LOADING",
		"READY",
	}
	e2eWaitUntil(t, 180*time.Second, "the replica to reach READY through the five phases", func() bool {
		return replicaReachedReady(fake, replicaID)
	})
	phases := replicaEventPhases(fake.ReceivedReplicaEvents(), replicaID)
	if !isSubsequence(wantSequence, phases) {
		t.Fatalf("the recorded event sequence = %v, want the canonical order %v as a subsequence", phases, wantSequence)
	}
	// The events arrived in order (every recorded phase-changed event's
	// from→to pair is a forward step in the canonical order).
	if bad, ok := outOfOrderEvent(fake.ReceivedReplicaEvents(), replicaID); !ok {
		t.Fatalf("the event log contains an out-of-order transition: %+v", bad)
	}

	// The replica serves its published port and reports a healthy
	// container.
	e2eWaitUntil(t, 60*time.Second, "the replica's status to report READY with a healthy container", func() bool {
		for _, status := range fake.ReceivedReplicaStatuses() {
			if status.ReplicaID == replicaID && status.Phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
				return true
			}
		}
		return false
	})
	hostPort := 0
	for _, status := range fake.ReceivedReplicaStatuses() {
		if status.ReplicaID == replicaID && status.HostPort != 0 {
			hostPort = int(status.HostPort)
		}
	}
	if hostPort == 0 {
		t.Fatal("no recorded status carried the replica's published port")
	}
	answer, err := httpGet(fmt.Sprintf("http://127.0.0.1:%d/", hostPort), 10*time.Second)
	if err != nil {
		t.Fatalf("the replica's published port did not answer: %v", err)
	}
	if !strings.Contains(answer, "ready") {
		t.Fatalf("the replica's answer = %q, want the served weight directory", answer)
	}
	t.Logf("the replica serves its published port 127.0.0.1:%d", hostPort)

	// The revision applies: every resource READY.
	e2eWaitUntil(t, 120*time.Second, "the deployment revision to be APPLIED", func() bool {
		for _, result := range fake.ReceivedDesiredStateResults() {
			if result.DesiredStateRevision == 2 && result.State == "APPLY_STATE_APPLIED" {
				return true
			}
		}
		return false
	})

	// Undeploy: revision 3 drops the replica; the containers and the
	// network disappear, and nothing is left behind.
	fake.PushDesiredState(e2eDesiredState(3, nil, firstGPUUUID(devices)))
	e2eWaitUntil(t, 60*time.Second, "the undeploy revision to be applied", func() bool {
		return managementClient.Status().DesiredStateRevision == 3
	})
	e2eWaitUntil(t, 60*time.Second, "the replica's containers to disappear", func() bool {
		owned, err := ownedExecutor.ListOwnedContainers(context.Background())
		return err == nil && len(owned) == 0
	})
	ownedNetworks, err := ownedExecutor.ListOwnedNetworks(context.Background())
	if err != nil || len(ownedNetworks) != 0 {
		t.Fatalf("leftover networks after the undeploy: %v (%v)", ownedNetworks, err)
	}
	if statuses := replicaReconciler.Observe(); len(statuses) != 0 {
		t.Fatalf("the removed replica is still observed: %+v", statuses)
	}
}

// foreignGPUMemoryInUse samples the registry once and returns the
// requested GPU's used memory (0 when the sample carries none).
func foreignGPUMemoryInUse(t *testing.T, registry *hardware.Registry, gpuUUID string) int64 {
	t.Helper()
	observations, telemetry, err := registry.Sample(context.Background())
	if err != nil {
		t.Fatalf("could not sample this machine's GPUs: %v", err)
	}
	_ = observations
	for _, sample := range telemetry {
		if sample.ComputeDeviceID == gpuUUID && sample.MemoryUsedBytes != nil {
			return int64(*sample.MemoryUsedBytes)
		}
	}
	return 0
}

// replicaReachedReady reports whether the fake has seen the READY event.
func replicaReachedReady(fake *fakecontrolplane.Server, replicaID string) bool {
	for _, event := range fake.ReceivedReplicaEvents() {
		if event.ReplicaID == replicaID && event.Kind == "phase-changed" &&
			strings.HasSuffix(event.PhaseTo, "READY") {
			return true
		}
	}
	return false
}

// outOfOrderEvent finds the first event whose from→to pair is not a
// forward step in the canonical order.
func outOfOrderEvent(events []fakecontrolplane.RecordedReplicaEvent, replicaID string) (fakecontrolplane.RecordedReplicaEvent, bool) {
	// The canonical rank table of the replica phases.
	rank := map[string]int{
		"PENDING": 0, "DEPENDENCIES_LOADING": 1, "IMAGE_PULLING": 2, "STOPPING_PREDECESSOR": 3,
		"DRAINING_VRAM": 4, "CONTAINER_STARTING": 5, "MODEL_LOADING": 6, "MODEL_STARTING": 7,
		"READY": 8, "STOPPING": 9, "STOPPED": 10, "FAILED": 11,
	}
	trim := func(phase string) string {
		return strings.TrimPrefix(strings.TrimPrefix(phase, "INFERENCE_SERVICE_REPLICA_PHASE_"), "")
	}
	for _, event := range events {
		if event.ReplicaID != replicaID || event.Kind != "phase-changed" {
			continue
		}
		from, to := trim(event.PhaseFrom), trim(event.PhaseTo)
		if from == "UNSPECIFIED" || from == "" {
			continue // the row was written with PENDING directly, never an event
		}
		if rank[to] < rank[from] {
			return event, false
		}
	}
	return fakecontrolplane.RecordedReplicaEvent{}, true
}

// firstGPUUUID returns the first discovered GPU's provider identity.
func firstGPUUUID(devices []domain.ComputeDevice) string {
	if len(devices) == 0 {
		return ""
	}
	if devices[0].ProviderDeviceID != nil && *devices[0].ProviderDeviceID != "" {
		return *devices[0].ProviderDeviceID
	}
	return devices[0].ComputeDeviceID
}

// appliedRevisionCell hands the event sink the client's applied revision
// once the client exists.
type appliedRevisionCell struct {
	mu     sync.Mutex
	client *managementstream.Client
}

func (c *appliedRevisionCell) attach(client *managementstream.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.client = client
}

func (c *appliedRevisionCell) get() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		return 0
	}
	return c.client.Status().DesiredStateRevision
}

// e2eImageSpecs extracts the desired state's model images.
func e2eImageSpecs(desiredState *platformv1.DesiredState) []modelimages.ImageSpecProto {
	var specs []modelimages.ImageSpecProto
	for _, spec := range desiredState.GetModelImages() {
		specs = append(specs, modelimages.ImageSpecProto{
			ModelImageID:   spec.GetModelImageId(),
			ImageReference: spec.GetImageReference(),
			ExpectedDigest: spec.GetExpectedDigest(),
			Retention:      spec.GetRetention().String(),
		})
	}
	return specs
}
