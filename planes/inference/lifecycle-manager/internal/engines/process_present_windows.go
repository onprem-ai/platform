//go:build windows

package engines

import "fmt"

// processPresent is the existence probe on Windows: POSIX signals do not
// exist, so the probe is the honest refusal — this slice of the lifecycle
// manager manages engine processes on Linux alone, and a Windows build
// that reaches adoption says so rather than pretending the pid was
// checked.
func processPresent(pid int) error {
	return fmt.Errorf(
		"checking whether a process exists is not supported on this operating system (pid %d)", pid)
}
