//go:build !windows

package controlplane

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// MoveDataOutOfInstallDirectory moves what a control plane installed before
// the data folder keeps in its install directory (InstallFolderEntries) into
// the data folder, once: an entry the install directory no longer holds was
// moved already. A folder the data folder already has takes the install
// directory's entries in; a file both have is refused. A move that fails moves back what
// it moved and answers why. Owners and modes are kept: an entry is renamed
// when both folders are on one file system, and copied otherwise.
//
// The lock file stays where it is, in the install directory's state folder
// (moveState): the caller holds it, and the programs of the release before,
// which run on the machine until the update ends, find it held.
func (m Machine) MoveDataOutOfInstallDirectory(layout Layout) (DataMove, error) {
	var move DataMove
	if layout.DataDirectory() == layout.Directory {
		return move, nil
	}
	pending := false
	for _, name := range InstallFolderEntries {
		if m.Exists(filepath.Join(layout.Directory, name)) {
			pending = true
		}
	}
	if !pending {
		return move, nil
	}
	if err := os.MkdirAll(m.path(layout.DataDirectory()), 0o755); err != nil { //nolint:gosec // root's data folder; state/ in it is read by the unprivileged update-sidecar
		return move, fmt.Errorf("could not create the data folder %s: %w", layout.DataDirectory(), err)
	}
	for _, name := range InstallFolderEntries {
		from, to := m.path(filepath.Join(layout.Directory, name)), m.path(filepath.Join(layout.DataDirectory(), name))
		if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var err error
		if name == stateFolderName {
			// Named as moved before it moves: a move of the folder's entries
			// that stops halfway is moved back too.
			move.Moved = append(move.Moved, name)
			err = m.moveState(from, to)
		} else if err = m.moveEntry(from, to); err == nil {
			move.Moved = append(move.Moved, name)
		}
		if err != nil {
			failure := fmt.Errorf("could not move %s to %s: %w", filepath.Join(layout.Directory, name), layout.DataDirectory(), err)
			if backErr := m.MoveDataBack(layout, move); backErr != nil {
				return DataMove{}, errors.Join(failure, backErr)
			}
			return DataMove{}, failure
		}
	}
	return move, nil
}

// MoveDataBack moves what MoveDataOutOfInstallDirectory moved back into the
// install directory, the last moved first: going back to a release that keeps
// its data there.
func (m Machine) MoveDataBack(layout Layout, move DataMove) error {
	var errs []error
	for index := len(move.Moved) - 1; index >= 0; index-- {
		name := move.Moved[index]
		from, to := m.path(filepath.Join(layout.DataDirectory(), name)), m.path(filepath.Join(layout.Directory, name))
		var err error
		if name == stateFolderName {
			err = m.moveStateBack(from, to)
		} else {
			err = m.moveEntry(from, to)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("could not move %s back to %s: %w", filepath.Join(layout.DataDirectory(), name), layout.Directory, err))
		}
	}
	return errors.Join(errs...)
}

// moveState moves the entries of the install directory's state folder into
// the data folder's, all but the lock file. The folder and its lock file stay:
// the lock is the one the programs of the release before take, and a lock
// that moved away is no lock to them (they make the file again and take it).
func (m Machine) moveState(from, to string) error {
	source, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(to, source.Mode().Perm()); err != nil {
			return err
		}
		if err := m.keepOwnerAndMode(source, to); err != nil {
			return err
		}
	}
	return m.moveEntries(from, to)
}

// moveStateBack moves the entries of the data folder's state folder back into
// the install directory's, which kept its lock file, and removes the data
// folder's: a state folder there says that the data is there
// (WhereTheDataIs). The data folder's own lock file is not moved: a command
// of this release made it, and no program of the release before looks there.
func (m Machine) moveStateBack(from, to string) error {
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := removeIfPresent(filepath.Join(from, lockFileName)); err != nil {
		return err
	}
	if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		return m.moveEntry(from, to)
	}
	if err := m.moveEntries(from, to); err != nil {
		return err
	}
	return os.Remove(from)
}

// moveEntries moves every entry of the folder from into the folder to, but
// the lock file.
func (m Machine) moveEntries(from, to string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == lockFileName {
			continue
		}
		if err := m.moveEntry(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// moveEntry moves one file, link or folder from to. A folder that exists at
// to takes the entries in; a file that exists at both is refused.
func (m Machine) moveEntry(from, to string) error {
	source, err := os.Lstat(from)
	if err != nil {
		return err
	}
	target, err := os.Lstat(to)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Rename(from, to); err == nil || !errors.Is(err, syscall.EXDEV) {
			return err
		}
		if err := m.copyTree(from, to); err != nil {
			return errors.Join(err, os.RemoveAll(to))
		}
		return os.RemoveAll(from)
	case err != nil:
		return err
	case source.IsDir() && target.IsDir():
		entries, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := m.moveEntry(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name())); err != nil {
				return err
			}
		}
		return os.Remove(from)
	default:
		return fmt.Errorf("%s exists in both folders", filepath.Base(from))
	}
}

// copyTree copies from to to with the owners and modes of from: files,
// folders and links.
func (m Machine) copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(to, relative)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, destination); err != nil {
				return err
			}
		case info.IsDir():
			if err := os.Mkdir(destination, info.Mode().Perm()); err != nil {
				return err
			}
		default:
			if err := copyFile(path, destination, info.Mode().Perm()); err != nil {
				return err
			}
		}
		return m.keepOwnerAndMode(info, destination)
	})
}

// keepOwnerAndMode gives destination the owner and the mode of source.
func (m Machine) keepOwnerAndMode(source fs.FileInfo, destination string) error {
	if stat, ok := source.Sys().(*syscall.Stat_t); ok {
		chown := m.Chown
		if chown == nil {
			chown = os.Lchown
		}
		if err := chown(destination, int(stat.Uid), int(stat.Gid)); err != nil {
			return fmt.Errorf("could not keep the owner of %s: %w", destination, err)
		}
	}
	if source.Mode()&fs.ModeSymlink == 0 {
		// Mkdir and OpenFile apply the umask; the mode is set again.
		return os.Chmod(destination, source.Mode().Perm())
	}
	return nil
}

func copyFile(from, to string, mode fs.FileMode) (err error) {
	source, err := os.Open(from) //nolint:gosec // a file of the control plane's own folders
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, source.Close()) }()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) //nolint:gosec // a file of the control plane's own folders
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, target.Close()) }()
	if _, err := io.Copy(target, source); err != nil {
		return err
	}
	return target.Sync()
}
