// The removal-flow regression tests, one per pinned removal behavior:
// the two-loop removal that dismisses every settled job (including the jobs
// that were already terminal when the removal began), the warning-and-no-
// dismiss for a job that never settles, the re-add that never adopts a
// dying job, and the cancel classification that settles a control-plane
// cancel inside the removal's settle timeout.
package modelweights

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// seedTrackedWeight applies one revision that tracks a weight and flips its
// enqueued job to the given state, so a later revision can remove it.
func seedTrackedWeight(t *testing.T, reconciler *Reconciler, queue *fakeQueue, id string, jobState string) string {
	t.Helper()
	ctx := context.Background()
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec(id))); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(queue.jobs))
	}
	queue.jobs[0].State = jobState
	return queue.jobs[0].ID
}

// A job that was already terminal when the removal began is dismissed too:
// the removal's second loop waits for and dismisses every job of the
// destination, not only the ones it cancelled itself. The orphaned
// cancelled job is what accumulated forever before the second dismiss loop.
func TestRemovalDismissesEverySettledJobIncludingPreTerminalOnes(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{settleAfterPolls: map[string]int{}}
	reconciler.SetQueue(queue)

	// The weight is tracked with a live job; an older, already-cancelled
	// job for the same destination is the orphan the old fused loop skipped.
	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)
	olderJob := Job{
		ID: "older-cancelled", Source: onpremAiJobSource("weights"),
		Destination: queue.jobs[0].Destination, State: jobStateCancelled,
	}
	queue.jobs = append([]Job{olderJob}, queue.jobs...)
	// The live job settles two polls after its cancel, like a worker that
	// notices the cancel at its next chunk boundary.
	queue.settleAfterPolls[dyingJobID] = 2

	directory := filepath.Join(root, "onprem-ai", "weights")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}

	// The next revision drops the weight: the removal runs.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	if len(queue.cancelCalls) != 1 || queue.cancelCalls[0] != dyingJobID {
		t.Fatalf("cancelCalls = %v, want only the live job %s", queue.cancelCalls, dyingJobID)
	}
	if len(queue.dismissCalls) != 2 {
		t.Fatalf("dismissCalls = %v, want both jobs dismissed (the settled live job and the pre-cancelled one)", queue.dismissCalls)
	}
	for _, jobID := range []string{olderJob.ID, dyingJobID} {
		for _, job := range queue.jobs {
			if job.ID == jobID {
				t.Fatalf("job %s survived the removal; want it dismissed", jobID)
			}
		}
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("the removed directory still exists: %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 0 {
		t.Fatalf("records = %v (err %v), want the row forgotten", records, err)
	}
}

// A removal takes each stopped download's staging directory with it: the
// .<name>.<job_id>.partial a cancelled download leaves beside its destination
// is outside every listing, so without this it held its bytes on the disk
// forever (issue #154, item 17). A sibling weight's staging is untouched.
func TestRemovalRemovesTheStagingDirectoriesOfTheJobsItDismisses(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{settleAfterPolls: map[string]int{}}
	reconciler.SetQueue(queue)

	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)
	destination := filepath.Join(root, "onprem-ai", "weights")
	queue.jobs[0].Destination = destination
	queue.settleAfterPolls[dyingJobID] = 1
	staging := stagingDirectory(destination, dyingJobID)
	if err := os.MkdirAll(filepath.Join(staging, "model"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "model", "part.safetensors"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := stagingDirectory(filepath.Join(root, "onprem-ai", "other"), "other-job")
	if err := os.MkdirAll(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("the stopped download's staging directory %s survived the removal: %v", staging, err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("another weight's staging directory was touched: %v", err)
	}
}

// A job that never settles within the cancel settle timeout is never
// dismissed: the removal logs its warning — the directory is removed
// anyway — and no dismiss is attempted against a job that is still running.
func TestRemovalWarnsAndNeverDismissesAnUnsettledJob(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	var logBuffer bytes.Buffer
	reconciler.logger = slog.New(slog.NewTextHandler(&logBuffer, nil))
	// The production timeout is 15 seconds; the test shortens the wait so
	// the unsettled branch is reached in milliseconds.
	reconciler.cancelSettleTimeout = 300 * time.Millisecond
	reconciler.cancelPollInterval = 40 * time.Millisecond

	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)

	directory := filepath.Join(root, "onprem-ai", "weights")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	if len(queue.dismissCalls) != 0 {
		t.Fatalf("dismissCalls = %v, want none: an unsettled job is never dismissed", queue.dismissCalls)
	}
	logged := logBuffer.String()
	if !bytes.Contains([]byte(logged), []byte("did not stop within the cancel settle timeout")) {
		t.Fatalf("log = %q, want the removal-anyway warning", logged)
	}
	if !bytes.Contains([]byte(logged), []byte(dyingJobID)) {
		t.Fatalf("log = %q, want the warning to name the job %s", logged, dyingJobID)
	}
	// The job itself survives as unsettled, the directory is removed anyway,
	// and the row is forgotten.
	if len(queue.jobs) != 1 || queue.jobs[0].State != jobStateCancelRequested {
		t.Fatalf("jobs = %+v, want the unsettled job left in cancel_requested", queue.jobs)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("the removed directory still exists: %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 0 {
		t.Fatalf("records = %v (err %v), want the row forgotten", records, err)
	}
}

// A re-add after a removal never adopts a dying job: the decision table
// treats a cancel-requested latest job as cancelled for reuse, so a fresh
// job is enqueued for the weight instead of a row that names a job already
// on its way out — the corpse row that reported the weight REMOVING forever.
func TestReAddNeverAdoptsADyingJob(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	// Shorten the settle wait: the dying job never settles, and the test
	// only needs the removal to run past its timeout.
	reconciler.cancelSettleTimeout = 200 * time.Millisecond
	reconciler.cancelPollInterval = 40 * time.Millisecond

	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)

	// The removal: the dying job never settles, so it survives the removal
	// in cancel_requested, exactly the race the live sequence produced.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatalf("removal Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != jobStateCancelRequested {
		t.Fatalf("jobs = %+v, want the dying job still in cancel_requested", queue.jobs)
	}

	// The re-add, the user's retry click: the fresh revision must not point
	// the row at the dying job.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("re-add Reconcile() error = %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v (err %v), want the weight tracked again", records, err)
	}
	record := records[0]
	if record.DownloadJobID == nil {
		t.Fatal("the re-added weight has no job id")
	}
	if *record.DownloadJobID == dyingJobID {
		t.Fatalf("the re-add adopted the dying job %s; a fresh job must be enqueued", dyingJobID)
	}
	if len(queue.jobs) != 2 {
		t.Fatalf("jobs = %d, want the dying job plus the fresh one", len(queue.jobs))
	}
	if queue.jobs[1].ID != *record.DownloadJobID {
		t.Fatalf("the row names %q, want the fresh job %q", *record.DownloadJobID, queue.jobs[1].ID)
	}
}

// While the dying job is still unsettled, the enqueue the re-add performs
// surfaces the queue's conflict refusal — the same refusal the queue
// raises for any enqueue against a non-terminal job — as a retryable
// per-weight failure, never as adoption.
func TestReAddSurfacesTheQueueConflictWhileTheDyingJobSettles(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	// Shorten the settle wait: the dying job never settles, and the test
	// only needs the removal to run past its timeout.
	reconciler.cancelSettleTimeout = 200 * time.Millisecond
	reconciler.cancelPollInterval = 40 * time.Millisecond

	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatalf("removal Reconcile() error = %v", err)
	}

	// The durable queue refuses an enqueue that targets a destination with
	// a non-terminal job: the re-add's enqueue surfaces that refusal.
	queue.enqueueF = func(_ JobSource, destination string) (Job, error) {
		return Job{}, &downloadqueue.JobConflictError{
			Message: fmt.Sprintf("an active download already targets this destination: %s", destination),
		}
	}
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("re-add Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v, want the enqueue conflict reported on the weight", outcomes)
	}
	if !bytes.Contains([]byte(outcomes[0].Error.Message), []byte("an active download already targets this destination")) {
		t.Fatalf("error message = %q, want the queue's conflict refusal carried whole", outcomes[0].Error.Message)
	}
	if !outcomes[0].Error.Retryable {
		t.Fatal("the enqueue conflict must be retryable; the next revision enqueues afresh")
	}
	// The row never names the dying job.
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v (err %v), want the weight tracked", records, err)
	}
	if records[0].DownloadJobID != nil && *records[0].DownloadJobID == dyingJobID {
		t.Fatalf("the re-add adopted the dying job %s through the conflict path", dyingJobID)
	}
}

// A cancellation request from the control plane finishes the job cancelled —
// it is not a shutdown, so it is never released back to queued. The merged
// check this replaced released a cancel-requested job instead, a release the
// queue refuses in that state, leaving the job un-settled until its lease
// expired and every removal's settle wait out of time.
func TestManagerControlPlaneCancelFinishesCancelledNotReleased(t *testing.T) {
	store := &fakePullStore{
		jobs:                  map[string]*Job{"job-c": {ID: "job-c", Source: onpremAiJobSource("m"), Destination: "/d"}},
		cancellationRequested: func(string, string) (bool, error) { return true, nil },
	}
	Manager := newTestManager(t, DefaultManagerConfig(), store, nil)

	if err := Manager.settleJob(Job{ID: "job-c"}, "token", fmt.Errorf("download cancelled"), false); err != nil {
		t.Fatal(err)
	}

	if len(store.finishCalls) != 1 || store.finishCalls[0] != "job-c:cancelled" {
		t.Fatalf("finishCalls = %v, want the job finished cancelled", store.finishCalls)
	}
	if len(store.releaseCalls) != 0 {
		t.Fatalf("releaseCalls = %v, want none: a control-plane cancel is not a shutdown", store.releaseCalls)
	}
}

// Shutdown releases unfinished work when no durable cancellation was requested.
func TestManagerShutdownReleasesTheJob(t *testing.T) {
	store := &fakePullStore{
		jobs:                  map[string]*Job{"job-s": {ID: "job-s", Source: onpremAiJobSource("m"), Destination: "/d"}},
		cancellationRequested: func(string, string) (bool, error) { return false, nil },
	}
	Manager := newTestManager(t, DefaultManagerConfig(), store, nil)

	if err := Manager.settleJob(Job{ID: "job-s"}, "token", fmt.Errorf("download cancelled"), true); err != nil {
		t.Fatal(err)
	}

	if len(store.releaseCalls) != 1 || store.releaseCalls[0] != "job-s" {
		t.Fatalf("releaseCalls = %v, want the job released for the next start", store.releaseCalls)
	}
	if len(store.finishCalls) != 0 {
		t.Fatalf("finishCalls = %v, want none: a shutdown never finishes the job", store.finishCalls)
	}
}

// The full settle path over the real durable queue: a download cancelled
// through the queue — the removal's own call — reaches the terminal
// cancelled state well inside the removal's settle timeout, so the removal
// dismisses it instead of removing the directory underneath a running
// worker. Before the in-process cancel signal and the cancel classification,
// the job sat in cancel_requested until its lease expired.
func TestQueueCancelSettlesAnActiveJobInsideTheRemovalSettleTimeout(t *testing.T) {
	ctx := context.Background()

	// Let exactly the first range establish progress; hold all remaining
	// ranges until cancellation. Runner speed cannot complete this download.
	file := make([]byte, 512*1024)
	for i := range file {
		file[i] = byte(i % 251)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(file))
	dirName := "org--repo--settle"
	origin := newE2EOrigin(t, map[string][]byte{dirName + "/model.safetensors": file})
	origin.remainingChunks = make(chan struct{})

	root := filepath.Join(t.TempDir(), "model-weights")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	queueStore, err := downloadqueue.Open(filepath.Join(root, QueueDatabaseName))
	if err != nil {
		t.Fatalf("queue Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })

	stateStore, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state Open() error = %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if _, err := stateStore.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}

	reconciler := NewReconciler(NewLocation(root), stateStore, nil)
	if err := reconciler.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	StoreAdapter := NewStoreAdapter(queueStore)
	config := DefaultManagerConfig()
	config.ChunkSize = 64 * 1024
	config.PollInterval = 50 * time.Millisecond
	config.LeaseSeconds = 30
	transfer := newTestJobTransfer(t, config, JobTransferDependencies{
		Store: StoreAdapter, HTTPClient: origin.server.Client(),
		FetchSnapshot: func(_ context.Context, repository string, _ *providers.Selection) (*SnapshotData, error) {
			return &SnapshotData{
				Repository:     repository,
				TotalBytes:     int64(len(file)),
				SnapshotSHA256: "sha256:" + fmt.Sprintf("%x", sha256.Sum256(nil)),
				Files: []SnapshotFile{{
					ObjectPath: "model.safetensors", RelativePath: "model.safetensors",
					Size: int64(len(file)), SourceID: "settle-src", SHA256: &digest,
				}},
			}, nil
		},
		FetchAccess: func(_ context.Context, repository, objectPath string) (*AccessGrant, error) {
			return &AccessGrant{
				URL:      origin.server.URL + "/objects/" + repository + "/" + objectPath,
				SourceID: "settle-src", Size: int64(len(file)),
			}, nil
		},
	})
	Manager := newTestManager(t, config, StoreAdapter, transfer.Execute)

	// The production queue: its Cancel is the removal's own call, durable
	// request plus the in-process signal to the worker.
	queue := NewQueue(root, queueStore, Manager, nil)
	reconciler.SetQueue(queue)
	queue.Start()
	t.Cleanup(queue.Close)

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec(dirName))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	jobs, err := queueStore.List(10)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %v (err %v), want the enqueued job", jobs, err)
	}
	jobID := jobs[0].ID

	// Wait until the worker is actively downloading.
	testwait.Eventually(t, func() bool {
		job, getErr := queueStore.Get(jobID)
		if getErr != nil {
			t.Fatalf("Get() error = %v", getErr)
		}
		if isTerminalJobState(job.State) || job.State == JobStateRetryWait {
			detail := ""
			if job.ErrorMessage != nil {
				detail = *job.ErrorMessage
			}
			t.Fatalf("download ended before the held-range cancellation scenario: state=%s, reason=%s", job.State, detail)
		}
		return job.State == jobStateDownloading && job.CompletedBytes > 0
	}, "the first chunk to be persisted while the other ranges are held")

	// The removal's cancel, through the queue.
	if _, err := queue.Cancel(ctx, jobID); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}

	// The job must settle cancelled well inside the removal's settle
	// timeout — the settle wait a removal performs next.
	var settled downloadqueue.DownloadJob
	testwait.EventuallyWithin(t, time.Duration(cancelSettleTimeoutSeconds*float64(time.Second)), func() bool {
		settled, err = queueStore.Get(jobID)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		return isTerminalJobState(settled.State)
	}, "the cancelled job to settle inside the removal deadline")
	if settled.State != jobStateCancelled {
		t.Fatalf("job state = %q after the cancel, want cancelled inside the %.0f second settle timeout", settled.State, cancelSettleTimeoutSeconds)
	}

	// The reconciler's own settle wait over the real queue returns the
	// settled job, so the removal that follows dismisses it.
	waited, found, waitErr := reconciler.waitUntilTerminal(ctx, queue, jobID)
	if waitErr != nil || !found {
		t.Fatalf("waitUntilTerminal() = %v, %v; want the settled job", waited, waitErr)
	}
	if waited.State != jobStateCancelled {
		t.Fatalf("waited state = %q, want cancelled", waited.State)
	}
}
