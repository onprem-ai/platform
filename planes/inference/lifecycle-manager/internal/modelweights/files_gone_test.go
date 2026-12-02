package modelweights

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

// The tests of a cached file set directory that changes outside this node:
// another inference node working in the same directory (a development
// stack and an installed release on one machine, one running at a time), or
// a person. A model weight whose download completed and whose files are
// gone is not ready and is pulled again; a complete directory the other
// node wrote is adopted without downloading.

// writeSnapshotOnDisk places what a finished pull leaves in a model weight
// directory: its files and, after them, SHA256SUMS.
func writeSnapshotOnDisk(t *testing.T, root, relativeDestination string) {
	t.Helper()
	directory := filepath.Join(root, relativeDestination)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "model.safetensors"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "SHA256SUMS"), []byte("sums\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// completedWeight reconciles one weight, completes its download and places
// its files, the state a node leaves behind when it stops.
func completedWeight(t *testing.T, name string) (*Reconciler, *fakeQueue, string) {
	t.Helper()
	reconciler, _, root := newTestReconciler(t)
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec(name))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	queue.jobs[0].State = jobStateCompleted
	writeSnapshotOnDisk(t, root, "onprem-ai/"+name)
	return reconciler, queue, root
}

func TestASameRevisionResendKeepsAWeightWhoseFilesAreThere(t *testing.T) {
	reconciler, queue, _ := completedWeight(t, "kept")
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != jobStateCompleted || len(queue.dismissCalls) != 0 {
		t.Fatalf("jobs = %+v, dismissed %v: want the completed job kept, nothing pulled again", queue.jobs, queue.dismissCalls)
	}
}

func TestASameRevisionResendPullsAWeightWhoseFilesAreGone(t *testing.T) {
	// The first desired state after a start resends the revision the node
	// holds: that is where a start finds a weight whose files another node
	// removed meanwhile.
	reconciler, queue, root := completedWeight(t, "gone")
	completedJobID := queue.jobs[0].ID
	if err := os.RemoveAll(filepath.Join(root, "onprem-ai", "gone")); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec("gone"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].ID == completedJobID || queue.jobs[0].State != "queued" {
		t.Fatalf("jobs = %+v, want one new queued pull in place of the completed job", queue.jobs)
	}
	if len(queue.dismissCalls) != 1 || queue.dismissCalls[0] != completedJobID {
		t.Fatalf("dismissed = %v, want the completed job %s", queue.dismissCalls, completedJobID)
	}
	records, err := reconciler.store.ListModelWeightDirectories(context.Background())
	if err != nil || len(records) != 1 || records[0].DownloadJobID == nil || *records[0].DownloadJobID != queue.jobs[0].ID {
		t.Fatalf("records = %+v (err %v), want the row bound to the new pull", records, err)
	}

	// The next resend finds the pull running and changes nothing.
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, onpremWeightSpec("gone"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || len(queue.dismissCalls) != 1 {
		t.Fatalf("jobs = %+v, dismissed %v: want the running pull kept", queue.jobs, queue.dismissCalls)
	}
}

func TestANewerRevisionPullsAWeightWhoseSnapshotIsGone(t *testing.T) {
	// A directory whose files are partly there but whose SHA256SUMS is gone
	// is not a finished snapshot: it is pulled, and the pull reuses every
	// file that is still there and verifies.
	reconciler, queue, root := completedWeight(t, "partial")
	if err := os.Remove(filepath.Join(root, "onprem-ai", "partial", "SHA256SUMS")); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(2, onpremWeightSpec("partial"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != "queued" || len(queue.dismissCalls) != 1 {
		t.Fatalf("jobs = %+v, dismissed %v: want the completed job replaced by a new pull", queue.jobs, queue.dismissCalls)
	}
}

func TestAWeightWhoseFilesAreGoneIsNotReportedReady(t *testing.T) {
	reconciler, _, root := completedWeight(t, "observed")
	if phase := observedPhase(t, reconciler, "observed"); phase != ResourcePhaseReady {
		t.Fatalf("phase = %q, want READY with the files on disk", phase)
	}
	if err := os.RemoveAll(filepath.Join(root, "onprem-ai", "observed")); err != nil {
		t.Fatal(err)
	}
	reconciler.mu.Lock()
	reconciler.diskScanResult = nil // the scan cache is five seconds; the test does not wait them out
	reconciler.mu.Unlock()
	if phase := observedPhase(t, reconciler, "observed"); phase != resourcePhasePending {
		t.Fatalf("phase = %q, want PENDING: no replica may mount a directory without its files", phase)
	}
}

func observedPhase(t *testing.T, reconciler *Reconciler, name string) string {
	t.Helper()
	for _, directory := range reconciler.Observe().Directories {
		if directory.ResourceID == name {
			return directory.Phase
		}
	}
	t.Fatalf("the observation reports no directory for %s", name)
	return ""
}

func TestAPullAdoptsACompleteDirectoryAnotherNodeWrote(t *testing.T) {
	// One node pulls the snapshot; a second node, with a download queue of
	// its own that knows nothing of that pull and no content store, pulls
	// the same snapshot into the same directory: it verifies the files it
	// finds and completes without downloading any.
	h := newUpdateHarness(t)
	files := baseSnapshot()
	h.mustPull(files)
	h.origin.servedAndReset()

	otherQueue, err := downloadqueue.Open(filepath.Join(t.TempDir(), QueueDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherQueue.Close() })
	h.queue, h.adapter = otherQueue, NewStoreAdapter(otherQueue)
	if err := os.RemoveAll(filepath.Join(h.root, ".blobs")); err != nil {
		t.Fatal(err)
	}

	h.mustPull(files)
	if served := h.origin.servedAndReset(); len(served) != 0 {
		t.Fatalf("served = %v, want nothing downloaded: the directory already holds the snapshot", served)
	}
	h.assertOnDisk(files)
	if replaced := h.replacedDirectories(); len(replaced) != 0 {
		t.Fatalf("replaced directories = %v, want the adopted directory kept in place", replaced)
	}
}
