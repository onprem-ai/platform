//go:build !windows

package modelimages

import (
	"golang.org/x/sys/unix"
)

type syscallStatT = unix.Statfs_t

func statDiskUsage(path string, stat *syscallStatT) error {
	return unix.Statfs(path, stat)
}
