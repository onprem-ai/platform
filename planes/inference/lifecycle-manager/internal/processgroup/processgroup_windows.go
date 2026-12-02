//go:build windows

// The Windows stub. Process groups and /proc are
// Linux concepts; the Windows lifecycle-manager build does not manage
// replica engine processes (the direct-process execution class is
// Linux-only in this slice).

package processgroup

import (
	"context"
	"fmt"
	"log/slog"
	"syscall"
	"time"
)

// Attr returns nil on Windows (no Setpgid equivalent in this slice).
func Attr() *syscall.SysProcAttr { return nil }

// Terminate stops a process by PID with the same escalation. The start
// identity is a Linux /proc concept; Windows callers pass zero
// (unknown, existence-only).
func Terminate(ctx context.Context, pid int, expectedStartTicks int64, timeout time.Duration, isDead func() bool, logger *slog.Logger) error {
	// The Windows implementation uses process handles, not group signals;
	// this stub carries the interface so the build succeeds.
	return fmt.Errorf("process-group termination is not implemented on Windows in this slice")
}

// Alive reports whether a process exists (the Windows task-list check).
func Alive(pid int) bool { return false }

// AliveIdentified is Alive with the start identity; Windows has no /proc
// identity, so it is Alive.
func AliveIdentified(pid int, expectedStartTicks int64) bool { return Alive(pid) }

// Identity is the start-identity token; Windows has no /proc, so it is
// never known.
func Identity(pid int) (int64, bool) { return 0, false }

// Owner is who a process belongs to and which process group it is in.
type Owner struct {
	UID            uint32
	ProcessGroupID int
}

// OwnerOf is not available on Windows: there is no process group to signal.
func OwnerOf(pid int) (Owner, error) {
	return Owner{}, fmt.Errorf("the owner of the process %d cannot be read on Windows in this slice", pid)
}
