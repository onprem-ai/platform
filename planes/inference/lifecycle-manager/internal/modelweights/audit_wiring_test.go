// The audit-ledger wiring of the model-weight reconciler and its Manager
// (docs/architecture/audit-log.md, "The inference node's audit log"): every state change the download flow drives
// leaves its ledger row — a tracked-directory addition or removal in the
// same transaction as the directory row, and each download job transition
// at the moment the queue transitioned, attributed to the revision that
// caused it or the code that decided it.
package modelweights

import (
	"context"
	"errors"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"os"
	"path/filepath"
	"testing"
)

// auditRowsOf lists the ledger's records newest first, filtered to one
// action.
func auditRowsOf(t *testing.T, store auditStoreLister, action audit.Action) []audit.Row {
	t.Helper()
	rows, err := store.ListAuditRecords(context.Background(), audit.ListFilter{Action: action})
	if err != nil {
		t.Fatalf("ListAuditRecords(%s) error = %v, want nil", action, err)
	}
	return rows
}

// waitForAuditRows polls the ledger the way the job-state wait above polls the
// queue: the row's write and the transition it records are separate commits,
// so a loaded runner can flip the job to failed a beat before the ledger row
// lands. Asserting the rows the instant the state is seen races that beat;
// waiting for the row with the same deadline removes the race without
// weakening the assertion (a row that never arrives still fails, later).
func waitForAuditRows(
	t *testing.T,
	store auditStoreLister,
	action audit.Action,
	want int,
) []audit.Row {
	t.Helper()
	// The real store owns this completion and SQLite exposes no
	// notification, so the wait is the sanctioned deadline-bounded poll —
	// in the repo's own helper, with its failure vocabulary.
	var rows []audit.Row
	testwait.Eventually(t, func() bool {
		rows = auditRowsOf(t, store, action)
		return len(rows) >= want
	}, fmt.Sprintf("%s audit rows to reach %d", action, want))
	return rows
}

// auditStoreLister is the ledger's read the wiring tests assert through.
type auditStoreLister interface {
	ListAuditRecords(ctx context.Context, filter audit.ListFilter) ([]audit.Row, error)
}

// TestAnAdditionWritesItsLedgerRowInTheSameTransactionAsTheDirectoryRow
// drives one revision that tracks a weight: the ledger carries the
// model-weight.added record with the revision's trigger, and the
// download.enqueued record for the job the queue transitioned.
func TestAnAdditionWritesItsLedgerRowInTheSameTransactionAsTheDirectoryRow(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	reconciler.SetAuditRecorder(audit.NewRecorder(store))
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(4, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v, want nil", err)
	}

	added := auditRowsOf(t, store, audit.ActionModelWeightAdded)
	if len(added) != 1 {
		t.Fatalf("model-weight.added rows = %d, want 1", len(added))
	}
	if added[0].Trigger.Kind != audit.TriggerKindDesiredStateRevision || added[0].Trigger.Revision != 4 {
		t.Fatalf("the addition's trigger = %+v, want the revision 4 that caused it", added[0].Trigger)
	}
	if len(added[0].Targets) != 1 || added[0].Targets[0].Kind != audit.TargetKindModelWeight ||
		added[0].Targets[0].ID != "onprem-ai/weights" {
		t.Fatalf("the addition's targets = %v, want the tracked model weight", added[0].Targets)
	}

	enqueued := auditRowsOf(t, store, audit.ActionDownloadEnqueued)
	if len(enqueued) != 1 {
		t.Fatalf("download.enqueued rows = %d, want 1", len(enqueued))
	}
	if enqueued[0].Trigger.Revision != 4 || len(enqueued[0].Targets) == 0 ||
		enqueued[0].Targets[0].Kind != audit.TargetKindDownloadJob {
		t.Fatalf("the enqueue's record = %+v, want the job targeted and revision 4 attributed", enqueued[0])
	}
}

// TestTheTwoLoopRemovalRecordsEveryTransitionItDrives drives the removal
// flow the 2026-09-11 incident had to reconstruct by hand: the ledger
// carries the cancellation of the live job, the dismissal of every settled
// job, and the removal of the directory — each at the moment it happened,
// each attributed to the revision whose removal caused it.
func TestTheTwoLoopRemovalRecordsEveryTransitionItDrives(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	reconciler.SetAuditRecorder(audit.NewRecorder(store))
	queue := &fakeQueue{settleAfterPolls: map[string]int{}}
	reconciler.SetQueue(queue)

	dyingJobID := seedTrackedWeight(t, reconciler, queue, "weights", jobStateDownloading)
	queue.settleAfterPolls[dyingJobID] = 1
	// An older, already-settled job of the same destination: the second
	// loop dismisses it too, and the ledger carries that dismissal.
	olderJob := Job{
		ID: "older-cancelled", Source: onpremAiJobSource("weights"),
		Destination: queue.jobs[0].Destination, State: jobStateCancelled,
	}
	queue.jobs = append([]Job{olderJob}, queue.jobs...)
	directory := filepath.Join(root, "onprem-ai", "weights")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(2)); err != nil {
		t.Fatalf("the removal Reconcile() error = %v, want nil", err)
	}

	cancelled := auditRowsOf(t, store, audit.ActionDownloadCancelled)
	if len(cancelled) != 1 || cancelled[0].Targets[0].ID != dyingJobID {
		t.Fatalf("download.cancelled rows = %v, want the live job's cancellation", cancelled)
	}
	if cancelled[0].Trigger.Kind != audit.TriggerKindDesiredStateRevision || cancelled[0].Trigger.Revision != 2 {
		t.Fatalf("the cancellation's trigger = %+v, want the removal's revision 2", cancelled[0].Trigger)
	}
	dismissed := auditRowsOf(t, store, audit.ActionDownloadDismissed)
	if len(dismissed) != 2 {
		t.Fatalf("download.dismissed rows = %d, want both settled jobs dismissed on the record", len(dismissed))
	}
	removed := auditRowsOf(t, store, audit.ActionModelWeightRemoved)
	if len(removed) != 1 || removed[0].Trigger.Revision != 2 {
		t.Fatalf("model-weight.removed rows = %v, want the removal attributed to revision 2", removed)
	}
	// The removal's ledger row rode the same transaction as the forget: the
	// directory row is gone and the ledger row is there — one unit.
	directories, err := store.ListModelWeightDirectories(context.Background())
	if err != nil || len(directories) != 0 {
		t.Fatalf("the tracked directories after the removal = %v (err %v), want none", directories, err)
	}
}

// TestTheManagerRecordsTheTransitionsItDecides drives the Manager over the
// real durable queue with a snapshot seam that fails terminally: the
// worker's claim and the terminal failure are on the ledger, attributed to
// the deciding code.
func TestTheManagerRecordsTheTransitionsItDecides(t *testing.T) {
	store := openReconcilerState(t)
	queueStore, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("opening the download queue: %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })
	adapter := NewStoreAdapter(queueStore)
	// The snapshot seam refuses terminally, so the claimed job fails without
	// a retry: the claim and the failure are the two transitions to see.
	snapshotRefused := errors.New("the snapshot seam is not configured")
	Manager, err := NewManager(DefaultManagerConfig(), ManagerDependencies{
		Store: adapter, AuditRecorder: audit.NewRecorder(store),
		WorkerID: "___probe___audit_worker", Jitter: func() float64 { return 0.5 },
		ExecuteJob: func(context.Context, Job, string, func() bool) error { return snapshotRefused },
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := queueStore.Enqueue(onpremAiQueueSource("weights"), "onprem-ai/weights"); err != nil {
		t.Fatalf("enqueueing: %v", err)
	}
	Manager.Start()
	defer Manager.Close()
	testwait.Eventually(t, func() bool {
		jobs, listErr := queueStore.List(10)
		return listErr == nil && len(jobs) == 1 && jobs[0].State == jobStateFailed
	}, "the claimed job to reach failed")

	claimed := waitForAuditRows(t, store, audit.ActionDownloadClaimed, 1)
	if len(claimed) != 1 {
		t.Fatalf("download.claimed rows = %d, want 1", len(claimed))
	}
	if claimed[0].Trigger.Kind != audit.TriggerKindInternal || claimed[0].Trigger.Function != audit.InternalDownloadClaim {
		t.Fatalf("the claim's trigger = %+v, want the claiming code's pointer", claimed[0].Trigger)
	}
	failed := waitForAuditRows(t, store, audit.ActionDownloadFailed, 1)
	if len(failed) != 1 {
		t.Fatalf("download.failed rows = %d, want 1", len(failed))
	}
	if failed[0].Outcome != audit.OutcomeFailed || failed[0].Trigger.Function != audit.InternalDownloadFailure {
		t.Fatalf("the failure's record = %+v, want outcome failed attributed to the terminal-failure code", failed[0])
	}
}
