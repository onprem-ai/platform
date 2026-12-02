//go:build windows

package trustedauthorities

import "io/fs"

// ownerOf answers no owner on Windows, which has no user ids: the folder is
// read on Linux and macOS only, and the rule is skipped elsewhere.
func ownerOf(fs.FileInfo) (int, bool) { return 0, false }
