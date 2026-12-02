//go:build !windows && !darwin

package processgroup

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// Owner is who a process belongs to and which process group it is in: what
// a root command checks before it signals a process group whose id came
// from a record it does not fully trust.
type Owner struct {
	// UID is the process's effective user id: the owner of /proc/<pid>.
	UID uint32
	// ProcessGroupID is the process group the process is in (/proc stat
	// field 5); a process leads its group when it equals the pid.
	ProcessGroupID int
}

// OwnerOf reads the owner and the process group of a live process. A process
// that does not exist answers an error wrapping os.ErrNotExist.
func OwnerOf(pid int) (Owner, error) {
	if pid <= 0 {
		return Owner{}, fmt.Errorf("the process id %d names no process", pid)
	}
	directory := fmt.Sprintf("/proc/%d", pid)
	info, err := os.Stat(directory)
	if err != nil {
		return Owner{}, fmt.Errorf("could not inspect the process %d: %w", pid, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Owner{}, fmt.Errorf("could not read the owner of the process %d", pid)
	}
	data, err := os.ReadFile(directory + "/stat") //nolint:gosec // fixed proc path built from an integer pid
	if err != nil {
		return Owner{}, fmt.Errorf("could not inspect the process %d: %w", pid, err)
	}
	content := string(data)
	closing := strings.LastIndexByte(content, ')')
	if closing == -1 {
		return Owner{}, fmt.Errorf("the process %d has an unreadable /proc stat line", pid)
	}
	// After "(comm)": state (field 3), ppid (field 4), pgrp (field 5).
	fields := strings.Fields(content[closing+1:])
	const processGroupIndex = 2
	if len(fields) <= processGroupIndex {
		return Owner{}, fmt.Errorf("the process %d has an unreadable /proc stat line", pid)
	}
	group, err := strconv.Atoi(fields[processGroupIndex])
	if err != nil {
		return Owner{}, fmt.Errorf("the process %d has an unreadable process group: %w", pid, err)
	}
	return Owner{UID: stat.Uid, ProcessGroupID: group}, nil
}
