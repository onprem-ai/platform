// What the root commands (`onprem-ai-node install`, `onprem-ai-node connect`, `onprem-ai-node disconnect`,
// `onprem-ai-node remove-data`, `onprem-ai-node uninstall`) check before they act on anything the
// service account can write: the data directory and the node's database
// belong to the service account, so a file there may be a link it placed, and
// a row there may name any path or any process. Root never follows such a
// link, never removes a path a row names unless the path is one the node
// itself would have written, and never signals a process the service account
// does not own.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

// databaseFileSuffixes are the files SQLite keeps beside the database.
var databaseFileSuffixes = []string{"", "-wal", "-shm", "-journal"}

// unsafeFileFailure is the refusal of a file or directory in the data
// directory that root must not open or hand over: what was found and the
// operator's next step.
func unsafeFileFailure(path, found string) *installer.Failure {
	return &installer.Failure{Code: "data-directory-entry-unsafe", Expected: true, Message: fmt.Sprintf(
		"%s is %s, so this command did not open it or change its owner: the inference node never creates one "+
			"there, and following it as root could change a file outside the inference node's data directory. "+
			"Check who placed it, remove it (rm %s), and run the command again.", path, found, path)}
}

// refuseUnsafeRegularFile refuses a path that exists and is not a regular
// file with one link: a symbolic link, a device, a directory, or a hard link
// to a file elsewhere. A path that does not exist is fine.
func refuseUnsafeRegularFile(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("could not inspect %s: %w", path, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return unsafeFileFailure(path, "a symbolic link")
	case !info.Mode().IsRegular():
		return unsafeFileFailure(path, "not a regular file")
	}
	if links, known := linkCount(info); known && links > 1 {
		return unsafeFileFailure(path, fmt.Sprintf("a file with %d hard links", links))
	}
	return nil
}

// refuseUnsafeDatabase refuses a node database, or one of the files SQLite
// keeps beside it, that is not a plain regular file, before root opens it.
func refuseUnsafeDatabase(databasePath string) error {
	for _, suffix := range databaseFileSuffixes {
		if err := refuseUnsafeRegularFile(databasePath + suffix); err != nil {
			return err
		}
	}
	return nil
}

// refuseUnsafeTree refuses a directory that is itself a link, or holds a link
// to a file elsewhere by a hard link or anything but regular files,
// directories and symbolic links. `chown -R -P` never follows a symbolic
// link, but it does change the owner of a hard-linked file wherever its other
// name lives.
func refuseUnsafeTree(directory string) error {
	info, err := os.Lstat(directory)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("could not inspect %s: %w", directory, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return unsafeFileFailure(directory, "a symbolic link")
	case !info.IsDir():
		return unsafeFileFailure(directory, "not a directory")
	}
	return filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("could not inspect %s: %w", path, err)
		}
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		return refuseUnsafeRegularFile(path)
	})
}

// systemDirectories are directories whose own contents are never model
// weights: the weights directory may not be one of them.
var systemDirectories = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib32", "/lib64", "/libx32", "/media", "/mnt",
	"/opt", "/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/usr/local", "/var", "/var/lib",
	"/Applications", "/Library", "/System", "/Users", "/Volumes", "/private",
}

// systemTrees are directories nothing below of which holds model weights.
var systemTrees = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/sbin", "/sys", "/usr", "/System"}

// trustedCachedFileSetDirectory decides whether root may remove model weights
// in the directory the node's database names. The default directory (the
// data directory's model-weights) is the configuration's own; any other must
// be an absolute, clean path outside the system directories, a real
// directory (not a link), and owned by the service account, as the node's
// own directory change leaves it: a directory the service account owns is
// one it could empty itself, so root removing what it names gives it nothing.
//
// keepWeightsInstead is the command's own way to finish while keeping the
// weights, which the refusal names as the alternative.
func trustedCachedFileSetDirectory(directory, defaultDirectory, rootedDirectory string, serviceAccountUID uint32, keepWeightsInstead string) error {
	refuse := func(reason string) error {
		return &installer.Failure{Code: "cached-file-set-directory-untrusted", Expected: true, Message: fmt.Sprintf(
			"This inference node's database names %q as its cached file set directory, and %s, so nothing in it was "+
				"removed and nothing else was changed. If you moved the model weights there, give the inference "+
				"node's service account ownership of the directory and run the command again; otherwise %s",
			directory, reason, keepWeightsInstead)}
	}
	if directory == defaultDirectory {
		return nil
	}
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return refuse("that is not a clean absolute path")
	}
	for _, system := range systemDirectories {
		if directory == system {
			return refuse("that is a system directory")
		}
	}
	for _, tree := range systemTrees {
		if isWithin(directory, tree) {
			return refuse("that is inside the system directory " + tree)
		}
	}
	info, err := os.Lstat(rootedDirectory)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil // nothing to remove
	case err != nil:
		return refuse(fmt.Sprintf("it could not be inspected (%v)", err))
	case info.Mode()&fs.ModeSymlink != 0:
		return refuse("it is a symbolic link")
	case !info.IsDir():
		return refuse("it is not a directory")
	}
	if owner, known := ownerUID(info); known && owner != serviceAccountUID {
		return refuse(fmt.Sprintf("it is owned by user id %d, not by the inference node's service account", owner))
	}
	return nil
}

// trackedWeightDirectory is one tracked model weight directory, relative to
// the cached file set directory, after its row was validated.
func trackedWeightDirectory(provider, modelWeightsCacheKey, keepWeightsInstead string) (string, error) {
	if err := modelweights.ValidateTrackedDirectory(provider, modelWeightsCacheKey); err != nil {
		return "", &installer.Failure{Code: "model-weight-record-invalid", Expected: true, Message: fmt.Sprintf(
			"This inference node's database tracks a model weight directory that is not one the inference node "+
				"creates (%v), so nothing was removed. The database was changed outside the inference node; %s",
			err, keepWeightsInstead)}
	}
	return filepath.Join(provider, modelWeightsCacheKey), nil
}

// lookupServiceAccountUID is the service account's user id.
func lookupServiceAccountUID(account string) (uint32, error) {
	entry, err := user.Lookup(account)
	if err != nil {
		return 0, fmt.Errorf("could not look up the inference node's service account %s: %w", account, err)
	}
	uid, err := strconv.ParseUint(entry.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("the inference node's service account %s has the user id %q, which is not a number: %w",
			account, entry.Uid, err)
	}
	return uint32(uid), nil
}

// engineProcessRefusal is the gate before root signals the process group a
// replica's recorded engine pid names: never the kernel's own pids, and only
// a process the service account owns that leads its own process group (the
// engine executor starts every engine that way). The database records no
// start identity for the pid, so ownership is what tells the node's engine
// from another process. A process that is gone needs no signal (nil, false).
func engineProcessRefusal(pid int, serviceAccountUID uint32, ownerOf func(int) (processgroup.Owner, error)) (bool, error) {
	if pid < 2 {
		return false, fmt.Errorf("the recorded process id %d is not one the inference node starts", pid)
	}
	owner, err := ownerOf(pid)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner.UID != serviceAccountUID {
		return false, fmt.Errorf("the process %d belongs to user id %d, not to the inference node's service account, "+
			"so it is not a model this node started and was not signalled", pid, owner.UID)
	}
	if owner.ProcessGroupID != pid {
		return false, fmt.Errorf("the process %d does not lead its own process group, so it is not a model this node "+
			"started and was not signalled", pid)
	}
	return true, nil
}
