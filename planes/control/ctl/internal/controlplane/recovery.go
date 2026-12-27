package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

// UpdateLogTailLines is how many of an update's last log lines a closing
// message names.
const UpdateLogTailLines = 5

// RecoveredUpdate says what RecoverInterruptedUpdate did.
type RecoveredUpdate struct {
	// Closed is true when an interrupted update was found and closed.
	Closed bool
	// WentBack is true when the release was returned to the previous one.
	WentBack bool
	// DatabasePutBack is true when the database was restored from the dump
	// the update took before its migrations. The control plane's services are
	// stopped then, except its database: the caller starts the release.
	DatabasePutBack bool
	// Message is the message written into the update's status.
	Message string
}

// interruptedUpdate answers the status of an update that stopped before its
// outcome. The caller must hold the lock.
func (m Machine) interruptedUpdate(layout Layout) (status UpdateStatus, interrupted bool, err error) {
	content, err := m.ReadFile(layout.UpdateStatusFile())
	if errors.Is(err, fs.ErrNotExist) {
		return status, false, nil
	}
	if err != nil {
		return status, false, fmt.Errorf("could not read %s: %w", layout.UpdateStatusFile(), err)
	}
	if err := json.Unmarshal(content, &status); err != nil {
		return status, false, fmt.Errorf("%s is not readable: %w", layout.UpdateStatusFile(), err)
	}
	if !slices.Contains(InFlightPhases, status.Phase) {
		return status, false, nil
	}
	runs, err := m.AnUpdateRuns(layout)
	return status, err == nil && !runs, err
}

// RecoverInterruptedUpdate closes an update that stopped without its outcome:
// its status file is in a phase of an update that has not ended (queued,
// downloading, migrating, switching, verifying), and no update's process runs
// (AnUpdateRuns: every update holds a shared flock on state/update-running.lock
// from before its queued status to its outcome, also while it waits for the
// control plane's lock). It does nothing for an update that ended or runs.
//
// The rule:
//   - Switched: the update recorded the digest of its compose file when it
//     began to switch, and compose.yaml is that file. The previous pair is put
//     back (Machine.ReturnToPreviousRelease), so the caller starts the release
//     that ran before, never one half switched.
//   - Not switched: compose.yaml is not the new file (the switch did not start,
//     or the previous pair was kept but the new file was not yet in place).
//     Nothing ran of the new release; compose.next.yaml is removed.
//   - Migrations started: the status names the dump the update took before
//     its migrations (UpdateStatus.DatabaseDump, recorded before they start;
//     an update in switching or verifying always ran them). The release before
//     the update refuses a database a newer one migrated, so the database is
//     put back before anything starts: the stack is stopped, the previous pair
//     put back when the update had switched, the database service started
//     alone, and the dump restored into it (restoreDatabase, the update's own
//     way back). The caller then starts the release.
//
// Either way the status is closed as failed, unexpected, with a message that
// names the phase, the release that runs now, the update's log, and its last
// lines, so the control plane records the outcome and writes its error report.
//
// A dump that is missing or cannot be restored stops the control plane
// instead of starting the previous release on a database it refuses: the stack
// is stopped and kept stopped until onprem-ai-ctl start (an OperatorStop that
// names the update), the status is closed as failed with the dump's path and
// the guide that restores it, and the answer is an error with that message.
//
// The caller must hold the lock; now stamps the status.
func RecoverInterruptedUpdate(ctx context.Context, machine Machine, layout Layout, stack engine.Stack, now time.Time) (RecoveredUpdate, error) {
	status, interrupted, err := machine.interruptedUpdate(layout)
	if err != nil || !interrupted {
		return RecoveredUpdate{}, err
	}
	result := RecoveredUpdate{Closed: true}
	switched := false
	if status.ComposeSHA256 != "" {
		if current, err := machine.ReadFile(layout.ComposeFile()); err == nil {
			switched = fmt.Sprintf("%x", sha256.Sum256(current)) == status.ComposeSHA256
		}
	}
	target := status.TargetRelease
	if target == "" {
		target = "the new release"
	}
	message := fmt.Sprintf("The update to %s did not finish: the machine restarted, or the update was ended, while it was %s. ", target, PhaseWords(status.Phase))
	dump := interruptedUpdateDump(machine, layout, status)
	var stopErr error
	if dump != "" {
		// Whatever runs (the engine starts the services again after a reboot)
		// must not use the database while it is replaced: stopped with the
		// compose file in place, which names every service that may run.
		stopErr = stack.StopStack(ctx)
	}
	if switched && machine.Exists(layout.PreviousComposeFile()) {
		if err := machine.ReturnToPreviousRelease(layout); err != nil {
			return RecoveredUpdate{}, fmt.Errorf("the update to %s stopped after it switched the control plane, and going back to the previous release failed: %w", target, err)
		}
		result.WentBack = true
	} else if err := removeIfPresent(machine.path(layout.NextComposeFile())); err != nil {
		return RecoveredUpdate{}, fmt.Errorf("could not remove %s: %w", layout.NextComposeFile(), err)
	}
	running := runningRelease(machine, layout, status.PreviousRelease)
	switch {
	case dump != "":
		if stopErr != nil {
			return result, notPutBack(ctx, machine, layout, stack, status, message, dump, fmt.Errorf("the control plane's services could not be stopped first: %w", stopErr), now)
		}
		if err := putBackDatabase(ctx, machine, stack, dump); err != nil {
			return result, notPutBack(ctx, machine, layout, stack, status, message, dump, err, now)
		}
		result.DatabasePutBack = true
		message += fmt.Sprintf("Its database update may have run, so the database was put back to how it was before the update, from the save %s, and %s is started on it again; changes made in the control plane while the update ran are not kept. ",
			machine.displayPath(dump), running)
	case result.WentBack:
		message += fmt.Sprintf("The control plane went back to %s, the release it ran before. ", running)
	default:
		message += fmt.Sprintf("Nothing of %s was installed; the control plane still runs %s. ", target, running)
	}
	logPath := filepath.Join(layout.UpdatesDirectory(), status.UpdateRequestID+".log")
	message += fmt.Sprintf("Start the update again under Configuration → Updates. Its whole log is on the control plane's machine in %s.", machine.displayPath(logPath))
	if tail := UpdateLogTail(machine, logPath, 1000-len(message)-20); tail != "" {
		message += " Its last lines: " + tail
	}
	if err := closeInterruptedUpdate(machine, layout, status, message, now); err != nil {
		return RecoveredUpdate{}, err
	}
	result.Message = message
	return result, nil
}

// interruptedUpdateDump is the dump to restore for an interrupted update: the
// one its status names, recorded before its migrations; empty when they did not
// start. A status that names none (written by an updater that did not record
// it) in migrating, switching or verifying takes the dump its request id
// names, when that exists: only a complete dump has that name, and the
// migrations follow it.
func interruptedUpdateDump(machine Machine, layout Layout, status UpdateStatus) string {
	if status.DatabaseDump != "" {
		return status.DatabaseDump
	}
	if !slices.Contains([]string{PhaseMigrating, PhaseSwitching, PhaseVerifying}, status.Phase) || status.UpdateRequestID == "" {
		return ""
	}
	if derived := layout.DatabaseDumpFile(status.UpdateRequestID); machine.Exists(derived) {
		return derived
	}
	return ""
}

// notPutBack stops an interrupted update whose database could not be put
// back: the stack stays stopped until onprem-ai-ctl start, and the status is
// closed with the reason, the save and the next step. It answers the failure.
func notPutBack(ctx context.Context, machine Machine, layout Layout, stack engine.Stack, status UpdateStatus, message, dump string, reason error, now time.Time) error {
	previous := runningRelease(machine, layout, status.PreviousRelease)
	stopped := OperatorStop{StoppedAt: now.UTC(), Command: fmt.Sprintf(
		"onprem-ai-ctl (the update to %s stopped without finishing, and its database could not be put back)", status.TargetRelease)}
	var also []string
	if err := machine.WriteOperatorStop(layout, stopped); err != nil {
		also = append(also, fmt.Sprintf("recording the stop failed (%v)", err))
	}
	if err := stack.StopStack(ctx); err != nil {
		also = append(also, fmt.Sprintf("stopping its services failed (%v)", err))
	}
	where := fmt.Sprintf("The save is %s", machine.displayPath(dump))
	if errors.Is(reason, errDatabaseDumpMissing) {
		where = fmt.Sprintf("The save %s is missing; use the backup you made before the update", machine.displayPath(dump))
	}
	next := fmt.Sprintf(" The control plane is stopped, because %s refuses a database the update changed. %s. Restore it as the guide Backing up and restoring says, then run sudo onprem-ai-ctl start.", previous, where)
	if len(also) > 0 {
		next += " Also: " + strings.Join(also, "; ") + "."
	}
	text := message + "The database could not be put back to how it was before the update: "
	text += errorreports.Crop(reason.Error(), max(1000-len(text)-len(next)-1, 80)) + "." + next
	if err := closeInterruptedUpdate(machine, layout, status, text, now); err != nil {
		return errors.Join(Unexpected("database-not-put-back", text), err)
	}
	return Unexpected("database-not-put-back", text)
}

// closeInterruptedUpdate writes the status as failed, unexpected, with message.
func closeInterruptedUpdate(machine Machine, layout Layout, status UpdateStatus, message string, now time.Time) error {
	status.Phase, status.Cause, status.Message, status.UpdatedAt = PhaseFailed, CauseUnexpected, message, now.UTC().Format(time.RFC3339)
	encoded, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	return machine.WriteFile(layout.UpdateStatusFile(), append(encoded, '\n'), 0o644)
}

func runningRelease(machine Machine, layout Layout, fallback string) string {
	if record, err := InstalledRelease(machine, layout); err == nil && record.Release != "" {
		return record.Release
	}
	if fallback != "" {
		return fallback
	}
	return "the release installed before the update"
}

// UpdateLogTail is the last UpdateLogTailLines lines of an update's log that
// hold text, joined with " | " and cropped to limit characters; empty when the
// log cannot be read.
func UpdateLogTail(machine Machine, path string, limit int) string {
	content, err := machine.ReadFile(path)
	if err != nil || limit <= 0 {
		return ""
	}
	var lines []string
	for line := range bytes.Lines(content) {
		if text := strings.TrimSpace(string(line)); text != "" {
			lines = append(lines, text)
		}
	}
	if len(lines) > UpdateLogTailLines {
		lines = lines[len(lines)-UpdateLogTailLines:]
	}
	return errorreports.Crop(strings.Join(lines, " | "), limit)
}

// PhaseWords is an update's phase as an operator reads it.
func PhaseWords(phase string) string {
	switch phase {
	case PhaseQueued:
		return "waiting to start"
	case PhaseDownloading:
		return "downloading the release"
	case PhaseMigrating:
		return "updating the database"
	case PhaseSwitching:
		return "switching to the new release"
	case PhaseVerifying:
		return "checking the new release"
	}
	return "running (" + phase + ")"
}
