package modelweights

import (
	"context"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeQueue is a controllable DownloadQueue for the reconciler tests. It
// is synchronized the way the production queue is (through the store's
// mutex): a reconciler's removals execute outside the reconciler mutex,
// so a Reconcile and an Observe genuinely run against the queue at the
// same time, and the race detector holds for the double too.
type fakeQueue struct {
	mu       sync.Mutex
	jobs     []Job
	enqueueF func(source JobSource, destination string) (Job, error)
	// settleAfterPolls: a job id whose cancellation was requested flips to
	// cancelled after this many Get polls, the way the worker settles a
	// cancel at its next chunk boundary; a cancel-requested job not in the
	// map never settles within the test's window.
	settleAfterPolls map[string]int
	polls            map[string]int
	cancelCalls      []string
	dismissCalls     []string
	attachCalls      []string
	// pauseCalls records every SetPaused as "jobID:true" or "jobID:false".
	pauseCalls []string
}

func (q *fakeQueue) Enqueue(_ context.Context, source JobSource, destination string) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.enqueueF != nil {
		job, err := q.enqueueF(source, destination)
		if err == nil {
			q.jobs = append(q.jobs, job)
		}
		return job, err
	}
	job := Job{ID: fmt.Sprintf("job-%d", len(q.jobs)+1), Source: source, Destination: destination, State: "queued"}
	q.jobs = append(q.jobs, job)
	return job, nil
}

func (q *fakeQueue) List(context.Context, int) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]Job(nil), q.jobs...), nil
}

// ListByDestination returns this destination's jobs newest first, the fake
// spelling of the queue's per-destination listing: the jobs whose
// destination equals the asked-for one or resolves to it under the
// model-weights root.
func (q *fakeQueue) ListByDestination(_ context.Context, destination string) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var matching []Job
	for _, job := range q.jobs {
		if job.Destination == destination ||
			strings.HasSuffix(job.Destination, "/"+destination) ||
			strings.HasSuffix(destination, "/"+job.Destination) {
			matching = append(matching, job)
		}
	}
	return matching, nil
}

func (q *fakeQueue) Get(_ context.Context, jobID string) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, job := range q.jobs {
		if job.ID == jobID {
			if polls, tracked := q.settleAfterPolls[jobID]; tracked {
				if q.polls == nil {
					q.polls = map[string]int{}
				}
				q.polls[jobID]++
				if q.polls[jobID] >= polls && q.jobs[i].State == jobStateCancelRequested {
					q.jobs[i].State = jobStateCancelled
				}
			}
			return q.jobs[i], nil
		}
	}
	return Job{}, &downloadqueue.JobNotFoundError{JobID: jobID}
}

// Cancel mirrors the durable store's RequestCancel: a queued job cancels
// immediately, an active one moves to cancel_requested, and a terminal job
// is left alone.
func (q *fakeQueue) Cancel(_ context.Context, jobID string) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, job := range q.jobs {
		if job.ID == jobID {
			q.cancelCalls = append(q.cancelCalls, jobID)
			switch {
			case job.State == JobStateQueued:
				q.jobs[i].State = jobStateCancelled
			case !isTerminalJobState(job.State):
				q.jobs[i].State = jobStateCancelRequested
			}
			return q.jobs[i], nil
		}
	}
	return Job{}, &downloadqueue.JobNotFoundError{JobID: jobID}
}

func (q *fakeQueue) Retry(_ context.Context, jobID string) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, job := range q.jobs {
		if job.ID == jobID {
			q.jobs[i].State = "queued"
			return q.jobs[i], nil
		}
	}
	return Job{}, &downloadqueue.JobNotFoundError{JobID: jobID}
}

// SetPaused mirrors the durable store's SetPaused: a terminal job is left
// as it is.
func (q *fakeQueue) SetPaused(_ context.Context, jobID string, paused bool) (Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pauseCalls = append(q.pauseCalls, fmt.Sprintf("%s:%v", jobID, paused))
	for i, job := range q.jobs {
		if job.ID == jobID {
			if !isTerminalJobState(job.State) {
				q.jobs[i].Paused = paused
			}
			return q.jobs[i], nil
		}
	}
	return Job{}, &downloadqueue.JobNotFoundError{JobID: jobID}
}

// AttachErrorReport mirrors the durable store's rule: the id lands only
// while the job is still in its failure (failed, or a streak of failures);
// attachCalls records every attempt as "jobID:errorReportID".
func (q *fakeQueue) AttachErrorReport(_ context.Context, jobID, errorReportID string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.attachCalls = append(q.attachCalls, jobID+":"+errorReportID)
	for i, job := range q.jobs {
		if job.ID == jobID {
			if job.State != jobStateFailed && job.ConsecutiveFailures == 0 {
				return false, nil
			}
			id := errorReportID
			q.jobs[i].ErrorReportID = &id
			return true, nil
		}
	}
	return false, &downloadqueue.JobNotFoundError{JobID: jobID}
}

func (q *fakeQueue) Dismiss(_ context.Context, jobID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dismissCalls = append(q.dismissCalls, jobID)
	for i, job := range q.jobs {
		if job.ID == jobID {
			q.jobs = append(q.jobs[:i], q.jobs[i+1:]...)
			return nil
		}
	}
	return &downloadqueue.JobNotFoundError{JobID: jobID}
}

func openReconcilerState(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	return store
}

func newTestReconciler(t *testing.T) (*Reconciler, *state.Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "model-weights")
	store := openReconcilerState(t)
	reconciler := NewReconciler(NewLocation(root), store, nil)
	if err := reconciler.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	return reconciler, store, root
}

func desiredStateWithWeights(revision uint64, specs ...*platformv1.ModelWeightSpec) *platformv1.DesiredState {
	return &platformv1.DesiredState{
		DesiredStateRevision: revision,
		ModelWeights:         specs,
		ModelStorage: &platformv1.ModelStorageSpec{
			VerifySignatures: false,
		},
	}
}

func onpremWeightSpec(id string) *platformv1.ModelWeightSpec {
	return &platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: id,
		Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
			OnpremAi: &platformv1.OnpremAiModelSource{Repository: id},
		}},
	}
}

func TestReconcileWithoutAQueueReportsThePolicyGap(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()

	err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		onpremWeightSpec("org--repo"),
	))
	if err != nil {
		t.Fatalf("Reconcile() error = %v, want nil (per-spec failures, not a revision abort)", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(outcomes))
	}
	if outcomes[0].Error == nil || outcomes[0].Error.Code != ReasonDownloadQueueUnavailable {
		t.Fatalf("outcome error = %+v, want the queue-unavailable code", outcomes[0].Error)
	}
}

func TestReconcileWithASigningPolicyGapReportsEveryWeight(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()

	// verify_signatures on with no identity: every desired weight reports
	// the incomplete policy, nothing is enqueued, and the directory is
	// still tracked.
	desired := &platformv1.DesiredState{
		DesiredStateRevision: 1,
		ModelWeights:         []*platformv1.ModelWeightSpec{onpremWeightSpec("a"), onpremWeightSpec("b")},
		ModelStorage:         &platformv1.ModelStorageSpec{VerifySignatures: true},
	}
	if err := reconciler.Reconcile(ctx, desired); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2", len(outcomes))
	}
	for _, outcome := range outcomes {
		if outcome.Error == nil || outcome.Error.Code != ReasonSigningPolicyIncomplete {
			t.Fatalf("outcome %s error = %+v, want the signing-policy-incomplete code", outcome.ResourceID, outcome.Error)
		}
	}
}

func TestReconcileEnqueuesThroughTheQueueAndTracksTheDirectory(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		onpremWeightSpec("org--repo"),
	)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1 enqueued", len(queue.jobs))
	}
	if source := queue.jobs[0].Source; source.Provider != onpremAiProvider || source.Repository != "org--repo" || source.Selection != nil {
		t.Fatalf("source = %+v, want the whole onprem-ai repository org--repo", source)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d (err %v), want 1 tracked", len(records), err)
	}
	if records[0].DownloadJobID == nil {
		t.Fatal("the tracked directory carries no download job id")
	}
	if records[0].DesiredStateRevision != 1 {
		t.Fatalf("revision = %d, want 1", records[0].DesiredStateRevision)
	}
	_ = root
}

func TestReconcileRefusesDuplicatesWithTheExactMessage(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		onpremWeightSpec("dup"), onpremWeightSpec("dup"),
	)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2 (both duplicate entries)", len(outcomes))
	}
	for _, outcome := range outcomes {
		if outcome.Error == nil || outcome.Error.Code != reasonInvalidSpec {
			t.Fatalf("error = %+v, want invalid-model-weight-spec", outcome.Error)
		}
		if !strings.Contains(outcome.Error.Message, "appears 2 times") {
			t.Fatalf("message = %q, want the occurrence count", outcome.Error.Message)
		}
	}
}

func TestReconcileEnqueuesAHuggingFaceWeightWithItsSource(t *testing.T) {
	huggingFaceWeightSource := &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_Huggingface{
		Huggingface: &platformv1.HuggingFaceModelSource{
			Repository: "org/___probe___repo",
			Revision:   "0123456789abcdef0123456789abcdef01234567",
			Selection:  &platformv1.FileSelection{Files: []string{"config.json", "model-00001-of-00002.safetensors"}},
		},
	}}
	_, huggingFaceWeightID, err := providers.FromProtobuf(huggingFaceWeightSource)
	if err != nil {
		t.Fatalf("providers.FromProtobuf() error = %v", err)
	}
	if !strings.HasPrefix(huggingFaceWeightID, "org--___probe___repo--commit-0123456--sel-") {
		t.Fatalf("id = %q, want <org>--<repo>--commit-<7 hex>--sel-<7 hex>", huggingFaceWeightID)
	}
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		&platformv1.ModelWeightSpec{
			ModelWeightsCacheKey: huggingFaceWeightID,
			Source:               huggingFaceWeightSource,
		},
	)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want one clean enqueue", outcomes)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want the Hugging Face weight enqueued", len(queue.jobs))
	}
	job := queue.jobs[0]
	if job.Destination != "huggingface/"+huggingFaceWeightID {
		t.Fatalf("destination = %q, want the huggingface provider directory", job.Destination)
	}
	source := job.Source
	files, selected := source.SelectedFiles()
	if !source.IsHuggingFace() || source.Repository != "org/___probe___repo" ||
		source.Revision != "0123456789abcdef0123456789abcdef01234567" ||
		!selected || strings.Join(files, ",") != "config.json,model-00001-of-00002.safetensors" {
		t.Fatalf("source = %+v, want the spec's repository, pinned commit and files", source)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Provider != "huggingface" {
		t.Fatalf("records = %+v, want one tracked huggingface directory", records)
	}
}

func TestReconcileRemovesDirectoriesTheRevisionNoLongerLists(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	// Revision 1 wants two weights.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1,
		onpremWeightSpec("keep-me"), onpremWeightSpec("remove-me"),
	)); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}
	// Simulate the removed weight's directory existing on disk.
	removedDirectory := filepath.Join(root, "onprem-ai", "remove-me")
	if err := os.MkdirAll(removedDirectory, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	// Revision 2 drops "remove-me": the directory and its row are removed.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2,
		onpremWeightSpec("keep-me"),
	)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if _, err := os.Stat(removedDirectory); !os.IsNotExist(err) {
		t.Fatalf("the removed directory still exists: %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d (err %v), want only the retained weight", len(records), err)
	}
	if records[0].ModelWeightsCacheKey != "keep-me" {
		t.Fatalf("remaining = %q, want keep-me", records[0].ModelWeightsCacheKey)
	}
}

func TestReconcileSameRevisionDoesNotEnqueueTwice(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	// The same revision twice: the second pass must not enqueue again for a
	// weight that already carries a job id.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(5, onpremWeightSpec("same"))); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(5, onpremWeightSpec("same"))); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1 (the same revision never enqueues twice)", len(queue.jobs))
	}
}

// A desired weight that lands on the downloader-did-not-start defect (the
// control plane's model storage configuration is complete but no downloader
// is attached) reaches the error-report recorder once per model weight; a
// resent revision must not multiply reports, and attaching the downloader
// ends the episode (the classification of this state: "a
// reconciliation defect, not an operator error").
func TestReconcileRecordsTheDownloaderDefectOncePerWeight(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()

	type recorded struct {
		code, message string
		context       map[string]string
	}
	var reports []recorded
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		reports = append(reports, recorded{code: code, message: message, context: errorContext})
		return "report-1"
	})

	// desiredStateWithWeights carries a complete policy (verification off),
	// so with no queue attached this is the defect branch.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// The same revision resent: the defect stands, but the report coalesces.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want exactly one for the standing defect", len(reports))
	}
	if reports[0].code != ReasonDownloadQueueUnavailable {
		t.Fatalf("code = %q, want %q", reports[0].code, ReasonDownloadQueueUnavailable)
	}
	if reports[0].context["model_weight_directory"] != "onprem-ai/weights" || reports[0].context["provider"] != "onprem-ai" {
		t.Fatalf("context = %v, want the model weight identities", reports[0].context)
	}
	if _, known := availableBytes(reconciler.location.Root()); known {
		if diskSpace := reports[0].context[knownerrors.DiskSpace]; !strings.HasPrefix(diskSpace, reconciler.location.Root()+": ") ||
			!strings.HasSuffix(diskSpace, " free") {
			t.Fatalf("disk_space = %q, want the cached file set directory's free space", diskSpace)
		}
	}

	// A second desired weight lands on the same defect: its own report,
	// naming its own resource id.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2,
		onpremWeightSpec("weights"), onpremWeightSpec("more-weights")),
	); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want one per model weight", len(reports))
	}
	if reports[1].context["model_weight_directory"] != "onprem-ai/more-weights" {
		t.Fatalf("context = %v, want the second weight's id", reports[1].context)
	}

	// Attaching the downloader ends the episode: a later defect of the same
	// weight is a new one and is reported again.
	reconciler.SetQueue(&fakeQueue{})
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3,
		onpremWeightSpec("weights"), onpremWeightSpec("more-weights")),
	); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(reports) != 2 {
		t.Fatalf("reports = %d, want no new report while the downloader runs", len(reports))
	}
}

// TestTheDownloaderDefectsMessageNamesTheErrorReportItTellsTheOperatorToQuote
// pins the defect this change fixes: the outcome's message ended "contact
// support with the error report id if it repeats" while the id the
// recorder returned was discarded — an instruction the operator could not
// comply with. The recorded id is named in the same pass's outcome and in
// every later pass's resource result.
func TestTheDownloaderDefectsMessageNamesTheErrorReportItTellsTheOperatorToQuote(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		return "report-7"
	})

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v, want the one defect outcome", outcomes)
	}
	if !strings.Contains(outcomes[0].Error.Message, "contact support with error report report-7") {
		t.Fatalf("the outcome's message = %q, want it to name error report report-7", outcomes[0].Error.Message)
	}
	if strings.Contains(outcomes[0].Error.Message, "contact support with the error report id") {
		t.Fatalf("the outcome's message = %q, want the id-less instruction replaced by the named one", outcomes[0].Error.Message)
	}

	// A later pass (the observation the management stream reports) builds
	// its message with the remembered id: the instruction stays answerable
	// for the whole episode, not only the pass that recorded it.
	observation := reconciler.Observe()
	var result *resourceResultObservation
	for index := range observation.ResourceResults {
		if observation.ResourceResults[index].ResourceID == "weights" {
			result = &observation.ResourceResults[index]
		}
	}
	if result == nil || result.Error == nil {
		t.Fatalf("the observation's resource results = %+v, want the defect's", observation.ResourceResults)
	}
	if !strings.Contains(result.Error.Message, "contact support with error report report-7") {
		t.Fatalf("the observation's message = %q, want it to name error report report-7", result.Error.Message)
	}
}

// TestAHeldWeightIsNotReDownloadedOnceTheListingWindowFills pins the
// defect this change fixes: the additions decision table consumed the
// newest-100 global listing, and completed job rows are only dismissed by
// removals, so they accumulate — once more than a hundred rows existed,
// an older destination's latest job fell outside the window, the decision
// table saw no job, and the node re-downloaded a completed weight from
// scratch. The latest job is asked for per destination now.
func TestAHeldWeightIsNotReDownloadedOnceTheListingWindowFills(t *testing.T) {
	reconciler, _, root := newTestReconciler(t)
	ctx := context.Background()

	queueStore, err := downloadqueue.Open(filepath.Join(t.TempDir(), ".downloads.sqlite"))
	if err != nil {
		t.Fatalf("the queue Open() error = %v", err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })
	queue := NewQueue(root, queueStore, nil, nil)
	reconciler.SetQueue(queue)

	// The held weight's job, driven to completed by hand (no worker
	// runs), enqueued FIRST so the hundred filler jobs below are newer
	// in the listing and push it past any newest-100 window.
	held, err := queue.Enqueue(ctx, onpremAiJobSource("weights"), "onprem-ai/weights")
	if err != nil {
		t.Fatalf("Enqueue(held) error = %v", err)
	}
	claimed, token, err := queueStore.Claim("w", 120)
	if err != nil || claimed.ID != held.ID {
		t.Fatalf("the held job's claim = %+v, %v", claimed, err)
	}
	if err := queueStore.SaveSnapshot(held.ID, token, downloadqueue.ModelSnapshot{
		Repository: "weights", SnapshotSHA256: "sha256:snapshot",
		Files: []downloadqueue.SnapshotFile{{RelativePath: "f.bin", Size: 10, SourceID: "s"}},
	}); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}
	files, _ := queueStore.Files(held.ID)
	digest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := queueStore.UpdateFile(files[0].ID, token, "completed", 10, &digest); err != nil {
		t.Fatalf("UpdateFile() error = %v", err)
	}
	if err := queueStore.MarkVerifying(held.ID, token); err != nil {
		t.Fatalf("MarkVerifying() error = %v", err)
	}
	if err := queueStore.Finish(held.ID, token, "completed", nil, nil); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	for i := range 100 {
		if _, err := queue.Enqueue(ctx, onpremAiJobSource(fmt.Sprintf("filler-%03d", i)), fmt.Sprintf("onprem-ai/filler-%03d", i)); err != nil {
			t.Fatalf("Enqueue(filler) error = %v", err)
		}
	}

	// The revision that retains the held weight: the decision table must
	// find its completed job and keep it — no fresh enqueue, no
	// re-download of a weight the node already holds.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want the held weight kept without an error", outcomes)
	}
	heldJobs, err := queue.ListByDestination(ctx, "onprem-ai/weights")
	if err != nil {
		t.Fatalf("ListByDestination() error = %v", err)
	}
	if len(heldJobs) != 1 || heldJobs[0].ID != held.ID {
		t.Fatalf("the held destination's jobs = %d (first %s), want exactly its one completed job: a fresh row here is the re-download the window once caused",
			len(heldJobs), firstJobID(heldJobs))
	}
}

// TestARemovingReconcileDoesNotStallObservation pins the defect this
// change fixes: the removal's settle wait (up to the timeout per matching
// job) and the on-disk tree removal once ran under the reconciler mutex,
// so one removal with a single stuck job stalled every observation of
// this node for the whole settle. The removal is decided under the mutex
// and executed outside it.
func TestARemovingReconcileDoesNotStallObservation(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()

	// A tracked weight whose job never settles: the settle wait runs its
	// full timeout while the removal executes.
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("the tracking Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("the tracked weight's jobs = %d, want its enqueued one", len(queue.jobs))
	}
	queue.mu.Lock()
	queue.jobs[0].State = "downloading"
	queue.mu.Unlock()
	reconciler.cancelSettleTimeout = 2 * time.Second
	reconciler.cancelPollInterval = 20 * time.Millisecond

	// The revision drops the weight: the removal decides at once, then
	// settles outside the mutex for the full two seconds.
	reconcileDone := make(chan error, 1)
	go func() {
		reconcileDone <- reconciler.Reconcile(ctx, desiredStateWithWeights(2))
	}()
	// The settle is underway (the decision pass and the cancel take
	// milliseconds; the settle holds for two seconds).
	time.Sleep(200 * time.Millisecond)

	observed := make(chan struct{})
	go func() {
		reconciler.Observe()
		close(observed)
	}()
	select {
	case <-observed:
		// The observation ran beside the settling removal.
	case <-time.After(time.Second):
		t.Fatal("Observe was stalled by the removal's settle wait; the removal must execute outside the reconciler mutex")
	}

	select {
	case err := <-reconcileDone:
		if err != nil {
			t.Fatalf("the removing Reconcile() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the removing Reconcile() did not finish within its settle timeout")
	}
	directories, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(directories) != 0 {
		t.Fatalf("the tracked directories after the removal = %v (err %v), want the row forgotten", directories, err)
	}
}

// firstJobID names a job list's first id for failure messages.
func firstJobID(jobs []Job) string {
	if len(jobs) == 0 {
		return "(none)"
	}
	return jobs[0].ID
}

// lifecycleQueue is a queue that records the reconciler's lifecycle calls
// (Start/Close) and can fail to open, standing in for the production Queue
// in the factory-driven tests.
type lifecycleQueue struct {
	fakeQueue
	started int
	closed  int
}

func (q *lifecycleQueue) Start() { q.started++ }
func (q *lifecycleQueue) Close() { q.closed++ }

func TestReconcileOpensTheQueueOnTheFirstCompletePolicy(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	opened := 0
	var lastPolicy StoragePolicy
	reconciler.SetQueueFactory(func(policy StoragePolicy) (DownloadQueue, error) {
		opened++
		lastPolicy = policy
		return &lifecycleQueue{}, nil
	})

	// An incomplete policy never opens the queue, and the gap is reported.
	incomplete := &platformv1.DesiredState{
		DesiredStateRevision: 1,
		ModelWeights:         []*platformv1.ModelWeightSpec{onpremWeightSpec("held")},
		ModelStorage:         &platformv1.ModelStorageSpec{VerifySignatures: true},
	}
	if err := reconciler.Reconcile(ctx, incomplete); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if opened != 0 {
		t.Fatalf("the queue was opened %d times under an incomplete policy", opened)
	}
	if outcomes := reconciler.SpecOutcomes(); len(outcomes) != 1 ||
		outcomes[0].Error == nil || outcomes[0].Error.Code != ReasonSigningPolicyIncomplete {
		t.Fatalf("outcomes = %+v, want the policy gap", outcomes)
	}

	// The first complete policy opens and starts it, and the weight is
	// enqueued through the opened queue.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if opened != 1 {
		t.Fatalf("the queue was opened %d times, want exactly once", opened)
	}
	if lastPolicy.VerifySignatures {
		t.Fatalf("policy = %+v, want the revision's policy", lastPolicy)
	}
	queue, ok := reconcilerQueueForTest(reconciler).(*lifecycleQueue)
	if !ok || len(queue.jobs) != 1 {
		t.Fatalf("the open queue = %T, want the lifecycle queue holding one enqueued job", reconcilerQueueForTest(reconciler))
	}
	if queue.started != 1 {
		t.Fatalf("the opened queue was started %d times, want once", queue.started)
	}

	// The same policy again neither reopens nor re-enqueues.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if opened != 1 {
		t.Fatalf("the queue was reopened for an unchanged policy (%d opens)", opened)
	}
}

// reconcilerQueueForTest reads the reconciler's open queue for assertions.
func reconcilerQueueForTest(reconciler *Reconciler) DownloadQueue {
	reconciler.mu.Lock()
	defer reconciler.mu.Unlock()
	return reconciler.queue
}

func TestReconcileReopensTheQueueWhenThePolicyChanges(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	var queues []*lifecycleQueue
	reconciler.SetQueueFactory(func(policy StoragePolicy) (DownloadQueue, error) {
		queue := &lifecycleQueue{}
		queues = append(queues, queue)
		return queue, nil
	})

	// One complete policy opens the queue.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// A changed policy closes it and reopens under the new flags, and the
	// in-flight downloads are durable (the store is the file, not the
	// queue).
	changed := &platformv1.DesiredState{
		DesiredStateRevision: 2,
		ModelWeights:         []*platformv1.ModelWeightSpec{onpremWeightSpec("weights")},
		ModelStorage: &platformv1.ModelStorageSpec{
			VerifySignatures: true,
			SigstoreIdentity: "release@onprem.ai",
			SigstoreIssuer:   "https://accounts.google.com",
		},
	}
	if err := reconciler.Reconcile(ctx, changed); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queues) != 2 {
		t.Fatalf("queues opened = %d, want a reopen on the policy change", len(queues))
	}
	if queues[0].closed != 1 {
		t.Fatalf("the first queue was closed %d times, want once", queues[0].closed)
	}
	if queues[1].started != 1 || queues[1].closed != 0 {
		t.Fatalf("the reopened queue: started %d, closed %d", queues[1].started, queues[1].closed)
	}
	// The reconciler's Close closes whatever is open.
	reconciler.Close()
	if queues[1].closed != 1 {
		t.Fatalf("the open queue was not closed by the reconciler's Close")
	}
}

func TestReconcileReportsAQueueThatCannotOpen(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	reconciler.SetQueueFactory(func(policy StoragePolicy) (DownloadQueue, error) {
		return nil, fmt.Errorf("could not open the model weight download queue: the disk is full")
	})

	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil ||
		outcomes[0].Error.Code != ReasonDownloadQueueUnavailable {
		t.Fatalf("outcomes = %+v, want the queue-unavailable outcome", outcomes)
	}
	if !strings.Contains(outcomes[0].Error.Message, "the disk is full") {
		t.Fatalf("message = %q, want the factory's reason carried", outcomes[0].Error.Message)
	}

	// The next revision tries again.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, onpremWeightSpec("weights"))); err != nil {
		t.Fatalf("the retrying reconcile error = %v", err)
	}
}

func TestReconcileKeepsACompletedJobAndRetriesAFailedOne(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()

	// Revision 1 enqueues the weight; the queue reports that job completed.
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	firstJobID := queue.jobs[0].ID
	queue.jobs[0].State = "completed"
	writeSnapshotOnDisk(t, reconciler.Location().Root(), "onprem-ai/kept")

	// Revision 2 keeps the completed job: no second enqueue.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].ID != firstJobID {
		t.Fatalf("jobs = %+v, want the completed job kept", queue.jobs)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].DownloadJobID == nil ||
		*records[0].DownloadJobID != firstJobID {
		t.Fatalf("records = %+v (err %v), want the kept job id", records, err)
	}

	// A failed job under a tracked record is retried on a newer revision,
	// not re-enqueued.
	queue.jobs[0].State = "failed"
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != "queued" {
		t.Fatalf("jobs = %+v, want the failed job retried (back to queued)", queue.jobs)
	}

	// A waiting job keeps its backoff on the same revision (a reconnect
	// resends it): the queue is not touched.
	queue.jobs[0].State = "retry_wait"
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("the same-revision Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != "retry_wait" {
		t.Fatalf("jobs = %+v, want the waiting job left waiting on the same revision", queue.jobs)
	}

	// A newer revision skips the backoff: the waiting job goes back to
	// queued for the next poll, not re-enqueued as a duplicate.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(4, onpremWeightSpec("kept"))); err != nil {
		t.Fatalf("the backoff-skipping Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != "queued" {
		t.Fatalf("jobs = %+v, want the waiting job's backoff skipped (back to queued)", queue.jobs)
	}
}

// TestReconcileEnqueuesATrackedWeightWithoutAJobOnTheReplay is the
// diagnosed startup scenario: a weight whose row was tracked while no
// downloader existed (download_job_id NULL, the revision already applied).
// The replay of the persisted desired state — the same revision, now with
// a queue — gives it its job.
func TestReconcileEnqueuesATrackedWeightWithoutAJobOnTheReplay(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()

	// Revision 1 arrives with no queue: the weight is tracked with no job.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(7, onpremWeightSpec("diagnosed"))); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].DownloadJobID != nil {
		t.Fatalf("records = %+v (err %v), want the weight tracked with no job", records, err)
	}

	// The same revision is replayed after the queue exists: the job is
	// enqueued and the row carries it.
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(7, onpremWeightSpec("diagnosed"))); err != nil {
		t.Fatalf("the replaying Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want the tracked weight enqueued on the replay", len(queue.jobs))
	}
	records, err = store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].DownloadJobID == nil ||
		*records[0].DownloadJobID != queue.jobs[0].ID {
		t.Fatalf("records = %+v (err %v), want the row carrying the enqueued job", records, err)
	}

	// A third replay of the same revision never enqueues again.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(7, onpremWeightSpec("diagnosed"))); err != nil {
		t.Fatalf("the repeated replay error = %v", err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %d, want no second enqueue", len(queue.jobs))
	}
}

// TestAWeightADesiredReplicaStillNamesIsNotRemoved pins the in-use guard:
// the control plane is trusted never to drop a weight a desired
// replica uses, but the node holds the whole desired state and can check —
// a composition error once meant the node removed the weight's files from
// under a replica this same revision was about to stop, the engine dying
// mid-flight on files that vanished. The weight stays (a later revision
// that stops naming it removes it), and the log carries the complete
// reason with the replica ids that kept it.
func TestAWeightADesiredReplicaStillNamesIsNotRemoved(t *testing.T) {
	reconciler, storage, root := newTestReconciler(t)
	ctx := context.Background()

	// Revision 1 desires the weight; its directory lands on disk.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("model-a"))); err != nil {
		t.Fatalf("Reconcile(1) error = %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "onprem-ai", "model-a"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Revision 2 drops the weight — but a replica this same revision
	// desires still names its directory.
	stillNaming := &platformv1.DesiredState{
		DesiredStateRevision: 2,
		ModelWeights:         nil,
		ModelStorage:         &platformv1.ModelStorageSpec{VerifySignatures: false},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "replica-still-using",
			ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		}},
	}
	if err := reconciler.Reconcile(ctx, stillNaming); err != nil {
		t.Fatalf("Reconcile(2) error = %v", err)
	}

	// The weight is retained: the store still tracks it and the directory
	// still exists — the guard, not the removal queue.
	records, err := storage.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].ModelWeightsCacheKey != "model-a" {
		t.Fatalf("tracked records = %+v (err %v), want the in-use weight retained", records, err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "onprem-ai", "model-a")); statErr != nil {
		t.Fatalf("the in-use weight's directory was removed from under a replica that still names it: %v", statErr)
	}

	// A later revision that stops naming it removes it: the guard retains,
	// it does not strand.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3)); err != nil {
		t.Fatalf("Reconcile(3) error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		records, err := storage.ListModelWeightDirectories(ctx)
		return err == nil && len(records) == 0
	}, "the weight no desired replica names to be removed")
}

// TestReconcileChecksAHeldWeightForANewSnapshotAtMostHourly: a newer
// revision checks a weight whose download completed more than an hour ago
// with a new download job (the previous one dismissed), and leaves a
// recently completed one alone; the same revision never checks, and a
// Hugging Face weight (its id names a pinned commit) never does.
func TestReconcileChecksAHeldWeightForANewSnapshotAtMostHourly(t *testing.T) {
	reconciler, _, _ := newTestReconciler(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC)
	reconciler.now = func() time.Time { return now }
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, onpremWeightSpec("held"))); err != nil {
		t.Fatal(err)
	}
	completedAt := now.Add(-10 * time.Minute).Format("2006-01-02T15:04:05.000000+00:00")
	queue.jobs[0].State = jobStateCompleted
	queue.jobs[0].CompletedAt = &completedAt

	// Ten minutes after the download: a newer revision keeps it.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, onpremWeightSpec("held"))); err != nil {
		t.Fatal(err)
	}
	if len(queue.jobs) != 1 {
		t.Fatalf("jobs = %+v, want no check within the hour", queue.jobs)
	}

	// Two hours after: the newer revision checks.
	now = now.Add(2 * time.Hour)
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("held"))); err != nil {
		t.Fatal(err)
	}
	if len(queue.jobs) != 1 || queue.jobs[0].State != JobStateQueued || queue.dismissCalls[0] != "job-1" {
		t.Fatalf("jobs = %+v, dismissed = %v; want the completed job replaced by a check", queue.jobs, queue.dismissCalls)
	}
	if outcomes := reconciler.SpecOutcomes(); len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want the check to be no failure", outcomes)
	}

	// The same revision resent never checks again.
	queue.jobs[0].State = jobStateCompleted
	old := now.Add(-3 * time.Hour).Format("2006-01-02T15:04:05.000000+00:00")
	queue.jobs[0].CompletedAt = &old
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(3, onpremWeightSpec("held"))); err != nil {
		t.Fatal(err)
	}
	if len(queue.dismissCalls) != 1 {
		t.Fatalf("dismissed = %v, want no check on a resent revision", queue.dismissCalls)
	}

	// A Hugging Face weight never checks: its snapshot is pinned.
	spec := Spec{ModelWeightsCacheKey: "hf", source: JobSource{Provider: huggingFaceProvider, Repository: "org/repo"}}
	if reconciler.snapshotCheckDue(spec, Job{State: jobStateCompleted, CompletedAt: &old}) {
		t.Fatal("a Hugging Face weight was due for a snapshot check")
	}
}

// desiredStateWithCachedFileSets is a desired state of a control plane of this
// release: the complete cached file set list, and model_weights with the sets
// of content kind model weights, as the control plane fills both.
func desiredStateWithCachedFileSets(revision uint64, sets ...*platformv1.CachedFileSetSpec) *platformv1.DesiredState {
	desired := desiredStateWithWeights(revision)
	desired.CachedFileSets = &platformv1.CachedFileSets{Specs: sets}
	for _, set := range sets {
		if set.GetContentKind() == platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS {
			desired.ModelWeights = append(desired.ModelWeights, &platformv1.ModelWeightSpec{
				ModelWeightsCacheKey: set.GetCacheKey(), Retention: set.GetRetention(), Source: set.GetSource(),
			})
		}
	}
	return desired
}

func cachedFileSet(key string, kind platformv1.ContentKind) *platformv1.CachedFileSetSpec {
	return &platformv1.CachedFileSetSpec{CacheKey: key, ContentKind: kind, Source: onpremAiSource(key)}
}

func TestReconcileDownloadsAndTracksABenchmarkFileSetBesideModelWeights(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()
	queue := &fakeQueue{}
	reconciler.SetQueue(queue)

	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(1,
		cachedFileSet("org--repo", platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS),
		cachedFileSet("___probe___-pages", platformv1.ContentKind_CONTENT_KIND_BENCHMARKS),
	)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(queue.jobs) != 2 {
		t.Fatalf("jobs = %d, want both sets downloaded alike", len(queue.jobs))
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %+v (err %v), want both tracked", records, err)
	}
	kinds := map[string]string{}
	for _, record := range records {
		kinds[record.ModelWeightsCacheKey] = record.ContentKind
	}
	if kinds["org--repo"] != "CONTENT_KIND_MODEL_WEIGHTS" || kinds["___probe___-pages"] != "CONTENT_KIND_BENCHMARKS" {
		t.Fatalf("content kinds = %v", kinds)
	}

	// The node reports both, and only the model weights in the field a control
	// plane of an earlier release reads.
	observation := reconciler.Observe()
	reported := map[string]bool{}
	for _, directory := range observation.Directories {
		reported[directory.ResourceID] = IsModelWeights(directory)
	}
	if !reported["org--repo"] || reported["___probe___-pages"] {
		t.Fatalf("reported as model weights = %v, want the weights and not the benchmark files", reported)
	}
}

func TestACompleteListThatLeavesOutABenchmarkFileSetRemovesIt(t *testing.T) {
	reconciler, store, root := newTestReconciler(t)
	ctx := context.Background()
	reconciler.SetQueue(&fakeQueue{})
	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(1,
		cachedFileSet("org--repo", platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS),
		cachedFileSet("___probe___-pages", platformv1.ContentKind_CONTENT_KIND_BENCHMARKS),
	)); err != nil {
		t.Fatal(err)
	}
	pages := filepath.Join(root, "onprem-ai", "___probe___-pages")
	if err := os.MkdirAll(pages, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(2,
		cachedFileSet("org--repo", platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS),
	)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pages); !os.IsNotExist(err) {
		t.Fatalf("the benchmark files the revision no longer lists are still on disk: %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].ModelWeightsCacheKey != "org--repo" {
		t.Fatalf("records = %+v (err %v), want the model weights only", records, err)
	}
}

func TestARevisionOfAnEarlierControlPlaneKeepsTheBenchmarkFileSets(t *testing.T) {
	reconciler, store, _ := newTestReconciler(t)
	ctx := context.Background()
	reconciler.SetQueue(&fakeQueue{})
	if err := reconciler.Reconcile(ctx, desiredStateWithCachedFileSets(1,
		cachedFileSet("org--repo", platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS),
		cachedFileSet("___probe___-pages", platformv1.ContentKind_CONTENT_KIND_BENCHMARKS),
	)); err != nil {
		t.Fatal(err)
	}
	// A control plane of an earlier release lists model weights only, and drops
	// one: the weight goes, the benchmark files it knows nothing of stay.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2)); err != nil {
		t.Fatal(err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 || records[0].ModelWeightsCacheKey != "___probe___-pages" {
		t.Fatalf("records = %+v (err %v), want only the benchmark files kept", records, err)
	}
}
