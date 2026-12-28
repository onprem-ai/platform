package reconciliation

import (
	"context"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// fakeContainerExecutor simulates the Docker lifecycle for tests.
type fakeContainerExecutor struct {
	// events is what Docker answers for any container and window.
	events         []containers.RuntimeEvent
	mu             sync.Mutex
	running        bool
	started        []*ReplicaSpec
	stopped        []string
	removed        []string
	containerState string // the state Inspect reports
	inspects       int    // how many times Inspect ran
	startError     error
	nextID         int
	// pidByContainerID carries each started container's own process id the
	// way Docker's inspect does, and hostProcessTreeByContainerID the full
	// host process tree walked from it — together, the attribution join's
	// keys.
	pidByContainerID             map[string]int
	hostProcessTreeByContainerID map[string][]int
	// portsByContainerID is the daemon's own port model: the host ports
	// each container is publishing RIGHT NOW, keyed by container id. Start
	// populates it from the spec's declared ports; a Docker-initiated
	// restart rebinds an entry (rebindHostPort) — the shape the real
	// materialization produces when every declared port is published
	// ephemeral and the default restart policy restarts containers under
	// Docker's own control.
	portsByContainerID map[string][]PortAllocationBoundary
	// The container log model the daemon itself has: an append-only write
	// buffer with each write's own nanosecond and output stream.
	// initialLogsByContainerID is the text a container has already written
	// when Start creates it, keyed by container name (stdout, the stream an
	// engine's own formatted log lines arrive on); appendContainerLogLines
	// adds lines mid-run on an explicit stream, keyed by container id. A
	// read returns the writes at or after its cursor — the inclusive since
	// semantics the log followers' cursors rely on for deduplication.
	// readLogsError, when set, is the refused read the deployment console
	// log follower must survive.
	initialLogsByContainerID map[string]string
	logWritesByContainerID   map[string][]fakeLogWrite
	readLogsError            error
	// containerExitCode is the exit code Inspect reports once
	// containerState is EXITED or DEAD, the way Docker's inspect does.
	containerExitCode int32
	// startEntered and startGate park a Start: when startGate is set, Start
	// signals startEntered (capacity-one, never blocking) and waits for the
	// test to close startGate, or for ctx to end, before it materializes
	// anything. A transition parked there holds its GPUs.
	startEntered chan string
	startGate    chan struct{}
}

// fakeLogWrite is one appended chunk of container log text at its own
// nanosecond, on one output stream.
type fakeLogWrite struct {
	writtenAtUnixNanoseconds int64
	stream                   containers.LogStream
	text                     string
}

func (f *fakeContainerExecutor) Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error) {
	f.mu.Lock()
	gate, entered := f.startGate, f.startEntered
	f.mu.Unlock()
	if gate != nil {
		if entered != nil {
			select {
			case entered <- spec.InferenceServiceReplicaID:
			default:
			}
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startError != nil {
		return nil, f.startError
	}
	if f.pidByContainerID == nil {
		f.pidByContainerID = map[string]int{}
	}
	if f.portsByContainerID == nil {
		f.portsByContainerID = map[string][]PortAllocationBoundary{}
	}
	f.running = true
	f.started = append(f.started, spec)
	runtime := &ContainerRuntime{NetworkID: fmt.Sprintf("network-%d", f.nextID)}
	// Every container of the spec, in start order, with every declared port
	// published on loopback at an ephemeral host port -- the shape the real
	// materialization produces.
	if spec.Containers != nil {
		for order, container := range spec.Containers.Containers {
			f.nextID++
			containerID := fmt.Sprintf("container-%d", f.nextID)
			f.pidByContainerID[containerID] = 1000 + f.nextID
			// The container's initial log text, keyed by the name the spec gave
			// it, written at the nanosecond Start created it.
			f.initLogWrites()
			if initial, ok := f.initialLogsByContainerID[container.Name]; ok {
				f.logWritesByContainerID[containerID] = append(
					f.logWritesByContainerID[containerID],
					fakeLogWrite{
						writtenAtUnixNanoseconds: time.Now().UnixNano(),
						stream:                   containers.LogStreamStdout,
						text:                     initial,
					},
				)
			}
			runtime.Containers = append(runtime.Containers, containerRecordBoundary{
				ContainerName: container.Name,
				ContainerID:   containerID,
				StartOrder:    order,
			})
			for _, port := range container.Ports {
				allocation := PortAllocationBoundary{
					ContainerPort: int(port.containerPort),         //nolint:gosec // the test mirrors the boundary type
					HostPort:      40000 + int(port.containerPort), //nolint:gosec // a synthetic test port derived from the container port, far below 65535
					HostAddress:   "127.0.0.1",
					Protocol:      port.Protocol,
					Exposure:      port.Exposure,
				}
				runtime.PortAllocations = append(runtime.PortAllocations, allocation)
				// The daemon's own record of what this container is
				// publishing right now — the model its inspect answers
				// from, rebindable per restart.
				f.portsByContainerID[containerID] = append(f.portsByContainerID[containerID], allocation)
			}
		}
	}
	return runtime, nil
}

func (f *fakeContainerExecutor) Stop(ctx context.Context, runtime *ContainerRuntime, timeoutSeconds float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	for _, container := range runtime.Containers {
		f.stopped = append(f.stopped, container.ContainerName)
	}
	return nil
}

func (f *fakeContainerExecutor) Remove(ctx context.Context, runtime *ContainerRuntime) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	f.removed = append(f.removed, runtime.NetworkID)
	return nil
}

func (f *fakeContainerExecutor) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspects++
	state := f.containerState
	if state == "" {
		state = "CONTAINER_STATE_RUNNING"
	}
	var result []ContainerStatusObservation
	for _, container := range runtime.Containers {
		published := f.publishedPorts(container, runtime)
		observation := ContainerStatusObservation{
			Name:            container.ContainerName,
			State:           state,
			Pid:             f.pidByContainerID[container.ContainerID],
			HostProcessTree: f.hostProcessTreeByContainerID[container.ContainerID],
			PortAllocations: published,
			StatusMessage:   "Docker state running",
		}
		if state == "CONTAINER_STATE_EXITED" || state == "CONTAINER_STATE_DEAD" {
			observation.ExitCode = f.containerExitCode
			observation.StatusMessage = fmt.Sprintf("Container exited with exit code %d", f.containerExitCode)
		}
		result = append(result, observation)
	}
	return result, nil
}

// rebindHostPort is what Docker's own restart does to an ephemeral
// published port: the container comes back on a NEW host port, and the old
// one returns to the ephemeral pool every other replica and listener
// allocates from.
func (f *fakeContainerExecutor) rebindHostPort(containerID string, newHostPort int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	allocations := f.portsByContainerID[containerID]
	for index := range allocations {
		allocations[index].HostPort = newHostPort
	}
}

// Locked accessors: the transition goroutine writes these fields, so the
// test's polling conditions must read them under the same mutex.
func (f *fakeContainerExecutor) startedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

func (f *fakeContainerExecutor) stoppedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stopped)
}

func (f *fakeContainerExecutor) removedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.removed)
}

func (f *fakeContainerExecutor) setContainerState(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containerState = state
}

// setContainerExitCode stages the exit code Inspect reports once the state
// is EXITED or DEAD.
func (f *fakeContainerExecutor) setContainerExitCode(code int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containerExitCode = code
}

// setHostProcessTree stages the host process tree one started container's
// inspect reports — the walk's output, the way the real executor's does.
func (f *fakeContainerExecutor) setHostProcessTree(containerID string, tree []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hostProcessTreeByContainerID == nil {
		f.hostProcessTreeByContainerID = map[string][]int{}
	}
	f.hostProcessTreeByContainerID[containerID] = tree
}

func (f *fakeContainerExecutor) MissingImages(ctx context.Context, pinnedReferences map[string]string) ([]string, error) {
	return nil, nil
}

func (f *fakeContainerExecutor) PullMissingImage(ctx context.Context, pinnedReference string, reportStatus func(string)) error {
	return nil
}

func (f *fakeContainerExecutor) InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	allocations := map[string][]PortAllocationBoundary{}
	for _, container := range runtime.Containers {
		allocations[container.ContainerName] = f.publishedPorts(container, runtime)
	}
	return allocations, nil
}

// publishedPorts is what the daemon answers for one container: the host
// ports from its own model when it started (or rebound) the container,
// and — for a container this fake never started, the adoption flows whose
// runtimes the recovery harness seeds by hand — the ports the row itself
// recorded, which an adopted container keeps publishing.
func (f *fakeContainerExecutor) publishedPorts(container containerRecordBoundary, runtime *ContainerRuntime) []PortAllocationBoundary {
	if modeled, ok := f.portsByContainerID[container.ContainerID]; ok {
		published := make([]PortAllocationBoundary, len(modeled))
		copy(published, modeled)
		return published
	}
	recorded := make([]PortAllocationBoundary, len(runtime.PortAllocations))
	copy(recorded, runtime.PortAllocations)
	return recorded
}

func (f *fakeContainerExecutor) ReadContainerLogs(ctx context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readLogsError != nil {
		return nil, f.readLogsError
	}
	var lines []containers.LogLine
	for _, write := range f.logWritesByContainerID[containerID] {
		if write.writtenAtUnixNanoseconds < sinceUnixNanoseconds {
			continue
		}
		text := write.text
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				continue
			}
			lines = append(lines, containers.LogLine{Stream: write.stream, Text: line})
		}
	}
	return lines, nil
}

func (f *fakeContainerExecutor) ContainerEvents(context.Context, string, time.Time, time.Time) ([]containers.RuntimeEvent, error) {
	return f.events, nil
}

func (f *fakeContainerExecutor) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	lines, err := f.ReadContainerLogs(ctx, containerID, 0)
	if err != nil {
		return nil, err
	}
	return lines[max(0, len(lines)-lineCount):], nil
}

// appendContainerLogs adds stdout text to one container's log as of now,
// the way an engine's own formatted log lines would.
func (f *fakeContainerExecutor) appendContainerLogs(containerID, text string) {
	f.appendContainerLogLines(containerID, containers.LogStreamStdout, text)
}

// readLogText is one container's whole log as text, for a test asserting
// what the daemon model holds.
func (f *fakeContainerExecutor) readLogText(t *testing.T, containerID string) string {
	t.Helper()
	lines, err := f.ReadContainerLogs(context.Background(), containerID, 0)
	if err != nil {
		t.Fatalf("ReadContainerLogs() error = %v", err)
	}
	return logLinesText(lines)
}

// appendContainerLogLines adds text on an explicit output stream as of now:
// a raw Python traceback, for instance, lands on stderr.
func (f *fakeContainerExecutor) appendContainerLogLines(containerID string, stream containers.LogStream, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLogWrites()
	f.logWritesByContainerID[containerID] = append(
		f.logWritesByContainerID[containerID],
		fakeLogWrite{writtenAtUnixNanoseconds: time.Now().UnixNano(), stream: stream, text: text},
	)
}

func (f *fakeContainerExecutor) initLogWrites() {
	if f.logWritesByContainerID == nil {
		f.logWritesByContainerID = map[string][]fakeLogWrite{}
	}
}

func (f *fakeContainerExecutor) ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error) {
	return nil, nil
}

func (f *fakeContainerExecutor) ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error) {
	return nil, nil
}

// eventuallyInTest polls a condition for up to five seconds.
func TestContainerReplicaLifecycle(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: containerExecutor,
	})

	// Reconcile: the transition starts the container asynchronously.
	err := reconciler.Reconcile(context.Background(), containerTestDesiredState())
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool { return containerExecutor.startedCount() == 1 }, "the container start")
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}

	// The transition reaches READY: the catalog declares no health check,
	// so the container is healthy by declaration and MODEL_STARTING is
	// skipped entirely.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")
	statuses := reconciler.Observe()
	if statuses[0].StatusMessage != "" {
		t.Fatalf("message = %q, want no line (the phase says Running)", statuses[0].StatusMessage)
	}
	// The observation carries the published port and the container status.
	if len(statuses[0].PortAllocations) != 1 || statuses[0].PortAllocations[0].ContainerPort != 8080 {
		t.Fatalf("port allocations = %+v", statuses[0].PortAllocations)
	}
	if statuses[0].PortAllocations[0].Exposure != "INGRESS_EXPOSURE_GATEWAY" {
		t.Fatalf("exposure = %q, want the desired exposure re-attached", statuses[0].PortAllocations[0].Exposure)
	}
	if len(statuses[0].Containers) != 1 || statuses[0].Containers[0].Name != "engine" {
		t.Fatalf("containers = %+v", statuses[0].Containers)
	}

	// A container exits: the READY demotion fails the replica.
	containerExecutor.setContainerState("CONTAINER_STATE_EXITED")
	// The demotion is applied outside the observer's lock: wait for the
	// failure to land on the replica, not only the optimistic phase.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the FAILED demotion after a container exit")
	statuses = reconciler.Observe()
	if statuses[0].Error == nil || !strings.Contains(statuses[0].Error.Message, "exited with exit code") {
		t.Fatalf("error = %+v, want the exit in the reason", statuses[0].Error)
	}

	// Remove: the containers stop and the network is removed.
	err = reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision: 2,
	})
	if err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool { return containerExecutor.stoppedCount() == 1 }, "the container stop")
	if containerExecutor.removedCount() != 1 {
		t.Fatalf("removed = %d, want 1 (the network)", containerExecutor.removedCount())
	}
	if len(reconciler.Observe()) != 0 {
		t.Fatal("the removed replica is still observed")
	}
}

func TestContainerReplicaReportsStartFailure(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.startError = context.DeadlineExceeded
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: containerExecutor,
	})

	err := reconciler.Reconcile(context.Background(), containerTestDesiredState())
	if err != nil {
		t.Fatalf("Reconcile() error = %v (per-replica failures, not a revision abort)", err)
	}
	// The failure lands on the replica through the transition, with the
	// complete reason; the outcome stays clean.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed
	}, "the replica to fail")
	statuses := reconciler.Observe()
	if statuses[0].Error == nil {
		t.Fatal("the start failure did not land on the replica")
	}
	if !statuses[0].Error.Retryable {
		t.Fatal("a container start failure should be retryable")
	}
	// A failure nobody classified keeps the reconciler's own
	// could-not-classify code: that is what the code means.
	if statuses[0].Error.Code != "inference-service-replica-reconciler-error" {
		t.Fatalf("an unclassified start failure's code = %q, want the reconciler's own", statuses[0].Error.Code)
	}
}

// TestAClassifiedExecutorFailureKeepsItsOwnCodeAndContext pins the defect
// this change fixes: failTransitionError's default relabeled every
// executor error as the reconciler's could-not-classify code and dropped
// its context, so a Docker image-pull failure arrived at the control plane
// as a generic reconciler error without the pinned image reference — the
// code the control plane keys operator guidance on, and the context the
// operator needs. The executor's classification rides through now.
func TestAClassifiedExecutorFailureKeepsItsOwnCodeAndContext(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.startError = &containers.ExecutorError{
		Code:    containers.ImagePullFailedCode,
		Message: "Could not pull \"registry.example/model:v1@sha256:abc\": the registry refused the credentials",
		Context: map[string]string{"image_reference": "registry.example/model:v1@sha256:abc"},
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: containerExecutor,
	})

	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v (per-replica failures, not a revision abort)", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed
	}, "the replica to fail")
	statuses := reconciler.Observe()
	if statuses[0].Error == nil {
		t.Fatal("the classified failure did not land on the replica")
	}
	if statuses[0].Error.Code != containers.ImagePullFailedCode {
		t.Fatalf("the failure's code = %q, want the executor's own %q: the executor's classification is preserved everywhere", statuses[0].Error.Code, containers.ImagePullFailedCode)
	}
	if !strings.Contains(statuses[0].Error.Message, "the registry refused the credentials") {
		t.Fatalf("the failure's message = %q, want the executor's complete reason preserved", statuses[0].Error.Message)
	}
	if statuses[0].Error.Context["image_reference"] != "registry.example/model:v1@sha256:abc" {
		t.Fatalf("the failure's context = %v, want the executor's pinned reference to ride through", statuses[0].Error.Context)
	}
}

// A container's log output rides the failure context, and a credential the
// engine printed into it is redacted there like in the message: the context
// reaches the status, the event, and the error report.
func TestAFailureContextIsRedactedLikeItsMessage(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.startError = &containers.ExecutorError{
		Code:    "inference-service-replica-container-exited",
		Message: "The engine's container \"engine\" exited with code 1 while starting.",
		Context: map[string]string{"container_name": "engine"},
		LogText: "loading\nAuthorization: Bearer ___probe___-secret-token-value\n",
	}
	recorder := &fakeErrorReportRecorder{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:     testPlanStore,
		ModelWeightsRoot:    func() string { return "/mw" },
		ContainerExecutor:   containerExecutor,
		ErrorReportRecorder: recorder.record,
	})

	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail")
	quote := reconciler.Observe()[0].Error.Context[knownerrors.LogOutput]
	if strings.Contains(quote, "___probe___-secret-token-value") || !strings.Contains(quote, "loading") {
		t.Fatalf("log output = %q, want it kept with the bearer token redacted", quote)
	}
	reports := recorder.recorded()
	if len(reports) != 1 || strings.Contains(reports[0].context[knownerrors.LogOutput], "___probe___-secret-token-value") {
		t.Fatalf("error report context = %+v, want the bearer token redacted", reports)
	}
}

func TestContainerReplicaReportsNotAvailableWithoutExecutor(t *testing.T) {
	// No container executor attached: this node runs direct-process
	// execution, so the container spec is refused with the complete reason.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/mw" },
	})
	// No container executor attached: this node runs direct-process
	// execution, so the container spec is refused with the complete reason.

	err := reconciler.Reconcile(context.Background(), &platformv1.DesiredState{
		DesiredStateRevision:     1,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{containerSpec()},
	})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v, want the direct-process refusal", outcomes)
	}
	if outcomes[0].Error.Code != directProcessNotSupportedCode {
		t.Fatalf("code = %q, want %q", outcomes[0].Error.Code, directProcessNotSupportedCode)
	}
	if outcomes[0].Error.Message != directProcessNodeMessage {
		t.Fatalf("message = %q, want the direct-process node reason", outcomes[0].Error.Message)
	}
}

// TestAnEngineThatDeclaresItsOwnFailureFailsWithinOnePoll is one half of
// the 2026-09-23 incident's regression (issue #79): the engine printed its
// fatal line and the container followed it out moments later, and the
// replica kept saying "model loading" for 29 minutes. The engine's own
// line now fails the replica within one poll of being printed -- even
// while the container still runs, the case a liveness check can never
// catch. The stderr-narrowed traceback marker is proven here too: the same
// text printed on stdout does not trip it.
func TestAnEngineThatDeclaresItsOwnFailureFailsWithinOnePoll(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.initialLogsByContainerID = map[string]string{
		"engine": "starting engine\nloading weights\n",
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:   testPlanStore,
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: containerExecutor,
		// Fast polls: one poll is the detection bound the test asserts.
		TransitionPollIntervalSeconds: 0.05,
	})

	if err := reconciler.Reconcile(context.Background(), logPhaseMarkerDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading
	}, "the replica to park in MODEL_LOADING behind the advance marker")

	// The same traceback text on STDOUT must not trip the stderr-narrowed
	// marker: an engine's formatted log lines are not the process's final
	// output, and the deployment keeps waiting.
	containerExecutor.appendContainerLogs("container-1", "Traceback (most recent call last): handled, carrying on")
	testwait.Eventually(t, func() bool {
		return strings.Contains(containerExecutor.readLogText(t, "container-1"), "handled, carrying on")
	}, "the stdout traceback line to reach the daemon's log")
	statuses := reconciler.Observe()
	if len(statuses) != 1 || statuses[0].Phase != phaseModelLoading {
		t.Fatalf("phase = %v, want MODEL_LOADING: a stdout line must not trip the stderr marker", statuses)
	}

	// The engine's own fatal line on stdout fails the replica within one
	// poll, with the matched line in the reason and the container still
	// running.
	containerExecutor.appendContainerLogs("container-1", "EngineCore failed to start.")
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail within one poll of the engine's fatal line")
	statuses = reconciler.Observe()
	if statuses[0].Error.Code != engineLogDeclaredFailureCode {
		t.Fatalf("code = %q, want %q", statuses[0].Error.Code, engineLogDeclaredFailureCode)
	}
	for _, want := range []string{
		"EngineCore failed to start.",
	} {
		if !strings.Contains(statuses[0].Error.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", statuses[0].Error.Message, want)
		}
	}
	if !statuses[0].Error.Retryable {
		t.Fatal("an engine that failed to start is retryable: the operator fixes the deployment and tries again")
	}
}

// TestAContainerThatExitsDuringModelLoadingFailsWithinOnePoll is the other
// half of the incident's regression: a container that dies printing
// nothing the vocabulary knows -- here an out-of-memory kill, tomorrow
// whatever the engine is -- fails the replica within one poll through the
// liveness check, with the exit code and the engine's final lines in the
// reason, instead of waiting out the 30-minute phase limit.
func TestAContainerThatExitsDuringModelLoadingFailsWithinOnePoll(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.initialLogsByContainerID = map[string]string{
		"engine": "starting engine\nloading weights\n",
	}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             containerExecutor,
		TransitionPollIntervalSeconds: 0.05,
	})

	// Nothing in the vLLM vocabulary names what this engine printed, so
	// only the liveness check can catch it.
	desiredState := logPhaseMarkerDesiredState()

	if err := reconciler.Reconcile(context.Background(), desiredState); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading
	}, "the replica to park in MODEL_LOADING behind the advance marker")

	// The engine dies in a way no pattern names: an allocation failure the
	// engine did not format as its own log line, then the container's exit.
	containerExecutor.appendContainerLogLines("container-1", containers.LogStreamStderr,
		"python: MemoryError: cannot allocate 83.58 GiB on device cuda:0")
	containerExecutor.setContainerState("CONTAINER_STATE_EXITED")
	containerExecutor.setContainerExitCode(1)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail within one poll of the exit")
	failedStatuses := reconciler.Observe()
	if failedStatuses[0].Error.Code != containerExitedCode {
		t.Fatalf("code = %q, want %q", failedStatuses[0].Error.Code, containerExitedCode)
	}
	for _, want := range []string{
		`container "engine" exited with code 1`,
	} {
		if !strings.Contains(failedStatuses[0].Error.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", failedStatuses[0].Error.Message, want)
		}
	}
	// The engine's last lines reach the operator as log output on the
	// failure's own context; the status line carries the one line that names
	// the cause, never the log tail.
	if quote := failedStatuses[0].Error.Context[knownerrors.LogOutput]; !strings.Contains(quote, "MemoryError: cannot allocate 83.58 GiB") {
		t.Fatalf("log output = %q, want the engine's last lines", quote)
	}
	if !strings.Contains(failedStatuses[0].StatusMessage, "Cause: the engine says: python: MemoryError: cannot allocate 83.58 GiB") {
		t.Fatalf("status line = %q, want the cause line", failedStatuses[0].StatusMessage)
	}
	if strings.Count(failedStatuses[0].StatusMessage, "\n") > 1 {
		t.Fatalf("status line = %q, want the sentence and the cause line only", failedStatuses[0].StatusMessage)
	}
}

// TestAContainerThatExitsWhileDeployingCarriesItsErrorReportIdOnTheFailure
// pins what the servers page reads: the failure's own error detail carries
// the id of the error report the same failure wrote, so the operator reading
// the reason can name the exact report minted for it — never the report of a
// different failure.
func TestAContainerThatExitsWhileDeployingCarriesItsErrorReportIdOnTheFailure(t *testing.T) {
	containerExecutor := &fakeContainerExecutor{}
	containerExecutor.initialLogsByContainerID = map[string]string{
		"engine": "starting engine\nloading weights\n",
	}
	recorder := &fakeErrorReportRecorder{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             containerExecutor,
		TransitionPollIntervalSeconds: 0.05,
		ErrorReportRecorder:           recorder.record,
	})

	if err := reconciler.Reconcile(context.Background(), logPhaseMarkerDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading
	}, "the replica to park in MODEL_LOADING behind the advance marker")

	containerExecutor.setContainerState("CONTAINER_STATE_EXITED")
	containerExecutor.setContainerExitCode(2)
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed && statuses[0].Error != nil
	}, "the replica to fail within one poll of the exit")
	failure := reconciler.Observe()[0].Error
	reports := recorder.recorded()
	if len(reports) != 1 {
		t.Fatalf("error reports = %+v, want exactly the one this failure wrote", reports)
	}
	if got := failure.Context[errorReportIDContextKey]; got != "___probe___-error-report-1" {
		t.Fatalf("failure context %q = %q, want the id of the report this failure wrote",
			errorReportIDContextKey, got)
	}
	// The report itself never names itself: the map the recorder was handed
	// stays without the id, so the id rides only the failure's own context.
	if _, selfNamed := reports[0].context[errorReportIDContextKey]; selfNamed {
		t.Fatalf("the error report's own context names itself: %v", reports[0].context)
	}
}

// inspectCalls is how many times Inspect ran, so a test can pin which paths
// ask Docker and which reuse what an observation already read.
func (f *fakeContainerExecutor) inspectCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inspects
}
