//go:build !windows

package modelweights

import (
	"os"
	"syscall"
)

// linkCount is the number of names a file has on disk; 0 when the platform
// does not say.
func linkCount(info os.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Nlink) //nolint:unconvert // Nlink is uint32 on some platforms
	}
	return 0
}

// deviceOf is the device a file is on; false when the platform does not say.
func deviceOf(info os.FileInfo) (uint64, bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), true //nolint:unconvert,gosec // Dev is int32 on some platforms; a device number is never negative
	}
	return 0, false
}

// fileIdentityOf is the inode that holds a file's bytes: two names with the
// same identity are hard links to one file. False when the platform does not say.
func fileIdentityOf(info os.FileInfo) (fileIdentity, bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fileIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino)}, true //nolint:unconvert,gosec // Dev is int32 on some platforms; device and inode numbers are never negative
	}
	return fileIdentity{}, false
}
