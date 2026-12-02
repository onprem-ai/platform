//go:build darwin

package modelweights

import (
	"os"
	"syscall"
	"time"
)

// statusChangedAt is when the file's content, mode or names last changed
// (its ctime; macOS names the field Ctimespec). Unlike the modification time, no ordinary tool can set it
// back, so a file edited in place always shows a later one.
func statusChangedAt(info os.FileInfo) time.Time {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(int64(stat.Ctimespec.Sec), int64(stat.Ctimespec.Nsec)) //nolint:unconvert // the field widths differ by platform
	}
	return info.ModTime()
}
