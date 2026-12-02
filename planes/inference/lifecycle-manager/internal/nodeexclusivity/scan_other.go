//go:build !linux

// Package nodeexclusivity supplies the guard on systems without Linux procfs: no
// process facts, so no detection and no takeover. The guard still runs the
// socket check and the port probe — the checks that need no process tree — and --replace-running is
// refused with the reason, never silently ignored: a flag that appeared to
// take over while killing nothing would be worse than the plain bind error
// this check exists to replace.
package nodeexclusivity

import (
	"fmt"
	"runtime"
	"syscall"
)

// scanNodeProcesses cannot find node processes here: the detection reads
// the Linux procfs (cmdline, status, cgroup, stat), and this operating
// system exposes no equivalent. The answer says so, and Ensure turns it
// into the socket check and the port probe alone plus the honest refusal for --replace-running.
var scanNodeProcesses = func(procRoot string, selfProcessID int) (scanResult, error) {
	return scanResult{
		Supported: false,
		UnsupportedReason: fmt.Sprintf(
			"replacing a running inference node requires the Linux process scan, "+
				"which this operating system (%s) does not expose.", runtime.GOOS),
	}, nil
}

// defaultSignalProcess never delivers a signal: without a scan there is no
// process to stop, so the stop path is unreachable, and an honest error is
// the answer if that ever changes rather than a signal that half-works.
var defaultSignalProcess = func(processID int, signal syscall.Signal) error {
	return fmt.Errorf(
		"stopping a process is not supported on this operating system (%s): "+
			"could not send signal %d to pid %d",
		runtime.GOOS, int(signal), processID)
}

// portHolderFinderCommand names the command that shows which process holds
// one port on this operating system: ss is Linux-only, and lsof is the
// equivalent here.
func portHolderFinderCommand(port int) string {
	return fmt.Sprintf("lsof -nP -iTCP:%d -sTCP:LISTEN", port)
}
