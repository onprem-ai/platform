//go:build windows

package modelimages

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// syscallStatT is the statfs shape the inventory reads, filled from
// GetDiskFreeSpaceEx: the total and available bytes, converted to the
// block counts the inventory's arithmetic expects (a nominal 1-byte
// block, so Blocks/Bfree/Bavail are plain byte counts and Bsize is 1).
type syscallStatT struct {
	Blocks, Bfree, Bavail, Bsize int64
}

// statDiskUsage measures one path's volume. Windows has no statfs; the
// Win32 call answers the same three numbers (total, free, available to
// this caller) as bytes, and a failure carries its complete reason — the
// inventory's documented failure shape (zeros, writable=false, the
// reason) depends on an error here, never on a silently zeroed stat.
func statDiskUsage(path string, stat *syscallStatT) error {
	var (
		totalAvailable uint64 // free bytes available to the caller
		totalFree      uint64 // free bytes on the volume
		totalBytes     uint64 // total bytes on the volume
	)
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("could not read the volume for %s: %w", path, err)
	}
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &totalAvailable, &totalFree, &totalBytes); err != nil {
		return fmt.Errorf("could not measure the volume at %s: %w", path, err)
	}
	const nominalBlockSize = 1
	stat.Blocks = int64(totalBytes)     //nolint:gosec // a volume's total bytes fit int64 on any volume Windows addresses
	stat.Bfree = int64(totalFree)       //nolint:gosec // as above
	stat.Bavail = int64(totalAvailable) //nolint:gosec // as above
	stat.Bsize = nominalBlockSize
	return nil
}
