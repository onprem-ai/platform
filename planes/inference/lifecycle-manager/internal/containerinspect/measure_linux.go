//go:build linux

package containerinspect

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// mountInfoPath is the kernel's mount table as this process sees it.
const mountInfoPath = "/proc/self/mountinfo"

// measureHostFilesystem finds the filesystem a host path lives on in the
// kernel's mount table (the longest mount point that contains it) and
// measures it with statfs. The mount table is kernel memory and cannot
// block; the statfs runs in the inspection's own goroutine, never on the
// connection's receive loop.
func measureHostFilesystem(_ context.Context, hostPath string) (hostFilesystem, error) {
	content, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return hostFilesystem{}, fmt.Errorf("could not read this inference node's mount table %s: %w", mountInfoPath, err)
	}
	entry, found := filesystemOf(hostPath, parseMountInfo(string(content)))
	if !found {
		return hostFilesystem{}, fmt.Errorf("no filesystem in this inference node's mount table contains %s", hostPath)
	}
	measured := hostFilesystem{Device: entry.Device, MountPoint: entry.MountPoint}
	var stat unix.Statfs_t
	if err := unix.Statfs(hostPath, &stat); err != nil {
		return measured, fmt.Errorf("could not measure the filesystem %s holding %s: %w", entry.MountPoint, hostPath, err)
	}
	blockSize := uint64(stat.Bsize) //nolint:gosec // statfs never reports a negative block size
	measured.TotalBytes = stat.Blocks * blockSize
	measured.AvailableBytes = stat.Bavail * blockSize
	return measured, nil
}

// DeviceOf is the device of the filesystem a host path lives on, from the
// kernel's mount table: the longest mount point that contains the path.
func DeviceOf(hostPath string) (string, error) {
	content, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return "", fmt.Errorf("could not read this inference node's mount table %s: %w", mountInfoPath, err)
	}
	entry, found := filesystemOf(hostPath, parseMountInfo(string(content)))
	if !found {
		return "", fmt.Errorf("no filesystem in this inference node's mount table contains %s", hostPath)
	}
	return entry.Device, nil
}
