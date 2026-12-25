// Package maintenance runs the inference node's maintenance: a temporary
// state in which the node takes no work and stops what ran on it, without
// changing the desired state (docs/architecture/inference-node-maintenance.md).
//
// One Controller owns the state. The control plane (MaintenanceRequest on the
// management stream), the operator on the machine (onprem-ai-node
// maintenance) and the node's own shutdown all go through it, so the order of
// the steps and the record are one:
//
//  1. start: the record is written (entering-maintenance, with the grace
//     period's end), the downloads pause at once, and no new replica or job
//     starts; running replicas keep serving and jobs keep running.
//  2. the grace period: the controller waits for the running jobs, at most
//     until the grace period ends.
//  3. in maintenance: the jobs still running are stopped (CANCELLED,
//     stopped-for-maintenance), every replica is stopped, and the record
//     says in-maintenance.
//  4. end: the record is removed, the desired replicas start again and the
//     downloads continue. A stopped job is not run again.
//
// The record survives a restart: a node that starts in maintenance holds its
// replicas and downloads at once, and one that starts entering maintenance
// continues the grace period it had.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// defaultGracePeriod is how long replicas keep serving and jobs keep running
// after a start that names no grace period, and in a software update's
// maintenance. A machine shutdown gives none: the machine turns off.
const defaultGracePeriod = 3 * time.Minute

// maximumNoteCharacters is the length a note is cropped to, never refused.
const maximumNoteCharacters = 500

// The refusal codes of a MaintenanceResult. Contract vocabulary.
const (
	codeAlreadyStarted         = "maintenance-already-started"
	codeNotStarted             = "maintenance-not-started"
	codeEndedBySoftwareUpdate  = "maintenance-ended-by-software-update"
	codeInvalidRequest         = "maintenance-invalid-request"
	codeNotPersisted           = "maintenance-not-persisted"
	maximumGracePeriodAccepted = 24 * time.Hour
)

// store is the node's database, where the maintenance is kept with its audit
// record, in one transaction.
type store interface {
	Maintenance(ctx context.Context) (*state.MaintenanceRecord, error)
	SetMaintenance(ctx context.Context, record state.MaintenanceRecord, auditRecord *audit.PreparedRecord) error
	ClearMaintenance(ctx context.Context, auditRecord *audit.PreparedRecord) error
}

// auditRecorder prepares the audit record of each change; nil records none
// (the tests).
type auditRecorder interface {
	Prepare(record audit.Record) (audit.PreparedRecord, error)
}

// replicas are the node's replicas as the maintenance holds them. The hold
// is recorded under the controller's lock, in the order the record changes,
// and applied outside it: each apply uses the hold in force when it begins,
// so the last hold recorded is the last applied.
type replicas interface {
	HoldForMaintenance(hold reconciliation.MaintenanceHold)
	ApplyMaintenanceHold(ctx context.Context) error
}

// downloads are the node's model downloads.
type downloads interface {
	PauseDownloads()
	ResumeDownloads()
}

// jobs are the replica jobs.
type jobs interface {
	WaitForRunningJobs(ctx context.Context) error
	StopAll(ctx context.Context, cancellation *platformv1.ErrorDetail) error
}

// Dependencies are what the controller acts on.
type Dependencies struct {
	// InferenceNodeID names the node in its audit records.
	InferenceNodeID string
	Store           store
	Audit           auditRecorder
	Replicas        replicas
	Downloads       downloads
	// Jobs is nil on a node that runs no container runtime.
	Jobs jobs
	// JobCancellation names why a job was stopped, with the maintenance's
	// reason (replicajobs.MaintenanceCancellation).
	JobCancellation func(reason string) *platformv1.ErrorDetail
	Logger          *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Changed is called after every change of the maintenance, so the node
	// reports it to the control plane at once. Nil calls nothing.
	Changed func()
	// Entered is called, on its own goroutine, once the node is in
	// maintenance after a grace period: a software update waiting for it
	// switches then. Nil calls nothing.
	Entered func()
	// Ended is called, on its own goroutine, after an operator ended the
	// maintenance: a software update that waited in it starts its own
	// maintenance then, so it is not left waiting. Nil calls nothing.
	Ended func()
	// Report logs a failure no operator action fixes and writes its error
	// report (errorreports.RecordUnexpectedException). Nil only logs (tests).
	Report func(ctx context.Context, err error)
}

// StartForUpdate puts the node into maintenance for its software update to
// release, unless it is in maintenance already, and answers whether it is in
// maintenance now (the update may switch). A maintenance an operator started
// stays as it is: the update switches once it is in it, without a grace period
// of its own, and leaves it in place afterwards.
func (c *Controller) StartForUpdate(ctx context.Context, release string) (bool, error) {
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return false, err
	}
	if existing != nil {
		return existing.Phase == state.MaintenancePhaseIn, nil
	}
	if _, refusal := c.start(ctx, state.MaintenanceReasonSoftwareUpdate,
		Requester{Kind: state.MaintenanceRequesterNodeAutomatic},
		"software update to "+release, defaultGracePeriod); refusal != nil {
		return false, errors.New(refusal.GetMessage())
	}
	return false, nil
}

// EndForUpdate ends a maintenance the node's software update started: the
// update switched and its release is healthy, it rolled back, it failed
// before the switch, or no update is pending. A maintenance for any other
// reason stays.
func (c *Controller) EndForUpdate(ctx context.Context) error {
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return err
	}
	if existing == nil || existing.Reason != state.MaintenanceReasonSoftwareUpdate {
		return nil
	}
	return c.end(ctx, nil)
}

// Requester is who starts a maintenance.
type Requester struct {
	// Kind is one of the state.MaintenanceRequester constants.
	Kind string
	// Value is the control plane's request id, or the local user name.
	Value string
}

// Controller owns the node's maintenance.
//
// The maintenance's work (the grace period's wait, then stopping the jobs and
// replicas) runs on one goroutine with one cancel. mu guards the record's
// changes, the replicas' hold and the work handle, and is never held across
// slow work, so an end is answered while the node still stops its models: it
// clears the record, records the None hold and cancels the work under mu,
// without waiting for the work. The work records the Stopped hold only after
// it rechecked the record under mu, so the hold recorded last is always the
// record's, and the reconciler applies the hold in force when each apply
// begins. The downloads follow the record the same way (syncDownloads).
type Controller struct {
	dependencies Dependencies
	mu           sync.Mutex
	// life ends when the controller closes or a shutdown takes over: a
	// replica stop of the work under way gives up then, and only then.
	life     context.Context
	stopLife context.CancelFunc
	// downloadsMu orders the downloads' pause and resume: each sets them to
	// what the record says when it holds the lock.
	downloadsMu sync.Mutex
	// cancelWork ends the running work early; workDone closes when it has
	// returned. Both nil while no work runs.
	cancelWork context.CancelFunc
	workDone   chan struct{}
	// group joins the work goroutine (Close).
	group sync.WaitGroup
}

// New builds the controller.
func New(dependencies Dependencies) *Controller {
	if dependencies.Logger == nil {
		dependencies.Logger = slog.Default()
	}
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	life, stopLife := context.WithCancel(context.Background())
	return &Controller{dependencies: dependencies, life: life, stopLife: stopLife}
}

// Resume applies the stored maintenance at the node's start, before the
// replicas are reconciled: in maintenance, every replica stays stopped and
// the downloads paused; entering maintenance, the grace period continues
// where it was. A maintenance a machine shutdown started ends here: the node
// is up again.
func (c *Controller) Resume(ctx context.Context) error {
	record, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return err
	}
	if record == nil {
		return nil
	}
	if record.Reason == state.MaintenanceReasonMachineShutdown {
		c.dependencies.Logger.Info("the inference node started again after its shutdown; its maintenance for the shutdown ends")
		return c.end(ctx, nil)
	}
	c.dependencies.Downloads.PauseDownloads()
	if record.Phase == state.MaintenancePhaseIn {
		c.dependencies.Replicas.HoldForMaintenance(reconciliation.MaintenanceHoldStopped)
		return c.dependencies.Replicas.ApplyMaintenanceHold(ctx)
	}
	c.dependencies.Replicas.HoldForMaintenance(reconciliation.MaintenanceHoldNoNewWork)
	if err := c.dependencies.Replicas.ApplyMaintenanceHold(ctx); err != nil {
		return err
	}
	ends := c.dependencies.Now()
	if record.GracePeriodEndsAt != nil {
		ends = *record.GracePeriodEndsAt
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startWorkLocked(ends, record.Reason)
	return nil
}

// Current answers the node's maintenance as the contract reports it.
func (c *Controller) Current(ctx context.Context) (*platformv1.NodeMaintenance, error) {
	record, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return nil, err
	}
	return toProtobuf(record), nil
}

// Start enters maintenance with the reason operator-requested. gracePeriod
// nil is the default.
func (c *Controller) Start(ctx context.Context, requester Requester, note string, gracePeriod *time.Duration) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
	grace := defaultGracePeriod
	if gracePeriod != nil {
		grace = *gracePeriod
	}
	return c.start(ctx, state.MaintenanceReasonOperatorRequested, requester, note, grace)
}

// StartForShutdown stops every replica and job at once because the machine
// shuts down: there is no grace period left to give. Without a maintenance it
// enters one with the reason machine-shutdown, which the next start ends. An
// operator's or an update's maintenance that is still in its grace period is
// entered now and keeps its reason, so it stays after the restart; one the
// node is in already has nothing left to stop. The stop runs on the caller's
// goroutine and ctx bounds it: what has not stopped when ctx ends is left to
// the machine's shutdown, and the error says so.
func (c *Controller) StartForShutdown(ctx context.Context) error {
	// The shutdown takes over from a grace period's work: the work gives up
	// (its replica stop too) and is not waited for, so ctx bounds the whole
	// stop. Its goroutine ends on its own; Close joins it.
	c.stopLife()
	c.cancelRunningWork()
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return err
	}
	reason := state.MaintenanceReasonMachineShutdown
	switch {
	case existing == nil:
		c.mu.Lock()
		_, refusal := c.recordStartLocked(ctx, reason,
			Requester{Kind: state.MaintenanceRequesterNodeAutomatic}, "", 0)
		c.mu.Unlock()
		if refusal != nil {
			return errors.New(refusal.GetMessage())
		}
	case existing.Phase == state.MaintenancePhaseEntering:
		reason = existing.Reason
	default:
		return nil
	}
	// The downloads pause beside the stop, not before it: a pause can wait
	// for a file hash, and the models stop first.
	c.group.Add(1)
	go func() {
		defer c.group.Done()
		c.syncDownloads(context.WithoutCancel(ctx))
	}()
	return c.enterMaintenance(ctx, ctx, reason)
}

// start records a new maintenance and starts its work.
func (c *Controller) start(ctx context.Context, reason string, requester Requester, note string,
	grace time.Duration,
) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
	if grace < 0 || grace > maximumGracePeriodAccepted {
		return nil, &platformv1.ErrorDetail{Code: codeInvalidRequest, Message: fmt.Sprintf(
			"The maintenance was not started: the grace period %s is outside 0 seconds to %s.",
			grace, maximumGracePeriodAccepted)}
	}
	c.mu.Lock()
	record, refusal := c.recordStartLocked(ctx, reason, requester, note, grace)
	if refusal != nil {
		c.mu.Unlock()
		return record, refusal
	}
	c.startWorkLocked(record.GetGracePeriodEndsAt().AsTime(), reason)
	// The answer does not wait for the pause or the hold: a download's file
	// hash or a reconcile under way can take minutes. The hold is recorded
	// already, so every apply from now on starts nothing new.
	c.group.Add(1)
	go func() {
		defer c.group.Done()
		// Bounded by the controller's life: a shutdown or Close ends it.
		c.holdForStart(c.life)
	}()
	c.mu.Unlock()
	return record, nil
}

// holdForStart pauses the downloads and lets no new replica start, outside
// the controller's lock: both can take their time (a download's file hash, a
// replica's drain), and an end meanwhile is answered.
func (c *Controller) holdForStart(ctx context.Context) {
	c.syncDownloads(ctx)
	if err := c.dependencies.Replicas.ApplyMaintenanceHold(ctx); err != nil && ctx.Err() == nil {
		c.report(ctx, fmt.Errorf("could not hold the replicas for the maintenance: %w", err))
	}
}

// syncDownloads sets the downloads to what the record says, under
// downloadsMu: paused while a maintenance exists, running otherwise. A start
// and an end that run side by side both end as the record says, whichever
// takes the lock last.
func (c *Controller) syncDownloads(ctx context.Context) {
	c.downloadsMu.Lock()
	defer c.downloadsMu.Unlock()
	record, err := c.dependencies.Store.Maintenance(context.WithoutCancel(ctx))
	if err != nil {
		c.report(ctx, fmt.Errorf("could not read the maintenance to pause or resume the downloads: %w", err))
		return
	}
	if record == nil {
		c.dependencies.Downloads.ResumeDownloads()
		return
	}
	c.dependencies.Downloads.PauseDownloads()
}

// report logs a failure and writes its error report.
func (c *Controller) report(ctx context.Context, err error) {
	c.dependencies.Logger.Error("the inference node's maintenance failed", "error", err.Error())
	if c.dependencies.Report != nil {
		c.dependencies.Report(context.WithoutCancel(ctx), err)
	}
}

// recordStartLocked writes a new maintenance in its grace period and records
// the hold that lets no new replica start (the caller pauses the downloads
// and applies the hold); a refusal (with the maintenance in force) when one
// exists already. The caller holds mu.
func (c *Controller) recordStartLocked(ctx context.Context, reason string, requester Requester, note string,
	grace time.Duration,
) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return nil, notPersisted(err)
	}
	if existing != nil {
		next := "End that maintenance first to start another."
		if existing.Reason == state.MaintenanceReasonSoftwareUpdate {
			next = "Its software update ends that maintenance itself once it is installed."
		}
		return toProtobuf(existing), &platformv1.ErrorDetail{Code: codeAlreadyStarted, Message: fmt.Sprintf(
			"The inference node is %s %s since %s. %s",
			phaseWords(existing.Phase), reasonWords(existing.Reason),
			existing.ChangedAt.UTC().Format("2006-01-02 15:04:05 UTC"), next)}
	}
	now := c.dependencies.Now()
	ends := now.Add(grace)
	record := state.MaintenanceRecord{
		Phase: state.MaintenancePhaseEntering, Reason: reason, Note: cropNote(note),
		RequesterKind: requester.Kind, RequesterValue: requester.Value,
		GracePeriodEndsAt: &ends, ChangedAt: now,
	}
	auditRecord, err := c.prepareAudit(audit.ActionMaintenanceStarted, record)
	if err != nil {
		return nil, notPersisted(err)
	}
	if err := c.dependencies.Store.SetMaintenance(ctx, record, auditRecord); err != nil {
		return nil, notPersisted(err)
	}
	c.dependencies.Logger.Info("the inference node enters maintenance",
		"reason", reason, "requester_kind", requester.Kind, "grace_period", grace.String())
	c.dependencies.Replicas.HoldForMaintenance(reconciliation.MaintenanceHoldNoNewWork)
	c.changed()
	return toProtobuf(&record), nil
}

// startWorkLocked runs the maintenance's work on its own goroutine: it waits
// for the running jobs at most until ends, then stops what still runs. The
// caller holds mu.
func (c *Controller) startWorkLocked(ends time.Time, reason string) {
	workContext, cancel := context.WithCancel(c.life)
	done := make(chan struct{})
	c.cancelWork, c.workDone = cancel, done
	c.group.Add(1)
	go func() {
		defer c.group.Done()
		defer close(done)
		defer cancel()
		graceContext, graceEnded := context.WithDeadline(workContext, ends)
		defer graceEnded()
		if c.dependencies.Jobs != nil {
			// Ends with the last job or the grace period, whichever is
			// first; an end of maintenance during it cancels the wait.
			_ = c.dependencies.Jobs.WaitForRunningJobs(graceContext)
		}
		// Replicas serve to the end of the grace period even when no job
		// held it up.
		<-graceContext.Done()
		if workContext.Err() != nil {
			return // the maintenance ended, or the node stops
		}
		// A database that could not be read or written leaves the node entering
		// its maintenance, and an update waiting for it: it is tried again until
		// the node is in maintenance, or the maintenance ended. One report covers
		// the streak.
		delay := enterRetryDelay
		for reported := false; ; {
			err := c.enterMaintenance(workContext, c.life, reason)
			if err != nil && c.life.Err() == nil && !reported {
				reported = true
				c.report(workContext, fmt.Errorf("could not stop everything for the maintenance: %w", err))
			}
			if !errors.Is(err, errNotEntered) {
				return
			}
			select {
			case <-workContext.Done():
				return // the maintenance ended, or the node stops
			case <-time.After(delay):
			}
			delay = min(2*delay, enterRetryMaximumDelay)
		}
	}()
}

// stopWork cancels the running work and returns once it has given up. The
// caller does not hold mu.
func (c *Controller) stopWork() {
	if done := c.cancelRunningWork(); done != nil {
		<-done
	}
}

// cancelRunningWork cancels the running work without waiting for it, and
// answers its done channel (nil when none runs). A stop under way gives up at
// its next step; an end does not wait for it.
func (c *Controller) cancelRunningWork() chan struct{} {
	c.mu.Lock()
	cancel, done := c.takeWorkLocked()
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return done
}

// takeWorkLocked hands over the running work's handle and forgets it. The
// caller holds mu.
func (c *Controller) takeWorkLocked() (context.CancelFunc, chan struct{}) {
	cancel, done := c.cancelWork, c.workDone
	c.cancelWork, c.workDone = nil, nil
	return cancel, done
}

// errNotEntered: the node's database refused the step into maintenance, so the
// node is still entering it.
var errNotEntered = errors.New("the inference node could not record that it is in maintenance")

// enterRetryDelay is the first wait before the step into maintenance is tried
// again; it doubles up to enterRetryMaximumDelay.
const (
	enterRetryDelay        = 5 * time.Second
	enterRetryMaximumDelay = time.Minute
)

// enterMaintenance stops what still runs and records in-maintenance, unless
// the maintenance ended meanwhile. The jobs stop first (a job's container is
// on its replica's network); the replicas then stop under the Stopped hold,
// which is set only after the record was rechecked under mu, so an end that
// cleared it first wins. ctx bounds the stop; the record is written whatever
// ctx says, so a shutdown records what it began.
//
// stopContext bounds the replicas' stop: the shutdown's deadline, or the
// controller's life for the grace period's work. It is never the work's own
// cancel: an end during the stop lets it finish, and the end's apply, which
// follows, starts the replicas again.
func (c *Controller) enterMaintenance(ctx, stopContext context.Context, reason string) error {
	var failures []error
	if c.dependencies.Jobs != nil {
		if err := c.dependencies.Jobs.StopAll(ctx, c.dependencies.JobCancellation(reason)); err != nil {
			failures = append(failures, err)
		}
	}
	c.mu.Lock()
	record, err := c.dependencies.Store.Maintenance(context.WithoutCancel(ctx))
	if err != nil {
		c.mu.Unlock()
		return errors.Join(append(failures, errNotEntered, err)...)
	}
	if record == nil || record.Phase != state.MaintenancePhaseEntering {
		c.mu.Unlock()
		// Ended while the node stopped its jobs: the replicas keep running.
		return errors.Join(failures...)
	}
	record.Phase = state.MaintenancePhaseIn
	record.GracePeriodEndsAt = nil
	record.ChangedAt = c.dependencies.Now()
	auditRecord, err := c.prepareAudit(audit.ActionMaintenanceEntered, *record)
	if err != nil {
		failures = append(failures, err)
	}
	if err := c.dependencies.Store.SetMaintenance(context.WithoutCancel(ctx), *record, auditRecord); err != nil {
		c.mu.Unlock()
		return errors.Join(append(failures, errNotEntered, err)...)
	}
	// Recorded with the record, under mu: an end clears both after this, so
	// its None is the last hold set, and the last applied.
	c.dependencies.Replicas.HoldForMaintenance(reconciliation.MaintenanceHoldStopped)
	c.mu.Unlock()
	c.dependencies.Logger.Info("the inference node is in maintenance; it stops its replicas", "reason", reason)
	c.changed()
	if err := c.dependencies.Replicas.ApplyMaintenanceHold(stopContext); err != nil {
		failures = append(failures, fmt.Errorf("could not stop the replicas for the maintenance: %w", err))
	}
	if c.dependencies.Entered != nil {
		go c.dependencies.Entered()
	}
	return errors.Join(failures...)
}

// End ends the maintenance: the node takes work again. endedBy is who asked,
// recorded in the node's audit record of the end.
func (c *Controller) End(ctx context.Context, endedBy Requester) (*platformv1.NodeMaintenance, *platformv1.ErrorDetail) {
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		return nil, notPersisted(err)
	}
	if existing == nil {
		return toProtobuf(nil), &platformv1.ErrorDetail{Code: codeNotStarted,
			Message: "The inference node is not in maintenance: it takes work."}
	}
	if existing.Reason == state.MaintenanceReasonSoftwareUpdate {
		return toProtobuf(existing), &platformv1.ErrorDetail{Code: codeEndedBySoftwareUpdate,
			Message: "The inference node is in maintenance for its software update, which ends it by itself."}
	}
	if err := c.end(ctx, &endedBy); err != nil {
		if errors.Is(err, errEndedBySoftwareUpdate) {
			current, _ := c.dependencies.Store.Maintenance(ctx)
			return toProtobuf(current), &platformv1.ErrorDetail{Code: codeEndedBySoftwareUpdate,
				Message: "The inference node is in maintenance for its software update, which ends it by itself."}
		}
		return toProtobuf(existing), notPersisted(err)
	}
	if c.dependencies.Ended != nil {
		go c.dependencies.Ended()
	}
	// When it ended, on the node's clock: the control plane orders this answer
	// and the node's snapshots by it.
	answer := toProtobuf(nil)
	answer.ChangedAt = timestamppb.New(c.dependencies.Now())
	return answer, nil
}

// errEndedBySoftwareUpdate: an operator's end found the software update's
// maintenance in force (it began after the end's first check).
var errEndedBySoftwareUpdate = errors.New("the maintenance belongs to the software update")

// end removes the record, then cancels the running work and lets the
// replicas and downloads run. It waits for neither the work nor the
// replicas: the record is cleared and the None hold recorded under mu, so the
// work records nothing more, and the replicas' start follows on its own
// goroutine, after a stop still under way (the reconciler applies the hold in
// force when each apply begins). A failure changes nothing: the work goes on.
// endedBy nil is the node's own end (the software update's).
func (c *Controller) end(ctx context.Context, endedBy *Requester) error {
	c.mu.Lock()
	existing, err := c.dependencies.Store.Maintenance(ctx)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if endedBy != nil && existing != nil && existing.Reason == state.MaintenanceReasonSoftwareUpdate {
		c.mu.Unlock()
		return errEndedBySoftwareUpdate
	}
	var auditRecord *audit.PreparedRecord
	if existing != nil {
		ended := *existing
		if endedBy != nil {
			// The audit record of the end names who ended it, not who started it.
			ended.RequesterKind, ended.RequesterValue = endedBy.Kind, endedBy.Value
		} else {
			ended.RequesterKind, ended.RequesterValue = state.MaintenanceRequesterNodeAutomatic, ""
		}
		if auditRecord, err = c.prepareAudit(audit.ActionMaintenanceEnded, ended); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	if err := c.dependencies.Store.ClearMaintenance(ctx, auditRecord); err != nil {
		c.mu.Unlock()
		return err
	}
	c.dependencies.Replicas.HoldForMaintenance(reconciliation.MaintenanceHoldNone)
	cancel, _ := c.takeWorkLocked()
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.dependencies.Logger.Info("the inference node's maintenance ended; it takes work again")
	c.changed()
	// The downloads and the replicas' start can wait for a pause or a stop
	// still under way; the end does not wait with them.
	c.group.Add(1)
	go func() {
		defer c.group.Done()
		background := context.WithoutCancel(ctx)
		c.syncDownloads(background)
		if err := c.dependencies.Replicas.ApplyMaintenanceHold(background); err != nil {
			c.report(background, fmt.Errorf("could not start the replicas again after the maintenance: %w", err))
		}
	}()
	return nil
}

// Close ends the running work without entering maintenance, and returns once
// it has ended: the node is stopping, and its next start continues the grace
// period from the record.
func (c *Controller) Close() {
	c.stopLife()
	c.stopWork()
	c.group.Wait()
}

// prepareAudit prepares the audit record of one change of the maintenance;
// nil when the controller records none.
func (c *Controller) prepareAudit(action audit.Action, record state.MaintenanceRecord) (*audit.PreparedRecord, error) {
	if c.dependencies.Audit == nil {
		return nil, nil
	}
	parameters := map[string]any{
		"reason":          record.Reason,
		"note":            record.Note,
		"requester_kind":  record.RequesterKind,
		"requester_value": record.RequesterValue,
	}
	if record.GracePeriodEndsAt != nil {
		parameters["grace_period_ends_at"] = record.GracePeriodEndsAt.UTC().Format(time.RFC3339)
	}
	prepared, err := c.dependencies.Audit.Prepare(audit.Record{
		Action:     action,
		Trigger:    audit.InternalTrigger(audit.InternalMaintenance),
		Outcome:    audit.OutcomeSucceeded,
		Targets:    []audit.Target{{Kind: audit.TargetKindInferenceNode, ID: c.dependencies.InferenceNodeID}},
		Parameters: parameters,
	})
	if err != nil {
		return nil, fmt.Errorf("could not prepare the audit record of %s: %w", action, err)
	}
	return &prepared, nil
}

func (c *Controller) changed() {
	if c.dependencies.Changed != nil {
		c.dependencies.Changed()
	}
}

func notPersisted(err error) *platformv1.ErrorDetail {
	return &platformv1.ErrorDetail{Code: codeNotPersisted, Message: fmt.Sprintf(
		"The inference node could not read or record its maintenance in its database: %s. Nothing was changed; "+
			"check the free space and the permissions of the node's data directory, then try again.", err)}
}

func cropNote(note string) string {
	if utf8.RuneCountInString(note) <= maximumNoteCharacters {
		return note
	}
	runes := []rune(note)
	return string(runes[:maximumNoteCharacters-1]) + "…"
}

// reasonWords is a maintenance reason in operator words.
func reasonWords(reason string) string {
	switch reason {
	case state.MaintenanceReasonOperatorRequested:
		return "requested by an operator"
	case state.MaintenanceReasonSoftwareUpdate:
		return "for its software update"
	case state.MaintenanceReasonMachineShutdown:
		return "because its machine shut down"
	}
	return "for a reason this release does not name"
}

func phaseWords(phase string) string {
	if phase == state.MaintenancePhaseIn {
		return "in maintenance"
	}
	return "entering maintenance"
}

// toProtobuf is the stored maintenance as the contract reports it; nil is a
// node that accepts work.
func toProtobuf(record *state.MaintenanceRecord) *platformv1.NodeMaintenance {
	if record == nil {
		return &platformv1.NodeMaintenance{Phase: platformv1.MaintenancePhase_MAINTENANCE_PHASE_ACCEPTING_WORK}
	}
	maintenance := &platformv1.NodeMaintenance{
		Phase:     platformv1.MaintenancePhase_MAINTENANCE_PHASE_IN_MAINTENANCE,
		Reason:    reasonToProtobuf(record.Reason),
		Note:      record.Note,
		Requester: requesterToProtobuf(record.RequesterKind, record.RequesterValue),
		ChangedAt: timestamppb.New(record.ChangedAt),
	}
	if record.Phase == state.MaintenancePhaseEntering {
		maintenance.Phase = platformv1.MaintenancePhase_MAINTENANCE_PHASE_ENTERING_MAINTENANCE
		if record.GracePeriodEndsAt != nil {
			maintenance.GracePeriodEndsAt = timestamppb.New(*record.GracePeriodEndsAt)
		}
	}
	return maintenance
}

func reasonToProtobuf(reason string) platformv1.MaintenanceReason {
	switch reason {
	case state.MaintenanceReasonOperatorRequested:
		return platformv1.MaintenanceReason_MAINTENANCE_REASON_OPERATOR_REQUESTED
	case state.MaintenanceReasonSoftwareUpdate:
		return platformv1.MaintenanceReason_MAINTENANCE_REASON_SOFTWARE_UPDATE
	case state.MaintenanceReasonMachineShutdown:
		return platformv1.MaintenanceReason_MAINTENANCE_REASON_MACHINE_SHUTDOWN
	}
	return platformv1.MaintenanceReason_MAINTENANCE_REASON_UNSPECIFIED
}

func requesterToProtobuf(kind, value string) *platformv1.MaintenanceRequester {
	switch kind {
	case state.MaintenanceRequesterControlPlaneRequest:
		return &platformv1.MaintenanceRequester{Requester: &platformv1.MaintenanceRequester_ControlPlaneRequest{
			ControlPlaneRequest: &platformv1.ControlPlaneMaintenanceRequest{RequestId: value}}}
	case state.MaintenanceRequesterNodeCommandUser:
		return &platformv1.MaintenanceRequester{Requester: &platformv1.MaintenanceRequester_NodeCommandUser{NodeCommandUser: value}}
	case state.MaintenanceRequesterNodeAutomatic:
		return &platformv1.MaintenanceRequester{Requester: &platformv1.MaintenanceRequester_NodeAutomatic{
			NodeAutomatic: &platformv1.NodeAutomaticMaintenance{}}}
	}
	return nil
}

// Handle answers one MaintenanceRequest from the control plane.
func (c *Controller) Handle(ctx context.Context, request *platformv1.MaintenanceRequest) *platformv1.MaintenanceResult {
	result := &platformv1.MaintenanceResult{RequestId: request.GetRequestId()}
	switch command := request.GetCommand().(type) {
	case *platformv1.MaintenanceRequest_Start:
		var grace *time.Duration
		if command.Start.GetGracePeriod() != nil {
			value := command.Start.GetGracePeriod().AsDuration()
			grace = &value
		}
		result.Maintenance, result.Error = c.Start(ctx,
			Requester{Kind: state.MaintenanceRequesterControlPlaneRequest, Value: request.GetRequestId()},
			command.Start.GetNote(), grace)
	case *platformv1.MaintenanceRequest_End:
		result.Maintenance, result.Error = c.End(ctx,
			Requester{Kind: state.MaintenanceRequesterControlPlaneRequest, Value: request.GetRequestId()})
	default:
		result.Error = &platformv1.ErrorDetail{Code: codeInvalidRequest,
			Message: "The maintenance request names no command: start or end."}
	}
	if result.Maintenance == nil {
		if current, err := c.Current(ctx); err == nil {
			result.Maintenance = current
		}
	}
	return result
}
