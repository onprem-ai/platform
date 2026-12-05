package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/bootrecord"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// NoticePhase is the stable phase vocabulary of a software-update notice.
const (
	noticePhaseDownloading = "downloading"
	noticePhaseVerifying   = "verifying"
	noticePhaseInstalling  = "installing"
	noticePhaseSwitching   = "switching"
	noticePhaseHealthy     = "healthy"
	noticePhaseRolledBack  = "rolled-back"
	noticePhaseFailed      = "failed"
)

// attemptRecorder is the audit ledger's surface the update lifecycle uses:
// the six rows of one attempt, satisfied by the composition's real
// *audit.Recorder and by the tests' capturing fake.
type attemptRecorder interface {
	RecordSoftwareUpdatePinned(ctx context.Context, revision uint64, release, manifestSHA256 string) error
	RecordSoftwareUpdateInstalled(ctx context.Context, release, previousRelease string) error
	RecordSoftwareUpdateSwitched(ctx context.Context, release, previousRelease string) error
	RecordSoftwareUpdateHealthy(ctx context.Context, release string) error
	RecordSoftwareUpdateRolledBack(ctx context.Context, release, previousRelease string) error
	RecordSoftwareUpdateFailed(ctx context.Context, revision uint64, release, errorCode, errorMessage string, fromControlPlane bool) error
	RecordSoftwareUpdatePruned(ctx context.Context, release, keptRelease string, removed []string, notRemoved map[string]string, freedBytes int64) error
}

// Consumer is the desired-state path of the software update, driving the
// same executor the CLI command drives (the operator-surface rule — one
// implementation, two paths). It resolves the pin from an accepted desired
// state, and when the pin names a version other than the running one it
// downloads by digest, installs side by side, and switches by exiting; the
// composition restarts the process through the same graceful shutdown a
// manual stop runs, the service manager starts the node again from the new
// version, and the reconnecting NodeHello naming the pinned version is the
// completion signal. Progress rides software-update notices; an expected
// failure (network, unpublish) is a notice with its operator wording and the
// node keeps running and reconciling its current version; an unexpected
// failure (a digest mismatch on the distribution service) is returned to the
// composition for the error-report path. The pin never gates the revision's
// reconciliation result: a switch skips resource reconciliation for the
// revision because the new version re-applies the same revision after the
// restart, and a failed switch leaves the revision to reconcile normally.
type Consumer struct {
	// Executor is the shared executor (install root, cache, target).
	Executor *Executor
	// DataDirectory is the node's data directory, where the boot records
	// the surviving reader reads live.
	DataDirectory string
	// Recorder is the node's audit ledger: every transition of one update
	// attempt writes its row -- pinned attributed to the desired-state
	// revision that carried the pin, the rest to this package's own
	// functions. Nil in the one-shot CLI process, which records nothing
	// today; every long-running node passes the composition's recorder.
	Recorder attemptRecorder
	// Logger is where a ledger row that cannot be written is reported:
	// the failure never blocks the update (the ledger is the trail, not
	// the machinery) but it is never swallowed either. Nil means the
	// discarding sink (the one-shot CLI process).
	Logger *slog.Logger
	// RunningVersion is the release this process runs from — the active
	// install, resolved from the version directory the current symlink
	// names, falling back to the compiled identity for development trees.
	RunningVersion version.ReleaseVersion
	// EmitNotice carries one progress line to the operator surface; the
	// composition wires it to the node-events outbox with the revision and the
	// id of the software update request the notice belongs to ("" when the
	// node knows none).
	EmitNotice func(ctx context.Context, revision uint64, softwareUpdateRequestID, phase, message string)
	// Restart asks the process to stop gracefully so the service manager
	// starts the node again; the composition wires it to the same shutdown
	// path a manual stop runs.
	Restart func(reason string)
	// ReportUnexpected is the error-report seam for the surviving reader:
	// after a rollback, the watch reads the failed release's boot record
	// and the finding -- a startup that failed, a startup that completed
	// but never became healthy, or a release that never wrote a record at
	// all -- becomes one report. Nil in the one-shot CLI process.
	ReportUnexpected func(err error)
	// SoftwareUpdateNoticesStored reports whether the control plane has
	// stored every software update notice this node sent (its rolled-back
	// notice included). Until then a pin for the release the node rolled
	// back from is the control plane's old pin, sent before it heard of the
	// rollback, and is not taken; afterwards the control plane decides alone.
	// Nil: the node keeps no record of a rollback.
	SoftwareUpdateNoticesStored func(ctx context.Context) (bool, error)
	// ReportUpdateFailure writes the error report of an update that stopped
	// on a failure the update itself must report so its notice can name the
	// report: a failed answer from the machine's root updater. It returns the
	// report's id, "" when none was written. Nil returns the failure to the
	// caller, whose own report path writes it.
	ReportUpdateFailure func(err error) string
	// RootPrograms is where this machine keeps the programs that run as
	// root and the files the update asks the root updater through. The zero
	// value is a machine with none (macOS), where an update asks nothing.
	RootPrograms RootProgramsUpdate
	// Maintenance puts the node into maintenance before a switch that needs
	// it, and ends it after. Nil: a pin that needs maintenance fails without
	// a switch (the one-shot CLI process).
	Maintenance updateMaintenance
	// SwitchSettled is called once a pending switch has settled: the
	// switched-to release is healthy, or it rolled back (restarting is true:
	// the process restarts into the previous release). It is not called when
	// no switch was pending: an update's maintenance then belongs to a pin
	// that waits, and the first desired state decides (the pin in force
	// takes it over; a withdrawn pin ends it). Nil calls nothing.
	SwitchSettled func(restarting bool)

	// handleMu serializes HandlePin: the desired-state loop and a
	// maintenance that was entered both run it.
	handleMu sync.Mutex
	// waiting is the pin installed and waiting for the node to be in
	// maintenance before it switches; nil when none waits. Guarded by
	// handleMu.
	waiting *pinWaiting
	// switched is set once this process switched to a release and asked to
	// restart: every later pin waits for the restart. Guarded by handleMu.
	switched bool
}

// pinWaiting is a pin that waits for the node's maintenance, with the
// desired-state revision that carried it and the release's manifest, which
// the switch needs (its programs that run as root).
type pinWaiting struct {
	revision uint64
	pin      Pin
	manifest *manifest
}

// updateMaintenance is the node's maintenance as a software update uses it.
type updateMaintenance interface {
	StartForUpdate(ctx context.Context, release string) (bool, error)
	EndForUpdate(ctx context.Context) error
}

// HandlePin resolves one desired state's release pin. It returns whether a
// version switch was initiated (the caller skips resource reconciliation for
// the revision: the new version re-applies it after the restart) and an
// unexpected failure for the error-report path. A pin equal to the running
// version is already satisfied; an absent pin is no update requested. A pin
// older than the running version is an earlier update this node has moved
// past (it was reinstalled, or updated by hand, on a newer release), never a
// request to go back: it is satisfied too, and the node stays on what it runs.
func (c *Consumer) HandlePin(ctx context.Context, revision uint64, pin Pin) (bool, error) {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	return c.handlePinLocked(ctx, revision, pin)
}

// handlePinLocked is HandlePin under handleMu.
func (c *Consumer) handlePinLocked(ctx context.Context, revision uint64, pin Pin) (bool, error) {
	if c.switched {
		// The process restarts into the switched release: its start handles
		// the pin in force.
		return true, nil
	}
	if ctx.Err() != nil {
		// The process stops: no failure of the update; the next start handles
		// the pin in force.
		return false, nil //nolint:nilerr // a stopping process is no update failure; the next start retries
	}
	// A pin's identity includes its request id: a notice must carry the id of the
	// request it reports on, so the same version asked again is a new pin.
	if c.waiting != nil && c.waiting.pin != pin {
		// The pin that waited for maintenance is replaced or withdrawn: its
		// maintenance ends, and the new pin (if any) is handled below.
		c.endWaitingUpdate(ctx)
	} else if c.waiting == nil && (pin.Version.IsZero() || pin.Version == c.RunningVersion) {
		// No pin waits in this process (a restart forgets it): an update's
		// maintenance left from before ends when no update needs it.
		c.endUpdateMaintenance(ctx)
	}
	if skip := c.skipRolledBack(ctx, pin); skip {
		c.endUpdateMaintenance(ctx)
		return false, nil
	}
	if pin.Version.IsZero() {
		return false, nil
	}
	if err := validatePin(pin); err != nil {
		c.recordFailed(ctx, revision, pin, err)
		return false, err
	}
	if pin.Version == c.RunningVersion {
		// The active install already is the pinned release: satisfied. Its
		// pending-switch watch ends the update's maintenance.
		return false, nil
	}
	if !c.RunningVersion.IsZero() && c.RunningVersion.Newer(pin.Version) {
		c.ledgerLogger().Info("the software update pin names an older release than this inference node runs; it stays on its release",
			"pinned", pin.Version.Exact(), "running", c.RunningVersion.Exact())
		return false, nil
	}
	if c.waiting != nil && c.waiting.pin == pin {
		// Installed already, and waiting for the node's maintenance: only the
		// maintenance is asked again.
		return c.switchWhenInMaintenance(ctx, revision, pin, nil)
	}
	c.recordPinned(ctx, revision, pin)
	c.notice(ctx, revision, pin.SoftwareUpdateRequestID, noticePhaseDownloading,
		fmt.Sprintf("Updating this inference node's software to %s; downloading the release by its digest", pin.Version.Exact()))
	// The executor's per-file progress is one process's one path (the CLI
	// runs in its own process with its own printer), so it is wired here to
	// the same notices: downloading, verifying, installing, file by file.
	c.Executor.Progress = func(stage, detail string) {
		c.notice(ctx, revision, pin.SoftwareUpdateRequestID, stage, detail)
	}
	manifest, err := c.Executor.FetchManifest(ctx, pin)
	if err != nil {
		return c.endFailedAttempt(ctx, revision, pin, err)
	}
	if err := c.Executor.Install(ctx, manifest); err != nil {
		return c.endFailedAttempt(ctx, revision, pin, err)
	}
	c.recordInstalled(ctx, pin)
	return c.switchWhenInMaintenance(ctx, revision, pin, manifest)
}

// switchWhenInMaintenance switches to the installed release: at once, or for
// a release that needs the node idle, once the node is in maintenance. The
// release is installed while the models serve; the node then enters
// maintenance, and the maintenance runs the waiting pin again when it is in
// it. installed is nil when the pin waited already (its manifest is kept).
func (c *Consumer) switchWhenInMaintenance(ctx context.Context, revision uint64, pin Pin, installed *manifest) (bool, error) {
	if installed == nil && c.waiting != nil {
		installed = c.waiting.manifest
	}
	if pin.EnterMaintenanceBeforeSwitch {
		if c.Maintenance == nil {
			return c.endFailedAttempt(ctx, revision, pin, &Failure{Code: "software-update-maintenance-unavailable", Retryable: true,
				Message: "this update needs the inference node in maintenance before it switches, and this process cannot start one"})
		}
		inMaintenance, err := c.Maintenance.StartForUpdate(ctx, pin.Version.Exact())
		if err != nil {
			return c.endFailedAttempt(ctx, revision, pin, &Failure{Code: "software-update-maintenance-failed", Retryable: true,
				Message: "the inference node could not enter maintenance for the update: " + err.Error()})
		}
		if !inMaintenance {
			if c.waiting == nil {
				c.notice(ctx, revision, pin.SoftwareUpdateRequestID, noticePhaseInstalling,
					fmt.Sprintf("%s is installed; the inference node enters maintenance and switches to it once it is in maintenance", pin.Version.Exact()))
			}
			c.waiting = &pinWaiting{revision: revision, pin: pin, manifest: installed}
			return false, nil
		}
		c.waiting = nil
	}
	manifest := installed
	// The programs that run as root come before the switch, so the new
	// version never starts against an old one of them
	// (docs/architecture/inference-node-root-program-updates.md, "Where it
	// sits in an update").
	if err := c.updateRootPrograms(ctx, revision, pin.SoftwareUpdateRequestID, manifest); err != nil {
		return c.endFailedAttempt(ctx, revision, pin, err)
	}
	c.notice(ctx, revision, pin.SoftwareUpdateRequestID, noticePhaseSwitching,
		fmt.Sprintf("Switching to %s; the previous version stays for rollback and the node restarts into the new one", pin.Version.Exact()))
	if err := c.Executor.switchForRequest(pin.Version, pin.SoftwareUpdateRequestID); err != nil {
		return c.endFailedAttempt(ctx, revision, pin, err)
	}
	c.recordSwitched(ctx, pin)
	c.switched = true
	if c.Restart != nil {
		c.Restart(fmt.Sprintf("software update to %s", pin.Version.Exact()))
	}
	return true, nil
}

// skipRolledBack reports whether pin is the release this node rolled back
// from, sent again before the control plane heard of the rollback: it is not
// taken again. The record goes once the control plane has stored the
// rolled-back notice (it withdraws the pin itself then, and a new request is
// the operator asking again), or when another pin, or none, arrives.
func (c *Consumer) skipRolledBack(ctx context.Context, pin Pin) bool {
	if c.Executor == nil {
		return false
	}
	rolledBack, err := c.Executor.rolledBackFrom()
	if err != nil {
		c.reportUnexpected(fmt.Errorf("could not read which release this inference node rolled back from: %w", err))
		return false
	}
	if rolledBack.IsZero() {
		return false
	}
	stored := c.SoftwareUpdateNoticesStored == nil
	if !stored {
		if stored, err = c.SoftwareUpdateNoticesStored(ctx); err != nil {
			c.reportUnexpected(fmt.Errorf("could not read whether the control plane stored the rollback notice: %w", err))
			stored = false
		}
	}
	if pin.Version == rolledBack && !stored {
		c.ledgerLogger().Info("not taking the release this inference node rolled back from: the control plane has not stored the rollback yet",
			"release", rolledBack.Exact())
		return true
	}
	if err := c.Executor.forgetRolledBack(); err != nil {
		c.reportUnexpected(fmt.Errorf("could not forget the rolled-back release %s: %w", rolledBack.Exact(), err))
	}
	return false
}

// reportUnexpected logs a failure no operator action fixes and writes its
// error report.
func (c *Consumer) reportUnexpected(err error) {
	c.ledgerLogger().Error("software update", "error", err.Error())
	if c.ReportUnexpected != nil {
		c.ReportUnexpected(err)
	}
}

// HandleWaitingPin runs the pin that waits for the node's maintenance again:
// the node entered it, or the operator ended a maintenance the update was
// waiting in. Nothing waits: nothing happens.
func (c *Consumer) HandleWaitingPin(ctx context.Context) (bool, error) {
	// One lock across the read and the handling: a newer revision that
	// replaces the pin meanwhile is handled before or after, never between.
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if c.waiting == nil {
		return false, nil
	}
	return c.handlePinLocked(ctx, c.waiting.revision, c.waiting.pin)
}

// endWaitingUpdate forgets the pin that waited for maintenance and ends the
// maintenance it started. The caller holds handleMu.
func (c *Consumer) endWaitingUpdate(ctx context.Context) {
	c.waiting = nil
	if c.Maintenance == nil {
		return
	}
	if err := c.Maintenance.EndForUpdate(ctx); err != nil {
		c.reportMaintenanceEndFailure(err)
	}
}

// endUpdateMaintenance ends a maintenance a software update started, when
// no pinned update needs it any more. A maintenance for any other reason
// stays (EndForUpdate checks the reason).
func (c *Consumer) endUpdateMaintenance(ctx context.Context) {
	if c.Maintenance == nil || c.switched {
		return
	}
	if err := c.Maintenance.EndForUpdate(ctx); err != nil {
		c.reportMaintenanceEndFailure(err)
	}
}

// reportMaintenanceEndFailure reports a software update's maintenance that
// did not end: the node stays in maintenance until it restarts, and support
// sees why.
func (c *Consumer) reportMaintenanceEndFailure(err error) {
	c.ledgerLogger().Error("could not end the software update's maintenance; the inference node ends it at its next start",
		"error", err.Error())
	if c.ReportUnexpected != nil {
		c.ReportUnexpected(fmt.Errorf("the inference node could not end the maintenance of its software update: %w", err))
	}
}

// endFailedAttempt ends one attempt at a step's failure: the row is written
// either way, an expected (retryable) failure also becomes a notice and the
// node keeps running its current version and reconciling normally (nil
// return), and anything else returns unchanged for the composition's
// error-report path.
func (c *Consumer) endFailedAttempt(ctx context.Context, revision uint64, pin Pin, cause error) (bool, error) {
	if ctx.Err() != nil {
		// The process stops: no failure of the update, which the next start
		// handles again. The cause is the stop itself, so it is not reported.
		c.ledgerLogger().Info("the software update stopped with the inference node; its next start continues it",
			"release", pin.Version.Exact(), "cause", cause.Error())
		return false, nil //nolint:nilerr // a stopping process is no update failure; the next start retries
	}
	c.recordFailed(ctx, revision, pin, cause)
	// A failure before the switch ends the update's maintenance: the node
	// takes work again on the release it runs.
	if pin.EnterMaintenanceBeforeSwitch {
		c.endWaitingUpdate(ctx)
	}
	var failure *Failure
	if errors.As(cause, &failure) && failure.Retryable {
		c.notice(ctx, revision, pin.SoftwareUpdateRequestID, noticePhaseFailed,
			fmt.Sprintf("The software update did not complete, so this inference node keeps running %s: %s",
				c.RunningVersion.Exact(), failure.Message))
		return false, nil
	}
	if failure != nil && failure.Code == rootProgramsFailedCode && c.ReportUpdateFailure != nil {
		// The machine's own answer is the failure: the report is written here,
		// so the notice the operator reads can name it, and nothing is returned
		// for the caller to report a second time.
		c.notice(ctx, revision, pin.SoftwareUpdateRequestID, noticePhaseFailed,
			fmt.Sprintf("The software update did not complete, so this inference node keeps running %s: %s. %s",
				c.RunningVersion.Exact(), strings.TrimSuffix(failure.Message, "."), reportSentence(c.ReportUpdateFailure(cause))))
		return false, nil
	}
	return false, cause
}

// reportSentence is the next step a notice gives for a failure that wrote an
// error report: its id when the writer returned one.
func reportSentence(reportID string) string {
	if reportID == "" {
		return "This is a defect; contact support and send this inference node's error reports"
	}
	return fmt.Sprintf("This is a defect; error report %s has the detail; contact support with the error report id", reportID)
}

// WatchPendingSwitch completes the marker lifecycle after a restart-by-exit:
// the switched-to version clears its marker once it proves healthy, and a
// version that never becomes healthy within the window rolls the active
// version back to the marker's previous and restarts again. A marker whose
// target is not the running version is stale and simply cleared. A version
// that cannot run at all can reach no code — that case is the documented
// break-glass path (point the current symlink at the previous version
// directory by hand and restart the service), not this watch. client
// reaches the node's own health endpoint at healthURL (the composition hands
// it the client of the node's health and status socket).
func (c *Consumer) WatchPendingSwitch(ctx context.Context, client *http.Client, healthURL string, window time.Duration) {
	pending, restarting := c.watchPendingSwitch(ctx, client, healthURL, window)
	if pending && c.SwitchSettled != nil && ctx.Err() == nil {
		c.SwitchSettled(restarting)
	}
}

// watchPendingSwitch is WatchPendingSwitch's body; it answers whether a
// switch was pending, and whether the process restarts (a rollback).
func (c *Consumer) watchPendingSwitch(ctx context.Context, client *http.Client, healthURL string, window time.Duration) (pending, restarting bool) {
	restarting, pending = c.watchMarker(ctx, client, healthURL, window)
	return pending, restarting
}

// watchMarker watches the pending switch's marker: whether the process
// restarts, and whether a switch was pending at all.
func (c *Consumer) watchMarker(ctx context.Context, client *http.Client, healthURL string, window time.Duration) (restarting, pending bool) {
	marker, err := c.Executor.readMarker()
	if err != nil || marker == nil {
		if err != nil {
			// The marker exists but cannot be read: the honest reading of
			// an unreadable marker is not "nothing is pending" — it once
			// discarded readMarker's own actionable reason (delete it and
			// roll back by hand) with a bare return.
			c.watchDefect(ctx, "", fmt.Sprintf(
				"the pending version switch marker on this inference node could not be read: %s. "+
					"Nothing was changed; the node keeps running the version it started with. If the node is mid-update, "+
					"delete the marker file (.pending-switch beside the current version symlink) and roll back by hand: "+
					"point the current symlink at the previous version directory and restart the service",
				redactForUpdate(err.Error())))
		}
		return false, false
	}
	if marker.Target != c.RunningVersion {
		// The switch already resolved some other way (a rollback ran, or the
		// symlink was fixed by hand): nothing is pending for this version.
		if err := c.Executor.clearMarker(); err != nil {
			c.watchDefect(ctx, marker.SoftwareUpdateRequestID, fmt.Sprintf(
				"a stale pending version switch marker on this inference node could not be cleared: %s. "+
					"Nothing was changed; the node keeps running the version it started with. Delete the marker file "+
					"(.pending-switch beside the current version symlink) by hand if it keeps reappearing",
				redactForUpdate(err.Error())))
		}
		return false, false
	}
	deadline := time.Now().Add(window)
	for {
		if err := ctx.Err(); err != nil {
			return false, true
		}
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if requestErr != nil {
			// A health URL the watch cannot even ask: the marker stays and
			// the window below never resolves it — the defect is named now
			// instead of a silent forever-pending marker.
			c.watchDefect(ctx, marker.SoftwareUpdateRequestID, fmt.Sprintf(
				"this inference node could not build the health check for its pending version switch: %s. "+
					"Nothing was changed; the node keeps running the version it started with. This is a defect; "+
					"an error report has the detail; contact support with the error report id",
				redactForUpdate(requestErr.Error())))
			return false, true
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				if err := c.Executor.clearMarker(); err != nil {
					c.watchDefect(ctx, marker.SoftwareUpdateRequestID, fmt.Sprintf(
						"the new software version proved healthy but its pending switch marker could not be cleared: %s. "+
							"The new version keeps running; delete the marker file (.pending-switch beside the current "+
							"version symlink) by hand so a later restart does not mistake this for a pending switch",
						redactForUpdate(err.Error())))
				}
				c.recordHealthy(ctx)
				c.notice(ctx, 0, marker.SoftwareUpdateRequestID, noticePhaseHealthy,
					fmt.Sprintf("The software update to %s completed: the new version is running and healthy", c.RunningVersion.Exact()))
				c.pruneAfterHealthySwitch(ctx, marker.Previous)
				return false, true
			}
		}
		if time.Now().After(deadline) {
			previous, err := c.Executor.Rollback()
			if err != nil {
				// The never-healthy window closed and the rollback itself
				// failed: the node is still running the version that never
				// became healthy, and the operator must act — the defect
				// names the break-glass path rather than leaving a silent
				// forever-pending switch.
				c.watchDefect(ctx, marker.SoftwareUpdateRequestID, fmt.Sprintf(
					"the new software version did not become healthy in time, and rolling this inference node back to %s failed: %s. "+
						"The node is still running the version that never became healthy. Point the current symlink at the previous "+
						"version directory by hand and restart the service",
					marker.Previous.Exact(), redactForUpdate(err.Error())))
				return false, true
			}
			if err := c.Executor.rememberRolledBack(marker.Target); err != nil {
				c.reportUnexpected(fmt.Errorf("could not record the rolled-back release %s; the node may try it once more: %w",
					marker.Target.Exact(), err))
			}
			c.recordRolledBack(ctx, previous)
			c.reportBootRecordFinding(marker.Target)
			c.notice(ctx, 0, marker.SoftwareUpdateRequestID, noticePhaseRolledBack,
				fmt.Sprintf("The new software version did not become healthy in time, so this inference node rolled back to %s; the previous version stays available for inspection", previous.Exact()))
			if c.Restart != nil {
				c.Restart(fmt.Sprintf("software update to %s never became healthy; rolled back to %s", c.RunningVersion.Exact(), previous.Exact()))
			}
			return true, true
		}
		select {
		case <-ctx.Done():
			return false, true
		case <-time.After(2 * time.Second):
		}
	}
}

// reportBootRecordFinding is the surviving reader: the previous boot
// record -- the failed release's, preserved by the survivor's own Begin --
// states why the rollback happened, and the finding becomes one error
// report. A record whose stamped version is not the target's is the
// strongest finding of all: the release never wrote a record, so its
// program never ran.
// watchDefect reports one WatchPendingSwitch failure branch: the notice
// is what the operator reads while the watch runs, and the error-report
// seam is what the developers read after it. A watch branch that
// swallowed its reason once left a failed switch silently
// forever-pending.
func (c *Consumer) watchDefect(ctx context.Context, softwareUpdateRequestID, message string) {
	c.notice(ctx, 0, softwareUpdateRequestID, noticePhaseFailed, message)
	if c.ReportUnexpected != nil {
		c.ReportUnexpected(errors.New(message))
	}
}

// redactForUpdate is the update path's redaction: the reasons above can
// echo paths and endpoints, and the notice and the report both persist.
func redactForUpdate(message string) string {
	return redaction.RedactSensitiveText(message, redaction.DefaultTextLimit)
}

func (c *Consumer) reportBootRecordFinding(target version.ReleaseVersion) {
	if c.ReportUnexpected == nil {
		return
	}
	finding := bootrecord.ReadPrevious(c.DataDirectory)
	var detail string
	switch {
	case finding.ProcessVersion != target.Exact():
		detail = fmt.Sprintf(
			"the release %s never wrote a boot record on this inference node, so its program never ran at all (an exec or linker-level failure); the rollback kept the previous version running. If the service is not running, point the current symlink at a version directory by hand and restart it; an error report has the detail; contact support with the error report id.",
			target.Exact())
	case finding.Verdict == bootrecord.VerdictStartupFailed:
		detail = fmt.Sprintf(
			"the release %s failed during startup on this inference node: %s; the rollback kept the previous version running. An error report has the detail; contact support with the error report id.",
			target.Exact(), finding.Detail)
	default:
		detail = fmt.Sprintf(
			"the release %s completed its startup (its last recorded step: %s) but never became healthy within the window on this inference node; the rollback kept the previous version running. An error report has the detail; contact support with the error report id.",
			target.Exact(), finding.Detail)
	}
	c.ReportUnexpected(errors.New(detail))
}

func (c *Consumer) notice(ctx context.Context, revision uint64, softwareUpdateRequestID, phase, message string) {
	if c.EmitNotice != nil {
		c.EmitNotice(ctx, revision, softwareUpdateRequestID, phase, message)
	}
}

// validatePin refuses a malformed pin as an unexpected failure: the pin's
// version arrives already parsed through the release vocabulary (a pin
// carrying the zero version never reaches here), so what remains to refuse
// is a manifest digest that is not a 64-character SHA-256. The pin comes
// from the control plane's operator surface, which validates against the
// release manifest before pinning, so a malformed pin is a defect there, not
// an operator's error and not something a retry resolves.
func validatePin(pin Pin) error {
	if len(pin.ManifestSHA256) != 64 || !isLowerHex(pin.ManifestSHA256) {
		return unexpectedFailure("software-update-pin-malformed",
			"the control plane pinned software update %s with manifest digest %q, which is not a 64-character SHA-256, so no update ran; the node keeps its running version. This is a defect in the control plane's update offering; an error report has the detail; contact support with the error report id.",
			pin.Version.Exact(), pin.ManifestSHA256)
	}
	return nil
}

func isLowerHex(value string) bool {
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// The ledger seams: every transition writes its row when a recorder is
// present, and a row that cannot be written never blocks the update -- the
// ledger is the trail, not the machinery. A write that fails is logged
// here with its complete reason, never swallowed: an update lifecycle
// absent from the ledger is a defect an operator must be able to see, and
// the only thing worse than a trail with a hole is a hole nobody noticed.
func (c *Consumer) recordPinned(ctx context.Context, revision uint64, pin Pin) {
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdatePinned(ctx, revision, pin.Version.Exact(), pin.ManifestSHA256); err != nil {
		c.ledgerLogger().Error("could not record the software update's pin in the audit log",
			"release", pin.Version.Exact(), "error", err.Error())
	}
}

func (c *Consumer) recordInstalled(ctx context.Context, pin Pin) {
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdateInstalled(ctx, pin.Version.Exact(), c.RunningVersion.Exact()); err != nil {
		c.ledgerLogger().Error("could not record the software update's install in the audit log",
			"release", pin.Version.Exact(), "error", err.Error())
	}
}

func (c *Consumer) recordSwitched(ctx context.Context, pin Pin) {
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdateSwitched(ctx, pin.Version.Exact(), c.RunningVersion.Exact()); err != nil {
		c.ledgerLogger().Error("could not record the software update's switch in the audit log",
			"release", pin.Version.Exact(), "error", err.Error())
	}
}

func (c *Consumer) recordFailed(ctx context.Context, revision uint64, pin Pin, cause error) {
	if c.Recorder == nil {
		return
	}
	code, message := "software-update-failed", cause.Error()
	var failure *Failure
	if errors.As(cause, &failure) {
		code, message = failure.Code, failure.Message
	}
	if err := c.Recorder.RecordSoftwareUpdateFailed(ctx, revision, pin.Version.Exact(), code, message, true); err != nil {
		c.ledgerLogger().Error("could not record the software update's failure in the audit log",
			"release", pin.Version.Exact(), "error", err.Error())
	}
}

func (c *Consumer) recordHealthy(ctx context.Context) {
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdateHealthy(ctx, c.RunningVersion.Exact()); err != nil {
		c.ledgerLogger().Error("could not record the software update's healthy start in the audit log",
			"release", c.RunningVersion.Exact(), "error", err.Error())
	}
}

func (c *Consumer) recordRolledBack(ctx context.Context, previous version.ReleaseVersion) {
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdateRolledBack(ctx, c.RunningVersion.Exact(), previous.Exact()); err != nil {
		c.ledgerLogger().Error("could not record the software update's rollback in the audit log",
			"release", c.RunningVersion.Exact(), "error", err.Error())
	}
}

// pruneAfterHealthySwitch removes the software versions older than the
// one kept for rollback, at the one moment every switch passes through --
// the switched-to version proving healthy -- whoever started the switch:
// the install command, the update command, or the control plane. A
// version that cannot be removed is logged with its reason and recorded;
// it never undoes the update.
func (c *Consumer) pruneAfterHealthySwitch(ctx context.Context, kept version.ReleaseVersion) {
	result := c.Executor.prune(c.RunningVersion, kept)
	// The ledger row is about software versions: emptying the update cache
	// alone (every switch leaves its archives there) is housekeeping, not
	// a decision anyone audits, and its bytes ride on the next row that
	// removes a version.
	if len(result.Removed) == 0 && len(result.NotRemoved) == 0 {
		return
	}
	for path, reason := range result.NotRemoved {
		c.ledgerLogger().Warn("could not remove an old software version; it stays on disk",
			"version_or_path", path, "error", reason)
	}
	if c.Recorder == nil {
		return
	}
	if err := c.Recorder.RecordSoftwareUpdatePruned(ctx, c.RunningVersion.Exact(), kept.Exact(),
		result.Removed, result.NotRemoved, result.FreedBytes); err != nil {
		c.ledgerLogger().Error("could not record the removal of old software versions in the audit log",
			"release", c.RunningVersion.Exact(), "error", err.Error())
	}
}

// ledgerLogger is the ledger-failure logger, discarding when the consumer
// was built without one (the one-shot CLI process records nothing and has
// no logger of its own to hand).
func (c *Consumer) ledgerLogger() *slog.Logger {
	if c.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return c.Logger
}
