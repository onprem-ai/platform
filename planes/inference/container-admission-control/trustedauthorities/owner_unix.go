//go:build !windows

package trustedauthorities

import (
	"io/fs"
	"syscall"
)

// ownerOf answers a file's owner, and whether the file system says one.
func ownerOf(info fs.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(stat.Uid), true
}
