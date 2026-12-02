//go:build !windows

// The process identity: a pid alone names whichever process the kernel
// most recently handed that number, and the kernel reuses them freely —
// a GPU node churning replica workers recycles pids constantly. The
// identity that survives reuse is the process's own start time (Linux
// /proc field 22, raw clock ticks since boot; the same field the
// computedeviceprocesses inspection already parses), compared before any
// signal so a recycled pid can never be signalled as the process this
// node once knew.

package processgroup

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Identity returns the process's start identity — the raw start ticks
// Linux reports in /proc/<pid>/stat field 22 — and whether it could be
// read. The zero identity (ok=false) means "unknown, existence-only":
// callers keep their old behavior for it rather than guessing.
func Identity(pid int) (startTicks int64, ok bool) {
	if pid <= 0 {
		return 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) //nolint:gosec // fixed proc path built from the kernel's PID
	if err != nil {
		return 0, false
	}
	content := string(data)
	// "(comm)" may contain spaces and parentheses, so the fields after it
	// are located relative to the last ")": fields[0] is state (stat field
	// 3), and starttime is field 22 at index 19.
	closing := strings.LastIndexByte(content, ')')
	if closing == -1 || closing+1 >= len(content) {
		return 0, false
	}
	fields := strings.Fields(content[closing+1:])
	// fields[0] is state; field 22 is index 19 counting state as field 3.
	const starttimeIndex = 19
	if len(fields) <= starttimeIndex {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[starttimeIndex], 10, 64)
	if err != nil {
		return 0, false
	}
	return ticks, true
}
