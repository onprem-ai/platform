//go:build windows

package controlplane

import (
	"context"
	"errors"
	"time"
)

// errNoControlPlaneOnWindows: the control plane is never installed on Windows,
// so its lock is never taken there; the commands that take it refuse first.
var errNoControlPlaneOnWindows = errors.New("the control plane is not installed on Windows")

// LockHolder is who holds the control plane's lock.
type LockHolder struct {
	Command string
	Process int
	Place   string
	Since   time.Time
}

// Describe is the holder in an operator's words.
func (h LockHolder) Describe(time.Time) string { return h.Command }

// Lock is the control plane's lock.
type Lock struct{}

// LockWaitReport is called while a command waits for the lock.
type LockWaitReport func(holder LockHolder)

func (m Machine) AcquireLock(context.Context, Layout, LockHolder, LockWaitReport) (*Lock, error) {
	return nil, errNoControlPlaneOnWindows
}
func (m Machine) TryLock(Layout, LockHolder) (*Lock, bool, error) {
	return nil, false, errNoControlPlaneOnWindows
}
func (m Machine) LockHeld(Layout) (bool, error)    { return false, errNoControlPlaneOnWindows }
func (l *Lock) Release()                           {}
func (m Machine) ReadLockHolder(Layout) LockHolder { return LockHolder{} }
func PlaceHere(bool) string                        { return "this machine" }
