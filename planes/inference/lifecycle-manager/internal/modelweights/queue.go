// The download queue boundary: the DownloadQueue the reconciler consumes,
// over the manager and the durable store, resolving destinations exactly as
// the opai-models DownloadManager does (manager.py:1004-1017).

package modelweights

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
)

// Queue is the download queue the reconciler consumes: Enqueue, List, Get,
// Cancel, Retry, and Dismiss over the durable store, Start and Close over
// the Manager it owns. It owns the store, the manager, and the provider
// client's release — Close stops the download workers, then releases the
// provider client, then closes the store.
type Queue struct {
	root    string
	store   *downloadqueue.Store
	adapter *StoreAdapter
	manager *Manager
	// closeClient releases the provider client; Close runs it after the
	// workers stop.
	closeClient func()
}

// NewQueue creates the queue over the durable store and the started-on-
// demand manager. closeClient may be nil (tests run the manager without a
// provider client); it runs after the workers stop.
func NewQueue(
	root string,
	store *downloadqueue.Store,
	manager *Manager,
	closeClient func(),
) *Queue {
	return &Queue{
		root:        root,
		store:       store,
		adapter:     NewStoreAdapter(store),
		manager:     manager,
		closeClient: closeClient,
	}
}

// Start launches the download workers.
func (q *Queue) Start() {
	q.manager.Start()
}

// PauseDownloads stops the download workers and returns once they stopped:
// a running download goes back to queued with its partial files, and the
// queue stays open. ResumeDownloads starts them again, continuing where each
// download stopped.
func (q *Queue) PauseDownloads() {
	q.manager.Close()
}

// ResumeDownloads starts the download workers again after PauseDownloads.
func (q *Queue) ResumeDownloads() {
	q.manager.Start()
}

// Close stops the download workers, releases the provider client, and
// closes the durable store, in that order — the workers must stop before
// anything they write through is taken away.
func (q *Queue) Close() {
	q.manager.Close()
	if q.closeClient != nil {
		q.closeClient()
	}
	// Nothing actionable remains: the workers are stopped and the database
	// was closed; a close failure after that has no operator consequence.
	_ = q.store.Close()
}

// Enqueue adds or revives a job for one destination, resolving the
// destination against the model-weights root: a relative destination
// lands inside the root, an absolute one must already be inside it, and
// anything that escapes the root is refused.
func (q *Queue) Enqueue(_ context.Context, source JobSource, destination string) (Job, error) {
	resolved := destination
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(q.root, destination)
	}
	absolute, err := filepath.Abs(resolved)
	if err != nil {
		return Job{}, fmt.Errorf("could not resolve the download destination %q: %w", destination, err)
	}
	if absolute != q.root && !strings.HasPrefix(absolute, q.root+string(filepath.Separator)) {
		return Job{}, fmt.Errorf("destination must be inside the cached file set directory: %q", destination)
	}
	job, err := q.store.Enqueue(source.persisted(), absolute)
	if err != nil {
		return Job{}, err
	}
	return jobToBoundary(job), nil
}

// ListByDestination returns one destination's jobs newest first, in the
// queue-boundary shape, resolving the destination against the
// model-weights root exactly as Enqueue does and consulting both
// spellings (the queue stores the absolute path; an adopted row may carry
// the relative form). The global List window once hid an older
// destination's jobs once more than a hundred rows existed.
func (q *Queue) ListByDestination(_ context.Context, destination string) ([]Job, error) {
	resolved := destination
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(q.root, destination)
	}
	absolute, err := filepath.Abs(resolved)
	if err != nil {
		return nil, fmt.Errorf("could not resolve the download destination %q: %w", destination, err)
	}
	spelling := absolute
	if destination != absolute {
		spelling = destination
	}
	jobs, err := q.store.ListByDestinations(absolute, spelling)
	if err != nil {
		return nil, err
	}
	result := make([]Job, len(jobs))
	for i, job := range jobs {
		result[i] = jobToBoundary(job)
	}
	return result, nil
}

// List returns the jobs newest first, in the queue-boundary shape.
func (q *Queue) List(_ context.Context, limit int) ([]Job, error) {
	jobs, err := q.store.List(limit)
	if err != nil {
		return nil, err
	}
	result := make([]Job, len(jobs))
	for i, job := range jobs {
		result[i] = jobToBoundary(job)
	}
	return result, nil
}

// Get returns one job by id.
func (q *Queue) Get(_ context.Context, jobID string) (Job, error) {
	job, err := q.store.Get(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToBoundary(job), nil
}

// Cancel requests the job's cancellation: queued jobs cancel immediately,
// active jobs transition to cancel_requested, and the worker running the
// job is signalled in-process so it stops within one chunk — matching the
// opai-models DownloadManager's cancel (manager.py:1040-1050), which sets
// the job's cancel event right after the durable request. The signal is
// what lets a removal's settle wait see the job stop within the cancel
// settle timeout instead of waiting for the lease to expire.
func (q *Queue) Cancel(_ context.Context, jobID string) (Job, error) {
	job, err := q.store.RequestCancel(jobID)
	if err != nil {
		return Job{}, err
	}
	q.manager.Cancel(jobID)
	return jobToBoundary(job), nil
}

// Retry revives a failed job.
func (q *Queue) Retry(_ context.Context, jobID string) (Job, error) {
	job, err := q.store.Retry(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToBoundary(job), nil
}

// SetPaused pauses or resumes the job. A pause also signals the worker
// running the job in-process, so it stops within one chunk instead of at
// its next heartbeat; the worker returns the job to queued, still paused,
// with its files and completed chunks.
func (q *Queue) SetPaused(_ context.Context, jobID string, paused bool) (Job, error) {
	job, err := q.store.SetPaused(jobID, paused)
	if err != nil {
		return Job{}, err
	}
	if paused {
		q.manager.Cancel(jobID)
	}
	return jobToBoundary(job), nil
}

// AttachErrorReport names the error report of the job's current failure on
// its row.
func (q *Queue) AttachErrorReport(_ context.Context, jobID, errorReportID string) (bool, error) {
	return q.store.AttachErrorReport(jobID, errorReportID)
}

// FailureEvidence is a download's newest failure with its evidence, as
// this process's download workers saw it (Manager.FailureEvidence).
func (q *Queue) FailureEvidence(jobID string) (DownloadFailureEvidence, bool) {
	return q.manager.FailureEvidence(jobID)
}

// Dismiss deletes a terminal job and its cascading history.
func (q *Queue) Dismiss(_ context.Context, jobID string) error {
	return q.store.Dismiss(jobID)
}
