//go:build !windows

package main

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// linkCount is a file's hard link count.
func linkCount(info fs.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Nlink), true //nolint:unconvert // Nlink is uint16 on darwin and uint64 on linux
}

// ownerUID is a file's owner.
func ownerUID(info fs.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

// dropToDataDirectoryOwner makes this process run as the account that owns
// the data directory when it runs as root, so what it writes there next
// belongs to that account. A data directory owned by root (or absent) keeps
// the process as it is. Go applies the change to every thread.
func dropToDataDirectoryOwner(dataDirectory string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	info, err := os.Stat(dataDirectory)
	if err != nil {
		return nil //nolint:nilerr // no data directory yet: the report goes where the settings say, as before
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid == 0 {
		return nil
	}
	if err := syscall.Setgroups([]int{int(stat.Gid)}); err != nil {
		return fmt.Errorf("could not take the group of the data directory %s to write the error report: %w", dataDirectory, err)
	}
	if err := syscall.Setgid(int(stat.Gid)); err != nil {
		return fmt.Errorf("could not take the group of the data directory %s to write the error report: %w", dataDirectory, err)
	}
	if err := syscall.Setuid(int(stat.Uid)); err != nil {
		return fmt.Errorf("could not take the owner of the data directory %s to write the error report: %w", dataDirectory, err)
	}
	return nil
}
