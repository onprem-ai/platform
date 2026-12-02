//go:build !windows

package processgroup

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestOwnerOfReadsThisProcesssOwnerAndGroup(t *testing.T) {
	owner, err := OwnerOf(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if int(owner.UID) != os.Geteuid() {
		t.Fatalf("UID = %d, want %d", owner.UID, os.Geteuid())
	}
	group, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if owner.ProcessGroupID != group {
		t.Fatalf("ProcessGroupID = %d, want %d", owner.ProcessGroupID, group)
	}
}

func TestOwnerOfAProcessThatDoesNotExistIsNotExist(t *testing.T) {
	// The kernel's pid_max is at most 2^22, so this pid never exists.
	if _, err := OwnerOf(1 << 30); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OwnerOf = %v, want os.ErrNotExist", err)
	}
}
