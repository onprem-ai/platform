//go:build windows

// The signal seam on Windows, where POSIX signals do not exist: the honest
// refusal, in the shape of the NVML stub — reporting the capability missing
// sends the caller down a path that says so rather than pretending.
package computedeviceprocesses

import (
	"fmt"
	"syscall"
)

// signalProcess cannot deliver POSIX signals on this operating system; the
// error text is the complete reason, and processPresent treats it as "the
// pid's state is unknown", so a wait reports what actually happened rather
// than claiming success.
var signalProcess = func(processID int, signal syscall.Signal) error {
	return fmt.Errorf(
		"signalling processes is not supported on this operating system (pid %d, signal %d)",
		processID, int(signal))
}
