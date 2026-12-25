package updater

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// A release is unproven from the switch until it is healthy; the pending-switch
// marker says so. The watch in the running process rolls back a release that runs
// but does not become healthy (Consumer.WatchPendingSwitch). A release that crashes
// first never lives to the end of that window, because each start begins it again,
// so the starts are counted here.

// MaximumUnprovenStarts is how often an unproven release may start: at this start
// it is rolled back.
const MaximumUnprovenStarts = 5

// maximumUnprovenTime is the second limit, for a marker that cannot be written (a
// full disk) and so cannot count.
const maximumUnprovenTime = 15 * time.Minute

// rollbackNoticeDueFile says that the control plane was not told of the rollback:
// the release that rolled back could not send the notice, or the notice went with
// the database that was replaced. The release that takes over sends it.
const rollbackNoticeDueFile = ".rollback-notice-due"

// RollBackCrashingRelease counts one start of an unproven release and, at
// MaximumUnprovenStarts, points the current symlink back at the previous version.
// The caller then exits, and the service manager starts that version. It is the
// first thing a start does: it needs no settings, no database and no network, so a
// release that fails on one of them is counted too. It answers the release it left
// and the one it went back to, or two zero versions while the release may go on. A
// release whose program cannot run at all reaches no code.
func RollBackCrashingRelease(installRoot string) (from, to version.ReleaseVersion, err error) {
	executor := &Executor{InstallRoot: installRoot}
	marker, err := executor.readMarker()
	if err != nil || marker == nil {
		return from, to, err
	}
	current, err := executor.CurrentVersion()
	if err != nil {
		return from, to, err
	}
	if marker.Target != current || marker.Previous.IsZero() {
		return from, to, nil
	}
	marker.Starts++
	countError := executor.writeMarker(*marker)
	expired := countError != nil && time.Since(marker.At) > maximumUnprovenTime
	if marker.Starts < MaximumUnprovenStarts && !expired {
		return from, to, countError
	}
	if err := executor.markRollbackNoticeDue(); err != nil {
		return from, to, errors.Join(countError, err)
	}
	previous, err := executor.rollBackFrom(marker.Target)
	if err != nil {
		return from, to, errors.Join(countError, err)
	}
	return marker.Target, previous, nil
}

// FailedRelease is the release this install root went back from, when the active
// one is the release that took over: the switch's marker names another target, or
// the rollback recorded it. The zero version otherwise. The start reads it before
// it opens the database, which the failed release may have migrated.
func FailedRelease(installRoot string) (version.ReleaseVersion, error) {
	executor := &Executor{InstallRoot: installRoot}
	current, err := executor.CurrentVersion()
	if err != nil || current.IsZero() {
		return version.ReleaseVersion{}, err
	}
	marker, err := executor.readMarker()
	if err != nil {
		return version.ReleaseVersion{}, err
	}
	if marker != nil {
		if marker.Target == current {
			return version.ReleaseVersion{}, nil
		}
		return marker.Target, nil
	}
	rolledBack, err := executor.rolledBackFrom()
	if err != nil || rolledBack == current {
		return version.ReleaseVersion{}, err
	}
	return rolledBack, nil
}

// MarkRollbackNoticeDue makes the pending-switch watch send the rollback's notice
// again: the caller replaced the database that held it.
func MarkRollbackNoticeDue(installRoot string) error {
	return (&Executor{InstallRoot: installRoot}).markRollbackNoticeDue()
}

func (e *Executor) markRollbackNoticeDue() error {
	path := filepath.Join(e.InstallRoot, rollbackNoticeDueFile)
	if err := atomicWrite(path, nil, 0o644); err != nil {
		return fmt.Errorf("could not record at %s that the control plane is still to be told of the rollback: %w", path, err)
	}
	return nil
}

func (e *Executor) rollbackNoticeDue() bool {
	_, err := os.Stat(filepath.Join(e.InstallRoot, rollbackNoticeDueFile))
	return err == nil
}

func (e *Executor) clearRollbackNoticeDue() error {
	path := filepath.Join(e.InstallRoot, rollbackNoticeDueFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not clear %s: %w", path, err)
	}
	return nil
}

// rollBackFrom rolls back from failed and records it. The record comes first: a
// process that stops between the two leaves the next start able to tell that it
// took over, and with it to restore the database.
func (e *Executor) rollBackFrom(failed version.ReleaseVersion) (version.ReleaseVersion, error) {
	if err := e.rememberRolledBack(failed); err != nil {
		return version.ReleaseVersion{}, fmt.Errorf("could not record the rolled-back release %s: %w", failed.Exact(), err)
	}
	previous, err := e.Rollback()
	if err != nil && previous.IsZero() {
		return previous, errors.Join(err, e.forgetRolledBack())
	}
	return previous, err
}

// writeMarker writes the pending-switch marker.
func (e *Executor) writeMarker(marker switchMarker) error {
	content, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("could not record the version switch: %w", err)
	}
	path := filepath.Join(e.InstallRoot, markerFile)
	if err := atomicWrite(path, content, 0o644); err != nil {
		return directoryFailure(e.InstallRoot, "software directory", err,
			fmt.Errorf("could not record the version switch marker at %s: %w", path, err))
	}
	return nil
}
