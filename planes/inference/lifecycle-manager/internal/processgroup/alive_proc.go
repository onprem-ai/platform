//go:build !windows && !darwin

package processgroup

import (
	"fmt"
	"os"
	"strings"
)

// Alive reports whether a process exists and is not a zombie. Linux exposes
// this state in /proc; a zombie counts as dead even before its parent reaps it.
func Alive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) //nolint:gosec // fixed proc path built from the kernel's PID
	if err != nil {
		return false
	}
	content := string(data)
	last := strings.LastIndexByte(content, ')')
	return last < 0 || last+2 >= len(content) || content[last+2] != 'Z'
}
