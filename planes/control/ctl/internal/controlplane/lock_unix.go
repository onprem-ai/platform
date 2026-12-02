//go:build !windows

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

// LockHolder is what the lock file says about whoever holds the control
// plane's lock: the command, where it runs, and since when. It is written by
// the holder after it took the lock, and read by whoever waits for it.
type LockHolder struct {
	Command string `json:"command"`
	// Process is the holder's process id where it runs: the host, or the
	// update job's container (Place says which).
	Process int       `json:"process"`
	Place   string    `json:"place"`
	Since   time.Time `json:"since"`
}

// Describe is the holder in an operator's words.
func (h LockHolder) Describe(now time.Time) string {
	if h.Command == "" {
		return "another onprem-ai-ctl command"
	}
	return fmt.Sprintf("%s (running for %s, since %s, process %d in %s)", h.Command,
		words(now.Sub(h.Since).Truncate(time.Second)), clock(h.Since), h.Process, h.Place)
}

// Lock is the control plane's one lock: every writer of the stack and of its
// records holds it (install, update, the return to the previous release,
// start, stop, uninstall, and each round of run). It is an flock on
// state/control-plane.lock, inside the data folder, which the update
// job's container mounts at the same path: the host and the job take the same
// lock. The kernel releases it when its holder dies, so a dead holder leaves
// no lock behind. A release before the data folder has the file in the
// install directory: an update that moves the data holds that one too
// (moveDataFor).
type Lock struct {
	file *os.File
}

// LockWaitReport is called while a command waits for the lock, with who holds
// it; nil says nothing.
type LockWaitReport func(holder LockHolder)

// AcquireLock takes the control plane's lock, waiting until it is free or ctx
// ends; every 30 seconds it reports who holds it. holder is written into the
// file once the lock is held.
func (m Machine) AcquireLock(ctx context.Context, layout Layout, holder LockHolder, waiting LockWaitReport) (*Lock, error) {
	lock, err := m.openLock(layout)
	if err != nil {
		return nil, err
	}
	nextReport := time.Now()
	for {
		err := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = lock.file.Close()
			return nil, fmt.Errorf("could not take the control plane's lock %s: %w", layout.LockFile(), err)
		}
		if waiting != nil && !time.Now().Before(nextReport) {
			waiting(m.ReadLockHolder(layout))
			nextReport = time.Now().Add(30 * time.Second)
		}
		select {
		case <-ctx.Done():
			_ = lock.file.Close()
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if err := lock.writeHolder(holder); err != nil {
		lock.Release()
		return nil, err
	}
	return lock, nil
}

// TryLock takes the lock if it is free; it answers nil, false when another
// command holds it.
func (m Machine) TryLock(layout Layout, holder LockHolder) (*Lock, bool, error) {
	lock, err := m.openLock(layout)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("could not take the control plane's lock %s: %w", layout.LockFile(), err)
	}
	if err := lock.writeHolder(holder); err != nil {
		lock.Release()
		return nil, false, err
	}
	return lock, true, nil
}

// LockHeld reports whether another command holds the lock now, without
// taking it for longer than the test.
func (m Machine) LockHeld(layout Layout) (bool, error) {
	lock, err := m.openLock(layout)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.file.Close() }()
	err = syscall.Flock(int(lock.file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read the control plane's lock %s: %w", layout.LockFile(), err)
	}
	_ = syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	return false, nil
}

func (m Machine) openLock(layout Layout) (*Lock, error) {
	if err := os.MkdirAll(m.path(layout.StateDirectory()), 0o755); err != nil {
		return nil, fmt.Errorf("could not create %s: %w", layout.StateDirectory(), err)
	}
	// O_NOFOLLOW: the state directory is root's; a link there is never ours.
	file, err := os.OpenFile(m.path(layout.LockFile()), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o644) //nolint:gosec // the install directory's own lock file
	if err != nil {
		return nil, fmt.Errorf("could not open the control plane's lock %s: %w", layout.LockFile(), err)
	}
	return &Lock{file: file}, nil
}

func (l *Lock) writeHolder(holder LockHolder) error {
	if holder.Process == 0 {
		holder.Process = os.Getpid()
	}
	if holder.Since.IsZero() {
		holder.Since = time.Now().UTC()
	}
	content, err := json.Marshal(holder)
	if err != nil {
		return err
	}
	if err := l.file.Truncate(0); err != nil {
		return fmt.Errorf("could not write the lock's holder: %w", err)
	}
	if _, err := l.file.WriteAt(append(content, '\n'), 0); err != nil {
		return fmt.Errorf("could not write the lock's holder: %w", err)
	}
	return nil
}

// Release gives the lock back. The holder's line stays in the file as the last
// holder; it means nothing while nobody holds the lock.
func (l *Lock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// ReadLockHolder reads who holds, or last held, the lock.
func (m Machine) ReadLockHolder(layout Layout) LockHolder {
	content, err := os.ReadFile(m.path(layout.LockFile()))
	if err != nil {
		return LockHolder{}
	}
	var holder LockHolder
	if json.Unmarshal([]byte(strings.TrimSpace(string(content))), &holder) != nil {
		return LockHolder{}
	}
	return holder
}

// PlaceHere is where this process runs, for the lock file: the update job's
// container, or the host.
func PlaceHere(inJob bool) string {
	if inJob {
		return "the update job's container"
	}
	if hostname, err := os.Hostname(); err == nil {
		return "host " + hostname
	}
	return "the host"
}
