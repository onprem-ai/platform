//go:build windows

package processes

import (
	"errors"
	"os"
	"syscall"
)

// sigTerm and sigKill both map to process termination on Windows, where
// POSIX signals do not exist.
var (
	sigTerm = os.Interrupt
	sigKill = os.Kill
)

// processGroupAttr creates a new process group on Windows. Full
// process-tree cleanup through
// Job Objects arrives with the Windows platform work.
func processGroupAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x00000200}
}

// signalProcessGroup terminates the child by pid on Windows; group signaling
// is not available there.
func signalProcessGroup(pid int, _ os.Signal) error {
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	err = process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
