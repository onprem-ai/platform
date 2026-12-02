//go:build !windows

// The signal seam on systems with POSIX signals. It is a package-level
// function variable, the seam the tests use to intercept the signal and
// fake the kernel's answer without touching any real process.

package computedeviceprocesses

import "syscall"

// signalProcess sends one signal to one pid; signal 0 is the kernel's
// existence probe, which is how waitForExit decides whether a pid is still
// there without disturbing it.
var signalProcess = syscall.Kill
