//go:build windows

package modelweights

import "os"

type syscallStatT struct {
	Blocks, Bfree, Bavail, Bsize int64
}

func statDiskUsage(path string, stat *syscallStatT) error {
	// Windows has no statfs; GetDiskFreeSpaceEx arrives with the Windows
	// platform work. Until then, storage reports not-unavailable but zeroed.
	return nil
}

func writable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() || (err == nil && info.Mode().Perm()&0200 != 0)
}
