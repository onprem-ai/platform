package processgroup

import (
	"errors"
	"log/slog"

	"golang.org/x/sys/unix"
)

// Alive reads macOS's native process table; macOS has no /proc filesystem.
// A failed inspection must not declare a live process dead. Confirm absence
// with signal 0, otherwise retain it and expose the inspection's reason.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			return false
		}
		slog.Warn("could not inspect the process state; retaining the process as alive", "pid", pid, "error", err.Error())
		return true
	}
	// SZOMB in Darwin's sys/proc.h: terminated, awaiting parent reaping.
	const zombie = 5
	return int(info.Proc.P_pid) == pid && info.Proc.P_stat != zombie
}
