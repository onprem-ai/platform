//go:build !windows

package engines

import "syscall"

// processPresent is the existence probe for an adopted engine process:
// signal 0 checks the pid exists without delivering a signal, the POSIX
// idiom.
func processPresent(pid int) error {
	return syscall.Kill(pid, 0) //nolint:gosec // signal 0 is the existence probe, not a signal
}
