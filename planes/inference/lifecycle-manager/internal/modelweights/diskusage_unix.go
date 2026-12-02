//go:build !windows

package modelweights

import (
	"golang.org/x/sys/unix"
)

type syscallStatT = unix.Statfs_t

func statDiskUsage(path string, stat *syscallStatT) error {
	return unix.Statfs(path, stat)
}

func writable(path string) bool {
	return unix.Access(path, unix.W_OK) == nil
}
