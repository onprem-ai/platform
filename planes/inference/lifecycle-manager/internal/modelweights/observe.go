// The Observation layer: what the reconciler sees when it looks at the
// queue, the tracked directories, and the disk. This is the bridge between
// the reconciler and the management client's progress and snapshot
// reporting.

package modelweights

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// ResourcePhaseName and TransferPhaseName, exactly the wire strings.
const (
	ResourcePhaseUnspecified = "RESOURCE_PHASE_UNSPECIFIED"
	resourcePhasePending     = "RESOURCE_PHASE_PENDING"
	resourcePhaseInProgress  = "RESOURCE_PHASE_IN_PROGRESS"
	ResourcePhaseReady       = "RESOURCE_PHASE_READY"
	resourcePhaseRemoving    = "RESOURCE_PHASE_REMOVING"
	resourcePhaseFailed      = "RESOURCE_PHASE_FAILED"

	TransferPhaseUnspecified     = "TRANSFER_PHASE_UNSPECIFIED"
	transferPhaseQueued          = "TRANSFER_PHASE_QUEUED"
	transferPhaseDownloading     = "TRANSFER_PHASE_DOWNLOADING"
	transferPhaseVerifying       = "TRANSFER_PHASE_VERIFYING"
	TransferPhaseCompleted       = "TRANSFER_PHASE_COMPLETED"
	transferPhaseCancelRequested = "TRANSFER_PHASE_CANCEL_REQUESTED"
	TransferPhaseCancelled       = "TRANSFER_PHASE_CANCELLED"
	TransferPhaseFailed          = "TRANSFER_PHASE_FAILED"
	TransferPhasePaused          = "TRANSFER_PHASE_PAUSED"

	resourceKindModelWeight = "RESOURCE_KIND_MODEL_WEIGHT"
	storageKindModelWeights = "STORAGE_KIND_MODEL_WEIGHTS"
)

// jobStatePhases maps a job state to its (TransferPhase, ResourcePhase);
// the table is pinned by tests.
//
// The retry_wait row is the one the contract's own text decides, and the
// reasoning is written down here because the review asked: PENDING means
// "no work on this resource has started, whatever the reason"
// (inference_management.proto) — a retrying download HAS started work, so
// PENDING would be a contract lie; FAILED is wrong too, because the wait
// is between attempts and the job's error carries retryable=true. The
// contract notes these phases are internal aggregation for the APPLIED
// decision, never shown to an operator, so IN_PROGRESS ("the node is
// actively changing it" — it is, between attempts) with the retryable
// error beside it is the honest fit.
var jobStatePhases = map[string][2]string{
	"queued":           {transferPhaseQueued, resourcePhasePending},
	"snapshotting":     {transferPhaseDownloading, resourcePhaseInProgress},
	"downloading":      {transferPhaseDownloading, resourcePhaseInProgress},
	"retry_wait":       {transferPhaseDownloading, resourcePhaseInProgress},
	"verifying":        {transferPhaseVerifying, resourcePhaseInProgress},
	"completed":        {TransferPhaseCompleted, ResourcePhaseReady},
	"cancel_requested": {transferPhaseCancelRequested, resourcePhaseRemoving},
	"cancelled":        {TransferPhaseCancelled, resourcePhaseRemoving},
	"failed":           {TransferPhaseFailed, resourcePhaseFailed},
}

// directoryObservation is one observed model weight directory.
type directoryObservation struct {
	ResourceID    string
	Provider      string
	DirectoryName string
	// ContentKind is the tracked cached file set's content kind; empty for
	// a directory the lifecycle manager did not create.
	ContentKind string
	SizeBytes   int64
	// UnsharedSizeBytes is the part of SizeBytes no other directory shares:
	// what removing it frees.
	UnsharedSizeBytes int64
	Phase             string
	Error             *ResourceError
	// LastUsedAt is when a replica that mounted it was last released; nil
	// for none, and for a directory the lifecycle manager did not create.
	LastUsedAt *time.Time
}

// TransferObservation is one observed transfer.
type TransferObservation struct {
	TransferID      string
	ResourceID      string
	ResourceKind    string
	Phase           string
	CompletedBytes  int64
	TotalBytes      int64
	ProgressPercent uint32
	BytesPerSecond  int64
	StatusMessage   string
	// StartedAt is the job's started_at, unset until a worker first claims
	// the job; UpdatedAt is the job's last_progress_at (the timestamp of
	// the same UPDATE that last moved completed_bytes). NextRetryAt is the
	// retry backoff's deadline, set while the job waits in retry_wait and
	// cleared on every other transition.
	StartedAt   *time.Time
	UpdatedAt   time.Time
	NextRetryAt *time.Time
	Error       *ResourceError
}

// storageObservation is the cached file set directory's storage inventory.
type storageObservation struct {
	Kind           string
	storageID      string
	CapacityBytes  int64
	UsedBytes      int64
	AvailableBytes int64
	Writable       bool
	Error          *ResourceError
}

// resourceResultObservation is one resource's phase for DesiredStateResult.
type resourceResultObservation struct {
	ResourceID   string
	ResourceKind string
	Phase        string
	Error        *ResourceError
}

// Observation is one full observe() pass.
type Observation struct {
	DesiredStateRevision uint64
	Directories          []directoryObservation
	Transfers            []TransferObservation
	Storage              storageObservation
	ResourceResults      []resourceResultObservation
}

// diskScan is one pass of the model-weights root.
type diskScan struct {
	// directorySizeBytes maps "<provider>/<name>" (or "<name>" for a
	// top-level non-provider directory) to its total tree size in bytes.
	directorySizeBytes map[string]int64
	// directoryUnsharedSizeBytes maps the same keys to the bytes of the
	// files no other scanned directory has a name for: what removing the
	// directory frees. Files are hard links into the blob store and into
	// the other sets that hold the same content, so the two sizes differ.
	directoryUnsharedSizeBytes map[string]int64
	// verifiedSnapshot names the "<provider>/<name>" directories that hold
	// a snapshot the node verified: a model weight directory is only ever
	// written by a verified swap, which places its SHA256SUMS, so one with
	// a SHA256SUMS is complete. A directory placed by hand has none until
	// its first pull takes it over.
	verifiedSnapshot map[string]bool
}

// Observe produces the full Observation. A download that ended failed, and
// a download in a streak of automatic retries, reach the error-report
// recorder here: once per failure, never once per poll. A download's
// report id is written to its row, so the failure names the same report on
// every later poll and after a restart; a streak keeps its one report
// across its retries.
func (r *Reconciler) Observe() Observation {
	r.mu.Lock()
	Observation, failureReports := r.observeLocked()
	queue := r.queue
	r.mu.Unlock()
	r.cleanUpInBackground()
	// The recorder and the attach run outside the reconciler mutex: the
	// recorder writes the error report package, and no goroutine may hold
	// r.mu across it.
	recorder := r.errorReportRecorder()
	for _, report := range failureReports {
		if recorder == nil {
			r.rememberUnnamedReport(report)
			continue
		}
		errorReportID := recorder(report.code, report.message, report.retryable, report.context)
		if report.jobID == "" {
			continue
		}
		if errorReportID == "" || queue == nil {
			r.rememberUnnamedReport(report)
			continue
		}
		attached, err := queue.AttachErrorReport(context.Background(), report.jobID, errorReportID)
		switch {
		case err != nil:
			r.logger.Error("could not name the error report on the download's record; the report is in the error report list",
				"job_id", report.jobID, "error_report_id", errorReportID, "error", err.Error())
			r.rememberUnnamedReport(report)
		case attached:
			report.surface(Observation, errorReportID)
		default:
			// The failure ended (progress, a finish, a retry) between the
			// poll and the attach: a later failure is a new one, with its
			// own report, so nothing is remembered.
			r.logger.Info("the download's failure ended before its error report was named on its record; the report is in the error report list",
				"job_id", report.jobID, "error_report_id", errorReportID)
		}
	}
	return Observation
}

// rememberUnnamedReport keeps a written report whose id no row carries
// from being written again on every poll while the same failure stands.
func (r *Reconciler) rememberUnnamedReport(report downloadFailureReport) {
	if report.jobID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reportedDownloadFailures[report.jobID] = report.failure
}

// errorReportIDContextKey is the error context key naming the error report
// a failure wrote, the key every surface of the node reads it under (the
// replica reconciler's events use the same one).
const errorReportIDContextKey = "error_report_id"

// downloadFailureReport is one download failure that must reach the
// error-report recorder once Observe releases the mutex: a terminal
// failure, the first failure of a streak of automatic retries, or a defect
// the observation found. jobID names the download whose row then names the
// report; empty for a report no row carries.
type downloadFailureReport struct {
	jobID string
	// failure is the failure reported (downloadFailureTerminal or
	// downloadFailureStreak), the in-memory record's key when no row
	// takes the report's id.
	failure   string
	code      string
	message   string
	retryable bool
	context   map[string]string
}

// surface names a freshly written report on this observation's own errors
// of the download, so the poll that wrote it already shows its id; every
// later poll reads it from the row.
func (report downloadFailureReport) surface(observation Observation, errorReportID string) {
	for index := range observation.Transfers {
		transfer := &observation.Transfers[index]
		if transfer.TransferID == report.jobID && transfer.Error != nil {
			transfer.Error.Context[errorReportIDContextKey] = errorReportID
		}
	}
	destination := report.context["destination"]
	for index := range observation.ResourceResults {
		result := &observation.ResourceResults[index]
		if result.Error != nil && result.Error.Context["destination"] == destination {
			result.Error.Context[errorReportIDContextKey] = errorReportID
		}
	}
	for index := range observation.Directories {
		directory := &observation.Directories[index]
		if directory.Error != nil && directory.Error.Context["destination"] == destination {
			directory.Error.Context[errorReportIDContextKey] = errorReportID
		}
	}
}

// observeLocked is Observe's body under the reconciler mutex. Its second
// return value carries the terminal download failures of this pass that
// have not been reported yet.
func (r *Reconciler) observeLocked() (Observation, []downloadFailureReport) {

	// Tracked records.
	trackedRecords, err := r.store.ListModelWeightDirectories(context.Background())
	if err != nil {
		r.logger.Error("could not list the tracked model weight directories for Observation",
			"error", err.Error())
		trackedRecords = nil
	}
	trackedByDestination := map[string]state.ModelWeightDirectoryRecord{}
	for _, record := range trackedRecords {
		trackedByDestination[record.Provider+"/"+record.ModelWeightsCacheKey] = record
	}

	// Jobs from the queue.
	var jobs []Job
	if r.queue != nil {
		jobs, err = r.queue.List(context.Background(), 100)
		if err != nil {
			r.logger.Error("could not list the download jobs for Observation",
				"error", err.Error())
			jobs = nil
		}
	}

	// Latest job per destination.
	latestJobByDestination := map[string]Job{}
	jobStates := map[string]string{}
	for _, job := range jobs {
		relative := job.relativeDestination(r.location.Root())
		if _, exists := latestJobByDestination[relative]; !exists {
			latestJobByDestination[relative] = job
		}
		jobStates[job.ID] = job.State
	}

	// Cache invalidation: a state change invalidates the disk scan.
	if !mapsEqual(jobStates, r.observedJobStates) {
		r.observedJobStates = jobStates
		r.diskScanResult = nil
	}

	// Download failures become error reports: a terminal failure gets its
	// report, and a streak of automatic retries gets one report for the
	// whole streak, its repeats coalesced into it. The job's row names the
	// report (ErrorReportID), so a failure whose row names one is reported
	// already, after a restart too; the in-memory record below only keeps
	// a report the row could not take from being written once per poll.
	// A streak ends with progress or with the job's finish, and a job that
	// ends failed is a new failure with its own report, as is a job that
	// left "failed" (an operator's retry, or a newer revision's) and
	// failed again.
	var failureReports []downloadFailureReport
	currentFailures := map[string]string{}
	for _, job := range jobs {
		if failure := downloadFailureOf(job); failure != "" {
			currentFailures[job.ID] = failure
		}
	}
	for jobID, failure := range r.reportedDownloadFailures {
		if currentFailures[jobID] != failure {
			delete(r.reportedDownloadFailures, jobID)
		}
	}
	for jobID := range r.reportedStreakCauses {
		if currentFailures[jobID] != downloadFailureStreak {
			delete(r.reportedStreakCauses, jobID)
		}
	}
	evidenceSource, _ := r.queue.(downloadFailureEvidenceSource)
	failureEvidence := func(jobID string) (DownloadFailureEvidence, bool) {
		if evidenceSource == nil {
			return DownloadFailureEvidence{}, false
		}
		return evidenceSource.FailureEvidence(jobID)
	}
	for _, job := range jobs {
		failure := currentFailures[job.ID]
		if failure == downloadFailureStreak && job.ErrorReportID != nil && job.State == JobStateRetryWait {
			// The streak's report is written; a later failure of the
			// streak with another cause becomes a report of its own.
			if report, changed := r.streakCauseChange(job, trackedByDestination, failureEvidence); changed {
				failureReports = append(failureReports, report)
			}
			continue
		}
		if failure == "" || job.ErrorReportID != nil || r.reportedDownloadFailures[job.ID] == failure {
			continue
		}
		// A streak's failure is reported while the job waits out its
		// backoff, the moment its reason is on the row; a claimed retry
		// clears the reason until the attempt settles.
		if failure == downloadFailureStreak && job.State != JobStateRetryWait {
			continue
		}
		// A failure without an error message has nothing actionable to
		// report, and the phase shows the failure without a reason either:
		// it is remembered so it is not looked at again on every poll.
		if job.ErrorMessage == nil || *job.ErrorMessage == "" {
			r.reportedDownloadFailures[job.ID] = failure
			continue
		}
		code := reasonDownloadFailed
		if job.ErrorCode != nil && *job.ErrorCode != "" {
			code = *job.ErrorCode
		}
		evidence, seen := failureEvidence(job.ID)
		errorContext := r.downloadFailureContext(job, trackedByDestination, evidence, seen)
		if seen && evidence.CauseChanged() {
			// The streak's newest cause, beside the message this failure
			// wrote (a stalled download's names its last attempt).
			errorContext[knownerrors.LatestCause] = evidence.LatestCause
		}
		if failure == downloadFailureStreak && seen {
			r.reportedStreakCauses[job.ID] = streakCauseReport{causeKey: evidence.LatestCauseKey, reportedAt: r.now()}
		}
		failureReports = append(failureReports, downloadFailureReport{
			jobID:     job.ID,
			failure:   failure,
			code:      code,
			message:   RedactErrorDetail(*job.ErrorMessage, 1000),
			retryable: failure == downloadFailureStreak,
			context:   errorContext,
		})
	}

	// A job in a state the observation cannot classify is a defect in
	// this node's software, and it becomes one error report per job —
	// once, not once per poll. A job whose state returns to a known one
	// resets its entry, so a later impossible state is a fresh defect.
	unknownStateJobIDs := map[string]bool{}
	for jobID, state := range jobStates {
		if _, known := jobStatePhases[state]; !known {
			unknownStateJobIDs[jobID] = true
		}
	}
	for jobID := range r.reportedUnknownStateJobs {
		if !unknownStateJobIDs[jobID] {
			delete(r.reportedUnknownStateJobs, jobID)
		}
	}
	for _, job := range jobs {
		if !unknownStateJobIDs[job.ID] || r.reportedUnknownStateJobs[job.ID] {
			continue
		}
		r.reportedUnknownStateJobs[job.ID] = true
		destination := job.relativeDestination(r.location.Root())
		resourceID, provider := destination, ""
		if record, tracked := trackedByDestination[destination]; tracked {
			resourceID, provider = record.ModelWeightsCacheKey, record.Provider
		} else if slash := strings.LastIndex(destination, "/"); slash >= 0 {
			resourceID, provider = destination[slash+1:], destination[:slash]
		}
		failureReports = append(failureReports, downloadFailureReport{
			code:    reasonDownloadFailed,
			message: unknownJobStateMessage(job.State),
			context: map[string]string{
				"model_weight_directory": provider + "/" + resourceID,
				"provider":               provider,
				"destination":            destination,
				"job_id":                 job.ID,
				"job_state":              job.State,
			},
		})
	}

	// Disk scan (cached for 5 seconds).
	scan := r.scanDisk()

	// Storage inventory.
	storage := r.storageInventory()

	// Transfers: one per job, newest-first. The latest job of a directory
	// that already holds a verified snapshot is an update of it: its status
	// line says the running replicas keep their files, and a failure says
	// the current files still serve.
	var transfers []TransferObservation
	for _, job := range jobs {
		relative := job.relativeDestination(r.location.Root())
		resourceID := ""
		if record, ok := trackedByDestination[relative]; ok {
			resourceID = record.ModelWeightsCacheKey
		}
		transfer := transferObservation(job, resourceID, r.location.Root())
		if r.downloadsPaused && job.State == "queued" && !job.Paused {
			// The node's maintenance holds it: it waits, and says so.
			transfer.StatusMessage = PausedForMaintenanceMessage
		}
		if latest, ok := latestJobByDestination[relative]; ok && latest.ID == job.ID && scan.verifiedSnapshot[relative] && !pausedByOperator(job) {
			describeUpdate(&transfer, job)
		}
		transfers = append(transfers, transfer)
	}

	// Tracked directories + resource results.
	reportedResourceIDs := map[string]bool{}
	var directories []directoryObservation
	var resourceResults []resourceResultObservation
	for _, record := range trackedRecords {
		destination := record.Provider + "/" + record.ModelWeightsCacheKey
		outcome := r.outcomeFor(record)
		latestJob := latestJobByDestination[destination]
		phase, phaseError := trackedPhase(r, record, outcome, latestJob, scan.directorySizeBytes[destination] > 0,
			scan.verifiedSnapshot[destination])
		directories = append(directories, directoryObservation{
			ResourceID:        record.ModelWeightsCacheKey,
			Provider:          record.Provider,
			DirectoryName:     record.ModelWeightsCacheKey,
			ContentKind:       record.ContentKind,
			SizeBytes:         scan.directorySizeBytes[destination],
			UnsharedSizeBytes: scan.directoryUnsharedSizeBytes[destination],
			Phase:             phase,
			Error:             phaseError,
			LastUsedAt:        record.LastUsedAt,
		})
		resourceResults = append(resourceResults, resourceResultObservation{
			ResourceID:   record.ModelWeightsCacheKey,
			ResourceKind: resourceKindModelWeight,
			Phase:        phase,
			Error:        phaseError,
		})
		reportedResourceIDs[record.ModelWeightsCacheKey] = true
	}

	// Spec outcomes with errors not already covered.
	for _, outcome := range r.specOutcomes {
		if outcome.Error != nil && !reportedResourceIDs[outcome.ResourceID] {
			resourceResults = append(resourceResults, resourceResultObservation{
				ResourceID:   outcome.ResourceID,
				ResourceKind: resourceKindModelWeight,
				Phase:        resourcePhaseFailed,
				Error:        outcome.Error,
			})
		}
	}

	// Untracked directories from the scan: reported, never touched.
	for relativePath, sizeBytes := range scan.directorySizeBytes {
		if _, tracked := trackedByDestination[relativePath]; tracked {
			continue
		}
		provider, _, directoryName := splitProviderPath(relativePath)
		directories = append(directories, directoryObservation{
			ResourceID:        "",
			Provider:          provider,
			DirectoryName:     directoryName,
			SizeBytes:         sizeBytes,
			UnsharedSizeBytes: scan.directoryUnsharedSizeBytes[relativePath],
			Phase:             ResourcePhaseReady,
		})
	}

	return Observation{
		DesiredStateRevision: r.desiredRevision,
		Directories:          directories,
		Transfers:            transfers,
		Storage:              storage,
		ResourceResults:      resourceResults,
	}, failureReports
}

// downloadFailureEvidenceSource is the download queue's memory of each
// download's newest failure with its evidence (Queue.FailureEvidence); a
// queue without it reports failures with the job row's facts alone.
type downloadFailureEvidenceSource interface {
	FailureEvidence(jobID string) (DownloadFailureEvidence, bool)
}

// streakCauseReport is the cause the newest report of a download's streak
// names, and when it was written.
type streakCauseReport struct {
	causeKey   string
	reportedAt time.Time
}

// streakCauseReportInterval is the least time between two reports of one
// streak: longer than the error report writer's coalescing window (60
// seconds), inside which a second report would only count as a repeat of
// the first and its newer cause would show nowhere.
const streakCauseReportInterval = 2 * time.Minute

// previousErrorReportIDContextKey names the report a streak wrote before
// this one, so support can follow the streak back to its first cause (the
// replica reconciler's restart streaks use the same key).
const previousErrorReportIDContextKey = "previous_error_report_id"

// downloadFailureContext is the context of a download failure's error
// report: the model weight and the download, the job's progress at the
// failure, and the evidence the failure carried (where the request went,
// the answer, the proxy, the disk space).
func (r *Reconciler) downloadFailureContext(
	job Job, trackedByDestination map[string]state.ModelWeightDirectoryRecord,
	evidence DownloadFailureEvidence, seen bool,
) map[string]string {
	destination := job.relativeDestination(r.location.Root())
	resourceID, provider := destination, ""
	if record, tracked := trackedByDestination[destination]; tracked {
		resourceID, provider = record.ModelWeightsCacheKey, record.Provider
	} else if slash := strings.LastIndex(destination, "/"); slash >= 0 {
		resourceID, provider = destination[slash+1:], destination[:slash]
	}
	errorContext := map[string]string{
		"model_weight_directory":     provider + "/" + resourceID,
		"provider":                   provider,
		"destination":                destination,
		"download_job_id":            job.ID,
		knownerrors.DownloadProgress: downloadProgressEvidence(job),
	}
	if seen {
		for key, value := range evidence.Evidence {
			errorContext[key] = value
		}
	}
	return errorContext
}

// streakCauseChange is the report of a streak whose newest failure has
// another cause than the one its report names: the writer cannot change a
// written report, so the new cause is a new report that names the
// previous one, and the download's row then names the new one. It waits
// out the writer's coalescing window after the previous report, so the
// new cause is never folded into the old report as a repeat; repeats of
// one cause write nothing. A streak this process did not see report keeps
// its row's report until its cause changes after this process saw it.
func (r *Reconciler) streakCauseChange(
	job Job, trackedByDestination map[string]state.ModelWeightDirectoryRecord,
	failureEvidence func(jobID string) (DownloadFailureEvidence, bool),
) (downloadFailureReport, bool) {
	evidence, seen := failureEvidence(job.ID)
	if !seen || job.ErrorMessage == nil || *job.ErrorMessage == "" {
		return downloadFailureReport{}, false
	}
	reported, known := r.reportedStreakCauses[job.ID]
	if !known {
		r.reportedStreakCauses[job.ID] = streakCauseReport{causeKey: evidence.LatestCauseKey, reportedAt: r.now()}
		return downloadFailureReport{}, false
	}
	if reported.causeKey == evidence.LatestCauseKey || r.now().Sub(reported.reportedAt) < streakCauseReportInterval {
		return downloadFailureReport{}, false
	}
	r.reportedStreakCauses[job.ID] = streakCauseReport{causeKey: evidence.LatestCauseKey, reportedAt: r.now()}
	code := reasonDownloadFailed
	if job.ErrorCode != nil && *job.ErrorCode != "" {
		code = *job.ErrorCode
	}
	errorContext := r.downloadFailureContext(job, trackedByDestination, evidence, true)
	errorContext[knownerrors.LatestCause] = evidence.LatestCause
	errorContext[previousErrorReportIDContextKey] = *job.ErrorReportID
	return downloadFailureReport{
		jobID:     job.ID,
		failure:   downloadFailureStreak,
		code:      code,
		message:   RedactErrorDetail(*job.ErrorMessage, 1000),
		retryable: true,
		context:   errorContext,
	}, true
}

// errorReportRecorder snapshots the recorder seam under the reconciler
// mutex (SetErrorReportRecorder may run at any time).
func (r *Reconciler) errorReportRecorder() func(code, message string, retryable bool, context map[string]string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordErrorReport
}

// The two failures a download's row can be in, as the report memory keys
// them: a terminal failure, and a streak of automatic retries.
const (
	downloadFailureTerminal = "failed"
	downloadFailureStreak   = "retrying"
)

// downloadFailureOf names the failure a job is in now: failed, in a streak
// of failures it retries on its own (waiting out the backoff, or claimed
// again with the streak still counted), or none.
func downloadFailureOf(job Job) string {
	switch {
	case job.State == jobStateFailed:
		return downloadFailureTerminal
	case job.ConsecutiveFailures > 0 && !isTerminalJobState(job.State):
		return downloadFailureStreak
	default:
		return ""
	}
}

// trackedPhase resolves one tracked directory's phase.
func trackedPhase(
	r *Reconciler,
	record state.ModelWeightDirectoryRecord,
	outcome *SpecOutcome,
	latestJob Job,
	directoryExists bool,
	holdsVerifiedSnapshot bool,
) (string, *ResourceError) {
	// 1. The current revision's outcome with an error.
	if outcome != nil && outcome.Error != nil {
		return resourcePhaseFailed, outcome.Error
	}
	// 2. No desired state has been reconciled: the disk is the evidence.
	if r.queue == nil && r.storagePolicy == nil {
		if directoryExists {
			return ResourcePhaseReady, nil
		}
		return resourcePhasePending, nil
	}
	// 3. No queue: report why downloads are unavailable.
	if r.queue == nil {
		return resourcePhaseFailed, r.downloadsUnavailableError(record.ModelWeightsCacheKey)
	}
	// 4. No job: the disk is the evidence.
	if latestJob.ID == "" {
		if directoryExists {
			return ResourcePhaseReady, nil
		}
		return resourcePhasePending, nil
	}
	// 5. A directory that holds a verified snapshot serves while an update
	// to a newer one runs, waits to retry, or failed: the update stages
	// beside it and replaces it only with a complete, verified snapshot,
	// so the replicas that need it start from it. The update's progress
	// and its failure are the transfer's; a cancelled update is the
	// removal's.
	if holdsVerifiedSnapshot && latestJob.State != jobStateCancelRequested && latestJob.State != jobStateCancelled {
		return ResourcePhaseReady, nil
	}
	// 6. A completed download whose directory holds no verified snapshot
	// lost its files outside this node (another inference node working in
	// the same cached file set directory removed them, or a person did). It
	// is not ready, so no replica mounts a directory without its files; the
	// next reconcile pulls it again (reconcileAddition).
	if latestJob.State == jobStateCompleted {
		return resourcePhasePending, nil
	}
	// 7. The job's state decides.
	phases, ok := jobStatePhases[latestJob.State]
	if !ok {
		return resourcePhaseFailed, &ResourceError{
			Code:      reasonDownloadFailed,
			Message:   unknownJobStateMessage(latestJob.State),
			Retryable: false,
		}
	}
	return phases[1], jobError(latestJob, r.location.Root())
}

// unknownJobStateMessage is the defect wording for a download job whose
// state the observation cannot classify: the queue's states are a closed
// set, so an unclassifiable one means a corrupted or incompatible queue
// database on this node. The resource result and the error report carry
// the same text, so the operator sees one story.
func unknownJobStateMessage(state string) string {
	return fmt.Sprintf(
		"Model downloads on this node found a download job in an impossible state (%q). "+
			"This is a defect in the node's software, not an operator error. "+
			"An error report has been generated; contact support with the error report id if it repeats. "+
			"The node retries automatically when the control plane sends a new configuration",
		state)
}

// jobError extracts the error for failed and retry_wait jobs: the queue
// retries on its own while the job waits, so a retry_wait error is
// retryable; a job marked failed exhausted that classification, so its
// error is not.
func jobError(job Job, modelWeightsRoot string) *ResourceError {
	if job.State != "failed" && job.State != "retry_wait" {
		return nil
	}
	if job.ErrorMessage == nil || *job.ErrorMessage == "" {
		return nil
	}
	code := reasonDownloadFailed
	if job.ErrorCode != nil && *job.ErrorCode != "" {
		code = *job.ErrorCode
	}
	errorContext := map[string]string{"destination": job.relativeDestination(modelWeightsRoot)}
	// The report of this failure, terminal or the streak's, once the row
	// names it: every surface that shows the failure names the report to
	// send.
	if job.ErrorReportID != nil && *job.ErrorReportID != "" {
		errorContext[errorReportIDContextKey] = *job.ErrorReportID
	}
	return &ResourceError{
		Code:      code,
		Message:   *job.ErrorMessage,
		Retryable: job.State == "retry_wait",
		Context:   errorContext,
	}
}

// PausedMessage is the status line of a download an operator paused.
const PausedMessage = "Paused; it keeps what it downloaded and continues when it is resumed"

// pausedByOperator: an operator paused the job, and it has not finished. A
// worker that still holds it stops within one chunk; it is reported paused
// from the moment of the pause.
func pausedByOperator(job Job) bool {
	switch job.State {
	case JobStateQueued, JobStateSnapshotting, jobStateDownloading, JobStateRetryWait, JobStateVerifying:
		return job.Paused
	}
	return false
}

// PausedForMaintenanceMessage is the status line of a download the node's
// maintenance holds: it waits, queued, and continues when maintenance ends.
const PausedForMaintenanceMessage = "Paused for the inference node's maintenance; it continues when maintenance ends"

// statusMessage produces the status_message strings, pinned by tests:
// a downloading job with a resolved file list counts its files.
func statusMessage(job Job) string {
	switch job.State {
	case "queued":
		return "Queued"
	case "snapshotting":
		return "Resolving file list"
	case "downloading":
		if job.TotalFiles == nil {
			return "Downloading"
		}
		return fmt.Sprintf("Downloading %d of %d files", job.CompletedFiles, *job.TotalFiles)
	case "retry_wait":
		message := "unknown error"
		if job.ErrorMessage != nil && *job.ErrorMessage != "" {
			message = *job.ErrorMessage
		}
		return "Waiting to retry: " + message
	case "verifying":
		return "Verifying checksums"
	case "completed":
		return "Downloaded"
	case "cancel_requested":
		return "Cancelling"
	case "cancelled":
		return "Cancelled"
	case "failed":
		message := "unknown error"
		if job.ErrorMessage != nil && *job.ErrorMessage != "" {
			message = *job.ErrorMessage
		}
		return "Failed: " + message
	default:
		return fmt.Sprintf("Unknown download job state %q", job.State)
	}
}

// describeUpdate words the transfer of an update of a directory that
// already serves: what the update costs, that running replicas keep their
// files, and, for a failure, that the current files still serve.
func describeUpdate(transfer *TransferObservation, job Job) {
	keep := "Running replicas keep the current files; replicas started after the update use the new ones."
	switch job.State {
	case JobStateQueued, JobStateSnapshotting:
		transfer.StatusMessage = "Checking for a new snapshot of the model weights. " + keep
	case jobStateDownloading, JobStateVerifying:
		toDownload := int64(0)
		if job.TotalBytes != nil {
			toDownload = *job.TotalBytes - job.CompletedBytes
		}
		transfer.StatusMessage = fmt.Sprintf("Updating to a new snapshot: %s still to download or reuse. %s",
			byteWords(toDownload), keep)
	case JobStateRetryWait, jobStateFailed:
		if transfer.Error != nil {
			transfer.Error.Message = "The update of the model weights to a new snapshot stopped; the current files are unchanged and still in use. " +
				transfer.Error.Message
		}
		transfer.StatusMessage = "Update stopped; the current files are unchanged and still in use"
	case jobStateCompleted:
		transfer.StatusMessage = "Up to date"
	}
}

// byteWords is a byte count in operator words: "4 KB", "1.4 GB".
func byteWords(bytes int64) string {
	units := []string{"bytes", "KB", "MB", "GB", "TB"}
	value := float64(bytes)
	unit := 0
	for value >= 1000 && unit < len(units)-1 {
		value /= 1000
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d bytes", bytes)
	}
	if value >= 10 {
		return fmt.Sprintf("%.0f %s", value, units[unit])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

// TransferObservation builds one TransferObservation from a job: the job
// row's progress columns become the transfer's bytes, percent, speed, and
// timestamps — completed is a flat 100, the percent is the floor of
// completed*100/total capped at 100, the speed is reported only while
// downloading, and updated_at falls back to now when the column is empty
// or unparsable.
func transferObservation(job Job, resourceID, modelWeightsRoot string) TransferObservation {
	phases, ok := jobStatePhases[job.State]
	if !ok {
		phases = [2]string{TransferPhaseFailed, resourcePhaseFailed}
	}
	totalBytes := int64(0)
	if job.TotalBytes != nil {
		totalBytes = *job.TotalBytes
	}
	progressPercent := uint32(0)
	if job.State == jobStateCompleted {
		progressPercent = 100
	} else if totalBytes > 0 {
		percent := job.CompletedBytes * 100 / totalBytes
		if percent > 100 {
			percent = 100
		}
		progressPercent = uint32(percent) //nolint:gosec // the cap above bounds the value to 0..100
	}
	bytesPerSecond := int64(0)
	if job.State == jobStateDownloading && job.BytesPerSecond != nil {
		bytesPerSecond = *job.BytesPerSecond
	}
	status := statusMessage(job)
	if pausedByOperator(job) {
		phases[0], status, bytesPerSecond = TransferPhasePaused, PausedMessage, 0
	}
	return TransferObservation{
		TransferID:      job.ID,
		ResourceID:      resourceID,
		ResourceKind:    resourceKindModelWeight,
		Phase:           phases[0],
		CompletedBytes:  job.CompletedBytes,
		TotalBytes:      totalBytes,
		ProgressPercent: progressPercent,
		BytesPerSecond:  bytesPerSecond,
		StatusMessage:   status,
		StartedAt:       parseQueueTimestamp(job.StartedAt),
		UpdatedAt:       parseQueueTimestampOrNow(job.LastProgressAt),
		NextRetryAt:     parseQueueTimestamp(job.NextRetryAt),
		Error:           jobError(job, modelWeightsRoot),
	}
}

// parseQueueTimestamp parses one queue-row timestamp: the queue writes UTC
// ISO-8601 with microseconds and a +00:00 offset.
func parseQueueTimestamp(value *string) *time.Time {
	if value == nil || *value == "" {
		return nil
	}
	parsed, err := time.Parse("2006-01-02T15:04:05.000000-07:00", *value)
	if err != nil {
		return nil
	}
	return &parsed
}

// parseQueueTimestampOrNow parses the job's progress timestamp, falling
// back to now when the column is empty or unparsable.
func parseQueueTimestampOrNow(value string) time.Time {
	pointer := parseQueueTimestamp(&value)
	if pointer == nil {
		return time.Now().UTC()
	}
	return *pointer
}

// scanDisk walks the model-weights root, measuring visible directories and
// excluding hidden entries (the queue database, staging directories).
func (r *Reconciler) scanDisk() diskScan {
	// The cache: valid for 5 seconds, invalidated by a job-state change.
	if r.diskScanResult != nil && time.Since(r.diskScanAt) < 5*time.Second {
		return *r.diskScanResult
	}
	scan := diskScan{
		directorySizeBytes:         map[string]int64{},
		directoryUnsharedSizeBytes: map[string]int64{},
		verifiedSnapshot:           map[string]bool{},
	}
	measured := newTreeMeasurements()
	entries, err := os.ReadDir(r.location.Root())
	if err != nil {
		if !os.IsNotExist(err) {
			r.logger.Error("could not scan the cached file set directory",
				"directory", r.location.Root(), "error", err.Error())
		}
		r.diskScanResult = &scan
		r.diskScanAt = time.Now()
		return scan
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, hiddenDirectoryPrefix) {
			continue // the node's own bookkeeping, not a model weight
		}
		if !entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(r.location.Root(), name)
		if isKnownProvider(name) {
			// A provider directory: each visible subdirectory is a model weight.
			subEntries, err := os.ReadDir(fullPath)
			if err != nil {
				continue
			}
			for _, subEntry := range subEntries {
				subName := subEntry.Name()
				if strings.HasPrefix(subName, hiddenDirectoryPrefix) || !subEntry.IsDir() {
					continue
				}
				relative := name + "/" + subName
				measured.add(relative, filepath.Join(fullPath, subName))
				if info, err := os.Lstat(filepath.Join(fullPath, subName, "SHA256SUMS")); err == nil && info.Mode().IsRegular() {
					scan.verifiedSnapshot[relative] = true
				}
			}
		} else {
			// A top-level non-provider directory: measured directly.
			measured.add(name, fullPath)
		}
	}
	measured.sizes(scan.directorySizeBytes, scan.directoryUnsharedSizeBytes)
	r.diskScanResult = &scan
	r.diskScanAt = time.Now()
	return scan
}

// fileIdentity is the inode that holds a file's bytes.
type fileIdentity struct {
	device uint64
	inode  uint64
}

// measuredFile is one file of a measured tree: its size, and the inode its
// name points at (absent when the platform does not say).
type measuredFile struct {
	size        int64
	identity    fileIdentity
	hasIdentity bool
}

// treeMeasurements collects the files of every directory one scan measures,
// so a file with names in two directories (a hard link) is known as shared.
type treeMeasurements struct {
	filesByDirectory      map[string][]measuredFile
	directoriesByIdentity map[fileIdentity]map[string]bool
}

func newTreeMeasurements() *treeMeasurements {
	return &treeMeasurements{
		filesByDirectory:      map[string][]measuredFile{},
		directoriesByIdentity: map[fileIdentity]map[string]bool{},
	}
}

// add walks one directory tree under its scan key, skipping entries that
// disappear mid-walk.
func (m *treeMeasurements) add(key, directory string) {
	files := []measuredFile{}
	_ = filepath.Walk(directory, func(path string, info os.FileInfo, err error) error {
		// A walk error skips that entry: returning it would abort the walk,
		// and a download removing its temporary file mid-walk must not zero
		// the whole measurement.
		if err == nil && !info.IsDir() {
			files = append(files, m.measure(key, info))
		}
		return nil
	})
	m.filesByDirectory[key] = files
}

// measure is one walked file: its size, and its inode recorded as named
// inside the directory under key.
func (m *treeMeasurements) measure(key string, info os.FileInfo) measuredFile {
	file := measuredFile{size: info.Size()}
	if info.Mode().IsRegular() {
		file.identity, file.hasIdentity = fileIdentityOf(info)
	}
	if file.hasIdentity {
		if m.directoriesByIdentity[file.identity] == nil {
			m.directoriesByIdentity[file.identity] = map[string]bool{}
		}
		m.directoriesByIdentity[file.identity][key] = true
	}
	return file
}

// sizes writes each directory's size (every name's bytes, as du counts one
// tree) and its unshared size: the bytes of the files whose every name among
// the measured directories is inside it, each file counted once.
func (m *treeMeasurements) sizes(sizeBytes, unsharedSizeBytes map[string]int64) {
	for key, files := range m.filesByDirectory {
		var total, unshared int64
		counted := map[fileIdentity]bool{}
		for _, file := range files {
			total += file.size
			if !file.hasIdentity {
				unshared += file.size
				continue
			}
			if counted[file.identity] || len(m.directoriesByIdentity[file.identity]) > 1 {
				continue
			}
			counted[file.identity] = true
			unshared += file.size
		}
		sizeBytes[key] = total
		unsharedSizeBytes[key] = unshared
	}
}

// storageInventory measures the cached file set directory's disk.
func (r *Reconciler) storageInventory() storageObservation {
	var stat syscallStatT
	if err := statDiskUsage(r.location.Root(), &stat); err != nil {
		return storageObservation{
			Kind:      storageKindModelWeights,
			storageID: storageID,
			Writable:  false,
			Error: &ResourceError{
				Code:      reasonStorageUnavailable,
				Message:   fmt.Sprintf("Could not inspect %s: %s", r.location.Root(), err.Error()),
				Retryable: true,
				Context:   map[string]string{"directory": r.location.Root()},
			},
		}
	}
	writable := writable(r.location.Root())
	return storageObservation{
		Kind:           storageKindModelWeights,
		storageID:      storageID,
		CapacityBytes:  int64(stat.Blocks) * int64(stat.Bsize),            //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		UsedBytes:      int64(stat.Blocks-stat.Bfree) * int64(stat.Bsize), //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		AvailableBytes: int64(stat.Bavail) * int64(stat.Bsize),            //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		Writable:       writable,
	}
}

// outcomeFor finds the current revision's outcome for one tracked record.
func (r *Reconciler) outcomeFor(record state.ModelWeightDirectoryRecord) *SpecOutcome {
	for i, outcome := range r.specOutcomes {
		if outcome.ResourceID == record.ModelWeightsCacheKey &&
			(outcome.Provider == "" || outcome.Provider == record.Provider) {
			return &r.specOutcomes[i]
		}
	}
	return nil
}

func isKnownProvider(name string) bool {
	return name == onpremAiProvider || name == huggingFaceProvider
}

// splitProviderPath splits "<provider>/<name>" into its parts; a path with
// no slash carries no provider.
func splitProviderPath(relativePath string) (provider, _, directoryName string) {
	slash := strings.LastIndex(relativePath, "/")
	if slash < 0 {
		return "", "", relativePath
	}
	return relativePath[:slash], "", relativePath[slash+1:]
}

func mapsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}
