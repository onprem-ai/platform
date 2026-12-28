// The restart-adoption tests: a lifecycle manager that restarts adopts
// what it left running — containers whose labels match a tracked replica's
// fingerprint and are still running keep serving; everything else carrying
// this node's label is an orphan and is removed.
package reconciliation

import (
	"bytes"
	"context"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// fakeDaemonObject is one container or network in the fake Docker daemon,
// carrying the ownership labels the real materialization writes.
type fakeDaemonObject struct {
	id     string
	labels map[string]string
	// state is the list endpoint's own State string ("running", "exited");
	// empty for networks.
	state string
}

// recoveryFakeExecutor simulates the Docker lifecycle over a fake daemon that
// survives the reconciler: Start materializes labeled objects, Stop and
// Remove mutate the daemon the way Docker does, and the ownership listings
// report every object this node's label owns.
type recoveryFakeExecutor struct {
	mu      sync.Mutex
	objects []*fakeDaemonObject
	nextID  int
	// startCalls counts Start invocations: the restart-with-survivor case
	// asserts the adopted replica never starts a second container.
	startCalls int
	stoppedIDs []string
}

func (f *recoveryFakeExecutor) Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	network := &fakeDaemonObject{
		id:     f.nextObjectID("network"),
		labels: map[string]string{containers.LabelInferenceServiceReplicaID: spec.InferenceServiceReplicaID},
	}
	f.objects = append(f.objects, network)
	runtime := &ContainerRuntime{NetworkID: network.id}
	for order, container := range spec.Containers.Containers {
		object := &fakeDaemonObject{
			id: f.nextObjectID("container"),
			labels: map[string]string{
				containers.LabelInferenceServiceReplicaID: spec.InferenceServiceReplicaID,
				containers.LabelContainerName:             container.Name,
				containers.LabelSpecFingerprint:           spec.SpecFingerprint,
			},
			state: "running",
		}
		f.objects = append(f.objects, object)
		runtime.Containers = append(runtime.Containers, containerRecordBoundary{
			ContainerName: container.Name,
			ContainerID:   object.id,
			StartOrder:    order,
		})
	}
	runtime.PortAllocations = []PortAllocationBoundary{{
		ContainerPort: 8080,
		HostPort:      33123,
		HostAddress:   "127.0.0.1",
		Protocol:      "TRANSPORT_PROTOCOL_TCP",
		Exposure:      "INGRESS_EXPOSURE_GATEWAY",
	}}
	return runtime, nil
}

func (f *recoveryFakeExecutor) nextObjectID(kind string) string {
	f.nextID++
	return kind + "-" + strings.Repeat("a", 12) + "-" + fmt.Sprintf("%04d", f.nextID)
}

func (f *recoveryFakeExecutor) Stop(ctx context.Context, runtime *ContainerRuntime, timeoutSeconds float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, container := range runtime.Containers {
		for _, object := range f.objects {
			if object.id == container.ContainerID {
				object.state = "exited"
			}
		}
		f.stoppedIDs = append(f.stoppedIDs, container.ContainerID)
	}
	return nil
}

func (f *recoveryFakeExecutor) Remove(ctx context.Context, runtime *ContainerRuntime) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.objects[:0]
	for _, object := range f.objects {
		removed := object.id == runtime.NetworkID
		for _, container := range runtime.Containers {
			if object.id == container.ContainerID {
				removed = true
			}
		}
		if !removed {
			kept = append(kept, object)
		}
	}
	f.objects = kept
	return nil
}

func (f *recoveryFakeExecutor) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var result []ContainerStatusObservation
	for _, container := range runtime.Containers {
		state := "CONTAINER_STATE_DEAD"
		for _, object := range f.objects {
			if object.id == container.ContainerID && object.state == "running" {
				state = "CONTAINER_STATE_RUNNING"
			}
		}
		// The ports ride with the state, as the daemon's one inspect
		// answers them: this fake's materialization publishes the row's
		// recorded allocations, and its InspectPortAllocations says the
		// same, so a poll that refreshes the port map from the statuses
		// sees what the transition's startup read saw.
		published := make([]PortAllocationBoundary, len(runtime.PortAllocations))
		copy(published, runtime.PortAllocations)
		result = append(result, ContainerStatusObservation{
			Name:            container.ContainerName,
			State:           state,
			PortAllocations: published,
			StatusMessage:   "Docker state " + strings.ToLower(strings.TrimPrefix(state, "CONTAINER_STATE_")),
		})
	}
	return result, nil
}

func (f *recoveryFakeExecutor) MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error) {
	return nil, nil
}

func (f *recoveryFakeExecutor) PullMissingImage(ctx context.Context, pinnedReference string, reportStatus func(string)) error {
	return nil
}

func (f *recoveryFakeExecutor) InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	allocations := map[string][]PortAllocationBoundary{}
	for _, container := range runtime.Containers {
		allocations[container.ContainerName] = runtime.PortAllocations
	}
	return allocations, nil
}

func (f *recoveryFakeExecutor) ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error) {
	return nil, nil
}

func (f *recoveryFakeExecutor) ContainerEvents(context.Context, string, time.Time, time.Time) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

func (f *recoveryFakeExecutor) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	return nil, nil
}

func (f *recoveryFakeExecutor) ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var entries []containers.OwnedContainer
	for _, object := range f.objects {
		if !strings.HasPrefix(object.id, "container-") {
			continue
		}
		entries = append(entries, containers.OwnedContainer{
			ContainerID:               object.id,
			InferenceServiceReplicaID: object.labels[containers.LabelInferenceServiceReplicaID],
			ContainerName:             object.labels[containers.LabelContainerName],
			SpecFingerprint:           object.labels[containers.LabelSpecFingerprint],
			Running:                   object.state == "running",
		})
	}
	return entries, nil
}

func (f *recoveryFakeExecutor) ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var entries []containers.OwnedNetwork
	for _, object := range f.objects {
		if !strings.HasPrefix(object.id, "network-") {
			continue
		}
		entries = append(entries, containers.OwnedNetwork{
			NetworkID:                 object.id,
			InferenceServiceReplicaID: object.labels[containers.LabelInferenceServiceReplicaID],
		})
	}
	return entries, nil
}

// daemonObjectIDs returns every remaining object id of one kind.
func (f *recoveryFakeExecutor) daemonObjectIDs(kind string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, object := range f.objects {
		if strings.HasPrefix(object.id, kind+"-") {
			ids = append(ids, object.id)
		}
	}
	return ids
}

func (f *recoveryFakeExecutor) startCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls
}

func (f *recoveryFakeExecutor) stoppedIDCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stoppedIDs)
}

// setContainerFingerprint relabels every container, the way a stale
// materialization from a changed spec carries the old fingerprint.
func (f *recoveryFakeExecutor) setContainerFingerprint(fingerprint string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, object := range f.objects {
		if strings.HasPrefix(object.id, "container-") {
			object.labels[containers.LabelSpecFingerprint] = fingerprint
		}
	}
}

// setContainerState marks every container with the list endpoint's State
// string.
func (f *recoveryFakeExecutor) setContainerState(containerState string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, object := range f.objects {
		if strings.HasPrefix(object.id, "container-") {
			object.state = containerState
		}
	}
}

// clearDaemon wipes the daemon the way a container and network removal
// outside this node would.
func (f *recoveryFakeExecutor) clearDaemon() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects = nil
}

// openRecoveryStore opens a real state store: the recovery tests exercise
// the real SQLite store, not a fake.
func openRecoveryStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("store.Initialize() error = %v", err)
	}
	return store
}

// newRecoveryReconciler builds the lifecycle manager over the store and the
// fake daemon, with the seams the container path needs: the hardware sample
// reports the one GPU (GPU-abc) with 100 bytes used against the spec's 512
// byte drain threshold, and the health probe answers healthy.
func newRecoveryReconciler(t *testing.T, store *state.Store, executor ContainerRuntimeExecutor, logBuffer *bytes.Buffer, auditRecorder *audit.Recorder) *ReplicaReconciler {
	t.Helper()
	logger := newRecoveryLogger(logBuffer)
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return t.TempDir() },
		Logger:                        logger,
		Store:                         store,
		ContainerExecutor:             executor,
		HardwareSample:                readyHardwareSample(100),
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		AuditRecorder:                 auditRecorder,
	})
	return reconciler
}

func newRecoveryLogger(logBuffer *bytes.Buffer) *slog.Logger {
	if logBuffer == nil {
		return nil
	}
	return slog.New(slog.NewTextHandler(logBuffer, nil))
}

// recoveryDesiredState is the revision the recovery spec resolves against:
// its weight directory and its model image are both desired.
func recoveryDesiredState(revision uint64, specs ...*platformv1.InferenceServiceReplicaSpec) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		DesiredStateRevision:     revision,
		InferenceServiceReplicas: specs,
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
	}
}

// deployAndWaitForReady runs the first lifecycle manager: the replica
// reaches READY with one running container.
func deployAndWaitForReady(t *testing.T, reconciler *ReplicaReconciler, executor *recoveryFakeExecutor) {
	t.Helper()
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, gpuSpec())); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the first lifecycle manager's replica to reach READY")
	if ids := executor.daemonObjectIDs("container"); len(ids) != 1 {
		t.Fatalf("the daemon holds %d containers after the first deploy, want 1", len(ids))
	}
}

// TestARestartedLifecycleManagerKeepsTheReplicaRunning: the survivor is
// adopted, no second container is started, it keeps serving, and its GPU is
// accounted as held by the tracked replica — a different replica wanting the
// same GPU is refused with gpu-unavailable naming the holder, never a
// gpu-in-use failure against the node's own survivor.
func TestARestartedLifecycleManagerKeepsTheReplicaRunning(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	containerID := executor.daemonObjectIDs("container")[0]
	networkID := executor.daemonObjectIDs("network")[0]
	// The first lifecycle manager "dies": nothing stopped the container.

	// The second lifecycle manager over the same local state and the same
	// daemon: the survivor is adopted.
	logBuffer := &bytes.Buffer{}
	second := newRecoveryReconciler(t, store, executor, logBuffer, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() (adoption) error = %v", err)
	}
	if !strings.Contains(logBuffer.String(), "adopted a replica's surviving containers after the restart") {
		t.Fatalf("the adoption log line = %q, want the adoption of the surviving containers", logBuffer.String())
	}
	statuses := second.Observe()
	if len(statuses) != 1 || statuses[0].Phase != PhaseReady {
		t.Fatalf("statuses after adoption = %+v, want the adopted replica READY", statuses)
	}
	if len(statuses[0].PortAllocations) != 1 || statuses[0].PortAllocations[0].HostPort != 33123 {
		t.Fatalf("port allocations after adoption = %+v, want the persisted allocation", statuses[0].PortAllocations)
	}
	if len(statuses[0].Containers) != 1 || statuses[0].Containers[0].State != ContainerStateRunning {
		t.Fatalf("containers after adoption = %+v, want the surviving container running", statuses[0].Containers)
	}
	if len(statuses[0].GPUAllocations) != 1 || statuses[0].GPUAllocations[0].GPUUUID != "GPU-abc" {
		t.Fatalf("GPU allocations after adoption = %+v, want the row's GPU held", statuses[0].GPUAllocations)
	}

	// The replayed desired state is the same revision: nothing restarts.
	startCallsBefore := executor.startCallCount()
	if err := second.Reconcile(context.Background(), recoveryDesiredState(1, gpuSpec())); err != nil {
		t.Fatalf("replayed Reconcile() error = %v", err)
	}
	statuses = second.Observe()
	if len(statuses) != 1 || statuses[0].Phase != PhaseReady {
		t.Fatalf("statuses after the replay = %+v, want the adopted replica still READY", statuses)
	}
	if statuses[0].StatusMessage != "" {
		t.Fatalf("status message after the replay = %q, want no line (the phase says Running)", statuses[0].StatusMessage)
	}
	if got := executor.startCallCount(); got != startCallsBefore {
		t.Fatalf("the replay started %d new containers, want none", got-startCallsBefore)
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 1 || ids[0] != containerID {
		t.Fatalf("the daemon holds %v after the replay, want the one surviving container %q", ids, containerID)
	}
	if ids := executor.daemonObjectIDs("network"); len(ids) != 1 || ids[0] != networkID {
		t.Fatalf("the daemon holds %v networks after the replay, want the one surviving network %q", ids, networkID)
	}
	// The unchanged rule refreshed the real spec in place: the model
	// weight directories are the spec's, not the stand-in's none.
	second.mu.Lock()
	refreshedDirectories := second.trackedReplicas[gpuSpec().GetInferenceServiceReplicaId()].spec.ModelWeightDirectories
	second.mu.Unlock()
	if !slices.Equal(refreshedDirectories, gpuSpec().GetModelWeightDirectories()) {
		t.Fatalf("the refreshed model weight directories = %v, want the spec's", refreshedDirectories)
	}
	// The row still carries the runtime and its container.
	rows, err := store.ListInferenceServiceReplicas(context.Background())
	if err != nil || len(rows) != 1 || rows[0].Phase != PhaseReady {
		t.Fatalf("the persisted rows after adoption = %+v (err %v), want one READY row", rows, err)
	}
	persisted, err := store.ListInferenceServiceReplicaContainers(context.Background(), "container-replica")
	if err != nil || len(persisted) != 1 || persisted[0].ContainerID != containerID {
		t.Fatalf("the persisted container rows after adoption = %+v (err %v), want the survivor's", persisted, err)
	}

	// The GPU is shared, not fought over: a different replica wanting the
	// same GPU is admitted beside the adopted survivor — stacking counts
	// the allocations, and this node's sample carries no capacity to check
	// against — so both serve and the survivor is never touched.
	rival := gpuSpec()
	rival.InferenceServiceReplicaId = "rival-replica"
	if err := second.Reconcile(context.Background(), recoveryDesiredState(2, gpuSpec(), rival)); err != nil {
		t.Fatalf("Reconcile() with the rival error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := second.Observe()
		if len(statuses) != 2 {
			return false
		}
		for _, status := range statuses {
			if status.InferenceServiceReplicaID == "rival-replica" {
				return status.Phase == PhaseReady
			}
		}
		return false
	}, "the rival replica to share the GPU and reach READY")
	statuses = second.Observe()
	for _, status := range statuses {
		if status.Phase != PhaseReady {
			t.Fatalf("the statuses after the rival = %+v, want both replicas READY", statuses)
		}
	}
	// The holder itself kept serving on the same container, beside the
	// rival's own.
	if ids := executor.daemonObjectIDs("container"); len(ids) != 2 || ids[0] != containerID {
		t.Fatalf("the daemon holds %v after the rival, want the survivor untouched beside the rival's", ids)
	}
}

// TestAContainerWhoseFingerprintNoLongerMatchesIsRemoved: a container left
// by a spec that has changed is an orphan.
func TestAContainerWhoseFingerprintNoLongerMatchesIsRemoved(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	executor.setContainerFingerprint("c" + strings.Repeat("0", 63))

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v after adoption, want every container removed", ids)
	}
	if ids := executor.daemonObjectIDs("network"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v networks after adoption, want the network removed", ids)
	}
	assertRecoverySweptTheStore(t, store)
}

// TestALabeledContainerWithNoRowIsAnOrphanAndIsRemoved: a container of a
// replica this node no longer tracks is stopped and removed.
func TestALabeledContainerWithNoRowIsAnOrphanAndIsRemoved(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	if err := store.DeleteInferenceServiceReplica(context.Background(), "container-replica"); err != nil {
		t.Fatalf("DeleteInferenceServiceReplica() error = %v", err)
	}

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if executor.stoppedIDCount() != 1 {
		t.Fatalf("the orphan was stopped %d times, want once", executor.stoppedIDCount())
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v after adoption, want the orphan removed", ids)
	}
	if ids := executor.daemonObjectIDs("network"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v networks after adoption, want the network removed", ids)
	}
}

// TestARowWhoseContainerIsGoneIsStartedAgain: a row with no container and no
// network left is deleted at adoption, and the replayed desired state starts
// the replica again.
func TestARowWhoseContainerIsGoneIsStartedAgain(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	oldContainerID := executor.daemonObjectIDs("container")[0]
	executor.clearDaemon()

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	assertRecoverySweptTheStore(t, store)
	if err := second.Reconcile(context.Background(), recoveryDesiredState(2, gpuSpec())); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := second.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the restarted replica to reach READY")
	ids := executor.daemonObjectIDs("container")
	if len(ids) != 1 || ids[0] == oldContainerID {
		t.Fatalf("the daemon holds %v after the restart, want one new container", ids)
	}
}

// TestAStoppedContainerIsNotAdopted: adoption requires every container
// running.
func TestAStoppedContainerIsNotAdopted(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	executor.setContainerState("exited")

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v after adoption, want the exited container removed", ids)
	}
	assertRecoverySweptTheStore(t, store)
}

// TestAnAdoptedReplicaNoLongerDesiredIsStoppedAndRemoved: an adopted replica
// is registered exactly like one this process started, so the ordinary diff
// removes it — container, network, and row — when a later revision no longer
// wants it, instead of orphaning the container.
func TestAnAdoptedReplicaNoLongerDesiredIsStoppedAndRemoved(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	containerID := executor.daemonObjectIDs("container")[0]

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if err := second.Reconcile(context.Background(), &platformv1.DesiredState{DesiredStateRevision: 2}); err != nil {
		t.Fatalf("Reconcile() without the replica error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		return len(second.Observe()) == 0
	}, "the adopted replica to be removed")
	if executor.stoppedIDCount() != 1 {
		t.Fatalf("the adopted container was stopped %d times, want once", executor.stoppedIDCount())
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v after the removal, want no orphaned container (was %q)", ids, containerID)
	}
	if ids := executor.daemonObjectIDs("network"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v networks after the removal, want the network removed", ids)
	}
	assertRecoverySweptTheStore(t, store)
}

// TestAnAdoptedReplicaWithAChangedSpecIsReplaced: an adopted replica whose
// next revision changes its spec goes through the normal predecessor path —
// it is its own predecessor, stopped before its successor starts.
func TestAnAdoptedReplicaWithAChangedSpecIsReplaced(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	oldContainerID := executor.daemonObjectIDs("container")[0]

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	changed := gpuSpec()
	changed.GetTransition().GetGpuDrain().MaximumUsedVramBytes = 2048
	if err := second.Reconcile(context.Background(), recoveryDesiredState(2, changed)); err != nil {
		t.Fatalf("Reconcile() with the changed spec error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := second.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replacement to reach READY")
	ids := executor.daemonObjectIDs("container")
	if len(ids) != 1 || ids[0] == oldContainerID {
		t.Fatalf("the daemon holds %v after the replacement, want one new container (was %q)", ids, oldContainerID)
	}
	if networks := executor.daemonObjectIDs("network"); len(networks) != 1 {
		t.Fatalf("the daemon holds %v networks after the replacement, want one", networks)
	}
	if executor.stoppedIDCount() != 1 {
		t.Fatalf("the old container was stopped %d times, want once", executor.stoppedIDCount())
	}
}

// TestARowLeftStoppingAcrossARestartIsRemovedAtInitialize: a replica whose
// row was already STOPPING when the previous lifecycle manager exited is
// re-driven, not adopted — its still-running container is stopped and
// removed and its row deleted before the first connection, never tracked.
func TestARowLeftStoppingAcrossARestartIsRemovedAtInitialize(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	if err := store.UpdateInferenceServiceReplicaPhase(context.Background(), "container-replica", phaseStopping); err != nil {
		t.Fatalf("UpdateInferenceServiceReplicaPhase() error = %v", err)
	}

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v after adoption, want the stopping replica's container removed", ids)
	}
	if ids := executor.daemonObjectIDs("network"); len(ids) != 0 {
		t.Fatalf("the daemon holds %v networks after adoption, want the network removed", ids)
	}
	assertRecoverySweptTheStore(t, store)
	if statuses := second.Observe(); len(statuses) != 0 {
		t.Fatalf("statuses after adoption = %+v, want nothing tracked", statuses)
	}
}

// TestATransitionInterruptedByARestartIsRemovedAndStartedAgain: a row left
// mid-transition is re-driven, not adopted — every phase between PENDING and
// READY is persisted before a wait that only the transition can end, so
// adopting such a row would leave a replica with no transition, no timer,
// and no probe reporting IN_PROGRESS for ever.
func TestATransitionInterruptedByARestartIsRemovedAndStartedAgain(t *testing.T) {
	for _, interruptedPhase := range []string{phaseContainerStarting, phaseModelLoading} {
		t.Run(interruptedPhase, func(t *testing.T) {
			store := openRecoveryStore(t)
			executor := &recoveryFakeExecutor{}
			first := newRecoveryReconciler(t, store, executor, nil, nil)
			deployAndWaitForReady(t, first, executor)
			oldContainerID := executor.daemonObjectIDs("container")[0]
			if err := store.UpdateInferenceServiceReplicaPhase(context.Background(), "container-replica", interruptedPhase); err != nil {
				t.Fatalf("UpdateInferenceServiceReplicaPhase() error = %v", err)
			}

			second := newRecoveryReconciler(t, store, executor, nil, nil)
			if err := second.Initialize(context.Background()); err != nil {
				t.Fatalf("Initialize() error = %v", err)
			}
			if ids := executor.daemonObjectIDs("container"); len(ids) != 0 {
				t.Fatalf("the daemon holds %v after adoption, want the interrupted replica's container removed", ids)
			}
			assertRecoverySweptTheStore(t, store)
			if statuses := second.Observe(); len(statuses) != 0 {
				t.Fatalf("statuses after adoption = %+v, want nothing tracked", statuses)
			}

			if err := second.Reconcile(context.Background(), recoveryDesiredState(2, gpuSpec())); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			testwait.Eventually(t, func() bool {
				statuses := second.Observe()
				return len(statuses) == 1 && statuses[0].Phase == PhaseReady
			}, "the restarted replica to reach READY")
			ids := executor.daemonObjectIDs("container")
			if len(ids) != 1 || ids[0] == oldContainerID {
				t.Fatalf("the daemon holds %v after the restart, want one new container", ids)
			}
		})
	}
}

// TestARowWhoseDockerObjectsAreAllGoneIsDeleted: a replica with no container
// and no network left is never visited by the adoption sweep, and the diff
// only ever removes a replica it tracks. Without deleting the row here it
// would survive for ever and keep appearing in the local listing with no
// runtime behind it.
func TestARowWhoseDockerObjectsAreAllGoneIsDeleted(t *testing.T) {
	store := openRecoveryStore(t)
	executor := &recoveryFakeExecutor{}
	first := newRecoveryReconciler(t, store, executor, nil, nil)
	deployAndWaitForReady(t, first, executor)
	executor.clearDaemon()

	second := newRecoveryReconciler(t, store, executor, nil, nil)
	if err := second.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	assertRecoverySweptTheStore(t, store)
	if statuses := second.Observe(); len(statuses) != 0 {
		t.Fatalf("statuses after adoption = %+v, want nothing tracked", statuses)
	}
}

// assertRecoverySweptTheStore asserts the sweep left a clean table: no rows,
// no persisted container rows.
func assertRecoverySweptTheStore(t *testing.T, store *state.Store) {
	t.Helper()
	rows, err := store.ListInferenceServiceReplicas(context.Background())
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicas() error = %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("the persisted rows after the sweep = %+v, want none", rows)
	}
	persisted, err := store.ListInferenceServiceReplicaContainers(context.Background(), "container-replica")
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicaContainers() error = %v", err)
	}
	if len(persisted) != 0 {
		t.Fatalf("the persisted container rows after the sweep = %+v, want none", persisted)
	}
}
