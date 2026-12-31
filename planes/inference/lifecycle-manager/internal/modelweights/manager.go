// The download Manager: the worker loop that claims jobs from the durable
// queue, executes them through the transfer engine, heartbeats the lease,
// and handles the retry/cancel/failure policy.

package modelweights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
)

// ManagerConfig carries the download manager's configuration parameters.
type ManagerConfig struct {
	MaxConcurrentDownloads int
	LeaseSeconds           int
	PollInterval           time.Duration
	ChunkSize              int64
	RangeWorkers           int
	RequestRetries         int
	IntegrityRetries       int
	InitialBackoff         float64
	MaxBackoff             float64
	// NoProgressTimeout is how long a download may go without a byte of
	// progress across its automatic retries before it fails for good: a
	// retryable failure that settles this long after the job's last
	// progress (or after the claim that started the streak) ends the job
	// with noProgressCode instead of another retry.
	NoProgressTimeout time.Duration
}

// DefaultManagerConfig returns the default download-manager configuration.
func DefaultManagerConfig() ManagerConfig {
	return ManagerConfig{
		MaxConcurrentDownloads: 2,
		LeaseSeconds:           120,
		PollInterval:           500 * time.Millisecond,
		ChunkSize:              64 * 1024 * 1024,
		RangeWorkers:           4,
		RequestRetries:         8,
		IntegrityRetries:       2,
		InitialBackoff:         0.5,
		MaxBackoff:             60.0,
		NoProgressTimeout:      3600 * time.Second,
	}
}

// ManagerDependencies is the complete, immutable wiring of a download runtime.
// ExecuteJob is a finite operation: it must honor its context and join its
// child work before returning. NewManager never contacts external systems.
type ManagerDependencies struct {
	Store         managerStoreOps
	ExecuteJob    func(context.Context, Job, string, func() bool) error
	AuditRecorder *audit.Recorder
	Logger        *slog.Logger
	WorkerID      string
	Jitter        func() float64
}

// Manager owns workers, per-job request contexts, and lease heartbeats.
// Start/Close are serialized; Close joins the entire run before returning.
type Manager struct {
	config        ManagerConfig
	storeOps      managerStoreOps
	logger        *slog.Logger
	auditRecorder *audit.Recorder
	executeJob    func(context.Context, Job, string, func() bool) error
	jitter        func() float64

	workerID    string
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	running     bool
	stop        chan struct{}
	wg          sync.WaitGroup
	// Per-job cancel flags, set by Cancel and checked by the transfer.
	cancels map[string]*jobCancel
	// failures is each download's newest failure, with the evidence its
	// error report carries (FailureEvidence). Guarded by mu. Kept in memory
	// only: the observation writes the report moments after the failure
	// settles, and a report written after a restart carries the job row's
	// own facts (its error, its progress) without the evidence this process
	// saw. A completed or cancelled download leaves it.
	failures map[string]DownloadFailureEvidence
}

// jobCancel is one job's cooperative cancel state: the control plane's
// per-job cancellation request, which no channel carries, and the
// interrupt that ends the job's execution. Manager shutdown is NOT a
// field here: the closed stop channel is that fact, and shouldCancel and
// shouldShutdown read it directly — a per-job copy of it would be a
// second owner of one fact that a later path could set without the other.
type jobCancel struct {
	cancelled bool
	interrupt context.CancelCauseFunc
}

// SnapshotData is what the snapshot phase produces.
type SnapshotData struct {
	Repository     string
	Files          []SnapshotFile
	TotalBytes     int64
	SnapshotSHA256 string
}

// SnapshotFile is one file in the snapshot.
type SnapshotFile struct {
	ObjectPath   string
	RelativePath string
	Size         int64
	SourceID     string
	SHA256       *string
}

// managerStoreOps is the extended store interface the Manager needs (the
// claim/heartbeat/schedule-retry operations beyond what PullJob uses).
type managerStoreOps interface {
	// Get reads one job as it is stored now; settlement reads the job's
	// last progress from it, which moved while the job ran.
	Get(ctx context.Context, jobID string) (Job, error)
	// Claim returns the next claimable job and its fencing token.
	Claim(workerID string, leaseSeconds int) (Job, string, error)
	// Heartbeat renews the lease; false means the lease was lost.
	Heartbeat(jobID, token string, leaseSeconds int) (bool, error)
	// ScheduleRetry moves the job to retry_wait with the backoff.
	ScheduleRetry(jobID, token string, delaySeconds float64, errorCode, errorMessage string) error
	// Release returns the job to queued.
	Release(jobID, token string) error
	// Finish moves the job to a terminal state.
	Finish(jobID, token string, state string, errorCode, errorMessage *string) error
	// CancellationRequested is the worker's cooperative cancel check.
	CancellationRequested(jobID, token string) (bool, error)
	// RecordJobError persists a job-level error row.
	RecordJobError(jobID, token string, errorType, message string, retryable bool) error
}

// pauseReader is the optional pause read of a store: true while an
// operator paused the job (downloadqueue.Store.PauseRequested). A store
// without it has no pause, and its jobs are never paused.
type pauseReader interface {
	PauseRequested(jobID string) (bool, error)
}

// pauseRequested reads whether an operator paused the job.
func (m *Manager) pauseRequested(jobID string) (bool, error) {
	reader, ok := m.storeOps.(pauseReader)
	if !ok {
		return false, nil
	}
	return reader.PauseRequested(jobID)
}

// NewManager validates all runtime dependencies before work can start.
func NewManager(config ManagerConfig, deps ManagerDependencies) (*Manager, error) {
	if deps.Store == nil || deps.ExecuteJob == nil || deps.Jitter == nil || strings.TrimSpace(deps.WorkerID) == "" {
		return nil, fmt.Errorf("download manager requires a store, job executor, jitter source, and worker identity")
	}
	if config.MaxConcurrentDownloads <= 0 || config.LeaseSeconds <= 0 || config.PollInterval <= 0 || config.NoProgressTimeout <= 0 ||
		config.InitialBackoff < 0 || config.MaxBackoff < config.InitialBackoff || math.IsNaN(config.InitialBackoff) ||
		math.IsNaN(config.MaxBackoff) || math.IsInf(config.InitialBackoff, 0) || math.IsInf(config.MaxBackoff, 0) {
		return nil, fmt.Errorf("invalid download manager configuration: workers %d, lease %d, poll %s, backoff %g/%g, no-progress timeout %s", config.MaxConcurrentDownloads, config.LeaseSeconds, config.PollInterval, config.InitialBackoff, config.MaxBackoff, config.NoProgressTimeout)
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	return &Manager{
		config:        config,
		storeOps:      deps.Store,
		executeJob:    deps.ExecuteJob,
		auditRecorder: deps.AuditRecorder,
		logger:        deps.Logger,
		workerID:      deps.WorkerID,
		jitter:        deps.Jitter,
		stop:          make(chan struct{}),
		cancels:       map[string]*jobCancel{},
		failures:      map[string]DownloadFailureEvidence{},
	}, nil
}

// Start launches the worker goroutines.
func (m *Manager) Start() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return
	}
	m.running = true
	m.stop = make(chan struct{})
	for range m.config.MaxConcurrentDownloads {
		m.wg.Add(1)
		go m.worker()
	}
}

// Close stops the workers and waits for them.
func (m *Manager) Close() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}
	m.running = false
	// The closed stop channel is the shutdown fact every job reads; the
	// interrupts end the jobs' executions promptly.
	close(m.stop)
	var interrupts []context.CancelCauseFunc
	for _, cancel := range m.cancels {
		if cancel.interrupt != nil {
			interrupts = append(interrupts, cancel.interrupt)
		}
	}
	m.mu.Unlock()
	for _, interrupt := range interrupts {
		interrupt(context.Canceled)
	}
	m.wg.Wait()
}

// Cancel requests cancellation of one job.
func (m *Manager) Cancel(jobID string) {
	m.mu.Lock()
	var interrupt context.CancelCauseFunc
	if cancel, ok := m.cancels[jobID]; ok {
		cancel.cancelled = true
		interrupt = cancel.interrupt
	}
	m.mu.Unlock()
	if interrupt != nil {
		interrupt(context.Canceled)
	}
}

// worker is one download worker: the claim-and-execute loop.
func (m *Manager) worker() {
	defer m.wg.Done()
	workerID := m.workerID
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		job, token, err := m.storeOps.Claim(workerID, m.config.LeaseSeconds)
		if err != nil {
			m.logger.Error("could not claim a download job", "error", err.Error())
			select {
			case <-m.stop:
				return
			case <-time.After(m.config.PollInterval):
			}
			continue
		}
		if job.ID == "" {
			// Nothing claimable: wait for the poll interval.
			select {
			case <-m.stop:
				return
			case <-time.After(m.config.PollInterval):
			}
			continue
		}
		m.recordClaimed(job)
		if err := m.execute(job, token); err != nil {
			m.logger.Error("could not settle the download job", "job_id", job.ID, "error", RedactErrorDetail(err.Error(), 2000))
		}
	}
}

// recordClaimed records one download job a worker claimed — the Manager's
// own decision, attributed to the claiming code. The claim already happened
// in the queue's own database; a record that cannot be written is logged
// with its complete reason, never swallowed, and the download proceeds: the
// ledger row is the record, not the gate.
func (m *Manager) recordClaimed(job Job) {
	m.mu.Lock()
	recorder := m.auditRecorder
	m.mu.Unlock()
	if recorder == nil {
		return
	}
	if err := recorder.RecordDownloadClaimed(context.Background(), job.ID, job.Source.Repository, job.Destination); err != nil {
		m.logger.Error("could not record the claimed download job in the audit log",
			"job_id", job.ID, "error", err.Error())
	}
}

// recordCancelledByClassification records one download job the
// shutdown-vs-cancel classification finished cancelled — the control
// plane's cancellation request, recognized by the Manager. Same rule as
// recordClaimed: the queue transition already happened; a failed record is
// logged in full, never swallowed.
func (m *Manager) recordCancelledByClassification(job Job) {
	m.mu.Lock()
	recorder := m.auditRecorder
	m.mu.Unlock()
	if recorder == nil {
		return
	}
	if err := recorder.RecordDownloadCancelled(context.Background(),
		audit.InternalTrigger(audit.InternalDownloadCancelDecision), job.ID, job.Source.Repository); err != nil {
		m.logger.Error("could not record the cancelled download job in the audit log",
			"job_id", job.ID, "error", err.Error())
	}
}

// recordTerminalFailure records one download job's terminal failure with
// its reason. Same rule as recordClaimed: logged in full, never swallowed.
func (m *Manager) recordTerminalFailure(job Job, errorCode, errorMessage string) {
	m.mu.Lock()
	recorder := m.auditRecorder
	m.mu.Unlock()
	if recorder == nil {
		return
	}
	if err := recorder.RecordDownloadFailed(context.Background(), job.ID, job.Source.Repository, errorCode, errorMessage); err != nil {
		m.logger.Error("could not record the failed download job in the audit log",
			"job_id", job.ID, "error", err.Error())
	}
}

// shouldCancel builds the cancellation check for one job.
func (m *Manager) shouldCancel(jobID string) func() bool {
	return func() bool {
		select {
		case <-m.stop:
			return true
		default:
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if cancel, ok := m.cancels[jobID]; ok {
			return cancel.cancelled
		}
		return false
	}
}

// shuttingDown is the shutdown-only check a job settles on. A shutdown and
// a cancellation request from the control plane are kept apart, exactly as
// the opai-models DownloadManager's _execute keeps its shutdown and cancel
// events apart (manager.py): a shutdown releases the job so the next start
// re-claims it, while a cancellation request finishes the job cancelled.
// Deciding on the merged shouldCancel here is what left a cancelled job
// un-settled until its lease expired. The closed stop channel is the one
// owner of the shutdown fact.
func (m *Manager) shuttingDown() bool {
	select {
	case <-m.stop:
		return true
	default:
		return false
	}
}

// execute runs one claimed job to its terminal state: the snapshot phase,
// the transfer, the heartbeat, and the retry/cancel/failure policy.
func (m *Manager) execute(job Job, token string) error {
	ctx, cancelExecution := context.WithCancelCause(context.Background())
	jobCancel := &jobCancel{interrupt: cancelExecution}
	m.mu.Lock()
	m.cancels[job.ID] = jobCancel
	// Close may have arrived after the claim and before this registration;
	// the stop channel, read under the same mutex Close closes it under,
	// already answers shouldShutdown, so only the execution is interrupted.
	select {
	case <-m.stop:
		cancelExecution(context.Canceled)
	default:
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.cancels, job.ID)
		m.mu.Unlock()
	}()

	shouldCancel := m.shouldCancel(job.ID)
	if ctx.Err() == nil {
		requested, err := m.storeOps.CancellationRequested(job.ID, token)
		if err != nil {
			cancelExecution(fmt.Errorf("checking cancellation before download %s starts: %w", job.ID, err))
		} else if requested {
			m.Cancel(job.ID)
		} else if paused, err := m.pauseRequested(job.ID); err != nil {
			cancelExecution(fmt.Errorf("checking the pause before download %s starts: %w", job.ID, err))
		} else if paused {
			m.Cancel(job.ID)
		}
	}

	// The heartbeat goroutine: renew the lease, check for cancellation.
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		interval := time.Duration(max(1, min(5, m.config.LeaseSeconds/3))) * time.Second
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-time.After(interval):
			}
			requested, err := m.storeOps.CancellationRequested(job.ID, token)
			if err != nil {
				cancelExecution(fmt.Errorf("checking cancellation for download %s failed: %w", job.ID, err))
				return
			}
			if requested {
				m.Cancel(job.ID)
				return
			}
			paused, err := m.pauseRequested(job.ID)
			if err != nil {
				cancelExecution(fmt.Errorf("checking the pause of download %s failed: %w", job.ID, err))
				return
			}
			if paused {
				m.Cancel(job.ID)
				return
			}
			renewed, err := m.storeOps.Heartbeat(job.ID, token, m.config.LeaseSeconds)
			if err != nil {
				cancelExecution(fmt.Errorf("renewing the lease for download %s failed: %w", job.ID, err))
				return
			}
			if !renewed {
				cancelExecution(fmt.Errorf("download %s no longer holds its lease", job.ID))
				return
			}
		}
	}()
	defer func() {
		stopHeartbeat()
		cancelExecution(context.Canceled)
		<-heartbeatDone
	}()

	var executionErr error
	if ctx.Err() == nil {
		executionErr = m.executeJob(ctx, job, token, shouldCancel)
	}
	// Join the heartbeat before choosing an outcome. Its final in-flight
	// store call may report a failure after ExecuteJob returns; that cause
	// must not be replaced by the cleanup cancellation of a successful job.
	stopHeartbeat()
	<-heartbeatDone
	if cause := context.Cause(ctx); cause != nil {
		executionErr = errors.Join(executionErr, cause)
	}
	return m.settleJob(job, token, executionErr, m.shuttingDown())
}

// settleJob observes persistence once, applies the pure policy, and executes
// the selected storage action. It returns persistence failures to its owner;
// a failed error-history write must not suppress the terminal-state attempt.
func (m *Manager) settleJob(job Job, token string, executionErr error, shutdown bool) error {
	cancelled, err := m.storeOps.CancellationRequested(job.ID, token)
	if err != nil {
		return fmt.Errorf("reading cancellation for download %s: %w", job.ID, errors.Join(executionErr, err))
	}
	// A pause the download stopped for settles as a shutdown does: back to
	// queued with its files and chunks, no failure recorded. A download
	// that completed before the pause reached it stays completed.
	paused, err := m.pauseRequested(job.ID)
	if err != nil {
		return fmt.Errorf("reading the pause of download %s: %w", job.ID, errors.Join(executionErr, err))
	}
	shutdown = shutdown || (paused && executionErr != nil)
	sample := 0.0
	if !cancelled && !shutdown && executionErr != nil && isRetryable(executionErr) {
		sample = m.jitter()
		if sample < 0 || sample >= 1 || math.IsNaN(sample) {
			return fmt.Errorf("download jitter source returned %g, want a value in [0, 1)", sample)
		}
	}
	outcome := decideJobOutcome(shutdown, cancelled, executionErr, job.ConsecutiveFailures, m.config.InitialBackoff, m.config.MaxBackoff, sample)
	if outcome.state == JobStateRetryWait {
		stalledFor, stalled, err := m.stalledFor(job.ID)
		if err != nil {
			return fmt.Errorf("reading the progress of download %s: %w", job.ID, errors.Join(executionErr, err))
		}
		if stalled {
			return m.failStalledJob(job, token, executionErr, stalledFor)
		}
	}
	switch outcome.state {
	case JobStateQueued:
		if err := m.storeOps.Release(job.ID, token); err != nil {
			if err := m.finishRacingCancellation(job, token, err); err != nil {
				return fmt.Errorf("releasing download %s after shutdown: %w", job.ID, errors.Join(executionErr, err))
			}
		}
		return nil
	case jobStateCancelled:
		m.forgetFailure(job.ID)
		code, message := "cancelled", "Download cancelled"
		if err := m.storeOps.Finish(job.ID, token, jobStateCancelled, &code, &message); err != nil {
			return fmt.Errorf("finishing cancellation of download %s: %w", job.ID, errors.Join(executionErr, err))
		}
		m.recordCancelledByClassification(job)
		return nil
	case jobStateCompleted:
		m.forgetFailure(job.ID)
		if err := m.storeOps.Finish(job.ID, token, jobStateCompleted, nil, nil); err != nil {
			if err := m.finishRacingCancellation(job, token, err); err != nil {
				return fmt.Errorf("finishing completed download %s: %w", job.ID, err)
			}
		}
		return nil
	}

	// The job's error is what every surface shows the operator: the
	// reason vocabulary's code and a sentence in operator words. The
	// failure's Go type is engineering detail: it rides the log line and
	// the job's error history, never the operator's message.
	code := reasonDownloadFailed
	retryable := outcome.state == JobStateRetryWait
	m.rememberFailure(job, executionErr)
	message := downloadFailedMessage(job, executionErr)
	if retryable {
		message = downloadRetryingMessage(job, executionErr)
	}
	var failures []error
	if err := m.storeOps.RecordJobError(job.ID, token, fmt.Sprintf("%T", executionErr), message, retryable); err != nil {
		failures = append(failures, fmt.Errorf("recording download %s error history: %w", job.ID, err))
	}
	if retryable {
		if err := m.storeOps.ScheduleRetry(job.ID, token, outcome.retryDelay, code, message); err != nil {
			if err := m.finishRacingCancellation(job, token, err); err != nil {
				failures = append(failures, fmt.Errorf("scheduling download %s retry: %w", job.ID, err))
			}
		}
	} else {
		if err := m.storeOps.Finish(job.ID, token, jobStateFailed, &code, &message); err != nil {
			if err := m.finishRacingCancellation(job, token, err); err != nil {
				failures = append(failures, fmt.Errorf("finishing failed download %s: %w", job.ID, err))
			}
		} else {
			m.recordTerminalFailure(job, code, message)
		}
		m.logger.Error("download failed", "job_id", job.ID, "error_code", code,
			"error_type", fmt.Sprintf("%T", executionErr), "error", message)
	}
	if len(failures) > 0 {
		return errors.Join(append([]error{executionErr}, failures...)...)
	}
	return nil
}

// noProgressCode is the terminal failure of a download that made no
// progress for the configured no-progress timeout across its automatic
// retries. Contract vocabulary: the control plane and the Rust lifecycle
// manager use the same code.
const noProgressCode = "model-weight-download-no-progress"

// stalledFor reads the job's progress clock as it is stored now (the claim
// that started the streak, or the last byte of progress since) and reports
// whether it is older than the no-progress timeout.
func (m *Manager) stalledFor(jobID string) (time.Duration, bool, error) {
	current, err := m.storeOps.Get(context.Background(), jobID)
	if err != nil {
		return 0, false, err
	}
	lastProgressAt := parseQueueTimestamp(&current.LastProgressAt)
	if lastProgressAt == nil {
		return 0, false, fmt.Errorf("the download's last progress time %q is not a time this node writes", current.LastProgressAt)
	}
	stalledFor := time.Since(*lastProgressAt)
	return stalledFor, stalledFor >= m.config.NoProgressTimeout, nil
}

// failStalledJob ends a download that made no progress for the no-progress
// timeout: terminal, with an expected, operator-worded reason. The
// model-weights observation turns the failed job into its one error report,
// and the replica waiting on the weights becomes DEPENDENCIES_BLOCKED.
func (m *Manager) failStalledJob(job Job, token string, executionErr error, stalledFor time.Duration) error {
	m.rememberFailure(job, executionErr)
	message := noProgressMessage(job, m.config.NoProgressTimeout, executionErr)
	code := noProgressCode
	var failures []error
	if err := m.storeOps.RecordJobError(job.ID, token, code, message, false); err != nil {
		failures = append(failures, fmt.Errorf("recording download %s error history: %w", job.ID, err))
	}
	if err := m.storeOps.Finish(job.ID, token, jobStateFailed, &code, &message); err != nil {
		if err := m.finishRacingCancellation(job, token, err); err != nil {
			failures = append(failures, fmt.Errorf("finishing stalled download %s: %w", job.ID, err))
		}
	} else {
		m.recordTerminalFailure(job, code, message)
	}
	m.logger.Error("download made no progress and was stopped", "job_id", job.ID, "error_code", code,
		"stalled_for", stalledFor.String(), "error", message)
	if len(failures) > 0 {
		return errors.Join(append([]error{executionErr}, failures...)...)
	}
	return nil
}

// noProgressMessage is the operator's message for a stalled download: what
// stopped, from where, for how long, and the last failure as its cause.
func noProgressMessage(job Job, timeout time.Duration, lastErr error) string {
	return fmt.Sprintf(
		"Download of %s from %s made no progress for %s; the inference node stopped retrying it.\nCause: %s",
		job.Source.Repository, sourceWords(job), durationWords(timeout), causeText(lastErr, downloadFailureDetailMaximum))
}

// sourceWords names where a download pulls from, in operator words.
func sourceWords(job Job) string {
	if job.Source.IsHuggingFace() {
		return "the Hugging Face repository " + job.Source.Repository
	}
	return "the model storage"
}

// downloadFailureDetailMaximum bounds the failure's own text inside a
// download failure message, so the whole message stays within the
// operator message length (1000 characters). The complete text, its
// evidence and the newest cause of a streak are in the error report.
const downloadFailureDetailMaximum = 800

// downloadRetryingMessage is the operator's message for a download that
// failed and retries on its own: what failed, that it retries, and why.
func downloadRetryingMessage(job Job, err error) string {
	return fmt.Sprintf(
		"Download of %s from %s failed; the inference node retries it on its own.\nCause: %s",
		job.Source.Repository, sourceWords(job), causeText(err, downloadFailureDetailMaximum))
}

// downloadFailedMessage is the operator's message for a download that
// failed in a way retrying cannot change: what failed, and why. A failure
// that is its own operator message (ownOperatorMessage) is the message.
func downloadFailedMessage(job Job, err error) string {
	if message, own := ownOperatorMessage(err); own {
		return message
	}
	return fmt.Sprintf(
		"Download of %s from %s failed.\nCause: %s",
		job.Source.Repository, sourceWords(job), causeText(err, downloadFailureDetailMaximum))
}

// operatorMessageMaximum is the length of an operator message.
const operatorMessageMaximum = 1000

// ownOperatorMessage is the message of a failure that carries a complete
// operator message of its own, in the message layout (what failed, Cause:,
// the numbered Fix: steps): a source's refusal the operator resolves, such
// as a Hugging Face repository that needs an access token. Set under this
// package's "Download of ... failed" sentence it would be a second message
// inside the first one's Cause, with its steps cropped first. The failure
// says so with an OperatorMessage method, anywhere in its chain. The text
// is redacted and bounded like every other.
func ownOperatorMessage(err error) (string, bool) {
	var carrier interface{ OperatorMessage() string }
	if !errors.As(err, &carrier) {
		return "", false
	}
	return boundedText(carrier.OperatorMessage(), operatorMessageMaximum), true
}

// causeText is a failure's text for a message or the evidence: redacted
// (URLs, bearer tokens, license keys, Hugging Face access tokens removed)
// and, past maximum, cropped and marked with "...".
func causeText(err error, maximum int) string {
	return boundedText(err.Error(), maximum)
}

// boundedText is a text redacted and, past maximum, cropped and marked
// with "...".
func boundedText(text string, maximum int) string {
	full := RedactErrorDetail(text, math.MaxInt32)
	if len(full) <= maximum {
		return full
	}
	return RedactErrorDetail(full, maximum-3) + "..."
}

// rememberFailure keeps a download's newest failure with its evidence for
// the observation that writes its error report. A failure of a job with no
// failure before it (consecutive failures zero) starts a streak, whose
// first cause the later failures are compared with.
func (m *Manager) rememberFailure(job Job, executionErr error) {
	if executionErr == nil {
		return
	}
	key := causeKey(executionErr)
	m.mu.Lock()
	defer m.mu.Unlock()
	firstCauseKey := key
	if previous, ok := m.failures[job.ID]; ok && job.ConsecutiveFailures > 0 && previous.FirstCauseKey != "" {
		firstCauseKey = previous.FirstCauseKey
	}
	m.failures[job.ID] = DownloadFailureEvidence{
		Evidence:       failureEvidenceOf(executionErr),
		LatestCause:    causeText(executionErr, evidenceValueLimit),
		LatestCauseKey: key,
		FirstCauseKey:  firstCauseKey,
	}
}

// forgetFailure drops a download's failure once it completed or was
// cancelled.
func (m *Manager) forgetFailure(jobID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failures, jobID)
}

// FailureEvidence is a download's newest failure as this process saw it;
// ok is false when this process saw none (none happened, or it happened
// before this process started).
func (m *Manager) FailureEvidence(jobID string) (DownloadFailureEvidence, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	failure, ok := m.failures[jobID]
	if !ok {
		return DownloadFailureEvidence{}, false
	}
	failure.Evidence = maps.Clone(failure.Evidence)
	return failure, true
}

// durationWords is a duration in operator words: "1 hour", "3 hours",
// "45 minutes".
func durationWords(duration time.Duration) string {
	if duration >= time.Hour && duration%time.Hour == 0 {
		hours := int64(duration / time.Hour)
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	minutes := int64(duration.Round(time.Minute) / time.Minute)
	if minutes == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", minutes)
}

// A cancellation can commit after the decision's read but before its write.
// The store's atomic state/claim guard refuses that obsolete decision. Resolve
// this one expected conflict as cancellation, still with the same fenced token;
// a new owner's claim can never be changed by this worker.
func (m *Manager) finishRacingCancellation(job Job, token string, refusal error) error {
	if !errors.Is(refusal, errClaimChanged) {
		return refusal
	}
	requested, err := m.storeOps.CancellationRequested(job.ID, token)
	if err != nil {
		return errors.Join(refusal, fmt.Errorf("reading competing cancellation: %w", err))
	}
	if !requested {
		return refusal
	}
	code, message := "cancelled", "Download cancelled"
	if err := m.storeOps.Finish(job.ID, token, jobStateCancelled, &code, &message); err != nil {
		return errors.Join(refusal, fmt.Errorf("finishing competing cancellation: %w", err))
	}
	m.recordCancelledByClassification(job)
	return nil
}
