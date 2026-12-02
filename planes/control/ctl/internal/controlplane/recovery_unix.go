//go:build !windows

package controlplane

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// updateAlive is held, shared, by every running update from before its queued
// status until its outcome (Updater.Update), in the host or the update job's
// container, which mounts the install directory at the same path. The kernel
// releases it when the update's process ends.
type updateAlive struct{ file *os.File }

func (m Machine) holdUpdateAlive(layout Layout) (*updateAlive, error) {
	file, err := m.openUpdateAlive(layout)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH); err != nil {
		return nil, errors.Join(fmt.Errorf("could not mark the update as running in %s: %w", layout.UpdateRunningFile(), err), file.Close())
	}
	return &updateAlive{file: file}, nil
}

func (a *updateAlive) release() {
	if a == nil || a.file == nil {
		return
	}
	_ = syscall.Flock(int(a.file.Fd()), syscall.LOCK_UN)
	_ = a.file.Close()
	a.file = nil
}

// AnUpdateRuns reports whether an update's process runs now, on the host or in
// the update job's container: one holds updateAlive.
func (m Machine) AnUpdateRuns(layout Layout) (bool, error) {
	file, err := m.openUpdateAlive(layout)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read whether an update runs (%s): %w", layout.UpdateRunningFile(), err)
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return false, nil
}

func (m Machine) openUpdateAlive(layout Layout) (*os.File, error) {
	if err := os.MkdirAll(m.path(layout.StateDirectory()), 0o755); err != nil {
		return nil, fmt.Errorf("could not create %s: %w", layout.StateDirectory(), err)
	}
	file, err := os.OpenFile(m.path(layout.UpdateRunningFile()), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o644) //nolint:gosec // the install directory's own lock file
	if err != nil {
		return nil, fmt.Errorf("could not open %s: %w", layout.UpdateRunningFile(), err)
	}
	return file, nil
}
