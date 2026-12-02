package managementstream

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeWorkloadObserver is a scriptable workload observation source.
type fakeWorkloadObserver struct {
	mu          sync.Mutex
	observation WorkloadObservation
	err         error
	calls       int
}

func (f *fakeWorkloadObserver) ObserveWorkloads(ctx context.Context) (WorkloadObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	observation := f.observation
	observation.Transfers = append([]*platformv1.TransferProgress(nil), f.observation.Transfers...)
	observation.Replicas = append([]*platformv1.InferenceServiceReplicaStatus(nil), f.observation.Replicas...)
	observation.ModelImages = append([]*platformv1.ModelImage(nil), f.observation.ModelImages...)
	observation.ModelWeights = append([]*platformv1.ModelWeightDirectory(nil), f.observation.ModelWeights...)
	observation.CachedFileSets = append([]*platformv1.CachedFileSet(nil), f.observation.CachedFileSets...)
	observation.ResourceResults = append([]*platformv1.ResourceResult(nil), f.observation.ResourceResults...)
	return observation, f.err
}

func (f *fakeWorkloadObserver) set(observation WorkloadObservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observation = observation
}

func (f *fakeWorkloadObserver) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func replicaStatus(id string, phase platformv1.InferenceServiceReplicaPhase, message string) *platformv1.InferenceServiceReplicaStatus {
	return &platformv1.InferenceServiceReplicaStatus{
		InferenceServiceReplicaId: id,
		Phase:                     phase,
		StatusMessage:             message,
	}
}

func replicaResource(id string, phase platformv1.ResourcePhase) *platformv1.ResourceResult {
	return &platformv1.ResourceResult{
		ResourceId: id,
		Kind:       platformv1.ResourceKind_RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
		Phase:      phase,
	}
}

func transferProgress(id string, completed, total uint64) *platformv1.TransferProgress {
	return &platformv1.TransferProgress{
		TransferId:     id,
		ResourceId:     "busybox:1.36.1",
		ResourceKind:   platformv1.ResourceKind_RESOURCE_KIND_MODEL_IMAGE,
		Phase:          platformv1.TransferPhase_TRANSFER_PHASE_DOWNLOADING,
		CompletedBytes: completed,
		TotalBytes:     total,
		UpdatedAt:      timestamppb.Now(),
	}
}

// runningTransferProgress is one model-weight download mid-flight: the
// observation the reconciler builds from an active job row, with the
// percent, speed, and both timestamps the control plane's inventory
// renders. The regression this guards: an observation layer that drops the
// job row's progress columns sends a "downloading, zero bytes" event, the
// Redis progress entry never changes, its TTL expires, and the panel's
// transfer list goes blank while the download runs.
func runningTransferProgress(id string, completed, total uint64, percent uint32, bytesPerSecond uint64) *platformv1.TransferProgress {
	transfer := transferProgress(id, completed, total)
	transfer.ResourceId = "unsloth--Qwen3.8-27B-NVFP4--model"
	transfer.ResourceKind = platformv1.ResourceKind_RESOURCE_KIND_MODEL_WEIGHT
	transfer.StatusMessage = "Downloading 3 of 12 files"
	transfer.ProgressPercent = percent
	transfer.BytesPerSecond = bytesPerSecond
	transfer.StartedAt = timestamppb.Now()
	return transfer
}

func progressTestSettings(nodeID string) Settings {
	settings := testSettings(nodeID)
	settings.TransferProgressIntervalSeconds = 0.02
	return settings
}

func TestProgressReportsReplicaStatusChangesAndFreshSnapshots(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, progressTestSettings(nodeID))
	observer := &fakeWorkloadObserver{}
	client.SetWorkloadObserver(observer)

	observer.set(WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_PENDING, "Queued"),
		},
		ResourceResults: []*platformv1.ResourceResult{
			replicaResource("replica-1", platformv1.ResourcePhase_RESOURCE_PHASE_PENDING),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedReplicaStatuses()) >= 1 }, "the first replica status event")

	// The replica reaches READY: one status event for the change, and a
	// fresh snapshot carrying the new phase.
	observer.set(WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY, "Running"),
		},
		ResourceResults: []*platformv1.ResourceResult{
			replicaResource("replica-1", platformv1.ResourcePhase_RESOURCE_PHASE_READY),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedReplicaStatuses()) >= 2 }, "the second replica status event")
	statuses := fake.ReceivedReplicaStatuses()
	if statuses[0].Phase != "INFERENCE_SERVICE_REPLICA_PHASE_PENDING" || statuses[1].Phase != "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
		t.Fatalf("replica status events = %+v, want PENDING then READY", statuses)
	}
	testwait.Eventually(t, func() bool {
		for _, snapshot := range fake.ReceivedSnapshots() {
			for _, replica := range snapshot.Replicas {
				if replica.ReplicaID == "replica-1" && replica.Phase == "INFERENCE_SERVICE_REPLICA_PHASE_READY" {
					return true
				}
			}
		}
		return false
	}, "a snapshot carrying the ready replica")

	// Unchanged rounds are driven explicitly in TestProgressDeduplicatesCompletedRounds.
}

func TestProgressReportsTransferChangesButNotTimestampOnlyChanges(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, progressTestSettings(nodeID))
	observer := &fakeWorkloadObserver{}
	client.SetWorkloadObserver(observer)

	observer.set(WorkloadObservation{
		Transfers: []*platformv1.TransferProgress{transferProgress("transfer-1", 10, 100)},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedTransfers()) >= 1 }, "the first transfer event")

	// The virtual-clock round test covers timestamp-only observations.
	seen := len(fake.ReceivedTransfers())

	// Real progress: exactly one new event.
	observer.set(WorkloadObservation{
		Transfers: []*platformv1.TransferProgress{transferProgress("transfer-1", 50, 100)},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedTransfers()) >= seen+1 }, "the progress transfer event")
	transfers := fake.ReceivedTransfers()
	if transfers[len(transfers)-1].CompletedBytes != 50 {
		t.Fatalf("last transfer event = %+v, want the progress change", transfers[len(transfers)-1])
	}
}

// A transfer event reported for a job whose row carries progress must carry
// that progress whole — nonzero bytes, percent, and speed, plus both
// timestamps — when it reaches the control plane. The bytes moving every
// report is what keeps the control plane's progress cache (a 60-second TTL)
// alive, so an event with zeroed fields is the blank-panel defect even
// though the event itself is sent.
func TestProgressEventsCarryTheUnderlyingJobProgressWhole(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, progressTestSettings(nodeID))
	observer := &fakeWorkloadObserver{}
	client.SetWorkloadObserver(observer)

	observer.set(WorkloadObservation{
		Transfers: []*platformv1.TransferProgress{
			runningTransferProgress("transfer-1", 8_300_000_000, 23_400_000_000, 35, 23_400_000),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedTransfers()) >= 1 }, "the running download's transfer event")

	received := fake.ReceivedTransfers()[0]
	if received.CompletedBytes != 8_300_000_000 || received.TotalBytes != 23_400_000_000 {
		t.Fatalf("wire bytes = %d/%d, want the job row's 8.3/23.4 GB", received.CompletedBytes, received.TotalBytes)
	}
	if received.ProgressPercent != 35 {
		t.Fatalf("wire percent = %d, want 35", received.ProgressPercent)
	}
	if received.BytesPerSecond != 23_400_000 {
		t.Fatalf("wire bytes_per_second = %d, want the measured 23.4 MB/s", received.BytesPerSecond)
	}
	if !received.StartedAtSet || !received.UpdatedAtSet {
		t.Fatalf("wire timestamps = started %v updated %v, both must be set", received.StartedAtSet, received.UpdatedAtSet)
	}

	// The bytes move: the next report fires another event carrying the new
	// numbers, so the control plane's cache stays fresh while the download
	// runs.
	observer.set(WorkloadObservation{
		Transfers: []*platformv1.TransferProgress{
			runningTransferProgress("transfer-1", 9_100_000_000, 23_400_000_000, 38, 23_100_000),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedTransfers()) >= 2 }, "the moved progress to be reported")
	latest := fake.ReceivedTransfers()[len(fake.ReceivedTransfers())-1]
	if latest.CompletedBytes != 9_100_000_000 || latest.ProgressPercent != 38 || latest.BytesPerSecond != 23_100_000 {
		t.Fatalf("latest event = %+v, want the moved progress whole", latest)
	}
}

func TestDesiredStateIsAppliedExactlyOnceWhenEveryResourceIsReady(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, progressTestSettings(nodeID))
	observer := &fakeWorkloadObserver{}
	client.SetWorkloadObserver(observer)

	// Push an empty desired state: every (zero) resource is READY, so it is
	// applied immediately.
	fake.PushDesiredState(testDesiredState(nodeID, 1).GetDesiredState())
	testwait.Eventually(t, func() bool { return client.Status().DesiredStateRevision == 1 }, "revision 1 to be applied")

	// A revision with one pending replica: RECONCILING while it is pending,
	// APPLIED once it is READY. The pending observation is in place before
	// the push, so the immediate result sees it.
	pending := WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_PENDING, "Queued"),
		},
		ResourceResults: []*platformv1.ResourceResult{
			replicaResource("replica-1", platformv1.ResourcePhase_RESOURCE_PHASE_PENDING),
		},
	}
	observer.set(pending)
	fake.PushDesiredState(testDesiredState(nodeID, 2).GetDesiredState())
	testwait.Eventually(t, func() bool {
		results := fake.ReceivedDesiredStateResults()
		return len(results) >= 1 &&
			results[len(results)-1].DesiredStateRevision == 2 &&
			results[len(results)-1].State == "APPLY_STATE_RECONCILING"
	}, "revision 2 to be reconciling")

	ready := WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY, "Running"),
		},
		ResourceResults: []*platformv1.ResourceResult{
			replicaResource("replica-1", platformv1.ResourcePhase_RESOURCE_PHASE_READY),
		},
	}
	observer.set(ready)
	// The wait is for the APPLIED result itself, not the accepted revision:
	// the revision moves when the desired state is accepted, while APPLIED
	// rides the progress loop's next poll, and a check that reads the
	// results the instant the revision moves races that poll.
	testwait.Eventually(t, func() bool {
		return countResults(fake.ReceivedDesiredStateResults(), 2, "APPLY_STATE_APPLIED") >= 1
	}, "revision 2 to be applied")

	results := fake.ReceivedDesiredStateResults()
	applied := countResults(results, 2, "APPLY_STATE_APPLIED")
	if applied != 1 {
		t.Fatalf("APPLIED results for revision 2 = %d, want exactly one (results: %+v)", applied, results)
	}
	// The APPLIED result carries every resource of the revision.
	for _, result := range results {
		if result.DesiredStateRevision == 2 && result.State == "APPLY_STATE_APPLIED" {
			if len(result.ResourceIDs) != 1 || result.ResourceIDs[0] != "replica-1" {
				t.Fatalf("APPLIED resources = %v, want the replica", result.ResourceIDs)
			}
		}
	}

	// Stable READY rounds are verified with a controlled clock below.
}

func TestDesiredStateReconcilingReportsFailedResourcesOncePerChange(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	client, _, _ := startClient(t, store, progressTestSettings(nodeID))
	observer := &fakeWorkloadObserver{}
	client.SetWorkloadObserver(observer)

	fake.PushDesiredState(testDesiredState(nodeID, 3).GetDesiredState())
	failed := func(message string) WorkloadObservation {
		return WorkloadObservation{
			ResourceResults: []*platformv1.ResourceResult{{
				ResourceId: "replica-1",
				Kind:       platformv1.ResourceKind_RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
				Phase:      platformv1.ResourcePhase_RESOURCE_PHASE_FAILED,
				Error: &platformv1.ErrorDetail{
					Code:      "inference-service-replica-container-start-failed",
					Message:   message,
					Retryable: true,
				},
			}},
		}
	}
	observer.set(failed("Docker refused to create the container: no such image"))
	// The immediate RECONCILING from the desired-state handler and the
	// progress loop's first poll both report the failure (the handler clears
	// the fingerprint so the first poll re-reports it); from then on the same failure is silent.
	testwait.Eventually(t, func() bool {
		return countResults(fake.ReceivedDesiredStateResults(), 3, "APPLY_STATE_RECONCILING") >= 2
	}, "the immediate and first-poll RECONCILING with the failed resource")

	// The same failure recurring: silent, not once per poll.
	seen := countResults(fake.ReceivedDesiredStateResults(), 3, "APPLY_STATE_RECONCILING")

	// The failure detail changes: reported again, with the complete reason.
	observer.set(failed("Docker refused to start the container: runtime error"))
	testwait.Eventually(t, func() bool {
		return countResults(fake.ReceivedDesiredStateResults(), 3, "APPLY_STATE_RECONCILING") >= seen+1
	}, "the changed failure to be reported")
	var last fakecontrolplane.RecordedDesiredStateResult
	for _, result := range fake.ReceivedDesiredStateResults() {
		if result.DesiredStateRevision == 3 && result.State == "APPLY_STATE_RECONCILING" {
			last = result
		}
	}
	if len(last.FailedResources) != 1 || last.FailedResources[0].ResourceID != "replica-1" ||
		last.FailedResources[0].ErrorMessage != "Docker refused to start the container: runtime error" {
		t.Fatalf("last RECONCILING = %+v, want the changed failure with the complete reason on the resource", last)
	}
}

// startClientPrepared starts a client with the observer attached before the
// first connection, so the progress goroutine rides connection one.
func startClientPrepared(t *testing.T, store *state.Store, settings Settings, prepare func(*Client)) (*Client, context.CancelFunc) {
	t.Helper()
	settings = withNodeIdentity(t, settings)
	ctx, cancel := context.WithCancel(context.Background())
	outbox := nodeevents.New(store, settings.InferenceNodeID, nil)
	client := New(settings, store, outbox, nil)
	if prepare != nil {
		prepare(client)
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = client.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Error("the client did not stop within 5 seconds of cancellation")
		}
	})
	return client, cancel
}

// rotateControlPlane moves the client to a second fake control plane: the
// first endpoint is disabled, the second enabled, and the first server
// stopped so the node's connection breaks and rotates.
func rotateControlPlane(t *testing.T, databasePath, from, to string, fromServer *fakecontrolplane.Server) {
	t.Helper()
	inspection := openInspection(t, databasePath)
	if _, err := inspection.ExecContext(
		context.Background(),
		"UPDATE control_plane_endpoints SET enabled = 0 WHERE control_plane_address = ?", from,
	); err != nil {
		t.Fatalf("disabling the first endpoint: %v", err)
	}
	if _, err := inspection.ExecContext(
		context.Background(),
		`INSERT INTO control_plane_endpoints (
			control_plane_address, control_plane_node_id, endpoint_source, topology_revision, enabled
		) VALUES (?, NULL, 'bootstrap', NULL, 1)
		ON CONFLICT(control_plane_address) DO UPDATE SET enabled = 1`,
		to,
	); err != nil {
		t.Fatalf("enabling the second endpoint: %v", err)
	}
	fromServer.Stop()
}

func TestAppliedIsNotResentWhenTheSameRevisionIsRedelivered(t *testing.T) {
	fake := startFake(t)
	store, nodeID, databasePath := openStoreWithEndpoints(t, fake.Address())
	desiredState := testDesiredState(nodeID, 5)
	observer := &fakeWorkloadObserver{observation: WorkloadObservation{
		ResourceResults: []*platformv1.ResourceResult{{
			ResourceId: "victoria-metrics",
			Kind:       platformv1.ResourceKind_RESOURCE_KIND_CONNECTION,
			Phase:      platformv1.ResourcePhase_RESOURCE_PHASE_READY,
		}},
	}}
	client, _ := startClientPrepared(t, store, progressTestSettings(nodeID), func(client *Client) {
		client.SetWorkloadObserver(observer)
	})
	fake.SetMessagesAfterConfirmation(desiredState)

	// The wait is for the APPLIED result itself: the reported revision
	// flips just before that result is queued, and it still has the whole
	// send pipeline to travel afterwards.
	testwait.Eventually(t, func() bool {
		return countResults(fake.ReceivedDesiredStateResults(), 5, "APPLY_STATE_APPLIED") >= 1
	}, "revision 5 to be applied")
	if applied := countResults(fake.ReceivedDesiredStateResults(), 5, "APPLY_STATE_APPLIED"); applied != 1 {
		t.Fatalf("APPLIED results for revision 5 = %d, want exactly one", applied)
	}

	// The control plane re-delivers the identical revision (a reconnect, a
	// resend): ACCEPTED and RECONCILING again, but never a second APPLIED.
	second := startFake(t, fakecontrolplane.WithDesiredState(desiredState.GetDesiredState()))
	defer second.Stop()
	rotateControlPlane(t, databasePath, fake.Address(), second.Address(), fake)
	testwait.Eventually(t, func() bool { return client.Status().Handshakes >= 2 }, "the reconnect to the second control plane")
	testwait.Eventually(t, func() bool {
		return countResults(second.ReceivedDesiredStateResults(), 5, "APPLY_STATE_RECONCILING") >= 1
	}, "the re-delivered revision to be accepted and reconciled again")
	if applied := countResults(second.ReceivedDesiredStateResults(), 5, "APPLY_STATE_APPLIED"); applied != 0 {
		t.Fatalf("APPLIED results for revision 5 on the second control plane = %d, want 0 (already applied)", applied)
	}
	// The node's applied revision survives the reconnect.
	if client.Status().DesiredStateRevision != 5 {
		t.Fatalf("applied revision = %d after the reconnect, want 5", client.Status().DesiredStateRevision)
	}
}

func TestProgressKeepsPollingWhenObservationFails(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &recordingFailureRecorder{}
	client, _, _ := startClient(t, store, progressTestSettings(nodeID), func(client *Client) {
		client.SetUnexpectedExceptionRecorder(recorder.record)
	})
	observer := &fakeWorkloadObserver{err: fmt.Errorf("the reconcilers are wedged")}
	client.SetWorkloadObserver(observer)

	// The failing poll is retried; once it recovers, the observation flows.
	testwait.Eventually(t, func() bool { return recorder.calls() > 0 }, "the failed observation to be reported before recovery")
	observer.setError(nil)
	observer.set(WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY, "Running"),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedReplicaStatuses()) >= 1 }, "the observation after recovery")
}

// TestObservationFailuresAreRedactedInTheLogAndReportedPerPass pins the
// observe loop's failure handling: an observation failure's detail is
// redacted before it reaches the log — it can echo credentials from a
// configured provider URL — and every failed pass is recorded as an
// unexpected-exception error report under the loop's domain and
// operation; the repeats of a streak are counted onto one report by the
// writer's coalescing window, not by this client.
func TestObservationFailuresAreRedactedInTheLogAndReportedPerPass(t *testing.T) {
	fake := startFake(t)
	store, nodeID, _ := openStoreWithEndpoints(t, fake.Address())
	recorder := &recordingFailureRecorder{}
	observeLog := &logRecorder{}
	client, _, _ := startClient(t, store, progressTestSettings(nodeID), func(client *Client) {
		client.SetUnexpectedExceptionRecorder(recorder.record)
		client.log = slog.New(observeLog)
	})
	observer := &fakeWorkloadObserver{
		err: fmt.Errorf("the storage provider refused the listing: bearer sekret-token-456"),
	}
	client.SetWorkloadObserver(observer)

	// Observe completed reports, not a guessed number of elapsed intervals.
	testwait.Eventually(t, func() bool { return recorder.calls() >= 2 }, "two failed observation reports")

	observeLog.mu.Lock()
	logText := observeLog.String()
	observeLog.mu.Unlock()
	if strings.Contains(logText, "sekret-token-456") {
		t.Fatalf("the observation-failure log = %q, want the bearer token redacted", logText)
	}
	if !strings.Contains(logText, "[REDACTED]") || !strings.Contains(logText, "storage provider refused") {
		t.Fatalf("the observation-failure log = %q, want the redacted reason in full", logText)
	}

	// Every failed pass is reported — the loop records each one and
	// lets the writer's coalescing window count the streak — with the
	// observe operation for this site.
	if calls := recorder.calls(); calls < 2 {
		t.Fatalf("the recorder was called %d times across a failing streak, want every failed pass", calls)
	}
	operation, recorded := recorder.first()
	if operation != "reconcile: observe" {
		t.Fatalf("the recorded operation = %q, want the observe operation", operation)
	}
	if recorded == nil || !strings.Contains(recorded.Error(), "storage provider refused") {
		t.Fatalf("the recorded error = %v, want the observer's own reason", recorded)
	}

	// The loop is still polling: once the observation recovers, the
	// observation flows.
	observer.setError(nil)
	observer.set(WorkloadObservation{
		Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("replica-1", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY, "Running"),
		},
	})
	testwait.Eventually(t, func() bool { return len(fake.ReceivedReplicaStatuses()) >= 1 }, "the observation after recovery")
}

func countResults(results []fakecontrolplane.RecordedDesiredStateResult, revision uint64, state string) int {
	count := 0
	for _, result := range results {
		if result.DesiredStateRevision == revision && result.State == state {
			count++
		}
	}
	return count
}

// The reporting loop runs without a network in this test. Virtual time and
// quiescence make "no duplicate message" a completed round's answer, rather
// than a wall-clock interval during which the loop might not have run.
func TestProgressDeduplicatesCompletedRounds(t *testing.T) {
	replicas := func(message string) WorkloadObservation {
		return WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{
			replicaStatus("___probe___replica", platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY, message),
		}}
	}
	failed := func(message string) WorkloadObservation {
		return WorkloadObservation{ResourceResults: []*platformv1.ResourceResult{{
			ResourceId: "___probe___replica", Kind: platformv1.ResourceKind_RESOURCE_KIND_INFERENCE_SERVICE_REPLICA,
			Phase: platformv1.ResourcePhase_RESOURCE_PHASE_FAILED,
			Error: &platformv1.ErrorDetail{Code: "container-start-failed", Message: message},
		}}}
	}
	for _, scenario := range []struct {
		name        string
		observation func() WorkloadObservation
		change      func(*Client, *fakeWorkloadObserver)
	}{
		{
			name:        "unchanged replica status",
			observation: func() WorkloadObservation { return replicas("Running") },
			change:      func(_ *Client, observer *fakeWorkloadObserver) { observer.set(replicas("Ready to serve")) },
		},
		{
			name: "timestamp-only transfer changes",
			observation: func() WorkloadObservation {
				return WorkloadObservation{Transfers: []*platformv1.TransferProgress{transferProgress("___probe___transfer", 10, 100)}}
			},
			change: func(_ *Client, observer *fakeWorkloadObserver) {
				observer.set(WorkloadObservation{Transfers: []*platformv1.TransferProgress{transferProgress("___probe___transfer", 50, 100)}})
			},
		},
		{
			name:        "unchanged resource failure",
			observation: func() WorkloadObservation { return failed("No such image") },
			change: func(_ *Client, observer *fakeWorkloadObserver) {
				observer.set(failed("Container runtime refused startup"))
			},
		},
		{
			name:        "already applied revision",
			observation: func() WorkloadObservation { return WorkloadObservation{} },
			change:      func(client *Client, _ *fakeWorkloadObserver) { client.beginReconciling(2) },
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := New(progressTestSettings("___probe___inference_node"), nil, nil, nil)
				observer := &fakeWorkloadObserver{observation: scenario.observation()}
				client.SetWorkloadObserver(observer)
				client.beginReconciling(1)
				outbound := make(chan *platformv1.InferenceNodeMessage, 32)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go client.sendObservedProgress(ctx, outbound, nil)
				synctest.Wait()
				if len(outbound) == 0 {
					t.Fatal("the first observation emitted no message")
				}
				for len(outbound) > 0 {
					<-outbound
				}
				for round := 1; round <= 5; round++ {
					observer.set(scenario.observation())
					synctest.Sleep(client.progressInterval())
					if observer.calls != round+1 {
						t.Fatalf("completed observations = %d, want %d", observer.calls, round+1)
					}
					if len(outbound) != 0 {
						t.Fatalf("stable round %d emitted %d duplicate messages", round, len(outbound))
					}
				}
				scenario.change(client, observer)
				synctest.Sleep(client.progressInterval())
				if len(outbound) == 0 {
					t.Fatal("a real change emitted no message after the stable rounds")
				}
			})
		})
	}
}

func TestTheSnapshotReportsTheDeploymentPlansTheNodeHolds(t *testing.T) {
	client := &Client{settings: progressTestSettings("node-1")}
	held := []string{"tree-" + strings.Repeat("a", 64), "tree-" + strings.Repeat("b", 64)}

	message := client.buildSnapshotMessage(nil, WorkloadObservation{HeldDeploymentPlanDigests: held})

	if got := message.GetSnapshot().GetHeldDeploymentPlanDigests(); !slices.Equal(got, held) {
		t.Fatalf("held_deployment_plan_digests = %v, want %v", got, held)
	}
}

func TestTheSnapshotReportsTheGpuHealthMonitoringStatusOnlyWhenThereIsOne(t *testing.T) {
	client := &Client{settings: progressTestSettings("node-1")}
	if got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetGpuHealthMonitoring(); got != nil {
		t.Fatalf("without a source the snapshot reports %v, want none", got)
	}

	var latest *platformv1.GpuHealthMonitoringStatus
	client.SetGpuHealthMonitoringStatusSource(func() *platformv1.GpuHealthMonitoringStatus { return latest })
	if got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetGpuHealthMonitoring(); got != nil {
		t.Fatalf("before an answer the snapshot reports %v, want none", got)
	}

	latest = &platformv1.GpuHealthMonitoringStatus{
		State:         platformv1.GpuHealthMonitoringStatus_FAILED,
		FailureReason: "the DCGM exporter container started but never answered",
		ErrorReportId: "01f105d3-2f5f-7cc1-8fa2-8b1d0e42d0d4",
	}
	got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetGpuHealthMonitoring()
	if got.GetState() != platformv1.GpuHealthMonitoringStatus_FAILED ||
		got.GetFailureReason() != "the DCGM exporter container started but never answered" ||
		got.GetErrorReportId() != "01f105d3-2f5f-7cc1-8fa2-8b1d0e42d0d4" {
		t.Fatalf("gpu_health_monitoring = %v, want the failed state with its reason and report id", got)
	}
}

func TestTheSnapshotReportsTheObservedPublicAddressOnlyWhenThereIsOne(t *testing.T) {
	client := &Client{settings: progressTestSettings("node-1")}
	if got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetObservedPublicAddress(); got != nil {
		t.Fatalf("without a source the snapshot reports %v, want none", got)
	}

	var latest *platformv1.ObservedPublicAddress
	client.SetObservedPublicAddressSource(func() *platformv1.ObservedPublicAddress { return latest })
	if got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetObservedPublicAddress(); got != nil {
		t.Fatalf("before an answer the snapshot reports %v, want none", got)
	}

	observedAt := timestamppb.New(time.Date(2026, 9, 26, 10, 0, 0, 0, time.UTC))
	latest = &platformv1.ObservedPublicAddress{Address: "198.51.100.20", ObservedAt: observedAt}
	got := client.buildSnapshotMessage(nil, WorkloadObservation{}).GetSnapshot().GetObservedPublicAddress()
	if got.GetAddress() != "198.51.100.20" || !got.GetObservedAt().AsTime().Equal(observedAt.AsTime()) {
		t.Fatalf("observed_public_address = %v, want 198.51.100.20 at %v", got, observedAt.AsTime())
	}
}
