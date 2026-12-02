//go:build windows

package main

import "io/fs"

// linkCount is not read on Windows, where the root commands do not run.
func linkCount(fs.FileInfo) (uint64, bool) { return 0, false }

// ownerUID is not read on Windows, where the root commands do not run.
func ownerUID(fs.FileInfo) (uint32, bool) { return 0, false }

// dropToDataDirectoryOwner has nothing to drop on Windows, where the root
// commands do not run.
func dropToDataDirectoryOwner(string) error { return nil }
