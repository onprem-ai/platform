//go:build windows

package modelweights

import (
	"os"
	"time"
)

// linkCount has no answer on Windows, where the inference node does not run
// yet: 0 keeps every blob.
func linkCount(_ os.FileInfo) uint64 { return 0 }

// statusChangedAt is the modification time on Windows, where the inference
// node does not run yet.
func statusChangedAt(info os.FileInfo) time.Time { return info.ModTime() }

// deviceOf: Windows does not say; no directory counts as a mount point.
func deviceOf(os.FileInfo) (uint64, bool) {
	return 0, false
}

// fileIdentityOf: Windows does not say; every name counts as its own file.
func fileIdentityOf(os.FileInfo) (fileIdentity, bool) {
	return fileIdentity{}, false
}
