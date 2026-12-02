// The cached file set directory in its one spelling: every path
// <data directory>/cached-file-sets of this plane is built here, so the
// directory the node writes, the directory an operator moves through the
// control plane, the directory the uninstall sweeps and the directory the
// install labels for containers are always the same one.

package modelweights

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// DirectoryName is the directory inside the data directory that holds the
// cached file sets (model weights and benchmark files) of a node whose
// operator never chose another one.
const DirectoryName = "cached-file-sets"

// earlierDirectoryName is the name the default directory had before release
// 5.6.0. A node renames it once, at start (AdoptEarlierDefaultDirectory).
const earlierDirectoryName = "model-weights"

// DefaultDirectory is the cached file set directory of a data directory: the
// one a node uses until the operator persists a different choice.
func DefaultDirectory(dataDirectory string) string {
	return filepath.Join(dataDirectory, DirectoryName)
}

// EarlierDefaultDirectory is the default directory of a release before 5.6.0,
// <data directory>/model-weights: the uninstall sweeps it, and the install's
// label rule for it is removed.
func EarlierDefaultDirectory(dataDirectory string) string {
	return filepath.Join(dataDirectory, earlierDirectoryName)
}

// EarlierDefaultAdoption is what AdoptEarlierDefaultDirectory did.
type EarlierDefaultAdoption int

const (
	// EarlierDefaultNotFound means no earlier default directory, or the new
	// one exists already; nothing changed.
	EarlierDefaultNotFound EarlierDefaultAdoption = iota
	// EarlierDefaultRenamed means <data>/model-weights became
	// <data>/cached-file-sets.
	EarlierDefaultRenamed
	// EarlierDefaultMountPoint means <data>/model-weights is a mount point (a disk
	// of its own, as the install guides for virtual machines set up), which
	// cannot be renamed; it stays, and the caller keeps it as the chosen
	// directory.
	EarlierDefaultMountPoint
)

// AdoptEarlierDefaultDirectory renames <data directory>/model-weights to
// <data directory>/cached-file-sets when the first exists and the second does
// not: a node updated from a release before 5.6.0 keeps every file, and the
// rename is one directory entry on the same filesystem, whatever the files
// weigh. A node whose new directory exists already, or that never had the
// old one, changes nothing. A mount point is not renamed (the disk would have
// to be mounted again): it is answered as EarlierDefaultMountPoint, and the
// node keeps using it. A failed rename is returned with its reason: the node
// cannot tell where its files are.
func AdoptEarlierDefaultDirectory(dataDirectory string) (EarlierDefaultAdoption, error) {
	earlier := EarlierDefaultDirectory(dataDirectory)
	current := DefaultDirectory(dataDirectory)
	if _, err := os.Lstat(current); err == nil {
		return EarlierDefaultNotFound, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return EarlierDefaultNotFound, fmt.Errorf("could not look for the cached file set directory %s: %w", current, err)
	}
	info, err := os.Lstat(earlier)
	if errors.Is(err, fs.ErrNotExist) {
		return EarlierDefaultNotFound, nil
	}
	if err != nil {
		return EarlierDefaultNotFound, fmt.Errorf("could not look for the earlier model weights directory %s: %w", earlier, err)
	}
	if !info.IsDir() {
		return EarlierDefaultNotFound, fmt.Errorf("%s is not a directory, so it cannot become the cached file set directory %s; "+
			"move it away, then start the inference node again", earlier, current)
	}
	mounted, err := isMountPoint(earlier)
	if err != nil {
		return EarlierDefaultNotFound, err
	}
	if mounted {
		return EarlierDefaultMountPoint, nil
	}
	if err := os.Rename(earlier, current); err != nil {
		return EarlierDefaultNotFound, fmt.Errorf("could not rename the model weights directory %s to the cached file set directory %s: %w; "+
			"rename it by hand (sudo mv %s %s), then start the inference node again", earlier, current, err, earlier, current)
	}
	return EarlierDefaultRenamed, nil
}

// isMountPoint reports whether a directory is the root of a filesystem of its
// own: its device differs from its parent's.
func isMountPoint(directory string) (bool, error) {
	own, err := os.Stat(directory)
	if err != nil {
		return false, fmt.Errorf("could not read %s: %w", directory, err)
	}
	parent, err := os.Stat(filepath.Dir(directory))
	if err != nil {
		return false, fmt.Errorf("could not read %s: %w", filepath.Dir(directory), err)
	}
	ownDevice, ownKnown := deviceOf(own)
	parentDevice, parentKnown := deviceOf(parent)
	return ownKnown && parentKnown && ownDevice != parentDevice, nil
}
