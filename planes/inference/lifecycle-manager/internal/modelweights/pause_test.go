package modelweights

import (
	"context"
	"path/filepath"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

func pausedCachedFileSet(key string, paused bool) *platformv1.CachedFileSetSpec {
	set := cachedFileSet(key, platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS)
	set.Paused = paused
	return set
}

// A set the control plane lists paused gets a job that is paused from the
// start, and the observation reports its transfer paused with the bytes it
// holds; a newer revision without the pause resumes the same job.
func TestAPausedCachedFileSetIsEnqueuedPausedAndResumedByANewerRevision(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(1, pausedCachedFileSet("org--paused", true))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || !queue.jobs[0].Paused {
		t.Fatalf("jobs = %+v, want one paused job", queue.jobs)
	}
	queue.mu.Lock()
	queue.jobs[0].CompletedBytes = 4096
	queue.mu.Unlock()

	observation := reconciler.Observe()
	if len(observation.Transfers) != 1 {
		t.Fatalf("transfers = %+v, want one", observation.Transfers)
	}
	transfer := observation.Transfers[0]
	if transfer.Phase != TransferPhasePaused || transfer.StatusMessage != PausedMessage || transfer.CompletedBytes != 4096 {
		t.Fatalf("transfer = %+v, want paused with the 4096 bytes it holds", transfer)
	}

	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(2, pausedCachedFileSet("org--paused", false))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].Paused {
		t.Fatalf("jobs after resume = %+v, want the same job, not paused", queue.jobs)
	}
	if got := reconciler.Observe().Transfers[0].Phase; got != transferPhaseQueued {
		t.Fatalf("transfer phase after resume = %s, want %s", got, transferPhaseQueued)
	}
}

// A desired state of a control plane before the pause (model_weights only)
// never pauses anything.
func TestModelWeightsWithoutCachedFileSetsAreNeverPaused(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec("org--repo"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].Paused {
		t.Fatalf("jobs = %+v, want one job, not paused", queue.jobs)
	}
}

// A running download that is paused settles as a release: back to queued,
// still paused, with no failure recorded and no retry streak.
func TestARunningDownloadThatIsPausedReturnsToQueuedWithoutAFailure(t *testing.T) {
	store, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	job, err := store.Enqueue(downloadqueue.Source{Provider: "onprem-ai", Repository: "org--running"}, "/weights/onprem-ai/org--running")
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewStoreAdapter(store)
	claimed, token, err := adapter.Claim("___probe___worker", 120)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("Claim() = %q (%v)", claimed.ID, err)
	}
	if _, err := store.SetPaused(job.ID, true); err != nil {
		t.Fatal(err)
	}

	manager := &Manager{storeOps: adapter, cancels: map[string]*jobCancel{}, stop: make(chan struct{})}
	if err := manager.settleJob(claimed, token, context.Canceled, false); err != nil {
		t.Fatalf("settleJob() = %v, want the paused job released", err)
	}
	settled, err := store.Get(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if settled.State != "queued" || !settled.Paused || settled.ConsecutiveFailures != 0 || settled.ErrorMessage != nil {
		t.Fatalf("settled job = state %s paused %v failures %d message %v, want queued, paused, no failure",
			settled.State, settled.Paused, settled.ConsecutiveFailures, settled.ErrorMessage)
	}
	errorsRecorded, err := store.Errors(job.ID)
	if err != nil || len(errorsRecorded) != 0 {
		t.Fatalf("error history = %v (%v), want none for a pause", errorsRecorded, err)
	}
}
