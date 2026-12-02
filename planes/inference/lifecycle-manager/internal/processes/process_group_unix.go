//go:build !windows

package processes

import (
	"errors"
	"fmt"
	"syscall"
)

// sigTerm and sigKill name the stop signals for the process-group helpers.
var (
	sigTerm = syscall.SIGTERM
	sigKill = syscall.SIGKILL
)

// processGroupAttr starts the child in its own process group so a stop
// reaches its descendants.
func processGroupAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// signalProcessGroup signals the whole process group; the negative pid
// addresses the group, and the child itself is signalled too in case it
// detached.
func signalProcessGroup(pid int, signal syscall.Signal) error {
	var failures []error
	for _, target := range []int{-pid, pid} {
		if err := syscall.Kill(target, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
			failures = append(failures, fmt.Errorf("signaling process target %d with %s: %w", target, signal, err))
		}
	}
	return errors.Join(failures...)
}
