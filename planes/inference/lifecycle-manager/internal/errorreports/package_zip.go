// The one archive an error report package becomes: deterministic order,
// symlinks skipped, every arcname relative to the package directory. Both callers
// (the CLI export and the file transfer) produce the same bytes.

package errorreports

import (
	"archive/zip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ZipPackage writes the package directory as a single deterministic zip,
// mirroring zip_error_report_package: sorted paths, symlinks skipped, every
// arcname relative to the package directory.
func ZipPackage(packageDirectory, destination string) (err error) {
	return zipPackage(packageDirectory, destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
}

// ZipPackageAsNewFile is ZipPackage into a file that must not exist yet: an
// existing file at the destination is refused and never replaced. The
// operator's export uses it; the transfer's staging file is its own.
func ZipPackageAsNewFile(packageDirectory, destination string) error {
	err := zipPackage(packageDirectory, destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists and is not replaced; name another file or directory: %w", destination, err)
	}
	return err
}

func zipPackage(packageDirectory, destination string, openFlags int) (err error) {
	// Collect every regular file under the package directory, sorted.
	var paths []string
	walkErr := filepath.WalkDir(packageDirectory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A vanished file or an unreadable subtree is skipped by
			// design: the archive holds what exists. The walk root is the
			// exception -- WalkDir hands the root's error with a nil
			// entry, and a missing or unreadable package directory is not
			// a skip, it is the whole package: returning nil here once
			// produced a valid zero-entry archive and a nil error, and
			// both callers delivered an empty zip as though it were the
			// report.
			if entry == nil {
				return err
			}
			return nil
		}
		if !entry.IsDir() {
			if info, infoErr := entry.Info(); infoErr == nil && info.Mode().IsRegular() {
				paths = append(paths, path)
			}
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	sort.Strings(paths)

	// Create the destination's parent directory.
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil { //nolint:gosec // the export destination's parent is the operator-visible export tree, created at 0755
		return err
	}

	// Write the zip.
	file, err := os.OpenFile(destination, openFlags, 0o644) //nolint:gosec // destination is the operator's chosen export path; writing it is the operation
	if err != nil {
		return err
	}
	archive := zip.NewWriter(file)
	// The archive must be flushed and closed before the file; a close
	// failure after writing means the package bytes may be lost, so it is
	// returned rather than dropped.
	defer func() {
		if closeErr := archive.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		if fileErr := file.Close(); fileErr != nil && err == nil {
			err = fileErr
		}
	}()

	for _, path := range paths {
		// The arcname is relative to the package directory; nothing in the
		// zip can name a path outside it.
		relative, err := filepath.Rel(packageDirectory, path)
		if err != nil {
			continue
		}
		// A path that escapes (via symlinks resolved during the walk) is skipped.
		if strings.HasPrefix(relative, "..") {
			continue
		}
		// Zip names use forward slashes.
		arcname := filepath.ToSlash(relative)
		entry, err := archive.Create(arcname)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path) //nolint:gosec // path was collected by the walk of the package directory, not from operator input
		if err != nil {
			return err
		}
		if _, err := entry.Write(content); err != nil {
			return err
		}
	}
	return nil
}
