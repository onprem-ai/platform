package processgroup

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Owner is who a process belongs to and which process group it is in: what
// a root command checks before it signals a process group whose id came
// from a record it does not fully trust.
type Owner struct {
	// UID is the process's effective user id.
	UID uint32
	// ProcessGroupID is the process group the process is in; a process
	// leads its group when it equals the pid.
	ProcessGroupID int
}

// OwnerOf reads the owner and the process group of a live process from
// macOS's process table. A process that does not exist answers an error
// wrapping os.ErrNotExist.
func OwnerOf(pid int) (Owner, error) {
	if pid <= 0 {
		return Owner{}, fmt.Errorf("the process id %d names no process", pid)
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			return Owner{}, fmt.Errorf("the process %d does not exist: %w", pid, os.ErrNotExist)
		}
		return Owner{}, fmt.Errorf("could not inspect the process %d: %w", pid, err)
	}
	if int(info.Proc.P_pid) != pid {
		return Owner{}, fmt.Errorf("the process %d does not exist: %w", pid, os.ErrNotExist)
	}
	return Owner{UID: info.Eproc.Ucred.Uid, ProcessGroupID: int(info.Eproc.Pgid)}, nil
}
