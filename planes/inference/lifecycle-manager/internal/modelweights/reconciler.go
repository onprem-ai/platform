// The model-weight reconciler's desired-state slice: validation, per-spec
// failure reporting with the contract reason codes and frozen operator
// messages, directory tracking, and removals — the pieces that run without
// the transfer engine. The engine-dependent enqueue path is a seam the
// engine fills once the consultation answers land.

package modelweights

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// Module constants. The queue database's file name is part of the node's
// on-disk layout; the cancel settle timeout and poll interval size the
// removal's settle wait.
const (
	storageID         = "model-weights"
	QueueDatabaseName = ".downloads.sqlite"

	cancelSettleTimeoutSeconds = 15.0
	cancelPollIntervalSeconds  = 0.2
)

// The messages, in operator language. The reason codes are contract
// vocabulary, frozen and pinned by tests; the human text is written for an
// operator who has never seen the source code — what the node was doing,
// why it stopped, and what to do next — and never names this node's
// internals (download queue, signing policy). Every message's EXPECTED or
// UNEXPECTED classification and wording is recorded in
// planes/inference/lifecycle-manager/OPERATOR_MESSAGES_AUDIT.md.
const (
	// downloadQueueNotOpenedMessage is the UNEXPECTED branch — "a
	// reconciliation defect, not an operator error". No operator action
	// fixes it, so the text tells the operator what a defect means for
	// them — the error report the recorder seam writes, and support —
	// while the complete technical state (configuration complete, the
	// node's download machinery not started) stays in the message.
	downloadQueueNotOpenedMessage = "Model downloads could not be started on this node: " +
		"its model download machinery did not start, although the control plane's " +
		"model storage configuration is already complete. This is a defect in the " +
		"node's software, not an operator error: no setting fixes it. An error " +
		"report has been generated; contact support with the error report id if it " +
		"repeats. The node retries automatically when the control plane sends a " +
		"new configuration"
	// noModelStoragePolicyYetMessage is the EXPECTED wait: no desired state
	// has arrived yet, and the configuration that carries the model storage
	// settings is exactly what starts downloads (the downloader opens on
	// the first revision that carries a complete policy). It resolves
	// itself; the message says so.
	noModelStoragePolicyYetMessage = "Model downloads have not started yet: this node is " +
		"waiting for the control plane to send its configuration, which brings the " +
		"model storage settings that downloads need. Downloads start automatically " +
		"once it arrives; no action is needed. If nothing starts, check that the " +
		"node is connected to the control plane"
	// signingPolicyIncompleteMessage is the EXPECTED operator action: the
	// model catalog's verification settings on the control plane are
	// incomplete, and completing them there is what starts downloads. It
	// names the page and the field the fix lives in.
	signingPolicyIncompleteMessage = "Model downloads are on hold: signature verification " +
		"is turned on for the model catalog these weights come from, but no signer " +
		"identity is set for it. Set the signer identity under Configuration → Catalogs " +
		"→ Signing policy, or turn verification off there for development only. " +
		"Downloads start automatically once it is set"
)

// SpecOutcome is one desired spec's reconciliation result.
type SpecOutcome struct {
	ResourceID string
	Provider   string
	Error      *ResourceError
}

// ResourceError is the complete, sanitized reason for one resource.
type ResourceError struct {
	Code      string
	Message   string
	Retryable bool
	Context   map[string]string
}

// DownloadQueue is the queue boundary the reconciler consumes. Production
// queues (Queue) also implement Start() and Close(); the
// reconciler starts a factory-opened queue and closes it on reopen and
// shutdown through those.
type DownloadQueue interface {
	// Enqueue adds or revives the download of one model weight; source
	// names where it is pulled from (OnPrem AI model storage by the model
	// weight id, or a Hugging Face snapshot).
	Enqueue(ctx context.Context, source JobSource, destination string) (Job, error)
	List(ctx context.Context, limit int) ([]Job, error)
	// ListByDestination returns one destination's jobs newest first,
	// unbounded by any global listing window: the latest job per
	// destination is what the additions decision table consumes.
	ListByDestination(ctx context.Context, destination string) ([]Job, error)
	Get(ctx context.Context, jobID string) (Job, error)
	Cancel(ctx context.Context, jobID string) (Job, error)
	Retry(ctx context.Context, jobID string) (Job, error)
	Dismiss(ctx context.Context, jobID string) error
	// SetPaused pauses or resumes one job (downloadqueue.Store.SetPaused);
	// a terminal job is answered unchanged.
	SetPaused(ctx context.Context, jobID string, paused bool) (Job, error)
	// AttachErrorReport names the error report written for the job's
	// failure on the job's row; false when the failure ended before the
	// attach arrived (downloadqueue.Store.AttachErrorReport).
	AttachErrorReport(ctx context.Context, jobID, errorReportID string) (bool, error)
}

// queueLifecycle is the optional Start/Close a DownloadQueue may carry; the
// production Queue implements it.
type queueLifecycle interface {
	Start()
	Close()
}

// queuePause is the optional pause of a queue's download workers, kept open.
type queuePause interface {
	PauseDownloads()
	ResumeDownloads()
}

// PauseDownloads stops every running download at once and starts none until
// ResumeDownloads, for the node's maintenance. A running download goes back
// to queued with its partial files, and continues where it stopped once
// resumed. The desired model weights are not changed.
func (r *Reconciler) PauseDownloads() {
	r.mu.Lock()
	r.downloadsPaused = true
	pause, _ := r.queue.(queuePause)
	r.mu.Unlock()
	if pause != nil {
		pause.PauseDownloads()
	}
}

// ResumeDownloads ends PauseDownloads.
func (r *Reconciler) ResumeDownloads() {
	r.mu.Lock()
	r.downloadsPaused = false
	pause, _ := r.queue.(queuePause)
	r.mu.Unlock()
	if pause != nil {
		pause.ResumeDownloads()
	}
}

// Job is the queue-boundary job the reconciler and the transfer engine
// consume. Its progress columns are what the Observation layer maps onto
// the transfer's bytes, percent, speed, and timestamps.
type Job struct {
	ID string
	// Source is what the job pulls: the provider, its repository and
	// revision, and the file selection.
	Source         JobSource
	Destination    string
	State          string
	CompletedBytes int64
	TotalBytes     *int64
	CompletedFiles int64
	TotalFiles     *int64
	BytesPerSecond *int64
	// CompletedAt is when the job reached its terminal state; nil while it
	// has not.
	CompletedAt *string
	// LastProgressAt is the queue row's NOT NULL progress timestamp, set by
	// the same UPDATE that moves completed_bytes (downloadqueue/store.go's
	// RecordProgress and UpdateFile).
	LastProgressAt string
	// ConsecutiveFailures counts the job's failed attempts since its last
	// success or reset; it is the job-level retry backoff's growth input.
	// NextRetryAt is that backoff's deadline, set while the job waits in
	// retry_wait and cleared on every other transition.
	ConsecutiveFailures int64
	NextRetryAt         *string
	SnapshotSHA256      *string
	// ErrorReportID names the error report of the job's current failure:
	// its terminal one, or the one report of its current streak of
	// automatic retries; nil while the job has no reported failure.
	ErrorReportID *string
	ErrorCode     *string
	ErrorMessage  *string
	StartedAt     *string
	// Paused: an operator paused the download (CachedFileSetSpec.paused).
	// No worker runs it; it keeps its files and completed chunks.
	Paused bool
}

// File is one persisted snapshot file the transfer engine consumes.
type File struct {
	ID             string
	ObjectPath     string
	RelativePath   string
	State          string
	ExpectedSize   int64
	SourceID       string
	ExpectedSHA256 *string
}

// relativeDestination returns the job's destination relative to the
// model-weights root.
func (j Job) relativeDestination(modelWeightsRoot string) string {
	if strings.HasPrefix(j.Destination, modelWeightsRoot) {
		relative := strings.TrimPrefix(j.Destination, modelWeightsRoot)
		return strings.TrimPrefix(relative, string(filepath.Separator))
	}
	return j.Destination
}

// stateStore is the inference-node database the reconciler reads and writes.
// The two mutators carry an optional prepared audit row: when one rides, the
// state change and its ledger row commit in ONE transaction — a directory
// addition or removal without its audit record rolls back together
// (docs/architecture/audit-log.md, "Same transaction as the change").
type stateStore interface {
	ListModelWeightDirectories(ctx context.Context) ([]state.ModelWeightDirectoryRecord, error)
	UpsertModelWeightDirectory(ctx context.Context, provider, modelWeightsCacheKey, contentKind string, jobID *string, desiredStateRevision uint64, auditRecord *audit.PreparedRecord) error
	DeleteModelWeightDirectory(ctx context.Context, provider, modelWeightsCacheKey string, auditRecord *audit.PreparedRecord) error
}

// Reconciler turns DesiredState.model_weights into tracked directories —
// the desired-state slice of the model-weight reconciliation.
type Reconciler struct {
	// location is the cached file set directory, shared with every other
	// component that builds a path under it (see Location).
	location *Location
	store    stateStore
	queue    DownloadQueue
	logger   *slog.Logger
	// rootPreparer and serviceAccount are the machine's directory
	// preparation for a change of the cached file set directory
	// (SetRootPreparer); nil leaves the change to the service account.
	rootPreparer   RootPreparer
	serviceAccount string
	// The error-report recorder seam, mirroring the replica reconciler's
	// SetErrorReportRecorder: it receives a terminal download failure (or
	// the downloader-did-not-start defect) once per resource, and returns
	// the error report id ("" when no recorder is wired — the CLI and
	// tests build a reconciler without one). THE COMPOSITION ROOT'S ONE
	// WIRING POINT for this seam is named in
	// OPERATOR_MESSAGES_AUDIT.md and in SetErrorReportRecorder's comment.
	recordErrorReport func(code, message string, retryable bool, context map[string]string) string
	// The audit recorder seam (docs/architecture/audit-log.md, "The inference node's audit log"): a tracked-
	// directory addition or removal carries its ledger row in the same
	// transaction (SetAuditRecorder), and the download job transitions
	// this reconciler drives — enqueued, cancelled, dismissed — are
	// recorded at the moment the queue transitions. Nil in tests and the
	// CLI; the composition root's one wiring point is SetAuditRecorder's
	// comment.
	auditRecorder *audit.Recorder

	// huggingFaceAccessToken is the Hugging Face access token of the newest
	// desired state this reconciler was given, nil or empty for none
	// (HuggingFaceAccessToken). It is a secret: this reconciler keeps it in
	// memory and never logs it, stores it in a download's row, or reports
	// it. (The node's state database holds it inside the accepted desired
	// state, as it holds a pinned env file's bytes.) Atomic, so a download's
	// request reads it without waiting for a reconcile pass.
	huggingFaceAccessToken atomic.Pointer[string]

	mu               sync.Mutex
	desiredRevision  uint64
	storagePolicy    *StoragePolicy
	queueUnavailable string
	// downloadsPaused: the node's maintenance paused the downloads; a queue
	// opened meanwhile opens paused. Guarded by mu.
	downloadsPaused bool
	specOutcomes    []SpecOutcome
	// queueFactory opens the download queue for one complete storage
	// policy: nil until the composition installs it, and nil in tests
	// that attach a queue directly through SetQueue instead.
	queueFactory queueFactory
	// Download job id -> the failure (downloadFailureTerminal or
	// downloadFailureStreak) this node already wrote a report for. The
	// job's row naming the report is the record; this memory only keeps a
	// report whose id the row could not take (the failure ended first, or
	// the write was refused) from being written again on every poll. A job
	// whose failure changes or ends leaves the memory.
	reportedDownloadFailures map[string]string
	// reportedStreakCauses is the cause the newest report of each
	// download's current streak names (streakCauseChange). Memory only: a
	// process that did not see the report takes the row's report as naming
	// the cause it sees first.
	reportedStreakCauses map[string]streakCauseReport
	// reportedUnknownStateJobs tracks which jobs in an unclassifiable
	// state already have their defect error report, so the observation
	// reports each such job once, not once per poll.
	reportedUnknownStateJobs map[string]bool
	// Model weight ids that already reported the
	// downloader-did-not-start defect. The defect stands until the
	// downloader starts, so coalescing by resource id keeps one report per
	// model weight instead of one per reconcile; SetQueue clears the set
	// because a started downloader ends the episode.
	reportedDownloaderDefects map[string]bool
	// downloaderDefectReportIDs names the error report each model
	// weight's downloader-did-not-start defect produced, so the
	// operator-facing message can name the id it tells the operator to
	// quote; the episode boundaries are reportedDownloaderDefects' own.
	downloaderDefectReportIDs map[string]string

	// Observation-layer state.
	observedJobStates map[string]string
	diskScanResult    *diskScan
	diskScanAt        time.Time

	// The removal's settle wait: the module constants by default; tests
	// shorten them so an unsettled job is reached in milliseconds.
	cancelSettleTimeout time.Duration
	cancelPollInterval  time.Duration

	// now is the clock the snapshot check reads; tests move it.
	now func() time.Time

	// The background cleanup the observation starts: at most one at a
	// time, at most once per cleanupInterval. A running cleanup holds
	// cleanupRunning until it ends, so Close joins it by taking the lock;
	// cleanupClosed (under the lock) starts no new one after Close.
	cleanupRunning sync.Mutex
	cleanupAt      time.Time
	cleanupClosed  bool
}

// NewReconciler creates the reconciler. The queue starts nil: the policy
// opens it, and until then every desired weight reports why.
//
// The Location is shared: the composition root hands the same one to the
// replica reconciler, so a directory change reaches both.
func NewReconciler(location *Location, store stateStore, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	reconciler := &Reconciler{
		location:                  location,
		store:                     store,
		logger:                    logger,
		reportedDownloadFailures:  map[string]string{},
		reportedStreakCauses:      map[string]streakCauseReport{},
		reportedUnknownStateJobs:  map[string]bool{},
		reportedDownloaderDefects: map[string]bool{},
		downloaderDefectReportIDs: map[string]string{},
		cancelSettleTimeout:       time.Duration(cancelSettleTimeoutSeconds * float64(time.Second)),
		cancelPollInterval:        time.Duration(cancelPollIntervalSeconds * float64(time.Second)),
		now:                       time.Now,
	}
	location.setCleanUp(reconciler.CleanUp)
	return reconciler
}

// SetErrorReportRecorder attaches the error-report writer hook, mirroring
// the replica reconciler's seam (internal/reconciliation's
// ErrorReportRecorder dependencies field): the recorder returns the error report id for a
// failure, or "" when no writer is installed. It fires once per terminal
// download failure (naming the model weight directory and its provider)
// and once per resource for the downloader-did-not-start defect; repeats
// coalesce. The recorder must not call back into this reconciler.
//
// The composition root's one wiring point is cmd/onprem-ai-node's
// bindModelWeightErrorReports (error_report_wiring.go, wired from main's
// composition): it builds the involved-object ids from the model weight
// directory and provider and hands the failure to
// errorreports.RecordReconciliationFailure with the model-weights domain
// and the "reconcile model weight download" operation.
func (r *Reconciler) SetErrorReportRecorder(recorder func(code, message string, retryable bool, context map[string]string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordErrorReport = recorder
}

// SetAuditRecorder attaches the node's audit ledger recorder. Where it is
// wired, every state change this reconciler drives leaves its ledger row:
// a tracked-directory addition or removal carries the row in the SAME
// transaction as the directory row (a state change without its audit row
// rolls back together), and each download job transition this reconciler
// itself causes — enqueued (or revived), cancelled, dismissed — is
// recorded at the moment the queue transitioned, attributed to the
// desired-state revision that caused it. The recorder never blocks or
// fails a state change silently: an audit write failure fails the change
// loudly (the removal's error path, the resource's reconciliation
// failure). The recorder must not call back into this reconciler.
//
// THE COMPOSITION ROOT'S ONE WIRING POINT (cmd/onprem-ai-node): beside
// bindModelWeightErrorReports, `modelWeightReconciler.SetAuditRecorder(auditRecorder)`
// over the same state store the reconciler writes through.
func (r *Reconciler) SetAuditRecorder(recorder *audit.Recorder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auditRecorder = recorder
}

// SetQueue attaches an already-open download queue. The queue starts nil:
// either this or SetQueueFactory attaches one. A queue attached this way is
// not managed by the reconciler's policy lifecycle — it stays attached
// until its composition closes it — so it is the test seam (the in-memory
// fakes) and the shape for a composition that manages the lifecycle
// itself. Production installs the factory, whose queue opens on the first
// complete policy and closes and reopens when the policy changes. A
// started downloader ends every downloader-did-not-start defect episode,
// so their coalescing resets.
func (r *Reconciler) SetQueue(queue DownloadQueue) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = queue
	r.queueUnavailable = ""
	r.reportedDownloaderDefects = map[string]bool{}
	r.downloaderDefectReportIDs = map[string]string{}
}

// queueFactory opens the download queue for one complete model storage
// signing policy: the durable store, the Manager with the policy's
// verification flags, the provider client, and the seams between them.
// The reconciler starts the returned queue; a queue the factory returns
// must not be running yet.
type queueFactory func(policy StoragePolicy) (DownloadQueue, error)

// SetQueueFactory installs the lazy queue opener: the queue opens on the
// first reconcile whose desired state carries a complete signing policy
// and is reopened when a later revision changes it. In-flight downloads
// are durable and resume under the new policy. A queue that cannot be
// opened does not stop the inference node: the reason is kept and reported
// on every desired model weight, and the next revision tries again.
func (r *Reconciler) SetQueueFactory(open queueFactory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queueFactory = open
}

// Close releases the download queue: the workers stop and the durable
// store closes; in-flight downloads resume on the next start. A queue
// attached through SetQueue without the lifecycle interface is not this
// reconciler's to close.
func (r *Reconciler) Close() {
	r.mu.Lock()
	lifecycle := r.queueLifecycle()
	r.queue = nil
	r.mu.Unlock()
	if lifecycle != nil {
		lifecycle.Close()
	}
	r.cleanupRunning.Lock()
	r.cleanupClosed = true
	r.cleanupRunning.Unlock()
}

// queueLifecycle returns the open queue's optional lifecycle, if it has one.
func (r *Reconciler) queueLifecycle() queueLifecycle {
	if r.queue == nil {
		return nil
	}
	if lifecycle, ok := r.queue.(queueLifecycle); ok {
		return lifecycle
	}
	return nil
}

// applyStoragePolicy opens, keeps, reopens, or leaves closed the download
// queue to match the policy. Runs under the reconciler mutex. A queue that
// cannot be opened does not stop the inference node: the reason is kept
// and reported on every desired model weight, and the next revision tries
// again.
func (r *Reconciler) applyStoragePolicy(policy StoragePolicy) {
	policyChanged := r.storagePolicy == nil || !policiesEqual(*r.storagePolicy, policy)
	if policyChanged && r.queue != nil && r.queueFactory != nil {
		// A changed policy closes the reconciler-managed queue so it can
		// reopen under the new verification flags; in-flight downloads are
		// durable and resume. A queue attached through SetQueue is not
		// this reconciler's to close.
		r.logger.Info("the control plane's model storage signing policy changed; reopening the model weight download queue (durable downloads resume under the new policy)")
		lifecycle := r.queueLifecycle()
		r.queue = nil
		if lifecycle != nil {
			lifecycle.Close()
		}
	}
	r.storagePolicy = &policy
	if policyChanged {
		r.queueUnavailable = ""
	}
	if r.queue != nil || !policy.isComplete() || r.queueFactory == nil {
		return
	}
	queue, err := r.queueFactory(policy)
	if err != nil {
		r.queueUnavailable = redaction.RedactSensitiveText(
			fmt.Sprintf("Model downloads could not be started on this node: %s. "+
				"The node retries automatically when the control plane sends a new configuration", err),
			redaction.DefaultTextLimit)
		r.logger.Error("model weight downloads are unavailable on this inference node",
			"error", r.queueUnavailable)
		return
	}
	if lifecycle, ok := queue.(queueLifecycle); ok && !r.downloadsPaused {
		lifecycle.Start()
	}
	r.queueUnavailable = ""
	r.queue = queue
	r.reportedDownloaderDefects = map[string]bool{}
	r.downloaderDefectReportIDs = map[string]string{}
}

// policiesEqual compares two storage policies by value: the verification
// flags and the identity and issuer they name.
func policiesEqual(a, b StoragePolicy) bool {
	stringEqual := func(x, y *string) bool {
		if x == nil || y == nil {
			return x == y
		}
		return *x == *y
	}
	return a.VerifySignatures == b.VerifySignatures &&
		stringEqual(a.SigstoreIdentity, b.SigstoreIdentity) &&
		stringEqual(a.SigstoreIssuer, b.SigstoreIssuer)
}

// Initialize creates the model-weights root directory, finishes a model
// weight update a crash interrupted between its two renames (before any
// replica starts, so none meets a missing directory), and writes the
// README.txt that explains the layout. It runs before the replica
// reconciler starts anything.
func (r *Reconciler) Initialize(ctx context.Context) error {
	root := r.location.Root()
	// On an installed node directory-preparation made the root already (2750,
	// with the reader group the containers read it with); a development node
	// makes it here, for its own account.
	if err := os.MkdirAll(root, cachedFileSetDirectoryMode); err != nil {
		return fmt.Errorf("could not create the cached file set directory at %s: %w", root, err)
	}
	if err := RecoverInterruptedSwaps(root); err != nil {
		return fmt.Errorf("could not finish a model weight update the last stop interrupted: %w", err)
	}
	return writeLayoutReadme(root)
}

// Location is the cached file set directory this reconciler works in, the
// one the composition root shares with the other components.
func (r *Reconciler) Location() *Location { return r.location }

// SpecOutcomes returns the last reconcile pass's per-spec results.
func (r *Reconciler) SpecOutcomes() []SpecOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SpecOutcome(nil), r.specOutcomes...)
}

// Reconcile applies one desired state's model weights: duplicate
// detection, validation, removals before additions, and per-spec outcomes
// that never abort the revision. The whole decision pass runs under the
// reconciler mutex; the removals it
// decides execute after the mutex is released — their queue cancels,
// settle waits, and on-disk tree removals are I/O the mutex never needed
// to protect, and holding it across them once stalled every observation
// of this node for a removal's whole duration.
func (r *Reconciler) Reconcile(ctx context.Context, desiredState *platformv1.DesiredState) error {
	// The access token moves first, before any download of this revision
	// can start: a token the administrator stored, changed or cleared counts
	// from the next request to Hugging Face on.
	accessToken := desiredState.GetHuggingfaceAccessToken()
	r.huggingFaceAccessToken.Store(&accessToken)

	r.mu.Lock()
	pendingRemovals, defectReports, err := r.reconcileLocked(ctx, desiredState)
	// The queue is snapshotted under the lock: the removals run without
	// it, and the pointer may be replaced by a policy change meanwhile.
	removalQueue := r.queue
	r.mu.Unlock()

	// The removals execute outside the reconciler mutex: each is queue
	// cancels, a settle wait of up to the timeout per matching job, and
	// the removal of arbitrarily large trees from disk — work that once
	// held the mutex and stalled every observation for its whole
	// duration. Nothing in an execution takes the reconciler mutex, and a
	// removed destination is never a spec of the removing revision, so no
	// concurrent pass's decisions depend on the removal having run.
	for _, record := range pendingRemovals {
		if err := r.removeTrackedDirectory(ctx, removalQueue, record, incomingRevisionOf(desiredState)); err != nil {
			r.logger.Error("could not remove a tracked model weight directory",
				"provider", record.Provider, "model_weights_cache_key", record.ModelWeightsCacheKey,
				"error", err.Error())
		}
	}
	// The recorder runs outside the reconciler mutex: it writes the error
	// report package, and no goroutine may hold r.mu across it.
	for _, report := range defectReports {
		errorReportID := r.recordDownloaderDefect(report)
		if errorReportID == "" {
			continue
		}
		// The id is named in the outcome the operator reads — the message
		// once told the operator to quote an error report id it never
		// carried — and remembered for every later pass's message.
		r.mu.Lock()
		r.downloaderDefectReportIDs[report.spec.ModelWeightsCacheKey] = errorReportID
		for index, outcome := range r.specOutcomes {
			if outcome.ResourceID != report.spec.ModelWeightsCacheKey || outcome.Error == nil {
				continue
			}
			r.specOutcomes[index].Error.Message = withNamedErrorReport(
				outcome.Error.Message, errorReportID)
		}
		r.mu.Unlock()
	}
	return err
}

// HuggingFaceAccessToken is the Hugging Face access token of the desired
// state in force: the one the newest Reconcile was given, which at start is
// the persisted desired state and afterwards every accepted revision. Empty
// when the control plane stores none. The Hugging Face source calls it at
// every request to the hub, so the download stack keeps no copy of the
// secret beyond the access grant of a file the hub itself serves, which
// lives in memory for that file's download.
func (r *Reconciler) HuggingFaceAccessToken() string {
	if accessToken := r.huggingFaceAccessToken.Load(); accessToken != nil {
		return *accessToken
	}
	return ""
}

// incomingRevisionOf is the desired state's own revision, the one the
// removal executor attributes its ledger rows to.
func incomingRevisionOf(desiredState *platformv1.DesiredState) uint64 {
	return desiredState.GetDesiredStateRevision()
}

// reconcileLocked is Reconcile's decision pass under the reconciler
// mutex. Its first return value carries the tracked directories this
// revision removes — decided here, executed once the mutex is released —
// and its second the desired weights whose downloader-did-not-start defect
// must reach the error-report recorder the same way.
func (r *Reconciler) reconcileLocked(ctx context.Context, desiredState *platformv1.DesiredState) ([]state.ModelWeightDirectoryRecord, []defectReport, error) {

	incomingRevision := desiredState.GetDesiredStateRevision()
	// Every cached file set the revision lists, of every content kind: they
	// download, track and remove alike (cached_file_sets.go).
	desiredSets := DesiredCachedFileSets(desiredState)
	outcomes := make([]SpecOutcome, 0, len(desiredSets))
	undeterminedIDs := map[string]bool{}
	retainedKeys := map[string]bool{}
	type validSpec struct {
		spec Spec
	}
	var validSpecs []validSpec

	// 1. Duplicate ids: an identity listed twice is a control-plane defect,
	// reported on that resource instead of picking one spec.
	idCounts := map[string]int{}
	for _, desired := range desiredSets {
		idCounts[desired.Spec.GetModelWeightsCacheKey()]++
	}
	for index, desired := range desiredSets {
		protoSpec := desired.Spec
		resourceID := protoSpec.GetModelWeightsCacheKey()
		if resourceID == "" {
			resourceID = fmt.Sprintf("model-weight-%d", index)
		}
		if idCounts[protoSpec.GetModelWeightsCacheKey()] > 1 {
			undeterminedIDs[protoSpec.GetModelWeightsCacheKey()] = true
			outcomes = append(outcomes, SpecOutcome{
				ResourceID: resourceID,
				Error: &ResourceError{
					Code:      reasonInvalidSpec,
					Message:   fmt.Sprintf("model_weights_cache_key %q appears %d times in desired state revision %d; a model weight identity is listed exactly once", protoSpec.GetModelWeightsCacheKey(), idCounts[protoSpec.GetModelWeightsCacheKey()], incomingRevision),
					Retryable: false,
					Context:   map[string]string{"model_weights_cache_key": resourceID},
				},
			})
			continue
		}

		// 2. Validation: an invalid spec is a per-spec failure.
		spec, err := SpecFromProtobuf(protoSpec)
		if err == nil {
			spec.ContentKind, err = contentKindName(desired.ContentKind)
			spec.Paused = desired.Paused
		}
		if err != nil {
			undeterminedIDs[protoSpec.GetModelWeightsCacheKey()] = true
			outcomes = append(outcomes, SpecOutcome{
				ResourceID: resourceID,
				Error: &ResourceError{
					Code:      reasonInvalidSpec,
					Message:   fmt.Sprintf("model weight spec %q is invalid: %s", resourceID, err.Error()),
					Retryable: false,
					Context:   map[string]string{"model_weights_cache_key": resourceID},
				},
			})
			continue
		}

		retainedKeys[spec.Provider()+"/"+spec.ModelWeightsCacheKey] = true
		validSpecs = append(validSpecs, validSpec{spec: spec})
	}

	// 4. Tracked rows.
	tracked, err := r.store.ListModelWeightDirectories(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not list the tracked model weight directories: %w", err)
	}
	trackedByKey := map[string]state.ModelWeightDirectoryRecord{}
	for _, record := range tracked {
		trackedByKey[record.Provider+"/"+record.ModelWeightsCacheKey] = record
	}

	// 5. Removals before additions: a directory tracked by an older revision
	// that this revision no longer lists — UNLESS a replica this same
	// revision still desires names it: the node holds the whole desired
	// state and can check what the revision's own replicas use, and a
	// composition error once meant the node removed the weight's files from
	// under a replica that was about to be stopped — the engine crashed
	// mid-flight reading files
	// that vanished. The guard retains the weight (the removal happens
	// whenever a later revision stops naming it) and logs the complete
	// reason with the replica ids that kept it: the composition error is
	// the control plane's to fix, never the node's to execute blindly.
	// The removal is DECIDED here and
	// EXECUTED once the mutex is released (Reconcile's third return
	// value): the decision is what the mutex protects, while the
	// execution is queue cancels, settle waits of up to the timeout per
	// job, and the removal of arbitrarily large trees from disk — work
	// that once held the mutex and stalled every observation of this
	// node for its whole duration. A removed key is never a spec of this
	// revision, so the additions below never consult these rows.
	// The in-use set: every model weight directory any replica this
	// revision desires names. Directories are `<provider>/<model_weights_cache_key>`.
	directoriesDesiredReplicasName := map[string][]string{}
	for _, replica := range desiredState.GetInferenceServiceReplicas() {
		for _, directory := range ReplicaCachedFileSetMounts(replica) {
			directoriesDesiredReplicasName[directory] = append(
				directoriesDesiredReplicasName[directory], replica.GetInferenceServiceReplicaId())
		}
	}

	// A revision from a control plane of an earlier release lists model
	// weights only (it knows no other content kind), so it says nothing about
	// a cached file set of another kind: that set stays.
	listsEveryContentKind := ListsCachedFileSets(desiredState)

	pendingRemovals := []state.ModelWeightDirectoryRecord{}
	for key, record := range trackedByKey {
		if retainedKeys[key] {
			continue
		}
		if !listsEveryContentKind && record.ContentKind != platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS.String() {
			continue
		}
		if undeterminedIDs[record.ModelWeightsCacheKey] {
			continue
		}
		if record.DesiredStateRevision >= incomingRevision {
			continue
		}
		if namingReplicas, inUse := directoriesDesiredReplicasName[record.Provider+"/"+record.ModelWeightsCacheKey]; inUse {
			r.logger.Warn("a revision dropped a model weight a replica it still desires uses; the weight stays until a revision stops naming it",
				"model_weights_cache_key", record.ModelWeightsCacheKey,
				"provider", record.Provider,
				"naming_replica_ids", strings.Join(namingReplicas, ", "))
			continue
		}
		pendingRemovals = append(pendingRemovals, record)
		delete(trackedByKey, key)
	}

	// 6. The signing policy travels with the revision; the queue follows
	// it, opening on the first complete policy and reopening on a change
	// (applyStoragePolicy). An older revision cannot change it, just as it
	// cannot remove anything.
	if incomingRevision >= r.desiredRevision || r.storagePolicy == nil {
		r.applyStoragePolicy(storagePolicyFromDesiredState(desiredState))
	}

	// 7. Additions. The latest job per destination is matched to its
	// tracked weight, so a newer revision keeps a running or completed job
	// and retries a failed or waiting one instead of enqueueing a duplicate. A spec
	// that lands on
	// the downloader-did-not-start defect (configuration complete,
	// downloader not running) is collected so its error report can be
	// recorded once the mutex is released.
	var defectReports []defectReport
	queue := r.queue
	jobsByDestination := map[string]Job{}
	if queue != nil {
		// The latest job per destination, asked for per destination: a
		// global newest-100 window once lost an older destination's
		// latest job once more than a hundred rows existed (completed
		// rows are only dismissed by removals, so they accumulate), and
		// the decision table then saw no job and re-downloaded a
		// completed weight from scratch.
		for _, entry := range validSpecs {
			key := entry.spec.Provider() + "/" + entry.spec.ModelWeightsCacheKey
			if _, seen := jobsByDestination[key]; seen {
				continue
			}
			jobs, err := queue.ListByDestination(ctx, entry.spec.RelativeDestination())
			if err != nil {
				return nil, nil, fmt.Errorf("could not list the download jobs for the additions: %w", err)
			}
			if len(jobs) > 0 {
				jobsByDestination[jobs[0].relativeDestination(r.location.Root())] = jobs[0]
			}
		}
	}
	for _, entry := range validSpecs {
		outcome := r.reconcileAddition(ctx, queue, jobsByDestination, entry.spec, trackedByKey, incomingRevision)
		if outcome.Error != nil && outcome.Error.Code == ReasonDownloadQueueUnavailable &&
			outcome.Error.Message != noModelStoragePolicyYetMessage &&
			outcome.Error.Message != signingPolicyIncompleteMessage {
			// The configuration is complete and the downloader still did
			// not start: a reconciliation defect, not an operator error —
			// whatever the specific reason (the machinery did not start,
			// or it could not be opened).
			defectReports = append(defectReports, defectReport{
				spec:    entry.spec,
				message: outcome.Error.Message,
			})
		}
		outcomes = append(outcomes, outcome)
	}

	// 8. Commit.
	r.specOutcomes = outcomes
	if incomingRevision > r.desiredRevision {
		r.desiredRevision = incomingRevision
	}
	return pendingRemovals, defectReports, nil
}

// defectReport is one desired weight's downloader-did-not-start defect,
// carried out of the reconciler mutex so the recorder can run without it.
type defectReport struct {
	spec    Spec
	message string
}

// recordDownloaderDefect records the error report for the
// downloader-did-not-start defect, once per model weight: the defect
// stands until the downloader starts, so repeats coalesce by resource id
// and an opened downloader resets the episode. The report carries the
// outcome's own message — the defect wording, or the specific reason a
// queue could not be opened — and returns the error report id, which
// the operator-facing message then names (the message once told the
// operator to quote an id it never carried). Called with the
// reconciler mutex NOT held (the recorder writes the error report
// package); a missing recorder leaves the outcome's message as the
// only report and returns "".
func (r *Reconciler) recordDownloaderDefect(report defectReport) string {
	r.mu.Lock()
	if r.reportedDownloaderDefects[report.spec.ModelWeightsCacheKey] {
		r.mu.Unlock()
		return ""
	}
	recorder := r.recordErrorReport
	if recorder == nil {
		r.mu.Unlock()
		return ""
	}
	r.reportedDownloaderDefects[report.spec.ModelWeightsCacheKey] = true
	r.mu.Unlock()
	errorContext := map[string]string{
		"model_weight_directory": report.spec.Provider() + "/" + report.spec.ModelWeightsCacheKey,
		"provider":               report.spec.Provider(),
	}
	// The cached file set directory's free space: a downloader that could
	// not open its database on a full disk says so here. What the download
	// needs is not known before its file list is resolved.
	if root := r.location.Root(); root != "" {
		if available, known := availableBytes(root); known {
			errorContext[knownerrors.DiskSpace] = fmt.Sprintf("%s: %s free", root, exactByteWords(available))
		}
	}
	return recorder(ReasonDownloadQueueUnavailable, report.message, true, errorContext)
}

// reconcileAddition handles one valid onprem-ai spec through the additions
// decision table. Without a queue (none is open yet: no complete policy
// has arrived, or the open failed), the directory is still tracked and the
// reason is reported on the resource.
func (r *Reconciler) reconcileAddition(
	ctx context.Context,
	queue DownloadQueue,
	jobsByDestination map[string]Job,
	spec Spec,
	trackedByKey map[string]state.ModelWeightDirectoryRecord,
	incomingRevision uint64,
) SpecOutcome {
	key := spec.Provider() + "/" + spec.ModelWeightsCacheKey
	record, hasRecord := trackedByKey[key]

	// An older revision cannot change anything about a tracked weight.
	if hasRecord && incomingRevision < record.DesiredStateRevision {
		return SpecOutcome{ResourceID: spec.ModelWeightsCacheKey, Provider: spec.Provider()}
	}

	// The latest job for this destination, and whether its completed files
	// are gone from the disk: a tracked weight whose download completed and
	// whose directory holds no SHA256SUMS lost its files outside this node
	// (another inference node working in the same cached file set
	// directory removed them, or a person did). Every finished pull writes
	// SHA256SUMS after its files, so its absence is the evidence.
	latestJob, hasLatestJob := jobsByDestination[spec.RelativeDestination()]
	filesGone := queue != nil && hasRecord && hasLatestJob &&
		latestJob.State == jobStateCompleted && !r.holdsSnapshotOnDisk(spec)

	// The same revision may be resent after a reconnect: a tracked weight
	// with a job, or with no queue, is a no-op, unless its files are gone.
	// The first desired state after a start is such a resend, so this is
	// where a start finds the weights it holds no longer on disk.
	if hasRecord && incomingRevision == record.DesiredStateRevision && !filesGone {
		if record.DownloadJobID != nil || queue == nil {
			return SpecOutcome{ResourceID: spec.ModelWeightsCacheKey, Provider: spec.Provider()}
		}
	}

	// Track the row before the job exists, so observe never reports a
	// transfer that names no model weight. The audit row rides the same
	// transaction: a tracked-directory addition without its ledger record
	// rolls back together.
	if !hasRecord {
		auditRecord, auditErr := r.prepareModelWeightAddedAudit(incomingRevision, spec, nil)
		if auditErr != nil {
			return r.reconciliationFailure(spec, auditErr)
		}
		if err := r.store.UpsertModelWeightDirectory(ctx, spec.Provider(), spec.ModelWeightsCacheKey, spec.ContentKind, nil, incomingRevision, auditRecord); err != nil {
			return r.reconciliationFailure(spec, err)
		}
	}

	if queue == nil {
		// No downloader is attached: report exactly why downloads are
		// unavailable, in the order causes are ruled out — a wait for the
		// control plane's configuration, an incomplete control-plane
		// setting, or a reconciliation defect.
		return SpecOutcome{
			ResourceID: spec.ModelWeightsCacheKey,
			Provider:   spec.Provider(),
			Error:      r.downloadsUnavailableError(spec.ModelWeightsCacheKey),
		}
	}

	// The additions decision table over the latest job for this
	// destination: a running or completed job is kept (a newer revision
	// never re-downloads a weight it already holds), a failed one is
	// retried and a waiting one's backoff is skipped, and a cancelled or
	// absent one is enqueued afresh. A job
	// whose cancellation was requested counts as cancelled for this
	// decision: it is dying — the worker stops it within one chunk — and a
	// re-add after a removal must never adopt it and end up with a row that
	// names a job already on its way out. The enqueue then surfaces the
	// queue's "an active download already targets this destination" refusal
	// until the job settles — a job whose cancellation was requested is
	// neither adopted nor revived — and the next revision enqueues afresh.
	var jobID string
	// downloadEnqueued carries the job this decision table's branch made
	// start and whether it started fresh or by the revival of a failed one
	// — the download.enqueued ledger row records exactly that, at the
	// moment the queue transitioned.
	var downloadEnqueued *Job
	downloadRevived := false
	switch {
	case !hasLatestJob || latestJob.State == jobStateCancelled || latestJob.State == jobStateCancelRequested:
		job, err := queue.Enqueue(ctx, spec.jobSource(), spec.RelativeDestination())
		if err != nil {
			return r.reconciliationFailure(spec, err)
		}
		jobID = job.ID
		downloadEnqueued = &job
	case (latestJob.State == jobStateFailed || latestJob.State == JobStateRetryWait) && hasRecord:
		// A newer revision is the control plane's request to retry a failed
		// download or to skip a waiting one's backoff (the operator pressed
		// Retry after fixing the cause, or any other desired-state change
		// bumped the revision); the same revision (handled above) never
		// does. A waiting one without its tracked row falls to the enqueue
		// branch below, where the queue adopts it waiting as it stands.
		job, err := queue.Retry(ctx, latestJob.ID)
		if err != nil {
			return r.reconciliationFailure(spec, err)
		}
		jobID = job.ID
		downloadEnqueued = &job
		downloadRevived = true
	case latestJob.State == jobStateFailed || latestJob.State == JobStateRetryWait:
		job, err := queue.Enqueue(ctx, spec.jobSource(), spec.RelativeDestination())
		if err != nil {
			return r.reconciliationFailure(spec, err)
		}
		jobID = job.ID
		downloadEnqueued = &job
	case filesGone || (latestJob.State == jobStateCompleted && hasRecord && r.snapshotCheckDue(spec, latestJob)):
		// A model weight the node holds is pulled again when its files are
		// gone from the disk, and checked for a newer snapshot of its source
		// on a newer revision, at most once per interval. Both are one new
		// job: it resolves the current snapshot, completes at once when the
		// directory holds it, and otherwise builds the directory again,
		// reusing every file that is still there and verifies, and
		// downloading only the rest. The completed job leaves the queue once
		// the new one exists, so the destination's latest job is the pull.
		if filesGone {
			r.logger.Warn("the files of a model weight this node downloaded are missing from its directory; downloading them again",
				"provider", spec.Provider(), "model_weights_cache_key", spec.ModelWeightsCacheKey,
				"directory", filepath.Join(r.location.Root(), spec.RelativeDestination()))
		}
		job, err := queue.Enqueue(ctx, spec.jobSource(), spec.RelativeDestination())
		if err != nil {
			return r.reconciliationFailure(spec, err)
		}
		if job.ID != latestJob.ID {
			if err := queue.Dismiss(ctx, latestJob.ID); err != nil {
				return r.reconciliationFailure(spec, fmt.Errorf("could not dismiss the previous download of the model weight: %w", err))
			}
		}
		jobID = job.ID
		downloadEnqueued = &job
	default:
		jobID = latestJob.ID
	}

	// The operator's pause is the spec's: every revision sets the job's
	// pause to it, so a pause or a resume reaches a job that is waiting, one
	// that runs (its worker stops within one chunk, keeping its files), and
	// one this revision enqueued or revived. A finished job is not changed.
	if _, err := queue.SetPaused(ctx, jobID, spec.Paused); err != nil {
		return r.reconciliationFailure(spec, fmt.Errorf("could not set the pause of the model weight's download: %w", err))
	}

	// The download job the queue just transitioned is recorded before the
	// tracked row binds it, so the ledger names the enqueue even if the row
	// write below fails and the next revision re-decides. The durable job
	// lives in the download queue's own database, so this record is written
	// in its own transaction at the transition, attributed to the revision
	// that caused it; a failure is the resource's reconciliation failure,
	// never a silent skip.
	if downloadEnqueued != nil {
		if err := r.recordDownloadEnqueued(ctx, incomingRevision, spec, *downloadEnqueued, downloadRevived); err != nil {
			return r.reconciliationFailure(spec, err)
		}
	}

	if err := r.store.UpsertModelWeightDirectory(ctx, spec.Provider(), spec.ModelWeightsCacheKey, spec.ContentKind, &jobID, incomingRevision, nil); err != nil {
		return r.reconciliationFailure(spec, err)
	}

	// With an incomplete policy, nothing was enqueued; report the gap.
	if r.storagePolicy != nil && !r.storagePolicy.isComplete() {
		return SpecOutcome{
			ResourceID: spec.ModelWeightsCacheKey,
			Provider:   spec.Provider(),
			Error: &ResourceError{
				Code:      ReasonSigningPolicyIncomplete,
				Message:   signingPolicyIncompleteMessage,
				Retryable: true,
				Context:   map[string]string{"provider": spec.Provider(), "model_weights_cache_key": spec.ModelWeightsCacheKey},
			},
		}
	}

	return SpecOutcome{ResourceID: spec.ModelWeightsCacheKey, Provider: spec.Provider()}
}

// holdsSnapshotOnDisk reports whether a model weight's directory holds the
// SHA256SUMS every finished pull writes after its files, the evidence the
// observation also reads (diskScan's verifiedSnapshot). A directory that
// cannot be read counts as not holding it: the pull it causes fails with
// the filesystem's own reason.
func (r *Reconciler) holdsSnapshotOnDisk(spec Spec) bool {
	info, err := os.Lstat(filepath.Join(r.location.Root(), spec.RelativeDestination(), "SHA256SUMS"))
	return err == nil && info.Mode().IsRegular()
}

// snapshotCheckInterval is how long a model weight the node holds goes
// without a check for a newer snapshot of its source: a newer desired state
// revision checks a weight whose last download finished longer ago than
// this. Each check is one listing of the source; a weight whose snapshot
// did not change downloads nothing.
const snapshotCheckInterval = time.Hour

// snapshotCheckDue reports whether a model weight whose latest download
// completed is due for a check of its source. Only OnPrem AI model storage
// publishes new snapshots under one model weights cache key: a Hugging Face model
// weight id names its pinned commit, so its snapshot cannot change.
func (r *Reconciler) snapshotCheckDue(spec Spec, completed Job) bool {
	if spec.Provider() != onpremAiProvider {
		return false
	}
	completedAt := parseQueueTimestamp(completed.CompletedAt)
	if completedAt == nil {
		return false
	}
	return r.now().Sub(*completedAt) >= snapshotCheckInterval
}

// ---------------------------------------------------------------------------
// The audit recorder's site helpers. Every one runs under the reconciler
// mutex (its callers are reconcileLocked and the paths it drives), so the
// recorder field is read directly — SetAuditRecorder takes the same mutex,
// which is what makes the read safe.

// prepareModelWeightAddedAudit prepares the model-weight.added ledger row
// for one tracked-directory addition, or nil when no recorder is wired.
// Runs under the reconciler mutex.
func (r *Reconciler) prepareModelWeightAddedAudit(revision uint64, spec Spec, jobID *string) (*audit.PreparedRecord, error) {
	if r.auditRecorder == nil {
		return nil, nil
	}
	record, err := r.auditRecorder.PrepareModelWeightDirectoryAdded(revision, spec.Provider(), spec.ModelWeightsCacheKey, jobID)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// prepareModelWeightRemovedAudit prepares the model-weight.removed ledger
// row for one tracked-directory removal, or nil when no recorder is wired.
// Runs under the reconciler mutex.
func (r *Reconciler) prepareModelWeightRemovedAudit(revision uint64, record state.ModelWeightDirectoryRecord) (*audit.PreparedRecord, error) {
	if r.auditRecorder == nil {
		return nil, nil
	}
	prepared, err := r.auditRecorder.PrepareModelWeightDirectoryRemoved(revision, record.Provider, record.ModelWeightsCacheKey)
	if err != nil {
		return nil, err
	}
	return &prepared, nil
}

// recordDownloadEnqueued records one download job this revision made start
// (a fresh enqueue, or the revival of a failed one) — nil recorder is a
// no-op, and the download job's home is the queue's own database, so the
// record is written at the transition in its own transaction. Runs under
// the reconciler mutex.
func (r *Reconciler) recordDownloadEnqueued(ctx context.Context, revision uint64, spec Spec, job Job, revived bool) error {
	if r.auditRecorder == nil {
		return nil
	}
	return r.auditRecorder.RecordDownloadEnqueued(ctx, revision, spec.ModelWeightsCacheKey, job.ID, spec.RelativeDestination(), revived)
}

// recordDownloadCancelled records one download job the removal's first
// loop cancelled — nil recorder is a no-op. Runs under the reconciler
// mutex.
func (r *Reconciler) recordDownloadCancelled(ctx context.Context, revision uint64, job Job) error {
	if r.auditRecorder == nil {
		return nil
	}
	return r.auditRecorder.RecordDownloadCancelled(ctx, audit.DesiredStateRevisionTrigger(revision), job.ID, job.Source.Repository)
}

// recordDownloadDismissed records one settled download job the removal's
// second loop dismissed — nil recorder is a no-op. Runs under the
// reconciler mutex.
func (r *Reconciler) recordDownloadDismissed(ctx context.Context, revision uint64, job Job) error {
	if r.auditRecorder == nil {
		return nil
	}
	return r.auditRecorder.RecordDownloadDismissed(ctx, revision, job.ID, job.Source.Repository)
}

// reconciliationFailure is one weight's reconciliation failure, with the
// complete reason and the automatic retry the next revision brings.
func (r *Reconciler) reconciliationFailure(spec Spec, err error) SpecOutcome {
	return SpecOutcome{
		ResourceID: spec.ModelWeightsCacheKey,
		Provider:   spec.Provider(),
		Error: &ResourceError{
			Code: reasonReconciliationFailed,
			Message: fmt.Sprintf("Could not reconcile model weight %q: %s; the node retries automatically when the control plane sends a new configuration",
				spec.RelativeDestination(), err.Error()),
			Retryable: true,
			Context:   map[string]string{"provider": spec.Provider(), "model_weights_cache_key": spec.ModelWeightsCacheKey},
		},
	}
}

// downloadsUnavailableError reports why no downloader is attached, in the
// order causes are ruled out: a recorded failure to open the downloader,
// no desired state yet (an operator's wait), an incomplete control-plane
// setting (an operator's action), and — last, when the configuration is
// complete and the downloader still did not start — a reconciliation
// defect (an error report).
func (r *Reconciler) downloadsUnavailableError(modelWeightsCacheKey string) *ResourceError {
	if r.queueUnavailable != "" {
		return &ResourceError{Code: ReasonDownloadQueueUnavailable, Message: r.queueUnavailable, Retryable: true}
	}
	if r.storagePolicy == nil {
		return &ResourceError{Code: ReasonDownloadQueueUnavailable, Message: noModelStoragePolicyYetMessage, Retryable: true}
	}
	if !r.storagePolicy.isComplete() {
		return &ResourceError{Code: ReasonSigningPolicyIncomplete, Message: signingPolicyIncompleteMessage, Retryable: true}
	}
	return &ResourceError{
		Code:      ReasonDownloadQueueUnavailable,
		Message:   withNamedErrorReport(downloadQueueNotOpenedMessage, r.downloaderDefectReportIDs[modelWeightsCacheKey]),
		Retryable: true,
	}
}

// withNamedErrorReport names the error report the message tells the
// operator to quote: the instruction once pointed at an id no surface
// carried. An unknown id (nothing recorded yet, or no recorder wired)
// leaves the message unchanged.
func withNamedErrorReport(message, errorReportID string) string {
	if errorReportID == "" {
		return message
	}
	return strings.Replace(message,
		"contact support with the error report id",
		"contact support with error report "+errorReportID, 1)
}

// removeTrackedDirectory removes one tracked directory with two separate
// loops over the destination's jobs: first every job that has not stopped
// is cancelled, then every job is waited to terminal — the settled ones,
// including jobs that were already terminal when the removal began, are
// dismissed so no orphan survives, and their staging directories
// (.<name>.<job_id>.partial, which hold a stopped download's files) are
// removed with them; the ones that never settled carry the warning below
// while the directory is removed anyway, and their staging directory stays,
// since the download may still be writing to it. Then the directory is
// removed from disk and the row forgotten.
func (r *Reconciler) removeTrackedDirectory(
	ctx context.Context,
	queue DownloadQueue,
	record state.ModelWeightDirectoryRecord,
	incomingRevision uint64,
) error {
	if queue != nil {
		// This destination's jobs, all of them, unbounded by any global
		// listing window: a matching job outside the newest-100 once
		// escaped both the cancellation and the dismissal, surviving as
		// an orphan the removal exists to prevent.
		matching, err := queue.ListByDestination(ctx, record.Provider+"/"+record.ModelWeightsCacheKey)
		if err != nil {
			return fmt.Errorf("could not list download jobs for the removal: %w", err)
		}
		// The first loop: cancel every job that has not stopped.
		// Each cancellation is recorded in the ledger at the moment the
		// queue transitioned, attributed to the revision whose removal
		// caused it.
		for _, job := range matching {
			if isTerminalJobState(job.State) {
				continue
			}
			if _, err := r.queue.Cancel(ctx, job.ID); err != nil {
				return fmt.Errorf("could not cancel the download job %s: %w", job.ID, err)
			}
			if err := r.recordDownloadCancelled(ctx, incomingRevision, job); err != nil {
				return err
			}
		}
		// The second loop: wait for each job to settle and
		// dismiss it, whatever made it stop; a job that never settles is
		// never dismissed — the warning below says the directory is removed
		// anyway, and a dismiss attempt on a job that is still running would
		// only be refused. Each dismissal is recorded like each
		// cancellation.
		for _, job := range matching {
			settled, found, waitErr := r.waitUntilTerminal(ctx, queue, job.ID)
			if waitErr != nil {
				return waitErr
			}
			if !found {
				// The job vanished while it was being waited on: nothing is
				// left to dismiss — the JobNotFoundError skip.
				continue
			}
			if isTerminalJobState(settled.State) {
				if err := r.queue.Dismiss(ctx, settled.ID); err != nil {
					return fmt.Errorf("could not dismiss the download job %s: %w", settled.ID, err)
				}
				if settled.Destination != "" {
					staging := stagingDirectory(settled.Destination, settled.ID)
					if err := os.RemoveAll(staging); err != nil {
						return fmt.Errorf("could not remove the stopped download's staging directory at %s: %w", staging, err)
					}
				}
				if err := r.recordDownloadDismissed(ctx, incomingRevision, settled); err != nil {
					return err
				}
				continue
			}
			r.logger.Warn("download did not stop within the cancel settle timeout; removing the model weight directory anyway",
				"job_id", settled.ID,
				"model_weight_directory", record.Provider+"/"+record.ModelWeightsCacheKey,
				"cancel_settle_timeout_seconds", cancelSettleTimeoutSeconds)
		}
	}

	// Remove the directory from disk. A running replica that still mounts
	// it keeps its files open (a removed file stays on disk while a process
	// holds it); its previous directories from updates go with the cleanup
	// once no replica uses them, and the blobs only this directory used go
	// with it.
	directory := filepath.Join(r.location.Root(), record.Provider, record.ModelWeightsCacheKey)
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("could not remove the model weight directory at %s: %w", directory, err)
	}
	if _, err := r.CleanUp(); err != nil {
		r.logger.Error("removed a model weight directory, but the cleanup of files no model uses failed; the next pass tries again",
			"provider", record.Provider, "model_weights_cache_key", record.ModelWeightsCacheKey, "error", err.Error())
	}

	// Forget the row; the removal's ledger row rides the same transaction,
	// so a forgotten directory without its audit record rolls back together.
	auditRecord, auditErr := r.prepareModelWeightRemovedAudit(incomingRevision, record)
	if auditErr != nil {
		return auditErr
	}
	if err := r.store.DeleteModelWeightDirectory(ctx, record.Provider, record.ModelWeightsCacheKey, auditRecord); err != nil {
		return fmt.Errorf("could not forget the model weight directory %s/%s: %w", record.Provider, record.ModelWeightsCacheKey, err)
	}
	r.logger.Info("removed a model weight directory",
		"provider", record.Provider, "model_weights_cache_key", record.ModelWeightsCacheKey)
	return nil
}

// waitUntilTerminal polls one download job until it reaches a terminal state
// or the cancel settle timeout passes: the job that never settled is
// returned as unsettled (found=true, non-terminal state), a job that
// vanished reports found=false, and any other read failure is returned
// whole.
func (r *Reconciler) waitUntilTerminal(ctx context.Context, queue DownloadQueue, jobID string) (Job, bool, error) {
	deadline := time.Now().Add(r.cancelSettleTimeout)
	for {
		current, err := queue.Get(ctx, jobID)
		if err != nil {
			var notFound *downloadqueue.JobNotFoundError
			if errors.As(err, &notFound) {
				return Job{}, false, nil
			}
			return Job{}, false, fmt.Errorf("could not read the download job %s while waiting for it to stop: %w", jobID, err)
		}
		if isTerminalJobState(current.State) {
			return current, true, nil
		}
		if !time.Now().Before(deadline) {
			return current, true, nil
		}
		select {
		case <-ctx.Done():
			return Job{}, false, ctx.Err()
		case <-time.After(r.cancelPollInterval):
		}
	}
}
