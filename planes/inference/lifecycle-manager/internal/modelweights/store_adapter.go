// The store adapter: bridges the real downloadqueue.Store to the interfaces
// the Manager and the transfer engine consume, so the end-to-end test (and
// the production wiring) runs through the real durable queue.

package modelweights

import (
	"context"
	"errors"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// StoreAdapter implements both storeOperations and managerStoreOps over the
// real downloadqueue.Store, converting between the queue's types and the
// modelweights package's boundary types.
type StoreAdapter struct {
	*downloadqueue.Store
}

// NewStoreAdapter creates the adapter over the real store.
func NewStoreAdapter(store *downloadqueue.Store) *StoreAdapter {
	return &StoreAdapter{Store: store}
}

// storeOperations implementation (the pull_job side).

// Get returns the download job by ID, converted to the boundary job type.
func (a *StoreAdapter) Get(ctx context.Context, jobID string) (Job, error) {
	job, err := a.Store.Get(jobID)
	if err != nil {
		return Job{}, err
	}
	return jobToBoundary(job), nil
}

// Files returns the job's file rows, converted to the boundary file type.
func (a *StoreAdapter) Files(ctx context.Context, jobID string) ([]File, error) {
	files, err := a.Store.Files(jobID)
	if err != nil {
		return nil, err
	}
	result := make([]File, len(files))
	for i, file := range files {
		result[i] = fileToBoundary(file)
	}
	return result, nil
}

// PrepareChunks delegates the chunk-range preparation for one file.
func (a *StoreAdapter) PrepareChunks(ctx context.Context, fileID, token string, size, chunkSize int64) error {
	return a.Store.PrepareChunks(fileID, token, size, chunkSize)
}

// CompletedChunks delegates the completed-chunk set read for one file.
func (a *StoreAdapter) CompletedChunks(ctx context.Context, fileID string) (map[int64]bool, error) {
	return a.Store.CompletedChunks(fileID)
}

// RecordProgress delegates one chunk-completion progress write.
func (a *StoreAdapter) RecordProgress(ctx context.Context, fileID, token string, chunkIndex, completedBytes int64, bytesPerSecond *int64) error {
	return a.Store.RecordProgress(fileID, token, chunkIndex, completedBytes, bytesPerSecond)
}

// RecordError persists one chunk error, redacting the message before it
// reaches the durable queue.
func (a *StoreAdapter) RecordError(ctx context.Context, jobID, token string, fileID *string, chunkIndex *int64, errorType, message string, retryable bool, httpStatus, requestAttempt *int64, backoffSeconds *float64) error {
	// Redact before persisting: the durable queue must never contain a
	// signed URL, a bearer token, or a license key.
	message = RedactErrorDetail(message, 1000)
	return a.Store.RecordError(jobID, token, fileID, chunkIndex, errorType, message, retryable, httpStatus, requestAttempt, backoffSeconds)
}

// ResetFile delegates the file-state reset that precedes a re-download.
func (a *StoreAdapter) ResetFile(ctx context.Context, fileID, token, errorCode, errorMessage string) error {
	return a.Store.ResetFile(fileID, token, errorCode, errorMessage)
}

// UpdateFile delegates the file-row state update.
func (a *StoreAdapter) UpdateFile(ctx context.Context, fileID, token string, state string, completedBytes int64, sha256 *string) error {
	return a.Store.UpdateFile(fileID, token, state, completedBytes, sha256)
}

// MarkVerifying delegates the job's verifying-state transition.
func (a *StoreAdapter) MarkVerifying(ctx context.Context, jobID, token string) error {
	return a.Store.MarkVerifying(jobID, token)
}

// managerStoreOps implementation (the Manager side).

// Claim takes the next leasable job for a worker, converting it to the
// boundary type; an empty job means the queue is idle.
func (a *StoreAdapter) Claim(workerID string, leaseSeconds int) (Job, string, error) {
	job, token, err := a.Store.Claim(workerID, leaseSeconds)
	if err != nil {
		return Job{}, "", err
	}
	if job.ID == "" {
		return Job{}, "", nil
	}
	return jobToBoundary(job), token, nil
}

// Heartbeat delegates the lease heartbeat; the returned bool reports
// whether the lease still holds.
func (a *StoreAdapter) Heartbeat(jobID, token string, leaseSeconds int) (bool, error) {
	return a.Store.Heartbeat(jobID, token, leaseSeconds)
}

// SaveSnapshot persists the immutable model snapshot, converting it to the
// downloadqueue's snapshot type.
func (a *StoreAdapter) SaveSnapshot(jobID, token string, snapshot SnapshotData) error {
	// Convert to the downloadqueue's snapshot type.
	files := make([]downloadqueue.SnapshotFile, len(snapshot.Files))
	for i, file := range snapshot.Files {
		files[i] = downloadqueue.SnapshotFile{
			ObjectPath:   file.ObjectPath,
			RelativePath: file.RelativePath,
			Size:         file.Size,
			SourceID:     file.SourceID,
			SHA256:       file.SHA256,
		}
	}
	return a.Store.SaveSnapshot(jobID, token, downloadqueue.ModelSnapshot{
		Repository:     snapshot.Repository,
		Files:          files,
		TotalBytes:     snapshot.TotalBytes,
		SnapshotSHA256: snapshot.SnapshotSHA256,
	})
}

// ScheduleRetry delegates the retry scheduling, redacting the error
// message before it is persisted.
func (a *StoreAdapter) ScheduleRetry(jobID, token string, delaySeconds float64, errorCode, errorMessage string) error {
	errorMessage = RedactErrorDetail(errorMessage, 500)
	return classifyClaimChange(a.Store.ScheduleRetry(jobID, token, delaySeconds, errorCode, errorMessage))
}

// Release delegates the job-lease release.
func (a *StoreAdapter) Release(jobID, token string) error {
	return classifyClaimChange(a.Store.Release(jobID, token))
}

// Finish delegates the terminal state write, redacting the error message
// before it is persisted.
func (a *StoreAdapter) Finish(jobID, token string, state string, errorCode, errorMessage *string) error {
	if errorMessage != nil {
		redacted := RedactErrorDetail(*errorMessage, 1000)
		errorMessage = &redacted
	}
	return classifyClaimChange(a.Store.Finish(jobID, token, state, errorCode, errorMessage))
}

// classifyClaimChange keeps the store's reason while exposing the expected
// competing-write condition to the workflow without coupling it to SQLite.
func classifyClaimChange(err error) error {
	var conflict *downloadqueue.JobConflictError
	if errors.As(err, &conflict) {
		return errors.Join(errClaimChanged, err)
	}
	return err
}

// CancellationRequested delegates the cancellation-flag read for a
// claimed job.
func (a *StoreAdapter) CancellationRequested(jobID, token string) (bool, error) {
	return a.Store.CancellationRequested(jobID, token)
}

// PauseRequested delegates the pause-flag read for a claimed job.
func (a *StoreAdapter) PauseRequested(jobID string) (bool, error) {
	return a.Store.PauseRequested(jobID)
}

// RecordJobError persists a job-level error row, redacting the message
// before it reaches the durable queue.
func (a *StoreAdapter) RecordJobError(jobID, token string, errorType, message string, retryable bool) error {
	message = RedactErrorDetail(message, 1000)
	return a.Store.RecordError(jobID, token, nil, nil, errorType, message, retryable, nil, nil, nil)
}

// Type converters.

// persisted is the source in the queue's persisted shape.
func (s JobSource) persisted() downloadqueue.Source {
	persisted := downloadqueue.Source{Provider: s.Provider, Repository: s.Repository, Revision: s.Revision}
	if files, selected := s.SelectedFiles(); selected {
		persisted.Selection = &files
	}
	return persisted
}

// jobSourceOf is a persisted job's source at the boundary.
func jobSourceOf(job downloadqueue.DownloadJob) JobSource {
	source := JobSource{Provider: job.Source.Provider, Repository: job.Source.Repository, Revision: job.Source.Revision}
	if job.Source.Selection != nil {
		source.Selection = &providers.Selection{Files: append([]string{}, *job.Source.Selection...)}
	}
	return source
}

func jobToBoundary(job downloadqueue.DownloadJob) Job {
	return Job{
		ID:                  job.ID,
		Source:              jobSourceOf(job),
		Destination:         job.Destination,
		State:               job.State,
		CompletedBytes:      job.CompletedBytes,
		TotalBytes:          job.TotalBytes,
		CompletedFiles:      job.CompletedFiles,
		TotalFiles:          job.TotalFiles,
		BytesPerSecond:      job.BytesPerSecond,
		CompletedAt:         job.CompletedAt,
		LastProgressAt:      job.LastProgressAt,
		ConsecutiveFailures: job.ConsecutiveFailures,
		NextRetryAt:         job.NextRetryAt,
		SnapshotSHA256:      job.SnapshotSHA256,
		ErrorCode:           job.ErrorCode,
		ErrorMessage:        job.ErrorMessage,
		StartedAt:           job.StartedAt,
		ErrorReportID:       job.ErrorReportID,
		Paused:              job.Paused,
	}
}

func fileToBoundary(file downloadqueue.DownloadFile) File {
	return File{
		ID:             file.ID,
		ObjectPath:     file.ObjectPath,
		RelativePath:   file.RelativePath,
		State:          file.State,
		ExpectedSize:   file.ExpectedSize,
		SourceID:       file.SourceID,
		ExpectedSHA256: file.ExpectedSHA256,
	}
}
