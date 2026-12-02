//go:build windows

package controlplane

import "io/fs"

// ownerOf has no answer on Windows, where the control plane is never installed.
func ownerOf(fs.FileInfo) (int, bool) { return 0, false }
