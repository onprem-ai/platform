package audit

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// transactionStore is the durable ledger seam: the transaction a record and
// its state change share, and the insert that joins it. Satisfied by
// *state.Store — this package imports nothing of the state package so the
// state package can import this one for the row types, the same direction
// the error-report rows use.
type transactionStore interface {
	// RunInTransaction commits work's statements together: a state change
	// without its audit row rolls back with it.
	RunInTransaction(ctx context.Context, work func(ctx context.Context, tx *sql.Tx) error) error
	// AppendAuditRecordInTransaction inserts one prepared record inside the
	// caller's transaction.
	AppendAuditRecordInTransaction(ctx context.Context, tx *sql.Tx, record PreparedRecord) error
}

// Recorder validates, sanitizes, and writes the node's audit records. A
// record whose state change is a row in the node's own database is written
// in that change's transaction, through the combined-write seams the state
// package carries — the state change's statements and the record's insert
// commit together, and either failing rolls both back (the
// same-transaction rule of docs/architecture/audit-log.md, in one place: the state
// package's RunInTransaction and AppendAuditRecordInTransaction, fed by
// the prepare* helpers below); a record whose state change lives
// elsewhere — the download queue's own database, an engine process, a
// start marker — is written in its own short transaction, and the wiring
// site surfaces a failure loudly.
type Recorder struct {
	store transactionStore
	now   func() time.Time
}

// NewRecorder creates the recorder over the ledger's transaction store.
func NewRecorder(store transactionStore) *Recorder {
	return &Recorder{store: store, now: func() time.Time { return time.Now().UTC() }}
}

// Prepare validates and sanitizes one record (see the package-level
// prepare); the recorder's clock supplies the occurred-at when the record
// carries none.
func (rec *Recorder) Prepare(record Record) (PreparedRecord, error) {
	return Prepare(record, rec.now())
}

// Record writes one prepared record in its own short transaction — for a
// record whose state change is not a row in this node's database. The
// return carries the store's complete reason; the wiring site surfaces it.
func (rec *Recorder) Record(ctx context.Context, record PreparedRecord) error {
	return rec.store.RunInTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return rec.store.AppendAuditRecordInTransaction(ctx, tx, record)
	})
}

// prepareOrRecord prepares one record and writes it in its own transaction.
// The site helpers that share this shape — a decision whose durable
// artifact is not a row in the node's database — all run through here, so
// the validation and the redaction rules are one code path.
func (rec *Recorder) prepareOrRecord(ctx context.Context, record Record) error {
	prepared, err := rec.Prepare(record)
	if err != nil {
		return err
	}
	return rec.Record(ctx, prepared)
}

// PrepareModelWeightDirectoryAdded prepares the ledger row for one
// tracked-directory addition — the row the state-changing seam carries so
// the directory row and its audit record commit in one transaction.
func (rec *Recorder) PrepareModelWeightDirectoryAdded(
	revision uint64, provider, modelWeightsCacheKey string, downloadJobID *string,
) (PreparedRecord, error) {
	parameters := map[string]any{
		"provider":     provider,
		"model_weight": modelWeightsCacheKey,
	}
	if downloadJobID != nil {
		parameters["download_job"] = *downloadJobID
	}
	return rec.Prepare(Record{
		Action:     ActionModelWeightAdded,
		Trigger:    DesiredStateRevisionTrigger(revision),
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindModelWeight, ID: provider + "/" + modelWeightsCacheKey}},
		Parameters: parameters,
	})
}

// PrepareModelWeightDirectoryRemoved prepares the ledger row for one
// tracked-directory removal.
func (rec *Recorder) PrepareModelWeightDirectoryRemoved(
	revision uint64, provider, modelWeightsCacheKey string,
) (PreparedRecord, error) {
	return rec.Prepare(Record{
		Action:     ActionModelWeightRemoved,
		Trigger:    DesiredStateRevisionTrigger(revision),
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindModelWeight, ID: provider + "/" + modelWeightsCacheKey}},
		Parameters: map[string]any{"provider": provider, "model_weight": modelWeightsCacheKey},
	})
}

// phaseFailedName is the replica phase machine's FAILED spelling, the
// contract's own value, written here as the literal because this package
// may not import the reconciliation package that owns the constant (the
// reconciliation package imports this one for its recorder). The literal is
// pinned by the same tests that pin the phase names.
const phaseFailedName = "INFERENCE_SERVICE_REPLICA_PHASE_FAILED"

// PrepareReplicaTransitioned prepares the ledger row for one replica phase
// transition — the row the composition's phase-transition seam carries so
// the phase row, the outbox event that delivers the transition, and this
// record commit in one transaction.
func (rec *Recorder) PrepareReplicaTransitioned(
	revision uint64,
	inferenceServiceReplicaID, inferenceServiceID, phaseFrom, phaseTo, message string,
	errorCode, errorReportID string,
) (PreparedRecord, error) {
	parameters := map[string]any{
		"inference_service_id": inferenceServiceID,
		"phase_from":           phaseFrom,
		"phase_to":             phaseTo,
	}
	if message != "" {
		parameters["message"] = message
	}
	if errorCode != "" {
		parameters["error_code"] = errorCode
	}
	if errorReportID != "" {
		parameters["error_report_id"] = errorReportID
	}
	// A transition into FAILED is the one outcome that is not a success:
	// outcome_reason carries the replica's own error code, so an operator
	// reading the ledger joins the record to the replica's vocabulary.
	outcome := OutcomeSucceeded
	outcomeReason := ""
	if phaseTo == phaseFailedName {
		outcome = OutcomeFailed
		outcomeReason = errorCode
	}
	return rec.Prepare(Record{
		Action:        ActionReplicaTransitioned,
		Trigger:       DesiredStateRevisionTrigger(revision),
		Outcome:       outcome,
		OutcomeReason: outcomeReason,
		Targets:       []Target{{Kind: TargetKindInferenceServiceReplica, ID: inferenceServiceReplicaID}},
		Parameters:    parameters,
	})
}

// RecordDownloadEnqueued records one download job the reconciler enqueued
// or revived — the durable job lives in the download queue's own database,
// so the ledger row is written in its own transaction at the moment the
// queue transitioned, with the revision that caused it.
func (rec *Recorder) RecordDownloadEnqueued(
	ctx context.Context, revision uint64, modelWeightsCacheKey, jobID, destination string, revived bool,
) error {
	parameters := map[string]any{
		"model_weight": modelWeightsCacheKey,
		"destination":  destination,
	}
	if revived {
		parameters["revived"] = true
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionDownloadEnqueued,
		Trigger: DesiredStateRevisionTrigger(revision),
		Outcome: OutcomeSucceeded,
		Targets: []Target{
			{Kind: TargetKindDownloadJob, ID: jobID},
			{Kind: TargetKindModelWeight, ID: modelWeightsCacheKey},
		},
		Parameters: parameters,
	})
}

// RecordDownloadClaimed records one download job a worker claimed — the
// node's own decision, attributed to the claiming code.
func (rec *Recorder) RecordDownloadClaimed(ctx context.Context, jobID, repository, destination string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:     ActionDownloadClaimed,
		Trigger:    InternalTrigger(InternalDownloadClaim),
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindDownloadJob, ID: jobID}},
		Parameters: map[string]any{"repository": repository, "destination": destination},
	})
}

// RecordDownloadCancelled records one download job cancellation: the
// reconciler's removal loop (the revision's doing) or the manager's cancel
// classification (the node's own). The caller names which through the
// trigger.
func (rec *Recorder) RecordDownloadCancelled(ctx context.Context, trigger Trigger, jobID, repository string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:     ActionDownloadCancelled,
		Trigger:    trigger,
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindDownloadJob, ID: jobID}},
		Parameters: map[string]any{"repository": repository},
	})
}

// RecordDownloadDismissed records one settled download job the reconciler's
// removal dismissed so no orphan survives.
func (rec *Recorder) RecordDownloadDismissed(ctx context.Context, revision uint64, jobID, repository string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:     ActionDownloadDismissed,
		Trigger:    DesiredStateRevisionTrigger(revision),
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindDownloadJob, ID: jobID}},
		Parameters: map[string]any{"repository": repository},
	})
}

// RecordDownloadFailed records one download job's terminal failure with its
// reason — the message is redacted again at this boundary, the same rule
// every persisted error text follows.
func (rec *Recorder) RecordDownloadFailed(ctx context.Context, jobID, repository, errorCode, errorMessage string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionDownloadFailed,
		Trigger:       InternalTrigger(InternalDownloadFailure),
		Outcome:       OutcomeFailed,
		OutcomeReason: errorCode,
		Targets:       []Target{{Kind: TargetKindDownloadJob, ID: jobID}},
		Parameters:    map[string]any{"repository": repository, "error_code": errorCode, "error_message": errorMessage},
	})
}

// RecordGpuAllocated records one transition's GPU allocation decision: the
// replica asked, the node resolved the ask against what holds the GPUs, and
// these devices were assigned.
func (rec *Recorder) RecordGpuAllocated(
	ctx context.Context, revision uint64, inferenceServiceReplicaID string, gpuUUIDs []string,
) error {
	targets := make([]Target, 0, len(gpuUUIDs)+1)
	targets = append(targets, Target{Kind: TargetKindInferenceServiceReplica, ID: inferenceServiceReplicaID})
	for _, gpuUUID := range gpuUUIDs {
		targets = append(targets, Target{Kind: TargetKindGpu, ID: gpuUUID})
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionGpuAllocated,
		Trigger: DesiredStateRevisionTrigger(revision),
		Outcome: OutcomeSucceeded,
		Targets: targets,
		Parameters: map[string]any{
			"inference_service_replica_id": inferenceServiceReplicaID,
			"gpu_uuids":                    gpuUUIDs,
		},
	})
}

// RecordGpuDrained records one drain decision completing: the GPUs a
// replica needed stayed at or below the drain policy's threshold for the
// stable window, so the transition could start its workload.
func (rec *Recorder) RecordGpuDrained(
	ctx context.Context, revision uint64, inferenceServiceReplicaID string, gpuUUIDs []string, maximumUsedVRAMBytes int64,
) error {
	targets := make([]Target, 0, len(gpuUUIDs)+1)
	targets = append(targets, Target{Kind: TargetKindInferenceServiceReplica, ID: inferenceServiceReplicaID})
	for _, gpuUUID := range gpuUUIDs {
		targets = append(targets, Target{Kind: TargetKindGpu, ID: gpuUUID})
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionGpuDrained,
		Trigger: DesiredStateRevisionTrigger(revision),
		Outcome: OutcomeSucceeded,
		Targets: targets,
		Parameters: map[string]any{
			"inference_service_replica_id": inferenceServiceReplicaID,
			"gpu_uuids":                    gpuUUIDs,
			"maximum_used_vram_bytes":      maximumUsedVRAMBytes,
		},
	})
}

// RecordNodeAdopted records one restart adoption: the workload this restart
// found still running and re-attached as its replica's own — a container
// replica's surviving containers, or a direct-process replica's engine
// process — or, with outcome failed, an engine process that did not
// survive, with the complete reason. The record carries the container
// reality the adoption decided on: how many containers were adopted, and
// the phase the replica was adopted in (the node.adopted
// action of docs/architecture/audit-log.md); a direct-process adoption carries the engine process id instead
// of containers.
func (rec *Recorder) RecordNodeAdopted(
	ctx context.Context,
	inferenceServiceReplicaID string,
	containerCount int,
	adoptedPhase string,
	enginePID int,
	engineSurvived bool,
	reason string,
) error {
	parameters := map[string]any{
		"inference_service_replica_id": inferenceServiceReplicaID,
		"container_count":              containerCount,
		"adopted_phase":                adoptedPhase,
	}
	if enginePID != 0 {
		parameters["engine_pid"] = enginePID
	}
	outcome := OutcomeSucceeded
	outcomeReason := ""
	if !engineSurvived {
		outcome = OutcomeFailed
		outcomeReason = "engine-exited"
		parameters["reason"] = reason
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionNodeAdopted,
		Trigger:       InternalTrigger(InternalAdoption),
		Outcome:       outcome,
		OutcomeReason: outcomeReason,
		Targets:       []Target{{Kind: TargetKindInferenceServiceReplica, ID: inferenceServiceReplicaID}},
		Parameters:    parameters,
	})
}

// RecordNodeUncleanShutdownDetected records one detected unclean shutdown
// of the previous process, naming the error report that carries the detail.
func (rec *Recorder) RecordNodeUncleanShutdownDetected(ctx context.Context, inferenceNodeID, errorReportID string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionNodeUncleanShutdownDetected,
		Trigger: InternalTrigger(InternalUncleanShutdown),
		Outcome: OutcomeSucceeded,
		Targets: []Target{
			{Kind: TargetKindInferenceNode, ID: inferenceNodeID},
			{Kind: TargetKindErrorReport, ID: errorReportID},
		},
		Parameters: map[string]any{"error_report_id": errorReportID},
	})
}

// Row is one stored ledger row as read back, in the shape the CLI prints
// and the delivery machinery replays.
type Row struct {
	DeliverySequence int64
	AuditLogID       string
	OccurredAt       time.Time
	Action           Action
	Trigger          Trigger
	Outcome          outcome
	OutcomeReason    string
	Targets          []Target
	// Parameters is the stored redacted, bounded JSON; nil when the record
	// carried none.
	Parameters   []byte
	Acknowledged bool
}

// ListFilter is the ledger's query: the filters compose, the records come
// back newest first, and the cursor pages older. Zero values mean "no
// filter" for every field.
type ListFilter struct {
	// Action filters to one member of the closed vocabulary.
	Action Action
	// Revision filters to the records one desired-state revision caused
	// (the join key with the control plane's ledger).
	Revision uint64
	// Since and Until bound occurred_at; zero means unbounded on that side.
	Since time.Time
	Until time.Time
	// BeforeSequence is the newest-first pagination cursor: only records
	// with a delivery sequence below it are returned (the last row of the
	// previous page).
	BeforeSequence int64
	// Limit bounds the page; 0 means the store's default.
	Limit int
}

// String renders one filter for operator-facing messages, naming every
// bound it carries so a refused or empty query can say what it asked for.
func (filter ListFilter) String() string {
	return fmt.Sprintf(
		"action=%q revision=%d since=%s until=%s before_sequence=%d limit=%d",
		filter.Action, filter.Revision, filter.Since.UTC(), filter.Until.UTC(),
		filter.BeforeSequence, filter.Limit,
	)
}

// RecordGpuHealthEventDetected records one device health event the DCGM
// health monitoring detected on a scrape — the event is not a state change
// in this node's database, so the row is written in its own transaction at
// the moment the scan saw it. OutcomeReason is the event's complete
// operator-facing message; the parameters carry the event's own facts
// (kind, metric family, value, the device's index and model) so the ledger
// row and the error report tell one story.
func (rec *Recorder) RecordGpuHealthEventDetected(
	ctx context.Context,
	gpuUUID, eventKind, metricFamily, outcomeReason string,
	value float64,
	gpuIndex, modelName string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionGpuHealthEventDetected,
		Trigger:       InternalTrigger(InternalDcgmHealthScan),
		Outcome:       OutcomeSucceeded,
		OutcomeReason: outcomeReason,
		Targets:       []Target{{Kind: TargetKindGpu, ID: gpuUUID}},
		Parameters: map[string]any{
			"event_kind":    eventKind,
			"metric_family": metricFamily,
			"value":         value,
			"gpu":           gpuIndex,
			"model_name":    modelName,
		},
	})
}

// The two directions of a control-plane address switch, as the record's
// "to" parameter names them.
const (
	ControlPlaneAddressListRecovery  = "recovery-list"
	ControlPlaneAddressListAnnounced = "announced-list"
)

// RecordControlPlaneAddressSwitched records one switch of the node's
// connection to the control plane between the announced addresses and the
// recovery list: to the recovery list (the outcome reason says why, naming
// the announced addresses it could not reach and since when) and back to an
// announced address. The switch is not a row in this node's database, so
// the record is written in its own transaction.
func (rec *Recorder) RecordControlPlaneAddressSwitched(
	ctx context.Context, toRecovery bool, address string,
	unreachableAnnounced []string, unreachableSince time.Time,
) error {
	to := ControlPlaneAddressListAnnounced
	reason := fmt.Sprintf("connected through %s, an address the control plane announces", address)
	if toRecovery {
		to = ControlPlaneAddressListRecovery
		reason = fmt.Sprintf(
			"connected through %s, an address this node used before, because the announced control-plane "+
				"address %s has not been reachable since %s",
			address, strings.Join(unreachableAnnounced, ", "), unreachableSince.UTC().Format(time.RFC3339))
	}
	parameters := map[string]any{
		"to":                              to,
		"address":                         address,
		"unreachable_announced_addresses": unreachableAnnounced,
	}
	if !unreachableSince.IsZero() {
		parameters["unreachable_since"] = unreachableSince.UTC().Format(time.RFC3339)
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionControlPlaneAddressSwitched,
		Trigger:       InternalTrigger(InternalControlPlaneAddressSelection),
		Outcome:       OutcomeSucceeded,
		OutcomeReason: reason,
		Targets:       []Target{{Kind: TargetKindControlPlaneAddress, ID: address}},
		Parameters:    parameters,
	})
}

// RecordSoftwareUpdatePinned records the consumer's acceptance of a release
// pin that differs from the active install -- the start of one update
// attempt, attributed to the desired-state revision that carried the pin,
// which is the join key the control plane resolves into who requested it.
func (rec *Recorder) RecordSoftwareUpdatePinned(
	ctx context.Context, revision uint64, release, manifestSHA256 string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionSoftwareUpdatePinned,
		Trigger: DesiredStateRevisionTrigger(revision),
		Outcome: OutcomeSucceeded,
		Targets: []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{
			"release":         release,
			"manifest_sha256": manifestSHA256,
		},
	})
}

// RecordSoftwareUpdateInstalled records the side-by-side install completing:
// the release's files are on disk, verified by digest, beside the running
// version.
func (rec *Recorder) RecordSoftwareUpdateInstalled(
	ctx context.Context, release, previousRelease string,
) error {
	return rec.RecordSoftwareUpdateInstalledBy(ctx, InternalUpdateConsumer, release, previousRelease)
}

// RecordSoftwareUpdateInstalledBy is RecordSoftwareUpdateInstalled for a
// named path: the consumer's, or the operator's update command.
func (rec *Recorder) RecordSoftwareUpdateInstalledBy(
	ctx context.Context, function, release, previousRelease string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionSoftwareUpdateInstalled,
		Trigger: InternalTrigger(function),
		Outcome: OutcomeSucceeded,
		Targets: []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{
			"release":          release,
			"previous_release": previousRelease,
		},
	})
}

// RecordSoftwareUpdateSwitched records the marker written and the active
// version symlink flipped: the process exits and the service manager starts
// the new release.
func (rec *Recorder) RecordSoftwareUpdateSwitched(
	ctx context.Context, release, previousRelease string,
) error {
	return rec.RecordSoftwareUpdateSwitchedBy(ctx, InternalUpdateConsumer, release, previousRelease)
}

// RecordSoftwareUpdateSwitchedBy is RecordSoftwareUpdateSwitched for a
// named path.
func (rec *Recorder) RecordSoftwareUpdateSwitchedBy(
	ctx context.Context, function, release, previousRelease string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionSoftwareUpdateSwitched,
		Trigger: InternalTrigger(function),
		Outcome: OutcomeSucceeded,
		Targets: []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{
			"release":          release,
			"previous_release": previousRelease,
		},
	})
}

// RecordSoftwareUpdateHealthy records the restarted process proving healthy
// and clearing its pending-switch marker: the attempt's success.
func (rec *Recorder) RecordSoftwareUpdateHealthy(ctx context.Context, release string) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:     ActionSoftwareUpdateHealthy,
		Trigger:    InternalTrigger(InternalUpdateWatch),
		Outcome:    OutcomeSucceeded,
		Targets:    []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{"release": release},
	})
}

// RecordSoftwareUpdateRolledBack records the never-healthy window's
// rollback: the active version returned to the marker's previous, both
// releases named.
func (rec *Recorder) RecordSoftwareUpdateRolledBack(
	ctx context.Context, release, previousRelease string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionSoftwareUpdateRolledBack,
		Trigger:       InternalTrigger(InternalUpdateWatch),
		Outcome:       OutcomeFailed,
		OutcomeReason: "never-healthy-window",
		Targets:       []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{
			"release":          release,
			"previous_release": previousRelease,
		},
	})
}

// RecordSoftwareUpdateFailed records an attempt that ended without a
// switch: the release it aimed at, the classified reason, and the trigger by
// origin -- the desired-state revision when the control plane's pin failed
// to resolve, the consumer's own function when a local step did.
func (rec *Recorder) RecordSoftwareUpdateFailed(
	ctx context.Context, revision uint64, release, errorCode, errorMessage string, fromControlPlane bool,
) error {
	trigger := InternalTrigger(InternalUpdateConsumer)
	if fromControlPlane {
		trigger = DesiredStateRevisionTrigger(revision)
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionSoftwareUpdateFailed,
		Trigger:       trigger,
		Outcome:       OutcomeFailed,
		OutcomeReason: errorCode,
		Targets:       []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters:    map[string]any{"release": release, "error_code": errorCode, "error_message": errorMessage},
	})
}

// RecordSoftwareUpdatePruned records the removal of software versions no
// rollback can reach any more: the running release, the one kept for
// rollback, every version removed, the ones that could not be removed with
// their reasons, and the bytes freed.
func (rec *Recorder) RecordSoftwareUpdatePruned(
	ctx context.Context, release, keptRelease string, removed []string, notRemoved map[string]string, freedBytes int64,
) error {
	outcome := OutcomeSucceeded
	reason := ""
	if len(notRemoved) > 0 {
		outcome = OutcomeFailed
		reason = "software-version-not-removed"
	}
	return rec.prepareOrRecord(ctx, Record{
		Action:        ActionSoftwareUpdatePruned,
		Trigger:       InternalTrigger(InternalUpdateWatch),
		Outcome:       outcome,
		OutcomeReason: reason,
		Targets:       []Target{{Kind: TargetKindSoftwareUpdate, ID: release}},
		Parameters: map[string]any{
			"release":          release,
			"kept_release":     keptRelease,
			"removed_releases": removed,
			"not_removed":      notRemoved,
			"freed_bytes":      freedBytes,
		},
	})
}

// RecordSoftwareUpdateRestored records the survivor's restoration of the
// database from the pre-migration snapshot: the failed release's update is
// named, the release that restored is the running one, and the snapshot it
// came from is named -- the restoration is never silent.
func (rec *Recorder) RecordSoftwareUpdateRestored(
	ctx context.Context, failedRelease, snapshotName string,
) error {
	return rec.prepareOrRecord(ctx, Record{
		Action:  ActionSoftwareUpdateRestored,
		Trigger: InternalTrigger(InternalUpdateWatch),
		Outcome: OutcomeSucceeded,
		Targets: []Target{{Kind: TargetKindSoftwareUpdate, ID: failedRelease}},
		Parameters: map[string]any{
			"failed_release": failedRelease,
			"snapshot":       snapshotName,
		},
	})
}
