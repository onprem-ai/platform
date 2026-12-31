// Package downloadqueue is the durable download queue: a single-host SQLite
// WAL queue with expiring leases and fencing tokens, carrying the external
// opai-models library's SQLiteQueueStore schema byte-for-byte — the same
// four tables, the same column names, the same state strings and guards — so
// a .downloads.sqlite a previous run wrote is adopted, not discarded. One
// column is its own: download_jobs.paused (an operator's pause), added in
// place to a database written before it.
package downloadqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	// The pure-Go SQLite driver, registered for database/sql.
	_ "modernc.org/sqlite"
)

// Job states, exactly the nine persisted strings.
const (
	stateQueued          = "queued"
	stateSnapshotting    = "snapshotting"
	stateDownloading     = "downloading"
	stateRetryWait       = "retry_wait"
	stateVerifying       = "verifying"
	stateCompleted       = "completed"
	stateFailed          = "failed"
	stateCancelRequested = "cancel_requested"
	stateCancelled       = "cancelled"
)

// File states, exactly the five persisted strings.
const (
	FileStateQueued      = "queued"
	FileStateDownloading = "downloading"
	FileStateVerifying   = "verifying"
	fileStateCompleted   = "completed"
	FileStateFailed      = "failed"
)

// The providers a download job pulls from, exactly as persisted in
// download_jobs.provider.
const (
	providerOnpremAi    = "onprem-ai"
	providerHuggingFace = "huggingface"
)

// Source is what one download job pulls: the provider, its repository and
// pinned revision (empty for a provider without one), and the file
// selection. It is persisted with the job, so a job resumed after a restart
// pulls exactly what it was enqueued for. Selection is nil to download every
// file of the repository; a non-nil empty selection downloads none. Paths
// never contain a newline (the desired state's validation refuses control
// characters), so a selection is stored newline-joined in the files column,
// with has_selection telling an empty selection from none.
type Source struct {
	Provider   string
	Repository string
	Revision   string
	Selection  *[]string
}

// equalSources compares two sources by value.
func equalSources(left, right Source) bool {
	if left.Provider != right.Provider || left.Repository != right.Repository || left.Revision != right.Revision {
		return false
	}
	if (left.Selection == nil) != (right.Selection == nil) {
		return false
	}
	return left.Selection == nil || joinPaths(*left.Selection) == joinPaths(*right.Selection)
}

func joinPaths(paths []string) string { return strings.Join(paths, "\n") }

func splitPaths(value string) []string {
	if value == "" {
		return []string{}
	}
	return strings.Split(value, "\n")
}

// DownloadJob is the queue's job row.
type DownloadJob struct {
	ID string
	// Source is what the job pulls.
	Source              Source
	Destination         string
	State               string
	CompletedBytes      int64
	TotalBytes          *int64
	CompletedFiles      int64
	TotalFiles          *int64
	BytesPerSecond      *int64
	RunCount            int64
	ConsecutiveFailures int64
	NextRetryAt         *string
	LastProgressAt      string
	SnapshotSHA256      *string
	ErrorCode           *string
	ErrorMessage        *string
	CreatedAt           string
	UpdatedAt           string
	StartedAt           *string
	CompletedAt         *string
	WorkerID            *string
	ClaimToken          *string
	LeaseExpiresAt      *string
	HeartbeatAt         *string
	// ErrorReportID names the error report the node wrote for the job's
	// current failure: its terminal failure, or, while the job retries on
	// its own, the one report of its current streak of failures. Nil while
	// the job has no reported failure. Kept across the streak's automatic
	// retries, so a streak names one report; cleared when the failure ends
	// or is replaced (progress, a finish, an operator's retry, a revival).
	ErrorReportID *string
	// Paused: an operator paused the download. No worker claims it, a
	// worker running it stops and returns it to queued, and its files and
	// completed chunks stay; clearing it lets the next claim continue from
	// them.
	Paused bool
}

// DownloadFile is one persisted snapshot file row.
type DownloadFile struct {
	ID                string
	JobID             string
	ObjectPath        string
	RelativePath      string
	State             string
	ExpectedSize      int64
	CompletedBytes    int64
	SourceID          string
	ExpectedSHA256    *string
	Etag              *string
	VersionID         *string
	ComputedSHA256    *string
	IntegrityFailures int64
	ErrorCode         *string
	ErrorMessage      *string
	CreatedAt         string
	UpdatedAt         string
	CompletedAt       *string
}

// DownloadError is one persisted error row.
type DownloadError struct {
	ID             int64
	JobID          string
	FileID         *string
	ChunkIndex     *int64
	OccurredAt     string
	ErrorType      string
	Message        string
	Retryable      bool
	HTTPStatus     *int64
	RequestAttempt *int64
	BackoffSeconds *float64
}

// SnapshotFile is one file of an immutable model snapshot.
type SnapshotFile struct {
	ObjectPath   string
	RelativePath string
	Size         int64
	SourceID     string
	SHA256       *string
	Etag         *string
	VersionID    *string
}

// ModelSnapshot is the immutable inventory saved at the snapshotting phase.
type ModelSnapshot struct {
	Repository     string
	Files          []SnapshotFile
	TotalBytes     int64
	SnapshotSHA256 string
}

// Errors, the queue's refusal conditions as typed error values.

// JobNotFoundError is the no-such-job refusal: no row carries this job id.
type JobNotFoundError struct{ JobID string }

func (e *JobNotFoundError) Error() string {
	return fmt.Sprintf("no such download job: %s", e.JobID)
}

// JobConflictError is the conflict refusal: the queue will not make the
// requested state change.
type JobConflictError struct{ Message string }

func (e *JobConflictError) Error() string { return e.Message }

const schema = `
CREATE TABLE IF NOT EXISTS download_jobs (
  id TEXT PRIMARY KEY, repository TEXT NOT NULL, destination TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('queued','snapshotting','downloading',
    'retry_wait','verifying','completed','failed','cancel_requested','cancelled')),
  completed_bytes INTEGER NOT NULL DEFAULT 0 CHECK(completed_bytes >= 0),
  total_bytes INTEGER CHECK(total_bytes IS NULL OR total_bytes >= 0),
  completed_files INTEGER NOT NULL DEFAULT 0 CHECK(completed_files >= 0),
  total_files INTEGER CHECK(total_files IS NULL OR total_files >= 0),
  bytes_per_second INTEGER CHECK(bytes_per_second IS NULL OR bytes_per_second >= 0),
  run_count INTEGER NOT NULL DEFAULT 0 CHECK(run_count >= 0),
  consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK(consecutive_failures >= 0),
  next_retry_at TEXT, last_progress_at TEXT NOT NULL, snapshot_sha256 TEXT,
  error_code TEXT, error_message TEXT, created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL, started_at TEXT, completed_at TEXT,
  worker_id TEXT, claim_token TEXT, lease_expires_at TEXT, heartbeat_at TEXT,
  provider TEXT NOT NULL CHECK(provider IN ('onprem-ai','huggingface')),
  revision TEXT,
  has_selection INTEGER NOT NULL CHECK(has_selection IN (0,1)),
  files TEXT NOT NULL DEFAULT '',
  error_report_id TEXT,
  paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1))
);
CREATE TABLE IF NOT EXISTS download_files (
  id TEXT PRIMARY KEY, job_id TEXT NOT NULL REFERENCES download_jobs(id) ON DELETE CASCADE,
  object_path TEXT NOT NULL, relative_path TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('queued','downloading','verifying','completed','failed')),
  expected_size INTEGER NOT NULL CHECK(expected_size >= 0),
  completed_bytes INTEGER NOT NULL DEFAULT 0 CHECK(completed_bytes >= 0),
  source_id TEXT NOT NULL, expected_sha256 TEXT, etag TEXT, version_id TEXT,
  computed_sha256 TEXT,
  integrity_failures INTEGER NOT NULL DEFAULT 0 CHECK(integrity_failures >= 0),
  error_code TEXT, error_message TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, completed_at TEXT,
  UNIQUE(job_id, relative_path)
);
CREATE TABLE IF NOT EXISTS download_chunks (
  file_id TEXT NOT NULL REFERENCES download_files(id) ON DELETE CASCADE,
  chunk_index INTEGER NOT NULL CHECK(chunk_index >= 0),
  start_byte INTEGER NOT NULL CHECK(start_byte >= 0), end_byte INTEGER NOT NULL,
  completed INTEGER NOT NULL DEFAULT 0 CHECK(completed IN (0,1)), completed_at TEXT,
  PRIMARY KEY(file_id, chunk_index), CHECK(end_byte >= start_byte)
);
CREATE TABLE IF NOT EXISTS download_errors (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id TEXT NOT NULL REFERENCES download_jobs(id) ON DELETE CASCADE,
  file_id TEXT REFERENCES download_files(id) ON DELETE CASCADE,
  chunk_index INTEGER, occurred_at TEXT NOT NULL,
  error_type TEXT NOT NULL, message TEXT NOT NULL,
  retryable INTEGER NOT NULL CHECK(retryable IN (0,1)),
  http_status INTEGER, request_attempt INTEGER,
  backoff_seconds REAL CHECK(backoff_seconds IS NULL OR backoff_seconds >= 0),
  FOREIGN KEY(file_id, chunk_index)
    REFERENCES download_chunks(file_id, chunk_index),
  CHECK((file_id IS NULL AND chunk_index IS NULL) OR file_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS download_jobs_claim ON download_jobs(state, created_at);
CREATE INDEX IF NOT EXISTS download_jobs_lease ON download_jobs(state, lease_expires_at);
CREATE INDEX IF NOT EXISTS download_jobs_destination ON download_jobs(destination, state);
CREATE INDEX IF NOT EXISTS download_files_job ON download_files(job_id, relative_path);
CREATE INDEX IF NOT EXISTS download_errors_job ON download_errors(job_id, occurred_at);
CREATE INDEX IF NOT EXISTS download_errors_chunk
  ON download_errors(file_id, chunk_index, occurred_at);
`

// Store is the durable queue. Every mutation is serialized behind one mutex
// over one connection, the same single-writer discipline as the node's own
// state store.
//
// The Store API is deliberately context-free — the accepted shape, not a
// stopgap. The opai-models download stack this store implements exposes no
// cancellation parameter by design: a queue mutation that was asked for
// must land even if the caller that asked went away — the row is the
// truth, a cancel request survives its connection, and a worker that died
// mid-lease is recovered by the lease's own expiry, not by callers
// abandoning statements. Threading a context through this store would add
// cancellation semantics no production caller wants: the reconciler's
// enqueue/cancel/dismiss and the worker's claim/heartbeat/progress/finish
// all want their mutation persisted. The
// internal context.Background() calls are therefore the deliberate
// spelling of "this statement is not cancellable", and the modelweights
// queue seam above the adapter is where any caller deadline already stops.
type Store struct {
	databasePath string
	db           *sql.DB
	mu           sync.Mutex
}

// Open opens (creating if needed) the queue database. WAL is required;
// synchronous is FULL; permissions are 0600.
//
// A database a release before this queue's shape wrote (its download_jobs
// table has a model_dir_name column) is discarded with its companion files
// and created anew: its jobs describe model weight directories under names
// this release no longer derives, which the model weight reconciliation
// removes and downloads again, so no job of it would ever run.
func Open(databasePath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o755); err != nil { //nolint:gosec // 0755 is the operator-visible queue directory mode, pinned by tests
		return nil, fmt.Errorf("could not create the model downloads database's parent directory: %w", err)
	}
	if err := discardOutdatedDatabase(databasePath); err != nil {
		return nil, err
	}
	db, err := openDatabase(databasePath)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		// Nothing actionable remains: the schema error is already returned.
		_ = db.Close()
		return nil, fmt.Errorf("could not create the model downloads database's tables at %s: %w", databasePath, err)
	}
	if err := addPausedColumn(db); err != nil {
		// Nothing actionable remains: the column error is already returned.
		_ = db.Close()
		return nil, fmt.Errorf("could not add the paused column to the model downloads database at %s: %w", databasePath, err)
	}
	if err := os.Chmod(databasePath, 0o600); err != nil {
		// Nothing actionable remains: the open error is already returned.
		_ = db.Close()
		return nil, fmt.Errorf("could not restrict the model downloads database at %s: %w", databasePath, err)
	}
	return &Store{databasePath: databasePath, db: db}, nil
}

// openDatabase opens the SQLite file with the queue's connection settings.
func openDatabase(databasePath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+databasePath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("could not open the model downloads database at %s: %w", databasePath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(context.Background(), "PRAGMA journal_mode=WAL;"); err != nil {
		// Nothing actionable remains: the pragma error is already returned.
		_ = db.Close()
		return nil, fmt.Errorf("SQLite WAL mode is required: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), "PRAGMA synchronous=FULL;"); err != nil {
		// Nothing actionable remains: the pragma error is already returned.
		_ = db.Close()
		return nil, fmt.Errorf("could not set synchronous=FULL on the model downloads database: %w", err)
	}
	return db, nil
}

// discardOutdatedDatabase removes a queue database in the shape before this
// release (download_jobs.model_dir_name), with its SQLite companion files.
// A missing database, or one in the current shape, is left alone.
func discardOutdatedDatabase(databasePath string) error {
	if _, err := os.Stat(databasePath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	db, err := openDatabase(databasePath)
	if err != nil {
		return err
	}
	present, err := downloadJobColumns(db)
	closeErr := db.Close()
	if err != nil {
		return fmt.Errorf("could not read the model downloads database's columns at %s: %w", databasePath, err)
	}
	if closeErr != nil {
		return fmt.Errorf("could not close the model downloads database at %s: %w", databasePath, closeErr)
	}
	if !present["model_dir_name"] {
		return nil
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(databasePath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("could not remove the model downloads database %s of an earlier release: %w", databasePath+suffix, err)
		}
	}
	return nil
}

// addPausedColumn adds download_jobs.paused to a database an earlier
// release wrote, keeping its jobs: their partial files continue to count.
func addPausedColumn(db *sql.DB) error {
	present, err := downloadJobColumns(db)
	if err != nil {
		return err
	}
	if present["paused"] {
		return nil
	}
	_, err = db.ExecContext(context.Background(),
		"ALTER TABLE download_jobs ADD COLUMN paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1))")
	return err
}

// downloadJobColumns reads the names of the download_jobs table's columns.
func downloadJobColumns(db *sql.DB) (present map[string]bool, err error) {
	rows, err := db.QueryContext(context.Background(), "SELECT name FROM pragma_table_info('download_jobs')")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	present = map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		present[name] = true
	}
	return present, rows.Err()
}

// Close releases the database.
func (s *Store) Close() error { return s.db.Close() }

// timestamp renders UTC ISO-8601 strings, always with the +00:00 suffix so
// lexicographic comparisons are correct.
func timestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
}

func timestampAfter(seconds float64) string {
	return time.Now().UTC().Add(time.Duration(seconds * float64(time.Second))).Format("2006-01-02T15:04:05.000000+00:00")
}

// Enqueue adds or revives a job for one destination, idempotently: an
// active job for the same source is returned as is; a failed one is revived;
// a different active source conflicts. A job counts as the same only when
// its whole source is the same: provider, repository, revision and
// selection.
func (s *Store) Enqueue(source Source, destination string) (DownloadJob, error) {
	if source.Provider != providerOnpremAi && source.Provider != providerHuggingFace {
		return DownloadJob{}, fmt.Errorf("a download job pulls from onprem-ai or huggingface; %q was given for %s",
			source.Provider, source.Repository)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var existingID, existingState string
	err := s.db.QueryRowContext(context.Background(),
		"SELECT id, state FROM download_jobs WHERE destination = ? ORDER BY created_at DESC LIMIT 1",
		destination,
	).Scan(&existingID, &existingState)
	switch err {
	case nil:
		existing, readErr := s.getLocked(existingID)
		if readErr != nil {
			return DownloadJob{}, readErr
		}
		if equalSources(existing.Source, source) {
			switch existingState {
			case stateQueued, stateSnapshotting, stateDownloading, stateRetryWait, stateVerifying:
				return s.getLocked(existingID)
			case stateFailed:
				if _, err := s.db.ExecContext(context.Background(),
					`UPDATE download_jobs SET state='queued', consecutive_failures=0,
					next_retry_at=NULL, error_code=NULL, error_message=NULL,
					completed_at=NULL, error_report_id=NULL, updated_at=? WHERE id=?`,
					timestamp(), existingID,
				); err != nil {
					return DownloadJob{}, fmt.Errorf("could not revive the failed download job: %w", err)
				}
				return s.getLocked(existingID)
			}
		}
		if !isTerminal(existingState) {
			return DownloadJob{}, &JobConflictError{
				Message: fmt.Sprintf("an active download already targets this destination: %s", existingID),
			}
		}
	case sql.ErrNoRows:
		// fall through to insert
	default:
		return DownloadJob{}, fmt.Errorf("could not read the model downloads database: %w", err)
	}

	jobID := uuid.NewString()
	now := timestamp()
	var revision *string
	if source.Revision != "" {
		revision = &source.Revision
	}
	hasSelection, files := 0, ""
	if source.Selection != nil {
		hasSelection, files = 1, joinPaths(*source.Selection)
	}
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO download_jobs (id, repository, destination, state,
		last_progress_at, created_at, updated_at, provider, revision, has_selection, files)
		VALUES (?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?)`,
		jobID, source.Repository, destination, now, now, now,
		source.Provider, revision, hasSelection, files,
	); err != nil {
		return DownloadJob{}, fmt.Errorf("could not enqueue the download job: %w", err)
	}
	return s.getLocked(jobID)
}

// Get returns one job by id.
func (s *Store) Get(jobID string) (DownloadJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked(jobID)
}

func (s *Store) getLocked(jobID string) (DownloadJob, error) {
	row := s.db.QueryRowContext(context.Background(), jobSelect+" WHERE id = ?", jobID)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return DownloadJob{}, &JobNotFoundError{JobID: jobID}
	}
	return job, err
}

const jobSelect = `SELECT id, repository, destination, state, completed_bytes,
	total_bytes, completed_files, total_files, bytes_per_second, run_count,
	consecutive_failures, next_retry_at, last_progress_at, snapshot_sha256,
	error_code, error_message, created_at, updated_at, started_at, completed_at,
	worker_id, claim_token, lease_expires_at, heartbeat_at, provider,
	revision, has_selection, files, error_report_id, paused FROM download_jobs`

// rowScanner is what scanJob reads one job from: a single row or one row of
// a listing.
type rowScanner interface {
	Scan(destinations ...any) error
}

func scanJob(row rowScanner) (DownloadJob, error) {
	var (
		job          DownloadJob
		revision     sql.NullString
		hasSelection bool
		files        string
	)
	err := row.Scan(
		&job.ID, &job.Source.Repository, &job.Destination, &job.State, &job.CompletedBytes,
		&job.TotalBytes, &job.CompletedFiles, &job.TotalFiles, &job.BytesPerSecond,
		&job.RunCount, &job.ConsecutiveFailures, &job.NextRetryAt, &job.LastProgressAt,
		&job.SnapshotSHA256, &job.ErrorCode, &job.ErrorMessage, &job.CreatedAt,
		&job.UpdatedAt, &job.StartedAt, &job.CompletedAt, &job.WorkerID,
		&job.ClaimToken, &job.LeaseExpiresAt, &job.HeartbeatAt, &job.Source.Provider,
		&revision, &hasSelection, &files, &job.ErrorReportID, &job.Paused,
	)
	if err != nil {
		return job, err
	}
	job.Source.Revision = revision.String
	if hasSelection {
		selected := splitPaths(files)
		job.Source.Selection = &selected
	}
	return job, nil
}

// ListByDestinations returns the named destinations' jobs newest first,
// every spelling of a destination consulted (the queue stores absolute
// paths; an adopted row may carry the relative form). A global listing
// window once lost an older destination's latest job once more than a
// hundred rows existed, and a completed weight was re-downloaded from
// scratch: the per-destination query is bounded by the destination's own
// lifecycle, not by any window.
func (s *Store) ListByDestinations(destinations ...string) ([]DownloadJob, error) {
	if len(destinations) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(destinations))
	placeholders = placeholders[:len(placeholders)-1]
	arguments := make([]any, 0, len(destinations))
	for _, destination := range destinations {
		arguments = append(arguments, destination)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(context.Background(),
		jobSelect+" WHERE destination IN ("+placeholders+") ORDER BY created_at DESC LIMIT 1000", arguments...)
	if err != nil {
		return nil, fmt.Errorf("could not list the destinations' download jobs: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var jobs []DownloadJob
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("could not read a download job row: %w", err)
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// List returns jobs newest first.
func (s *Store) List(limit int) ([]DownloadJob, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("limit must be 1..1000")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(context.Background(), jobSelect+" ORDER BY created_at DESC LIMIT ?", limit)
	if err != nil {
		return nil, fmt.Errorf("could not list download jobs: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var jobs []DownloadJob
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("could not read a download job row: %w", err)
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// Files returns one job's snapshot files ordered by relative path.
func (s *Store) Files(jobID string) ([]DownloadFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getLocked(jobID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT id, job_id, object_path, relative_path, state, expected_size,
		completed_bytes, source_id, expected_sha256, etag, version_id,
		computed_sha256, integrity_failures, error_code, error_message,
		created_at, updated_at, completed_at
		FROM download_files WHERE job_id = ? ORDER BY relative_path`, jobID,
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the download files: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var files []DownloadFile
	for rows.Next() {
		var file DownloadFile
		if err := rows.Scan(
			&file.ID, &file.JobID, &file.ObjectPath, &file.RelativePath, &file.State,
			&file.ExpectedSize, &file.CompletedBytes, &file.SourceID, &file.ExpectedSHA256,
			&file.Etag, &file.VersionID, &file.ComputedSHA256, &file.IntegrityFailures,
			&file.ErrorCode, &file.ErrorMessage, &file.CreatedAt, &file.UpdatedAt,
			&file.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("could not read a download file row: %w", err)
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

// Claim claims the next runnable job with a fencing token, transitioning
// expired cancels first.
func (s *Store) Claim(workerID string, leaseSeconds int) (DownloadJob, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()

	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='cancelled', completed_at=?, updated_at=?,
		worker_id=NULL, claim_token=NULL, lease_expires_at=NULL
		WHERE state='cancel_requested' AND (worker_id IS NULL OR lease_expires_at < ?)`,
		now, now, now,
	); err != nil {
		return DownloadJob{}, "", fmt.Errorf("could not transition expired cancels: %w", err)
	}

	var jobID string
	leaseExpiry := timestampAfter(float64(leaseSeconds))
	err := s.db.QueryRowContext(context.Background(),
		`SELECT id FROM download_jobs WHERE paused = 0 AND (
		state='queued' OR (state='retry_wait' AND next_retry_at <= ?)
		OR (state IN ('snapshotting','downloading','verifying') AND lease_expires_at < ?))
		ORDER BY created_at, id LIMIT 1`, now, now,
	).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return DownloadJob{}, "", nil
	}
	if err != nil {
		return DownloadJob{}, "", fmt.Errorf("could not select a claimable job: %w", err)
	}

	claimToken := strings.ReplaceAll(uuid.NewString(), "-", "")
	// last_progress_at is the no-progress clock's start as well as the
	// moment of the last byte: a claim out of retry_wait continues the
	// streak of automatic retries and keeps it, every other claim (a new,
	// revived or operator-retried job, one released at shutdown, one whose
	// lease expired with the node) starts the clock now, so time spent
	// queued or with the node down never counts as a stalled download.
	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET
		last_progress_at = CASE WHEN state = 'retry_wait' THEN last_progress_at ELSE ? END,
		state = CASE WHEN snapshot_sha256 IS NULL THEN 'snapshotting' ELSE 'downloading' END,
		worker_id = ?, claim_token = ?, lease_expires_at = ?, heartbeat_at = ?,
		run_count = run_count + 1, started_at = COALESCE(started_at, ?),
		next_retry_at = NULL, error_code = NULL, error_message = NULL
		WHERE id = ?`,
		now, workerID, claimToken, leaseExpiry, now, now, jobID,
	); err != nil {
		return DownloadJob{}, "", fmt.Errorf("could not claim the download job: %w", err)
	}
	job, err := s.getLocked(jobID)
	return job, claimToken, err
}

// Heartbeat renews the lease while the job is active and the token matches.
func (s *Store) Heartbeat(jobID, token string, leaseSeconds int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET lease_expires_at = ?, heartbeat_at = ?, updated_at = ?
		WHERE id = ? AND claim_token = ?
		AND state IN ('snapshotting','downloading','verifying')`,
		timestampAfter(float64(leaseSeconds)), timestamp(), timestamp(), jobID, token,
	)
	if err != nil {
		return false, fmt.Errorf("could not renew the download lease: %w", err)
	}
	updated, _ := result.RowsAffected()
	return updated > 0, nil
}

// SaveSnapshot persists the immutable inventory and moves the job to
// downloading.
func (s *Store) SaveSnapshot(jobID, token string, snapshot ModelSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()
	transaction, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("could not begin saving the snapshot: %w", err)
	}
	defer func() { _ = transaction.Rollback() }()

	var state string
	if err := transaction.QueryRowContext(context.Background(),
		"SELECT state FROM download_jobs WHERE id = ? AND claim_token = ?", jobID, token,
	).Scan(&state); err != nil {
		return fmt.Errorf("could not verify the snapshot claim: %w", err)
	}
	if state != stateSnapshotting {
		return &JobConflictError{Message: "snapshot can only be saved while snapshotting"}
	}
	if _, err := transaction.ExecContext(context.Background(), "DELETE FROM download_files WHERE job_id = ?", jobID); err != nil {
		return fmt.Errorf("could not clear the previous snapshot: %w", err)
	}
	var totalBytes int64
	for _, file := range snapshot.Files {
		if _, err := transaction.ExecContext(context.Background(),
			`INSERT INTO download_files (id, job_id, object_path, relative_path, state,
			expected_size, source_id, expected_sha256, etag, version_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), jobID, file.ObjectPath, file.RelativePath,
			file.Size, file.SourceID, file.SHA256, file.Etag, file.VersionID, now, now,
		); err != nil {
			return fmt.Errorf("could not persist a snapshot file: %w", err)
		}
		totalBytes += file.Size
	}
	var totalFiles = int64(len(snapshot.Files))
	if _, err := transaction.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='downloading', total_bytes=?, total_files=?,
		snapshot_sha256=?, last_progress_at=?, updated_at=? WHERE id=?`,
		totalBytes, totalFiles, snapshot.SnapshotSHA256, now, now, jobID,
	); err != nil {
		return fmt.Errorf("could not move the job to downloading: %w", err)
	}
	return transaction.Commit()
}

// PrepareChunks computes and persists the chunk ranges for one file; an
// existing-but-different layout conflicts.
func (s *Store) PrepareChunks(fileID, token string, size, chunkSize int64) error {
	if chunkSize < 1 {
		return fmt.Errorf("chunk_size must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var jobState string
	err := s.db.QueryRowContext(context.Background(),
		`SELECT j.state FROM download_jobs j JOIN download_files f ON f.job_id = j.id
		WHERE f.id = ? AND j.claim_token = ?`, fileID, token,
	).Scan(&jobState)
	if err != nil {
		return fmt.Errorf("could not verify the chunk claim: %w", err)
	}
	if jobState != stateDownloading && jobState != stateVerifying {
		return &JobConflictError{Message: "chunks can only be prepared while downloading or verifying"}
	}

	type chunkRange struct {
		Index     int64
		StartByte int64
		EndByte   int64
	}
	var expected []chunkRange
	var index int64
	for start := int64(0); start < size; start += chunkSize {
		end := start + chunkSize - 1
		if end >= size {
			end = size - 1
		}
		expected = append(expected, chunkRange{Index: index, StartByte: start, EndByte: end})
		index++
	}

	rows, err := s.db.QueryContext(context.Background(),
		"SELECT chunk_index, start_byte, end_byte FROM download_chunks WHERE file_id = ? ORDER BY chunk_index",
		fileID,
	)
	if err != nil {
		return fmt.Errorf("could not read the persisted chunks: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var existing []chunkRange
	for rows.Next() {
		var chunk chunkRange
		if err := rows.Scan(&chunk.Index, &chunk.StartByte, &chunk.EndByte); err != nil {
			return fmt.Errorf("could not read a chunk row: %w", err)
		}
		existing = append(existing, chunk)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("could not finish reading the persisted chunks: %w", err)
	}
	if len(existing) > 0 {
		if len(existing) != len(expected) {
			return &JobConflictError{Message: "chunk size differs from persisted download state"}
		}
		for i := range existing {
			if existing[i] != expected[i] {
				return &JobConflictError{Message: "chunk size differs from persisted download state"}
			}
		}
		return nil
	}
	now := timestamp()
	for _, chunk := range expected {
		if _, err := s.db.ExecContext(context.Background(),
			`INSERT INTO download_chunks (file_id, chunk_index, start_byte, end_byte, completed)
			VALUES (?, ?, ?, ?, 0)`,
			fileID, chunk.Index, chunk.StartByte, chunk.EndByte,
		); err != nil {
			return fmt.Errorf("could not persist a chunk: %w", err)
		}
	}
	_ = now
	return nil
}

// CompletedChunks returns the completed chunk indexes for one file.
func (s *Store) CompletedChunks(fileID string) (map[int64]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(context.Background(),
		"SELECT chunk_index FROM download_chunks WHERE file_id = ? AND completed = 1", fileID,
	)
	if err != nil {
		return nil, fmt.Errorf("could not read the completed chunks: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	completed := map[int64]bool{}
	for rows.Next() {
		var index int64
		if err := rows.Scan(&index); err != nil {
			return nil, fmt.Errorf("could not read a completed chunk: %w", err)
		}
		completed[index] = true
	}
	return completed, rows.Err()
}

// RecordProgress marks one chunk complete and recomputes the job aggregates.
func (s *Store) RecordProgress(fileID, token string, chunkIndex, completedBytes int64, bytesPerSecond *int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()
	// The file and chunk writes are fenced on the job's live claim token:
	// a worker whose lease expired and was taken over once kept writing
	// durable rows as though it still held them, its caller none the
	// wiser -- a fenced write is the lost claim, returned as the conflict
	// the caller already knows how to handle.
	fileResult, err := s.db.ExecContext(context.Background(),
		`UPDATE download_files SET state='downloading', completed_bytes=?
		WHERE id=? AND (SELECT claim_token FROM download_jobs
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?)) = ?`,
		completedBytes, fileID, fileID, token,
	)
	if err != nil {
		return fmt.Errorf("could not record file progress: %w", err)
	}
	if updated, _ := fileResult.RowsAffected(); updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE download_chunks SET completed=1, completed_at=? WHERE file_id=? AND chunk_index=?`,
		now, fileID, chunkIndex,
	); err != nil {
		return fmt.Errorf("could not mark the chunk complete: %w", err)
	}
	var completedFiles int64
	if err := s.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?) AND state = 'completed'",
		fileID,
	).Scan(&completedFiles); err != nil {
		return fmt.Errorf("could not count completed files: %w", err)
	}
	jobResult, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET
		completed_bytes = (SELECT COALESCE(SUM(completed_bytes), 0) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?)),
		bytes_per_second = ?, consecutive_failures = 0, error_report_id = NULL, last_progress_at = ?, updated_at = ?
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?) AND claim_token = ?`,
		fileID, bytesPerSecond, now, now, fileID, token,
	)
	if err != nil {
		return fmt.Errorf("could not record job progress: %w", err)
	}
	if updated, _ := jobResult.RowsAffected(); updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	return nil
}

// ScheduleRetry moves the job to retry_wait with the backoff.
func (s *Store) ScheduleRetry(jobID, token string, delaySeconds float64, errorCode, errorMessage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='retry_wait',
		consecutive_failures = consecutive_failures + 1,
		next_retry_at = ?, error_code = ?, error_message = ?,
		bytes_per_second = NULL, worker_id = NULL, claim_token = NULL,
		lease_expires_at = NULL, heartbeat_at = NULL, updated_at = ?
		WHERE id = ? AND claim_token = ?
		AND state IN ('snapshotting','downloading','verifying')`,
		timestampAfter(delaySeconds), truncate(errorCode, 100), truncate(errorMessage, errorMessageLimit),
		timestamp(), jobID, token,
	)
	if err != nil {
		return fmt.Errorf("could not schedule the retry: %w", err)
	}
	updated, _ := result.RowsAffected()
	if updated == 0 {
		return &JobConflictError{Message: "the download lease was lost"}
	}
	return nil
}

// Release returns the job to queued without a retry delay.
func (s *Store) Release(jobID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='queued', next_retry_at=NULL,
		bytes_per_second=NULL, worker_id=NULL, claim_token=NULL,
		lease_expires_at=NULL, heartbeat_at=NULL, updated_at=?
		WHERE id=? AND claim_token=?
		AND state IN ('snapshotting','downloading','verifying')`,
		timestamp(), jobID, token,
	)
	if err != nil {
		return fmt.Errorf("could not release the job: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("could not confirm the job release: %w", err)
	}
	if updated == 0 {
		return &JobConflictError{Message: "download claim or state changed before release"}
	}
	return nil
}

// ResetFile marks one file failed and resets its chunks, the
// integrity-failure reset.
// ResetFile returns one file to a fresh download under the caller's own
// reason: the code and message are the caller's (a checksum failure, a
// staging mismatch), never a hardcoded cause -- a size mismatch once
// persisted as checksum_mismatch with a NULL message, an invented reason
// where the real one differed. The write is fenced on the job's live
// claim token like every other worker write.
func (s *Store) ResetFile(fileID, token, errorCode, errorMessage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()
	var integrityFailure int
	if errorCode == "checksum_mismatch" {
		integrityFailure = 1
	}
	fileResult, err := s.db.ExecContext(context.Background(),
		`UPDATE download_files SET state='failed', completed_bytes=0, computed_sha256=NULL,
		integrity_failures = integrity_failures + ?, error_code=?, error_message=?, updated_at=?
		WHERE id=? AND (SELECT claim_token FROM download_jobs
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?)) = ?`,
		integrityFailure, errorCode, errorMessage, now, fileID, fileID, token,
	)
	if err != nil {
		return fmt.Errorf("could not reset the file: %w", err)
	}
	if updated, _ := fileResult.RowsAffected(); updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	if _, err = s.db.ExecContext(context.Background(),
		"UPDATE download_chunks SET completed=0, completed_at=NULL WHERE file_id=?", fileID,
	); err != nil {
		return fmt.Errorf("could not reset the file's chunks: %w", err)
	}
	_, err = s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET
		completed_bytes = (SELECT COALESCE(SUM(completed_bytes), 0) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?)),
		completed_files = (SELECT COUNT(*) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?) AND state='completed'),
		updated_at = ?
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?)`,
		fileID, fileID, now, fileID,
	)
	if err != nil {
		return fmt.Errorf("could not recompute the job aggregates: %w", err)
	}
	return nil
}

// UpdateFile sets one file's final state and recomputes the job aggregates.
func (s *Store) UpdateFile(fileID, token string, state string, completedBytes int64, sha256 *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()
	var completedAt any
	if state == fileStateCompleted {
		completedAt = now
	}
	fileResult, err := s.db.ExecContext(context.Background(),
		`UPDATE download_files SET state=?, completed_bytes=?, computed_sha256=?, completed_at=?,
		error_code = CASE WHEN ? = 'completed' THEN NULL ELSE error_code END,
		error_message = CASE WHEN ? = 'completed' THEN NULL ELSE error_message END,
		updated_at=?
		WHERE id=? AND (SELECT claim_token FROM download_jobs
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?)) = ?`,
		state, completedBytes, sha256, completedAt, state, state, now, fileID, fileID, token,
	)
	if err != nil {
		return fmt.Errorf("could not update the file: %w", err)
	}
	// A file that failed once then succeeded once ended 'completed' beside
	// its stale error code; the completion clears the failure columns, and
	// the fenced write (no row matched: the claim token changed) is the
	// lost claim, not a silent no-op.
	if updated, _ := fileResult.RowsAffected(); updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	jobResult, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET
		completed_bytes = (SELECT COALESCE(SUM(completed_bytes), 0) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?)),
		completed_files = (SELECT COUNT(*) FROM download_files WHERE job_id = (SELECT job_id FROM download_files WHERE id = ?) AND state='completed'),
		last_progress_at = ?, updated_at = ?
		WHERE id = (SELECT job_id FROM download_files WHERE id = ?) AND claim_token = ?`,
		fileID, fileID, now, now, fileID, token,
	)
	if err != nil {
		return fmt.Errorf("could not recompute the job aggregates: %w", err)
	}
	if updated, _ := jobResult.RowsAffected(); updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	return nil
}

// MarkVerifying moves the job to verifying, guarded on full byte and file
// progress.
func (s *Store) MarkVerifying(jobID, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='verifying', updated_at=?
		WHERE id=? AND claim_token=? AND state='downloading'
		AND total_files IS NOT NULL AND completed_files=total_files
		AND total_bytes=completed_bytes`,
		timestamp(), jobID, token,
	)
	if err != nil {
		return fmt.Errorf("could not mark the job verifying: %w", err)
	}
	updated, _ := result.RowsAffected()
	if updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	return nil
}

// Finish moves the job to a terminal state, with the completion guard when
// the terminal state is completed.
func (s *Store) Finish(jobID, token string, state string, errorCode, errorMessage *string) error {
	if !isTerminal(state) {
		return fmt.Errorf("finish state must be terminal")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := timestamp()
	guard := "AND state IN ('snapshotting','downloading','verifying','cancel_requested')"
	if state == stateFailed {
		guard = "AND state IN ('snapshotting','downloading','verifying')"
	}
	if state == stateCompleted {
		guard = "AND state='verifying' AND total_files IS NOT NULL AND completed_files=total_files AND total_bytes=completed_bytes"
	}
	var errorCodeValue, errorMessageValue any
	if errorCode != nil {
		errorCodeValue = truncate(*errorCode, 100)
	}
	if errorMessage != nil {
		errorMessageValue = truncate(*errorMessage, errorMessageLimit)
	}
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state=?, error_code=?, error_message=?,
		completed_at=?, updated_at=?, bytes_per_second=NULL, error_report_id=NULL,
		worker_id=NULL, claim_token=NULL, lease_expires_at=NULL
		WHERE id=? AND claim_token=? `+guard,
		state, errorCodeValue, errorMessageValue, now, now, jobID, token,
	)
	if err != nil {
		return fmt.Errorf("could not finish the job: %w", err)
	}
	updated, _ := result.RowsAffected()
	if updated == 0 {
		return &JobConflictError{Message: "download lease was lost"}
	}
	return nil
}

// AttachErrorReport names the error report written for the job's failure
// on the job's row, so every surface that shows the failure, and every
// later look after a restart, names the same report instead of a second
// one. It lands only while the job is still in that failure: failed, or
// waiting out a streak of failures (consecutive_failures above zero). A
// failure that progress, a finish or a retry ended before the attach
// arrived takes no stale id: the answer is false and nothing changes; the
// report stays in the node's error report list. Unfenced: the caller that
// wrote the report holds no claim.
func (s *Store) AttachErrorReport(jobID, errorReportID string) (bool, error) {
	if errorReportID == "" {
		return false, fmt.Errorf("could not name the error report of download job %s: the error report id is empty", jobID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET error_report_id=?
		WHERE id=? AND (state='failed' OR consecutive_failures > 0)`,
		errorReportID, jobID,
	)
	if err != nil {
		return false, fmt.Errorf("could not name the error report of download job %s: %w", jobID, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("could not confirm the error report of download job %s: %w", jobID, err)
	}
	return updated > 0, nil
}

// RequestCancel asks for cancellation: queued jobs cancel immediately,
// active jobs transition to cancel_requested, terminal jobs are no-ops.
func (s *Store) RequestCancel(jobID string) (DownloadJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getLocked(jobID)
	if err != nil {
		return DownloadJob{}, err
	}
	now := timestamp()
	switch job.State {
	case stateQueued:
		_, err = s.db.ExecContext(context.Background(),
			`UPDATE download_jobs SET state='cancelled', completed_at=?, updated_at=? WHERE id=?`,
			now, now, jobID,
		)
	case stateSnapshotting, stateDownloading, stateRetryWait, stateVerifying:
		_, err = s.db.ExecContext(context.Background(),
			`UPDATE download_jobs SET state='cancel_requested', updated_at=? WHERE id=?`,
			now, jobID,
		)
	}
	if err != nil {
		return DownloadJob{}, fmt.Errorf("could not request the cancel: %w", err)
	}
	return s.getLocked(jobID)
}

// SetPaused pauses or resumes one job. A paused job is never claimed; the
// worker running it sees the flag at its next cancellation check
// (PauseRequested) and returns it to queued with its files and chunks. A
// resumed job is claimable again: one that waited out a retry backoff when
// it was paused starts at once with a new streak, as an operator's retry
// does, so the time it spent paused never counts as a stalled download. A
// terminal job is left as it is: nothing of it runs to pause.
func (s *Store) SetPaused(jobID string, paused bool) (DownloadJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getLocked(jobID)
	if err != nil {
		return DownloadJob{}, err
	}
	if isTerminal(job.State) || job.Paused == paused {
		return job, nil
	}
	now := timestamp()
	if paused {
		_, err = s.db.ExecContext(context.Background(),
			`UPDATE download_jobs SET paused=1, bytes_per_second=NULL, updated_at=? WHERE id=?`,
			now, jobID,
		)
	} else {
		_, err = s.db.ExecContext(context.Background(),
			`UPDATE download_jobs SET paused=0, updated_at=?,
			state = CASE WHEN state='retry_wait' THEN 'queued' ELSE state END,
			consecutive_failures = CASE WHEN state='retry_wait' THEN 0 ELSE consecutive_failures END,
			next_retry_at = CASE WHEN state='retry_wait' THEN NULL ELSE next_retry_at END,
			error_code = CASE WHEN state='retry_wait' THEN NULL ELSE error_code END,
			error_message = CASE WHEN state='retry_wait' THEN NULL ELSE error_message END,
			error_report_id = CASE WHEN state='retry_wait' THEN NULL ELSE error_report_id END
			WHERE id=?`,
			now, jobID,
		)
	}
	if err != nil {
		return DownloadJob{}, fmt.Errorf("could not set the pause of download job %s: %w", jobID, err)
	}
	return s.getLocked(jobID)
}

// PauseRequested is the worker's cooperative pause check: true while the
// job is paused, and for a job that no longer exists (nothing to run).
func (s *Store) PauseRequested(jobID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var paused bool
	err := s.db.QueryRowContext(context.Background(),
		"SELECT paused FROM download_jobs WHERE id = ?", jobID,
	).Scan(&paused)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read the pause of download job %s: %w", jobID, err)
	}
	return paused, nil
}

// Retry revives a failed job.
func (s *Store) Retry(jobID string) (DownloadJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getLocked(jobID)
	if err != nil {
		return DownloadJob{}, err
	}
	if job.State != stateFailed && job.State != stateRetryWait {
		return DownloadJob{}, &JobConflictError{Message: "job is not retryable"}
	}
	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE download_jobs SET state='queued', consecutive_failures=0,
		next_retry_at=NULL, error_code=NULL, error_message=NULL,
		completed_at=NULL, error_report_id=NULL, worker_id=NULL, claim_token=NULL,
		lease_expires_at=NULL, heartbeat_at=NULL, updated_at=? WHERE id=?`,
		timestamp(), jobID,
	); err != nil {
		return DownloadJob{}, fmt.Errorf("could not retry the job: %w", err)
	}
	return s.getLocked(jobID)
}

// Dismiss deletes a terminal job and its cascading history.
func (s *Store) Dismiss(jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := s.getLocked(jobID)
	if err != nil {
		return err
	}
	if !isTerminal(job.State) {
		return &JobConflictError{Message: "only terminal download jobs can be dismissed"}
	}
	if _, err := s.db.ExecContext(context.Background(), "DELETE FROM download_jobs WHERE id = ?", jobID); err != nil {
		return fmt.Errorf("could not dismiss the job: %w", err)
	}
	return nil
}

// CancellationRequested is the worker's cooperative cancel check.
func (s *Store) CancellationRequested(jobID, token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var state string
	var claimToken sql.NullString
	err := s.db.QueryRowContext(context.Background(),
		"SELECT state, claim_token FROM download_jobs WHERE id = ?", jobID,
	).Scan(&state, &claimToken)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read the cancellation state: %w", err)
	}
	return !claimToken.Valid || claimToken.String != token || state == stateCancelRequested, nil
}

// RecordError persists one error row with its retry classification.
func (s *Store) RecordError(jobID, token string, fileID *string, chunkIndex *int64, errorType, message string, retryable bool, httpStatus, requestAttempt *int64, backoffSeconds *float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if errorType == "" {
		errorType = "DownloadError"
	}
	if _, err := s.db.ExecContext(context.Background(),
		`INSERT INTO download_errors (job_id, file_id, chunk_index, occurred_at,
		error_type, message, retryable, http_status, request_attempt, backoff_seconds)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		jobID, fileID, chunkIndex, timestamp(),
		truncate(errorType, 100), truncate(message, errorMessageLimit), boolToInt(retryable),
		httpStatus, requestAttempt, backoffSeconds,
	); err != nil {
		return fmt.Errorf("could not record the download error: %w", err)
	}
	return nil
}

// Errors returns one job's error history.
func (s *Store) Errors(jobID string) ([]DownloadError, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getLocked(jobID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT id, job_id, file_id, chunk_index, occurred_at, error_type, message,
		retryable, http_status, request_attempt, backoff_seconds
		FROM download_errors WHERE job_id = ? ORDER BY id`, jobID,
	)
	if err != nil {
		return nil, fmt.Errorf("could not list the download errors: %w", err)
	}
	// Nothing actionable remains: the rows are iterated to completion and
	// rows.Err() is checked; a close failure adds nothing an operator can act on.
	defer func() { _ = rows.Close() }()
	var errors []DownloadError
	for rows.Next() {
		var record DownloadError
		if err := rows.Scan(
			&record.ID, &record.JobID, &record.FileID, &record.ChunkIndex,
			&record.OccurredAt, &record.ErrorType, &record.Message, &record.Retryable,
			&record.HTTPStatus, &record.RequestAttempt, &record.BackoffSeconds,
		); err != nil {
			return nil, fmt.Errorf("could not read an error row: %w", err)
		}
		errors = append(errors, record)
	}
	return errors, rows.Err()
}

func isTerminal(state string) bool {
	return state == stateCompleted || state == stateFailed || state == stateCancelled
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// errorMessageLimit bounds an error message on a job row and in the error
// history: the operator message length, so a message the download path
// wrote whole (what failed, its cause) is stored whole.
const errorMessageLimit = 1000

func truncate(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	// The cut lands on a rune boundary: a byte-slice cut once split a
	// multi-byte character in half, persisting invalid UTF-8 into durable
	// rows — a stored message no reader could render.
	cut := maximum
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}
